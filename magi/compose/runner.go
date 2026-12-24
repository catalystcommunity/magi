package compose

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/model"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	"github.com/catalystcommunity/magi/primitives/execution/egressenv"
	"github.com/catalystcommunity/magi/primitives/execution/envd"
	modelsapi "github.com/catalystcommunity/magi/primitives/models/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// ScopeRunner lets a runner use RunnerService and the model proxy.
const ScopeRunner = "magi:runner"

// ScopePublish approves a runner for release builds and the publish step
// (decision record 0026, decision 10). A release build becomes the running
// Magi, its services, and the release of each runner; the publish step
// pushes to the upstream. The token decides, not the configuration that a
// runner reports: a runner machine is not trusted for that.
const ScopePublish = "magi:publish"

// labelApproved is the artifact label that Magi sets on a release artifact
// of an approved runner: the name of that runner. Magi removes the label
// from the labels of each runner request, so only Magi sets it, and the
// release step checks it again.
const labelApproved = "approved_runner"

// releaseKind reports whether an artifact of the kind is a release
// artifact: magi-server or a service ("build"), the Android app
// ("app-build"), or the packages of a fleet program ("runner-package-build",
// "inference-package-build").
func releaseKind(kind string) bool {
	return kind == "build" || kind == "app-build" || strings.HasSuffix(kind, "-package-build")
}

// releaseOutput reports whether a step output names a release artifact:
// the outputs of the release builds of the runner (magi/runner,
// buildRelease, buildPackages, buildApp) that the release and rollout steps
// read.
func releaseOutput(key string) bool {
	return key == "build.binary" || strings.HasPrefix(key, "build.service.") || key == "app.package" || strings.HasSuffix(key, ".packages")
}

// approved reports whether the caller has the scope ScopePublish.
func approved(ctx context.Context) bool {
	p, ok := authn.From(ctx)
	return ok && p.Has(ScopePublish)
}

// notApproved is the refusal of a release action of runner name.
func notApproved(name, what string) error {
	return rpc.Denied("runner %s cannot %s: its token has no scope %s. Mint a runner token with the scopes %s,%s (magi/README.md, \"Runners\")",
		name, what, ScopePublish, ScopeRunner, ScopePublish)
}

// RunnerQueue returns the queue of a step that runner runs.
func RunnerQueue(runner, step string) string { return "runner." + runner + "." + step }

// Runners implements RunnerService. A runner connects to Magi; Magi never
// connects to it. Magi forwards each call to the workflow, artifacts, and
// conversation services with its own service token.
type Runners struct{ S *System }

var _ magiapi.RunnerService = (*Runners)(nil)

// runnerName returns the name of the calling runner.
func runnerName(ctx context.Context) (string, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return "", err
	}
	name, ok := strings.CutPrefix(p.Subject, "runner:")
	if !ok || name == "" || p.Kind != authn.KindService || !p.Has(ScopeRunner) {
		return "", rpc.Denied("a runner token (subject runner:<name>, scope %s) is required", ScopeRunner)
	}
	return name, nil
}

// runnerLease is the lease of a step of a runner. Each call of the runner
// for the step starts it again; the runner sends a heartbeat each 30
// seconds. A runner reaches the workflow service only through Magi, so
// the lease is longer than a restart of Magi with some margin: the step
// of a runner must not end because Magi started again. The cost is the
// time until Magi sees a runner that is gone with no word.
const runnerLease = 5 * time.Minute

// held checks that the caller is a runner that holds the claim of the step.
// A claim is a secret that only the claimant got, and a runner can claim
// only from its own queues.
func (r *Runners) held(ctx context.Context, st magiapi.RunnerStep) (context.Context, error) {
	if _, err := runnerName(ctx); err != nil {
		return nil, err
	}
	sctx := r.S.AsService(ctx)
	ack, err := r.S.Workflow.Heartbeat(sctx, workflowapi.HeartbeatRequest{Run: st.Run, Step: st.Step, Claim: st.Claim, LeaseMs: ptr(uint64(runnerLease.Milliseconds()))})
	if err != nil {
		return nil, err
	}
	if !ack.Ok {
		return nil, rpc.Conflict("the claim of %s/%s is not held", st.Run, st.Step)
	}
	return sctx, nil
}

