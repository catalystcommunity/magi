package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
	sourceapi "github.com/catalystcommunity/magi/primitives/source/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// evalWorkflow serves one run that waits for a decision, and records the
// decisions that Magi applies to it.
type evalWorkflow struct {
	workflowapi.WorkflowService
	run workflowapi.Run
	dec []workflowapi.DecideRequest
	// reopened: the reopen calls (retry_test.go).
	reopened []workflowapi.ReopenRequest
}

func (f *evalWorkflow) GetRun(_ context.Context, r workflowapi.GetRunRequest) (workflowapi.Run, error) {
	if r.Id != f.run.Id {
		return workflowapi.Run{}, rpc.NotFound("no run %s", r.Id)
	}
	return f.run, nil
}

func (f *evalWorkflow) Decide(_ context.Context, r workflowapi.DecideRequest) (workflowapi.Run, error) {
	f.dec = append(f.dec, r)
	return f.run, nil
}

// evalRunSystem starts a System with a MagiService on the real HTTP
// transport. The workflow service serves the given run. The returned issuer
// signs the tokens of the callers.
func evalRunSystem(t *testing.T, run workflowapi.Run) (*magiapi.MagiClient, *authn.Issuer, *evalWorkflow) {
	t.Helper()
	url, iss, wf := evalRunServer(t, run, &fakeArtifacts{body: map[string][]byte{}})
	return magiapi.NewMagiClient(rpc.NewClient(url, nil)), iss, wf
}

// evalRunServer serves the MagiService and the RunnerService of a System
// on the real HTTP transport, with the workflow service of evalRunSystem
// and the artifacts of arts. The System has no execution service: what it
// serves does not come from an environment.
func evalRunServer(t *testing.T, run workflowapi.Run, arts *fakeArtifacts) (string, *authn.Issuer, *evalWorkflow) {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	tok, err := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService,
		Scopes: []string{"workflow:admin", "artifacts:act-as"}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	wf := &evalWorkflow{run: run}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv.Register("WorkflowService", workflowapi.WorkflowServiceOps(wf))
	srv.Register("ArtifactService", artifactsapi.ArtifactServiceOps(arts))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	s := &System{Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Cfg:       Config{ServiceToken: tokens.Static(tok), Repo: "magi"},
		Workflow:  workflowapi.NewWorkflowClient(rpc.NewClient(h.URL, rpc.StaticToken(tok))),
		Artifacts: artifactsapi.NewArtifactClient(rpc.NewClient(h.URL, rpc.StaticToken(tok)))}
	magi := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}},
		Log: s.Log}
	magi.Register("MagiService", magiapi.MagiServiceOps(&Service{S: s}))
	magi.Register("RunnerService", magiapi.RunnerServiceOps(&Runners{S: s}))
	mh := httptest.NewServer(rpc.Mux(magi, nil))
	t.Cleanup(mh.Close)
	return mh.URL, iss, wf
}