func (r *Runners) Claim(ctx context.Context, req magiapi.RunnerClaimRequest) (magiapi.RunnerClaimResponse, error) {
	name, err := runnerName(ctx)
	if err != nil {
		return magiapi.RunnerClaimResponse{}, err
	}
	if !strings.HasPrefix(req.Queue, "runner."+name+".") {
		return magiapi.RunnerClaimResponse{}, rpc.Denied("runner %s can claim only from queues runner.%s.*", name, name)
	}
	if req.Queue == RunnerQueue(name, "publish") && !approved(ctx) {
		return magiapi.RunnerClaimResponse{}, notApproved(name, "claim the publish step")
	}
	wait := uint64(20000)
	if req.WaitMs != nil {
		wait = min(*req.WaitMs, 25000)
	}
	res, err := r.S.Workflow.Claim(r.S.AsService(ctx), workflowapi.ClaimRequest{
		Queue: req.Queue, Worker: "runner:" + name, WaitMs: &wait, LeaseMs: ptr(uint64(runnerLease.Milliseconds())),
	})
	if err != nil || res.Assignment == nil {
		return magiapi.RunnerClaimResponse{}, err
	}
	a := res.Assignment
	// A runner gets a step only of work whose dispatch permits it now.
	if !r.S.permitted(r.S.AsService(ctx), *a) {
		return magiapi.RunnerClaimResponse{}, nil
	}
	vars := a.Vars
	if a.Step == "work" {
		if vars, err = r.S.roundCost(r.S.AsService(ctx), *a); err != nil || vars == nil {
			return magiapi.RunnerClaimResponse{}, err
		}
	}
	if (a.Step == "merge" || a.Step == "rebuild") && approved(ctx) {
		vars = r.S.withRenderValues(vars)
	}
	return magiapi.RunnerClaimResponse{Assignment: &magiapi.RunnerAssignment{
		Run: a.Run, Step: a.Step, Attempt: a.Attempt, Claim: a.Claim, Owner: a.Owner, Vars: vars,
	}}, nil
}

// RenderValuesVar is the variable of a merge or rebuild step of a runner
// that builds releases: the values file of the installation (Config
// RenderValues). The runner renders the released commit with it
// (RenderScript). Magi adds it to the claim only, so that the run
// variables do not keep it.
const RenderValuesVar = "render.values"

// withRenderValues gives vars with RenderValuesVar. With no values file,
// or a file that Magi cannot read, the runner gets no values: then the
// release rolls out images only, as before, and the log tells why.
func (s *System) withRenderValues(vars map[string]string) map[string]string {
	if s.Cfg.RenderValues == "" {
		return vars
	}
	b, err := os.ReadFile(s.Cfg.RenderValues)
	if err != nil {
		s.Log.Warn("render values: a release does not apply the render of its commit", "err", err)
		return vars
	}
	out := maps.Clone(vars)
	if out == nil {
		out = map[string]string{}
	}
	out[RenderValuesVar] = string(b)
	return out
}

// roundCost gives the vars of a work round of a code change under the cost
// limit of the task (docs/models.md, "Cost limit of a run"). The limit is
// for all rounds of the task: a revise, a round after the checks, and a
// round that runs again after its worker was lost would each get the whole
// limit again. So the model var of the round gets the rest of the limit as
// max_cost_usd, and the apprentice stops the round there.
//
// When nothing is left, the round does not start: roundCost ends the step
// as the apprentice ends a round at its step limit, and gives nil. The
// checks decide about the work that is there. A change that passes goes to
// the review; else guard_stop sends the task to the backup step, which
// tells the person. A plain "fail" of the step would start no review, and a
// "retry" would claim the same empty budget again.
func (s *System) roundCost(ctx context.Context, a workflowapi.Assignment) (map[string]string, error) {
	limit := s.costLimit(ctx, a.Vars["model"])
	if limit <= 0 {
		return a.Vars, nil
	}
	run, err := s.Workflow.GetRun(ctx, workflowapi.GetRunRequest{Id: a.Run})
	if err != nil {
		return nil, err
	}
	if run.Definition != CodeChange {
		return a.Vars, nil
	}
	spent := runCost(run)
	if spent >= limit {
		why := fmt.Sprintf("cost limit: %.2f of %.2f dollars spent", spent, limit)
		if _, err := s.Workflow.Progress(ctx, workflowapi.ProgressRequest{Run: a.Run, Step: a.Step, Claim: a.Claim,
			Note: "The work round does not start: " + why + "."}); err != nil {
			return nil, err
		}
		_, err := s.Workflow.Complete(ctx, workflowapi.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: "done",
			Outputs: map[string]string{"apprentice.status": "cost_limit", "apprentice.summary": "Stopped: " + why + ".",
				"apprentice.steps": "0", "apprentice.tool_calls": "0", "apprentice.error": "", "apprentice.blocked": "",
				"apprentice.guard_stop": "true", "apprentice.cost_usd": ""}})
		return nil, err
	}
	m := map[string]any{}
	if v := strings.TrimSpace(a.Vars["model"]); strings.HasPrefix(v, "{") {
		if json.Unmarshal([]byte(v), &m) != nil {
			// The apprentice refuses the var and ends the step with the
			// reason; a refused claim would come back again and again.
			return a.Vars, nil
		}
	} else if v != "" {
		m["name"] = v
	}
	// To the micro-dollar: a difference of two floats has digits that are
	// no money.
	m["max_cost_usd"] = math.Round((limit-spent)*1e6) / 1e6
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	vars := maps.Clone(a.Vars)
	vars["model"] = string(b)
	return vars, nil
}

// costLimit gives the cost limit of a task in dollars, 0 for none: the
// max_cost_usd of the model var, else cost.max_run_usd of the catalog
// model of the work. A model with no cost in the catalog has no limit.
func (s *System) costLimit(ctx context.Context, model string) float64 {
	var m struct {
		Name    string   `json:"name"`
		MaxCost *float64 `json:"max_cost_usd"`
	}
	if v := strings.TrimSpace(model); strings.HasPrefix(v, "{") {
		json.Unmarshal([]byte(v), &m)
	} else {
		m.Name = v
	}
	var sel *modelsapi.Selector
	if m.Name != "" && m.Name != "coder" {
		sel = &modelsapi.Selector{Name: ptr(m.Name), OnlyName: ptr(true)}
	}
	ms, err := s.Router.Models(ctx, "step."+CodeChange+".work", sel, false)
	if err != nil {
		// The apprentice reads the catalog again; its limit of the round is
		// the limit of the catalog.
		s.Log.Warn("cost limit", "model", m.Name, "err", err)
	}
	if len(ms) > 0 {
		if c := ms[0].Cost; c.InputPerMtok == 0 && c.OutputPerMtok == 0 {
			return 0
		}
	}
	if m.MaxCost != nil {
		return *m.MaxCost
	}
	if len(ms) > 0 && ms[0].Cost.MaxRunUsd != nil {
		return *ms[0].Cost.MaxRunUsd
	}
	return 0
}

// stepCost gives the dollars that a step attempt spent: the newest cost of
// its progress, or nil when its worker reported none.
func stepCost(st workflowapi.StepState) *float64 {
	for i := len(st.Progress) - 1; i >= 0; i-- {
		if c := st.Progress[i].CostUsd; c != nil {
			return c
		}
	}
	return nil
}

// runCost gives the dollars of all steps of run, also of the attempts
// whose worker was lost.
func runCost(run workflowapi.Run) float64 {
	sum := 0.0
	for _, st := range run.History {
		if c := stepCost(st); c != nil {
			sum += *c
		}
	}
	return sum
}

func (r *Runners) Heartbeat(ctx context.Context, req magiapi.RunnerStep) (magiapi.RunnerAck, error) {
	sctx, err := r.held(ctx, req)
	if err != nil {
		return magiapi.RunnerAck{}, err
	}
	ack := magiapi.RunnerAck{Ok: true}
	// The stall check asks the runner to end the step with its work kept.
	if why := r.S.stopAsked(sctx, req.Run, req.Step); why != "" {
		ack.Stop = &why
	}
	return ack, nil
}

func (r *Runners) Progress(ctx context.Context, req magiapi.RunnerProgressRequest) (magiapi.RunnerAck, error) {
	sctx, err := r.held(ctx, req.Step)
	if err != nil {
		return magiapi.RunnerAck{}, err
	}
	_, err = r.S.Workflow.Progress(sctx, workflowapi.ProgressRequest{Run: req.Step.Run, Step: req.Step.Step, Claim: req.Step.Claim, Note: req.Note, Ref: req.Ref,
		CostUsd: req.CostUsd})
	return magiapi.RunnerAck{Ok: err == nil}, err
}

func (r *Runners) Complete(ctx context.Context, req magiapi.RunnerCompleteRequest) (magiapi.RunnerAck, error) {
	name, err := runnerName(ctx)
	if err != nil {
		return magiapi.RunnerAck{}, err
	}
	if !approved(ctx) {
		for k := range req.Outputs {
			if releaseOutput(k) {
				return magiapi.RunnerAck{}, notApproved(name, "give the output "+k)
			}
		}
	}
	outputs, err := r.S.prWaitTurn(r.S.AsService(ctx), req.Step.Run, req.Step.Step, req.Outcome, req.Outputs)
	if err != nil {
		return magiapi.RunnerAck{}, err
	}
	_, err = r.S.Workflow.Complete(r.S.AsService(ctx), workflowapi.CompleteRequest{
		Run: req.Step.Run, Step: req.Step.Step, Claim: req.Step.Claim, Outcome: req.Outcome, Outputs: outputs, Error: req.Error,
	})
	return magiapi.RunnerAck{Ok: err == nil}, err
}