// evalRunCtx is the context of the operator that decides.
func evalRunCtx(t *testing.T, iss *authn.Issuer, sub string) context.Context {
	t.Helper()
	tok, err := iss.Issue(authn.Principal{Subject: sub, Kind: authn.KindUser, Scopes: []string{ScopeOperate}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return rpc.WithToken(context.Background(), tok)
}

// An eval run ends at review: the decision approve is refused. Revise is
// refused too: the environment is released at review. Reject still works.
func TestEvalRunDecision(t *testing.T) {
	run := workflowapi.Run{Id: "run_1", Definition: CodeChange, Owner: "user:a@example.local",
		Status: "waiting", CurrentStep: "review", WaitingFor: []string{"decision"},
		Vars: map[string]string{"repo": "magi", "base": "0123456789abcdef"}}
	mc, iss, wf := evalRunSystem(t, run)
	ctx := evalRunCtx(t, iss, "user:op@example.local")
	_, err := mc.Decide(ctx, magiapi.DecideRequest{Task: "run_1", Outcome: "approve"})
	var e *rpc.Error
	if !errors.As(err, &e) || e.Code != 400 ||
		e.Message != "an eval run (base 0123456789abcdef) ends at review; reject it after the grade" {
		t.Fatalf("approve: %v, want 400 with the eval message", err)
	}
	_, err = mc.Decide(ctx, magiapi.DecideRequest{Task: "run_1", Outcome: "revise", Comment: ptr("Add a test.")})
	if !errors.As(err, &e) || e.Code != 400 ||
		e.Message != "an eval run (base 0123456789abcdef) released its environment at review, so it cannot be revised; reject it after the grade" {
		t.Fatalf("revise: %v, want 400 with the eval message", err)
	}
	if _, err := mc.Decide(ctx, magiapi.DecideRequest{Task: "run_1", Outcome: "reject"}); err != nil {
		t.Fatalf("reject: %v", err)
	}
	if len(wf.dec) != 1 || wf.dec[0].Outcome != "reject" {
		t.Fatalf("the workflow did not get only the reject: %+v", wf.dec)
	}
	// A run without a base merges as before.
	run.Vars = map[string]string{"repo": "magi"}
	mc, iss2, wf2 := evalRunSystem(t, run)
	ctx2 := evalRunCtx(t, iss2, "user:op@example.local")
	if _, err := mc.Decide(ctx2, magiapi.DecideRequest{Task: "run_1", Outcome: "approve"}); err != nil {
		t.Fatalf("approve without a base: %v", err)
	}
	if len(wf2.dec) != 1 || wf2.dec[0].Outcome != "approve" {
		t.Fatalf("the workflow did not get the approve: %+v", wf2.dec)
	}
	// It keeps its environment at review, so a revise still works.
	if _, err := mc.Decide(ctx2, magiapi.DecideRequest{Task: "run_1", Outcome: "revise", Comment: ptr("Add a test.")}); err != nil {
		t.Fatalf("revise without a base: %v", err)
	}
	if len(wf2.dec) != 2 || wf2.dec[1].Outcome != "revise" {
		t.Fatalf("the workflow did not get the revise: %+v", wf2.dec)
	}
}

// Each comment of a person on a code change goes into review.comments with
// its decision, oldest first: a revise, an approve, an answer at the step
// "blocked". A decision with no comment, and a run of another workflow,
// add nothing.
func TestDecideKeepsEachReviewComment(t *testing.T) {
	run := workflowapi.Run{Id: "run_1", Definition: CodeChange, Owner: "user:a@example.local",
		Status: "waiting", CurrentStep: "review", WaitingFor: []string{"decision"}, Vars: map[string]string{"repo": "magi", "title": "Fix the notice"}}
	mc, iss, wf := evalRunSystem(t, run)
	ctx := evalRunCtx(t, iss, "user:a@example.local")
	decide := func(step, outcome string, comment *string) map[string]string {
		t.Helper()
		wf.run.CurrentStep = step
		if _, err := mc.Decide(ctx, magiapi.DecideRequest{Task: "run_1", Outcome: outcome, Comment: comment}); err != nil {
			t.Fatalf("%s: %v", outcome, err)
		}
		got := wf.dec[len(wf.dec)-1].Vars
		maps.Copy(wf.run.Vars, got)
		return got
	}
	decide("review", "revise", ptr("  Build the confirm button O7 in this change. "))
	if got := decide("review", "approve", nil); got != nil {
		t.Fatalf("an approve with no comment: %v", got)
	}
	decide("review", "approve", ptr("Fix the notice"))
	decide("blocked", "resume", ptr("Use the cache."))
	want := `[{"decision":"revise","text":"Build the confirm button O7 in this change."},{"decision":"approve","text":"Fix the notice"},{"decision":"resume","text":"Use the cache."}]`
	if got := wf.run.Vars[ReviewCommentsVar]; got != want {
		t.Fatalf("review.comments = %s, want %s", got, want)
	}
	if v := reviewCommentVars(workflowapi.Run{Definition: "todo", CurrentStep: "review"}, "done", "done by a"); v != nil {
		t.Fatalf("a run of another workflow: %v", v)
	}
}

// Magi tells the runner of an eval run that waits at review to release its
// environment, and not for a normal task at review or an eval run at an
// other step. The diff, the check output, and the transcript of the eval
// run come from artifacts, so they stay after the release: the System has
// no execution service.
func TestEvalRunReleasesEnvironment(t *testing.T) {
	arts := &fakeArtifacts{body: map[string][]byte{}}
	put := func(kind, body string) string {
		a, err := arts.Put(context.Background(), artifactsapi.PutRequest{MediaType: "text/plain", Body: []byte(body), Labels: map[string]string{"kind": kind}})
		if err != nil {
			t.Fatal(err)
		}
		return a.Digest
	}
	patch := "diff --git a/x.go b/x.go\n+x\n"
	vars := map[string]string{"repo": "magi", "runner": "r1", "environment": "run_1", "base": "0123456789abcdef",
		"branch": "magi/run_1", "base_commit": "0123456789abcdef", "head_commit": "fedcba9876543210",
		"patch": put("patch", patch), "patch.files": `[{"path":"x.go","additions":1,"deletions":0}]`,
		"check.output": put("check-output", "ok: all checks passed\n"), "apprentice.transcript": put("apprentice-transcript", "step 1: read x.go\n")}
	for _, c := range []struct {
		name, step string
		base       string
		release    bool
	}{
		{"eval run at review", "review", "0123456789abcdef", true},
		{"normal task at review", "review", "", false},
		{"eval run blocked", "blocked", "0123456789abcdef", false},
	} {
		v := maps.Clone(vars)
		v["base"] = c.base
		run := workflowapi.Run{Id: "run_1", Definition: CodeChange, Owner: "user:a@example.local",
			Status: "waiting", CurrentStep: c.step, WaitingFor: []string{"decision"}, Vars: v}
		url, iss, _ := evalRunServer(t, run, arts)
		rtok, err := iss.Issue(authn.Principal{Subject: "runner:r1", Kind: authn.KindService, Scopes: []string{ScopeRunner}}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		st, err := magiapi.NewRunnerClient(rpc.NewClient(url, rpc.StaticToken(rtok))).RunStatus(context.Background(), magiapi.RunnerRunStatusRequest{Run: "run_1"})
		if err != nil || st.Status != "waiting" || (st.Release != nil && *st.Release) != c.release {
			t.Fatalf("%s: run-status %+v, %v; want release %v", c.name, st, err, c.release)
		}
		if !c.release {
			continue
		}
		mc := magiapi.NewMagiClient(rpc.NewClient(url, nil))
		ctx := evalRunCtx(t, iss, "user:a@example.local")
		d, err := mc.GetTaskDiff(ctx, magiapi.GetTaskDiffRequest{Id: "run_1"})
		if err != nil || d.Patch != patch || len(d.Files) != 1 || d.Files[0].Path != "x.go" || d.Partial != nil {
			t.Fatalf("diff after the release: %+v, %v", d, err)
		}
		for name, want := range map[string]string{"check.output": "ok: all checks passed\n", "apprentice.transcript": "step 1: read x.go\n"} {
			o, err := mc.GetTaskOutput(ctx, magiapi.GetTaskOutputRequest{Id: "run_1", Name: name})
			if err != nil || o.Text != want {
				t.Fatalf("%s after the release: %+v, %v", name, o, err)
			}
		}
	}
}

// checkExecution passes each check and commit script of an environment,
// gives a bundle, and records the environments that Magi destroys.
type checkExecution struct {
	executionapi.ExecutionService
	mu        sync.Mutex
	destroyed []string
}

func (f *checkExecution) Exec(context.Context, executionapi.ExecRequest) (executionapi.ExecResult, error) {
	return executionapi.ExecResult{Stdout: []byte("fedcba9876543210\n"), Stderr: []byte{}}, nil
}

func (f *checkExecution) ReadFile(_ context.Context, r executionapi.ReadFileRequest) (executionapi.FileContent, error) {
	return executionapi.FileContent{Path: r.Path, Body: []byte("bundle")}, nil
}

func (f *checkExecution) Destroy(_ context.Context, r executionapi.DestroyRequest) (executionapi.Environment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.destroyed = append(f.destroyed, r.Id)
	return executionapi.Environment{Id: r.Id}, nil
}

// bundleSource takes each pushed bundle.
type bundleSource struct{ sourceapi.SourceService }

func (bundleSource) PushBundle(context.Context, sourceapi.PushBundleRequest) (sourceapi.PushBundleResponse, error) {
	return sourceapi.PushBundleResponse{Updated: []sourceapi.Ref{}}, nil
}

// Without runners, the check step of Magi destroys the environment of an
// eval run when it passes, and empties the var, so cleanup and cancel do
// not destroy it again. The check output stays in an artifact. A normal
// task keeps its environment for a revise.
func TestEvalRunCheckReleasesEnvironment(t *testing.T) {
	ex := &checkExecution{}
	arts := &fakeArtifacts{body: map[string][]byte{}}
	sys, _, _ := adminEnv(t, Config{CheckCommand: "./tools/check.sh"}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ExecutionService": executionapi.ExecutionServiceOps(ex),
		"ArtifactService":  artifactsapi.ArtifactServiceOps(arts),
		"SourceService":    sourceapi.SourceServiceOps(bundleSource{}),
	})
	ctx := sys.AsService(context.Background())
	for _, base := range []string{"0123456789abcdef", ""} {
		ex.destroyed = nil
		a := workflowapi.Assignment{Run: "run_1", Step: "check", Owner: "user:a@example.local", Vars: map[string]string{
			"repo": "magi", "title": "Fix the worker", "environment": "env_1", "workdir": "/work/repo",
			"branch": "magi/run_1", "base_commit": "0123456789abcdef", "base": base}}
		res, err := sys.check(ctx, a, func(string) {})
		if err != nil || res.Outcome != "pass" {
			t.Fatalf("base %q: %+v, %v", base, res, err)
		}
		got, err := sys.taskOutput(ctx, workflowapi.Run{Id: "run_1", Vars: res.Outputs}, "check.output", 1<<20)
		if err != nil || got.Text != "fedcba9876543210\n" {
			t.Fatalf("base %q: check output %+v, %v", base, got, err)
		}
		env, set := res.Outputs["environment"]
		if base == "" {
			if len(ex.destroyed) != 0 || set {
				t.Fatalf("a normal task lost its environment: destroyed %v, outputs %v", ex.destroyed, res.Outputs)
			}
			continue
		}
		if len(ex.destroyed) != 1 || ex.destroyed[0] != "env_1" || !set || env != "" {
			t.Fatalf("eval run: destroyed %v, outputs %v", ex.destroyed, res.Outputs)
		}
		// The reject after the grade: cleanup has nothing left to destroy.
		a.Vars["environment"] = env
		if _, err := sys.cleanup(ctx, a, func(string) {}); err != nil || len(ex.destroyed) != 1 {
			t.Fatalf("cleanup: destroyed %v, %v", ex.destroyed, err)
		}
	}
}