func (r *Runners) PutArtifact(ctx context.Context, req magiapi.RunnerPutArtifactRequest) (magiapi.RunnerPutArtifactResponse, error) {
	name, err := runnerName(ctx)
	if err != nil {
		return magiapi.RunnerPutArtifactResponse{}, err
	}
	release := releaseKind(req.Labels["kind"])
	if release && !approved(ctx) {
		return magiapi.RunnerPutArtifactResponse{}, notApproved(name, "store a release artifact (kind "+req.Labels["kind"]+")")
	}
	sctx, err := r.held(ctx, req.Step)
	if err != nil {
		return magiapi.RunnerPutArtifactResponse{}, err
	}
	run, err := r.S.Workflow.GetRun(sctx, workflowapi.GetRunRequest{Id: req.Step.Run})
	if err != nil {
		return magiapi.RunnerPutArtifactResponse{}, err
	}
	labels := map[string]string{}
	for k, v := range req.Labels {
		labels[k] = v
	}
	delete(labels, labelApproved)
	if release {
		labels[labelApproved] = name
	}
	labels["run"], labels["step"] = req.Step.Run, req.Step.Step
	a, err := r.S.Artifacts.Put(sctx, artifactsapi.PutRequest{MediaType: req.MediaType, Body: req.Body, Owner: ptr(run.Owner), Labels: labels})
	if err != nil {
		return magiapi.RunnerPutArtifactResponse{}, err
	}
	return magiapi.RunnerPutArtifactResponse{Digest: a.Digest}, nil
}

func (r *Runners) Post(ctx context.Context, req magiapi.RunnerPostRequest) (magiapi.RunnerAck, error) {
	sctx, err := r.held(ctx, req.Step)
	if err != nil {
		return magiapi.RunnerAck{}, err
	}
	run, err := r.S.Workflow.GetRun(sctx, workflowapi.GetRunRequest{Id: req.Step.Run})
	if err != nil {
		return magiapi.RunnerAck{}, err
	}
	as := workflowapi.Assignment{Run: run.Id, Step: req.Step.Step, Claim: req.Step.Claim, Owner: run.Owner, Vars: run.Vars}
	if title := strings.TrimSpace(deref(req.Notice)); title != "" {
		urgency := deref(req.Urgency)
		if urgency != "low" && urgency != "high" {
			urgency = "normal"
		}
		r.S.report(sctx, as, urgency, title, req.Text)
	} else {
		r.S.post(sctx, as, req.Text)
	}
	return magiapi.RunnerAck{Ok: true}, nil
}

func (r *Runners) RunStatus(ctx context.Context, req magiapi.RunnerRunStatusRequest) (magiapi.RunnerRunStatusResponse, error) {
	name, err := runnerName(ctx)
	if err != nil {
		return magiapi.RunnerRunStatusResponse{}, err
	}
	run, err := r.S.Workflow.GetRun(r.S.AsService(ctx), workflowapi.GetRunRequest{Id: req.Run})
	if err != nil {
		return magiapi.RunnerRunStatusResponse{}, err
	}
	// Only runs that this runner works on.
	if run.Vars["runner"] != name {
		return magiapi.RunnerRunStatusResponse{}, rpc.NotFound("run %s not found", req.Run)
	}
	res := magiapi.RunnerRunStatusResponse{Status: run.Status}
	if run.Status == "waiting" && run.CurrentStep == "review" && run.Vars["base"] != "" {
		// An eval run at review: approve and revise are refused, so only
		// reject and cancel are left, and they do not use the environment.
		// The change and the outputs are on the branch and in artifacts.
		// A series of eval runs kept a VM for each waiting run and used all
		// the memory of the runner host (2026-12-04).
		res.Release = ptr(true)
	}
	return res, nil
}

func (r *Runners) Hello(ctx context.Context, req magiapi.RunnerHelloRequest) (magiapi.RunnerHelloResponse, error) {
	name, err := runnerName(ctx)
	if err != nil {
		return magiapi.RunnerHelloResponse{}, err
	}
	r.S.fleet.seen(magiapi.RunnerInfo{Name: name, Version: req.Version, Os: req.Os, Arch: req.Arch, Repos: nonNil(req.Repos),
		Publishes: nonNil(req.Publishes), CanPublish: approved(ctx), Busy: req.Busy, SeenMs: uint64(time.Now().UnixMilli()), UpdateError: req.UpdateError,
		Status: req.Status, RepoFacts: keepRepoFacts(req.RepoFacts, req.Repos)})
	u, err := r.S.fleetUpdate(ctx, runnerProgram, req.Version, req.Os, req.Arch, deref(req.UpdateError))
	if err != nil || u == nil {
		return magiapi.RunnerHelloResponse{}, err
	}
	return magiapi.RunnerHelloResponse{Update: &magiapi.RunnerUpdate{Version: u.version, Digest: u.digest, Size: u.size}}, nil
}

func (r *Runners) GetPackage(ctx context.Context, req magiapi.RunnerGetPackageRequest) (magiapi.RunnerGetPackageResponse, error) {
	if _, err := runnerName(ctx); err != nil {
		return magiapi.RunnerGetPackageResponse{}, err
	}
	d, b, err := r.S.fleetPackage(ctx, runnerProgram, req.Version, req.Os, req.Arch)
	return magiapi.RunnerGetPackageResponse{Digest: d, Body: b}, err
}

func (r *Runners) GetArtifact(ctx context.Context, req magiapi.RunnerGetArtifactRequest) (magiapi.RunnerGetArtifactResponse, error) {
	sctx, err := r.held(ctx, req.Step)
	if err != nil {
		return magiapi.RunnerGetArtifactResponse{}, err
	}
	g, err := r.S.Artifacts.Get(sctx, artifactsapi.GetRequest{Digest: req.Digest})
	if err != nil {
		return magiapi.RunnerGetArtifactResponse{}, err
	}
	// Only evidence of this run.
	if g.Artifact.Labels["run"] != req.Step.Run {
		return magiapi.RunnerGetArtifactResponse{}, rpc.NotFound("artifact %s not found", req.Digest)
	}
	return magiapi.RunnerGetArtifactResponse{MediaType: g.Artifact.MediaType, Body: g.Body}, nil
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// ModelProxy serves an OpenAI-compatible Chat Completions endpoint for
// runners at /runner/v1/chat/completions. It sends the request to the
// coding model with Magi's own provider key, so a runner machine holds no
// provider key. The model name in the request names the model in the
// catalog ("coder" without a var): the router selects the models of the
// task step.code-change.work and the proxy tries them in order. With no
// router, or with no catalog default for the task, the fixed model c is
// the fallback. A streamed answer goes to the runner chunk by chunk, so
// that the runner sees a provider that stops sending (its idle limit).
// Each call is logged with its status and time.
//
// A model of the inference hosts has no host: the placement selects the
// host of each call (decision record 0016, placement.go). It loads the
// model when no host has it. For the first model of the chain, the model
// that the run names or that the task prefers, the host can stop idle
// engines to make room. A host that refuses a model that its report
// called loaded ("not_loaded") gets a second placement, from a new report.
func ModelProxy(ver *authn.Verifier, c *model.Client, router *ModelRouter, log *slog.Logger) http.Handler {
	// The gateway route /runner/v1/ permits 900 s (deploy/render.py).
	hc := &http.Client{Timeout: 15 * time.Minute}
	if c.HTTP != nil {
		hc.Transport = c.HTTP.Transport
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "use POST", http.StatusMethodNotAllowed)
			return
		}
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		p, err := ver.Verify(tok)
		if err == nil {
			_, err = runnerName(authn.With(r.Context(), p))
		}
		if err != nil {
			http.Error(w, `{"error":{"message":"a runner token is required"}}`, http.StatusUnauthorized)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(&body); err != nil {
			http.Error(w, `{"error":{"message":"bad request body"}}`, http.StatusBadRequest)
			return
		}
		name, _ := body["model"].(string)
		chain, err := runnerModels(r.Context(), c, router, name)
		if err != nil {
			// An unknown model name is a bad request; a catalog that does
			// not answer is a bad gateway.
			status := http.StatusBadRequest
			if code := rpc.CodeOf(err); code != 0 {
				status = code
			}
			http.Error(w, `{"error":{"message":`+strconv.Quote(err.Error())+`}}`, status)
			return
		}
		start := time.Now()
		stream, _ := body["stream"].(bool)
		replaced := false
		for i := 0; i < len(chain); i++ {
			m := chain[i]
			last := i == len(chain)-1
			// A busy inference host answers 503; a host that is down fails
			// the connection. The next model of the chain takes the call.
			body["model"] = m.Model
			base, done := m.BaseURL, func(int) {}
			if m.Placed != nil {
				root, d, err := router.Hosts.route(r.Context(), *m.Placed, i == 0)
				if err != nil {
					log.Warn("runner model call", "runner", p.Subject, "model", m.Model, "catalog", m.Name, "stream", stream,
						"err", err, "ms", time.Since(start).Milliseconds())
					if last {
						http.Error(w, `{"error":{"type":"not_loaded","message":`+strconv.Quote(err.Error())+`}}`, http.StatusServiceUnavailable)
						return
					}
					continue
				}
				base, done = root+"/v1", d
			}
			resp, err := postModel(r.Context(), hc, m, base, body)
			if err != nil {
				done(0)
				log.Warn("runner model call", "runner", p.Subject, "model", m.Model, "catalog", m.Name, "stream", stream,
					"err", err, "ms", time.Since(start).Milliseconds())
				if last {
					http.Error(w, `{"error":{"message":"the model provider is not available"}}`, http.StatusBadGateway)
					return
				}
				continue
			}
			var src io.Reader = resp.Body
			if resp.StatusCode == http.StatusServiceUnavailable {
				refusal, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
				resp.Body.Close()
				done(resp.StatusCode)
				if m.Placed != nil && !replaced && notLoaded(refusal) {
					// The report was old: the engine stopped after its
					// hold. One more placement for a call, from a new
					// report: it loads the model, or it selects a
					// different host.
					replaced = true
					i--
					continue
				}
				if !last {
					log.Log(r.Context(), slog.LevelWarn, "runner model call", "runner", p.Subject, "model", m.Model, "catalog", m.Name,
						"stream", stream, "status", resp.StatusCode, "ms", time.Since(start).Milliseconds())
					continue
				}
				src = bytes.NewReader(refusal)
				done = func(int) {}
			}
			defer resp.Body.Close()
			w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
			if ra := resp.Header.Get("Retry-After"); ra != "" {
				w.Header().Set("Retry-After", ra)
			}
			w.WriteHeader(resp.StatusCode)
			first := time.Since(start).Milliseconds()
			n, err := flushCopy(w, src)
			done(resp.StatusCode)
			lvl := slog.LevelInfo
			if resp.StatusCode >= 400 || err != nil {
				lvl = slog.LevelWarn
			}
			log.Log(r.Context(), lvl, "runner model call", "runner", p.Subject, "model", m.Model, "catalog", m.Name, "stream", stream,
				"status", resp.StatusCode, "first_ms", first, "ms", time.Since(start).Milliseconds(), "bytes", n, "err", err)
			return
		}
	})
}

// postModel sends body to one model endpoint, with the model name of that
// endpoint.
// base is the base URL of the call: the base URL of the model, or the
// host of the placement.
func postModel(ctx context.Context, hc *http.Client, m *runnerModel, base string, body map[string]any) (*http.Response, error) {
	b, err := json.Marshal(withEffort(withSampling(body, m.Attributes), m.ReasoningEffort))
	if err != nil {
		return nil, err
	}
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/chat/completions", bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	out.Header.Set("Content-Type", "application/json")
	key := m.APIKey
	if m.Token != nil {
		if key, err = m.Token(ctx); err != nil {
			return nil, fmt.Errorf("model token: %w", err)
		}
	}
	if key != "" {
		out.Header.Set("Authorization", "Bearer "+key)
	}
	// A catalog model has the client of the router (its transport reaches
	// inference hosts that connect out); the fixed model uses the client
	// of the proxy.
	if m.HTTP != nil {
		return m.HTTP.Do(out)
	}
	return hc.Do(out)
}

// withSampling gives body with the sampling of the model card (the
// sampling.* attributes of the catalog entry, docs/models.md) in place of
// the sampling of the runner. The catalog has the settings of each model;
// the apprentice sends one temperature for each model. A copy: the next
// model of the chain gets its own sampling. With no such attributes, or a
// bad value (the router skips such a model), body stays as it is.
func withSampling(body map[string]any, attrs map[string]string) map[string]any {
	s, _, err := model.FromAttributes(attrs)
	if err != nil {
		return body
	}
	set := map[string]any{}
	if s.Temperature != nil {
		set["temperature"] = *s.Temperature
	}
	if s.TopP != nil {
		set["top_p"] = *s.TopP
	}
	if s.TopK != nil {
		set["top_k"] = *s.TopK
	}
	if s.MinP != nil {
		set["min_p"] = *s.MinP
	}
	if s.PresencePenalty != nil {
		set["presence_penalty"] = *s.PresencePenalty
	}
	if len(set) == 0 {
		return body
	}
	out := make(map[string]any, len(body)+len(set))
	for k, v := range body {
		out[k] = v
	}
	for k, v := range set {
		out[k] = v
	}
	return out
}

// withEffort gives body with the reasoning_effort of the catalog endpoint
// in place of the effort of the runner, as the router sends it. A copy, as
// in withSampling. An empty effort leaves body as it is.
func withEffort(body map[string]any, effort string) map[string]any {
	if effort == "" {
		return body
	}
	out := make(map[string]any, len(body)+1)
	for k, v := range body {
		out[k] = v
	}
	out["reasoning_effort"] = effort
	return out
}

// runnerModel is one endpoint of the chain of the proxy.
type runnerModel struct {
	Name    string // catalog name, "" for the fixed model
	BaseURL string
	Model   string
	APIKey  string
	// Token gives the key of each call in place of APIKey (model.Client
	// Token): the own token of Magi for the inference hosts.
	Token func(context.Context) (string, error)
	// HTTP is the client of the endpoint: the transport of the router
	// (it reaches inference hosts that connect out), or nil for the
	// client of the proxy.
	HTTP *http.Client
	// Attributes are the attributes of the catalog model.
	Attributes map[string]string
	// Cost is the cost of the catalog model; zero for the fixed model.
	Cost modelsapi.Cost
	// ReasoningEffort is the reasoning_effort of the catalog endpoint, or
	// "" for none.
	ReasoningEffort string
	// Placed is the model of the inference hosts, with no BaseURL; nil for
	// a model with a base URL.
	Placed *placedModel
}

// RunnerModelLimits serves GET /runner/v1/models/<name>: the limits of a
// run with the model name of a runner call ("coder", or a model of the
// catalog). They come from the attributes of the first model of the chain
// of that name: "context" (the tokens of the context window of the engine)
// and "work_seconds" (the time limit of one work round). A model with no
// such attribute gives no such limit, and the apprentice keeps its own.
// A paid model also gives "cost", the cost of the catalog: the apprentice
// counts the dollars of its calls with it, and max_run_usd is the cost
// limit of a task that names none. A work round of a runner gets the rest
// of that limit in its model var (roundCost). A free model gives no cost,
// and so no cost limit.
func RunnerModelLimits(ver *authn.Verifier, c *model.Client, router *ModelRouter) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "use GET", http.StatusMethodNotAllowed)
			return
		}
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		p, err := ver.Verify(tok)
		if err == nil {
			_, err = runnerName(authn.With(r.Context(), p))
		}
		if err != nil {
			http.Error(w, `{"error":{"message":"a runner token is required"}}`, http.StatusUnauthorized)
			return
		}
		name := strings.TrimPrefix(r.URL.Path, "/runner/v1/models/")
		chain, err := runnerModels(r.Context(), c, router, name)
		if err != nil {
			status := http.StatusBadRequest
			if code := rpc.CodeOf(err); code != 0 {
				status = code
			}
			http.Error(w, `{"error":{"message":`+strconv.Quote(err.Error())+`}}`, status)
			return
		}
		out := map[string]any{"id": name}
		var served []string
		for _, m := range chain {
			if m.Name != "" {
				served = append(served, m.Name)
			}
		}
		if len(served) > 0 {
			out["models"] = served
		}
		for _, k := range []string{"context", "work_seconds"} {
			if n, err := strconv.Atoi(chain[0].Attributes[k]); err == nil && n > 0 {
				out[k] = n
			}
		}
		if c := chain[0].Cost; c.InputPerMtok > 0 || c.OutputPerMtok > 0 {
			cost := map[string]any{"input_per_mtok": c.InputPerMtok, "output_per_mtok": c.OutputPerMtok}
			if c.CachedInputPerMtok != nil {
				cost["cached_input_per_mtok"] = *c.CachedInputPerMtok
			}
			if c.MaxRunUsd != nil {
				cost["max_run_usd"] = *c.MaxRunUsd
			}
			out["cost"] = cost
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	})
}

// runnerModels gives the models of a runner call: the catalog models of
// the task step.code-change.work, or the fixed model c. name is the model
// name of the request body: "coder" when the run has no model var.
func runnerModels(ctx context.Context, c *model.Client, router *ModelRouter, name string) ([]*runnerModel, error) {
	fixed := func() []*runnerModel {
		return []*runnerModel{{BaseURL: c.BaseURL, Model: c.Model, APIKey: c.APIKey, Token: c.Token}}
	}
	if router == nil || router.Catalog == nil {
		// No catalog: only the fixed model, as before.
		return fixed(), nil
	}
	var sel *modelsapi.Selector
	if name != "" && name != "coder" {
		// The var of the run names one model; nothing else may answer.
		sel = &modelsapi.Selector{Name: ptr(name), OnlyName: ptr(true)}
	}
	ms, err := router.Models(ctx, "step."+CodeChange+".work", sel, false)
	if err != nil {
		router.log().Warn("model catalog", "task", "step."+CodeChange+".work", "err", err)
		if sel != nil {
			// The log has the error; it can name the host of the catalog.
			return nil, rpc.Errorf(http.StatusBadGateway, "the model catalog did not answer for model %q", name)
		}
		return fixed(), nil
	}
	var out []*runnerModel
	for _, m := range ms {
		cl, ok := router.client(m)
		if !ok {
			// A model without a key in Keys: the router logged why.
			if sel != nil {
				return nil, rpc.Invalid("model %q has no key that Magi holds", name)
			}
			continue
		}
		out = append(out, &runnerModel{Name: m.Name, BaseURL: cl.BaseURL, Model: cl.Model, APIKey: cl.APIKey, Token: cl.Token, HTTP: cl.HTTP, Attributes: m.Attributes,
			Cost: m.Cost, ReasoningEffort: cl.ReasoningEffort, Placed: placedOf(m)})
	}
	if len(out) == 0 {
		if sel != nil {
			return nil, rpc.Invalid("unknown model %q: the model catalog has no such model", name)
		}
		// No default for the task: the fixed model.
		return fixed(), nil
	}
	return out, nil
}

// flushCopy copies src to w and flushes after each read, so that the
// chunks of a streamed answer are not held in a buffer.
func flushCopy(w http.ResponseWriter, src io.Reader) (int64, error) {
	f, _ := w.(http.Flusher)
	buf := make([]byte, 32<<10)
	var n int64
	for {
		k, err := src.Read(buf)
		if k > 0 {
			if _, werr := w.Write(buf[:k]); werr != nil {
				return n, werr
			}
			n += int64(k)
			if f != nil {
				f.Flush()
			}
		}
		if err == io.EOF {
			return n, nil
		}
		if err != nil {
			return n, err
		}
	}
}

// EgressProxy is how runner sandboxes reach the egress proxy: through
// GET /runner/egress on Magi (EgressTunnel) to Addr.
type EgressProxy struct {
	Addr string // host:port of the proxy port, such as egress.magi.svc:3128
	Key  []byte // the environment key of the proxy
	CA   []byte // the proxy CA certificate, PEM
	// SSHPub is the OpenSSH public key of the SSH host key of the proxy;
	// empty when the proxy does not end SSH.
	SSHPub string
}

// ServiceUser is the proxy user of a Magi service: "svc_<name>". Magi
// answers its owner as "service:<name>" (Egress.Environment).
func ServiceUser(name string) string { return "svc_" + name }

// Transport sends requests through the proxy as the proxy user user, and
// trusts only the proxy CA: the proxy ends all TLS.
func (p *EgressProxy) Transport(user string) (*http.Transport, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(p.CA) {
		return nil, errors.New("the egress proxy CA is not PEM")
	}
	u, err := url.Parse(egressenv.URL(p.Addr, user, egressenv.Credential(p.Key, user)))
	if err != nil {
		return nil, err
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = http.ProxyURL(u)
	t.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return t, nil
}

// EgressAccess gives the sandbox of a run its proxy user. The environment
// is the run; EgressService/environment then answers with the owner of the
// run.
func (r *Runners) EgressAccess(ctx context.Context, req magiapi.RunnerStep) (magiapi.RunnerEgressAccessResponse, error) {
	sctx, err := r.held(ctx, req)
	if err != nil {
		return magiapi.RunnerEgressAccessResponse{}, err
	}
	p := r.S.EgressProxy
	if p == nil {
		return magiapi.RunnerEgressAccessResponse{}, nil
	}
	out := &magiapi.RunnerEgressProxy{Environment: req.Run, Credential: egressenv.Credential(p.Key, req.Run), Ca: p.CA}
	if p.SSHPub != "" {
		// One line for all hosts: the proxy ends each SSH connection.
		out.SshKnownHosts = ptr("* " + p.SSHPub)
	}
	if run, err := r.S.Workflow.GetRun(sctx, workflowapi.GetRunRequest{Id: req.Run}); err == nil {
		// The step that the runner holds: githubCall at pr-merge reads
		// GH_TOKEN here, and the sandbox that prepare starts does not get it.
		if env := r.S.taskEnv(run.Owner, req.Step, run.Vars, map[string]string{}); len(env) > 0 {
			out.Env = env
		}
	}
	return magiapi.RunnerEgressAccessResponse{Proxy: out}, nil
}

// EgressTunnel serves GET /runner/egress for runners: an HTTP upgrade
// that becomes one TCP connection to the egress proxy. The upgrade has the
// form of a WebSocket upgrade so that HTTP gateways pass it; after the 101
// answer the bytes are the proxy protocol. The proxy checks the proxy user
// of each request, so a runner reaches only the environments that Magi
// gave it.
func EgressTunnel(ver *authn.Verifier, p *EgressProxy) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p == nil {
			http.Error(w, "no egress proxy", http.StatusNotFound)
			return
		}
		if r.Method != http.MethodGet || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "expected an upgrade", http.StatusBadRequest)
			return
		}
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		pr, err := ver.Verify(tok)
		if err == nil {
			_, err = runnerName(authn.With(r.Context(), pr))
		}
		if err != nil {
			http.Error(w, "a runner token is required", http.StatusUnauthorized)
			return
		}
		up, err := net.DialTimeout("tcp", p.Addr, 10*time.Second)
		if err != nil {
			http.Error(w, "the egress proxy is not available", http.StatusBadGateway)
			return
		}
		defer up.Close()
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no upgrade on this connection", http.StatusInternalServerError)
			return
		}
		conn, brw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Time{})
		sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		fmt.Fprintf(brw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n",
			base64.StdEncoding.EncodeToString(sum[:]))
		if err := brw.Flush(); err != nil {
			return
		}
		if n := brw.Reader.Buffered(); n > 0 {
			b, _ := brw.Reader.Peek(n)
			if _, err := up.Write(b); err != nil {
				return
			}
		}
		envd.Splice(conn, up)
	})
}

// ScopeInferenceHost is the scope of the token of an inference host that
// connects out to Magi (subject inference:<name>).
const ScopeInferenceHost = "inference:host"

// InferenceHostName gives the name of the inference host of a connection
// request (/inference/connect), from its token.
func InferenceHostName(ver *authn.Verifier) func(r *http.Request) (string, error) {
	return func(r *http.Request) (string, error) {
		tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		p, err := ver.Verify(tok)
		if err != nil {
			return "", errors.New("an inference host token is required")
		}
		return inferenceHost(p)
	}
}

// inferenceHost gives the name of the inference host of a principal, or
// an error when it is not an inference host.
func inferenceHost(p authn.Principal) (string, error) {
	name, ok := strings.CutPrefix(p.Subject, "inference:")
	if !ok || name == "" || strings.ContainsAny(name, "./:@ ") || p.Kind != authn.KindService || !p.Has(ScopeInferenceHost) {
		return "", fmt.Errorf("an inference host token (subject inference:<name>, scope %s) is required", ScopeInferenceHost)
	}
	return name, nil
}
