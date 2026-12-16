package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	releaseapi "github.com/catalystcommunity/magi/primitives/release/goapi"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// approvedBuild gives the labels of a build of magi-server or a service
// that Runners.PutArtifact stored for the approved runner.
func approvedBuild(runner string) map[string]string {
	return map[string]string{"kind": "build", labelApproved: runner}
}

// approvalWorkflow gives each queue one step of run_1 with the claim "c",
// and records the steps that complete.
type approvalWorkflow struct {
	workflowapi.WorkflowService
	mu       sync.Mutex
	complete []workflowapi.CompleteRequest
}

func (w *approvalWorkflow) Claim(_ context.Context, r workflowapi.ClaimRequest) (workflowapi.ClaimResponse, error) {
	step := r.Queue[strings.LastIndexByte(r.Queue, '.')+1:]
	return workflowapi.ClaimResponse{Assignment: &workflowapi.Assignment{Run: "run_1", Step: step, Attempt: 1, Claim: "c",
		Owner: "user:a@example.local", Vars: map[string]string{"persona": Engineering, dispatchVar: testDispatch("user:a@example.local", Engineering)}}}, nil
}

func (w *approvalWorkflow) Heartbeat(_ context.Context, r workflowapi.HeartbeatRequest) (workflowapi.Ack, error) {
	return workflowapi.Ack{Ok: r.Run == "run_1" && r.Claim == "c"}, nil
}

func (w *approvalWorkflow) GetRun(_ context.Context, r workflowapi.GetRunRequest) (workflowapi.Run, error) {
	return workflowapi.Run{Id: r.Id, Definition: CodeChange, Owner: "user:a@example.local", Status: "running", Vars: map[string]string{}}, nil
}

func (w *approvalWorkflow) Complete(_ context.Context, r workflowapi.CompleteRequest) (workflowapi.Run, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.complete = append(w.complete, r)
	return workflowapi.Run{Id: r.Run, Status: "running"}, nil
}

func (w *approvalWorkflow) completed() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.complete)
}

// A runner does release builds and the publish step only with the scope
// magi:publish on its token (decision record 0026, decision 10). The test
// uses the HTTP transport, the generated runner client, and real tokens.
// A runner with only magi:runner gets 403 for the publish queue, for each
// release artifact, and for outputs that name one; its other steps go on.
// A runner with both scopes succeeds, and Magi labels its release
// artifacts. ListRunners tells which runner can publish, and the choice of
// the publisher skips a runner that cannot.
func TestReleaseNeedsPublishScope(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	serve := func(name string, ops map[string]func(context.Context, []byte) ([]byte, error)) string {
		srv := &rpc.Server{Verifier: ver, Log: log}
		srv.Register(name, ops)
		h := httptest.NewServer(rpc.Mux(srv, nil))
		t.Cleanup(h.Close)
		return h.URL
	}
	fa := &fakeArtifacts{body: map[string][]byte{}}
	wf := &approvalWorkflow{}
	svcTok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"artifacts:act-as"}}, time.Hour)
	sys := New(Config{Workflow: serve("WorkflowService", workflowapi.WorkflowServiceOps(wf)),
		Artifacts: serve("ArtifactService", artifactsapi.ArtifactServiceOps(fa)), ServiceToken: tokens.Static(svcTok), Runner: "pi"}, nil, log)
	srv := &rpc.Server{Verifier: ver, Log: log, MaxBody: 16 << 20}
	srv.Register("MagiService", magiapi.MagiServiceOps(&Service{S: sys}))
	srv.Register("RunnerService", magiapi.RunnerServiceOps(&Runners{S: sys}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	client := func(name string, scopes ...string) *magiapi.RunnerClient {
		tok, err := iss.Issue(authn.Principal{Subject: "runner:" + name, Kind: authn.KindService, Scopes: scopes}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return magiapi.NewRunnerClient(rpc.NewClient(h.URL, rpc.StaticToken(tok)))
	}
	pi := client("pi", ScopeRunner)
	studio := client("studio", ScopeRunner, ScopePublish)
	ctx := context.Background()
	step := func(name string) magiapi.RunnerStep { return magiapi.RunnerStep{Run: "run_1", Step: name, Claim: "c"} }
	denied := func(what string, err error) {
		t.Helper()
		if rpc.CodeOf(err) != 403 || !strings.Contains(err.Error(), "magi:publish") {
			t.Fatalf("%s: %v, want 403 that names magi:publish", what, err)
		}
	}

	// The publish queue.
	_, err := pi.Claim(ctx, magiapi.RunnerClaimRequest{Queue: "runner.pi.publish", WaitMs: ptr(uint64(0))})
	denied("claim of the publish queue without the scope", err)
	if res, err := studio.Claim(ctx, magiapi.RunnerClaimRequest{Queue: "runner.studio.publish", WaitMs: ptr(uint64(0))}); err != nil || res.Assignment == nil {
		t.Fatalf("claim of the publish queue with the scope: %+v, %v", res, err)
	}
	// The other steps need no other scope, pr-check and pr-merge too.
	for _, s := range []string{"merge", "pr-check", "pr-merge"} {
		if res, err := pi.Claim(ctx, magiapi.RunnerClaimRequest{Queue: "runner.pi." + s, WaitMs: ptr(uint64(0))}); err != nil || res.Assignment == nil {
			t.Fatalf("claim of %s without the scope: %+v, %v", s, res, err)
		}
	}

	// Each release artifact. A label of the runner does not approve it.
	for _, kind := range []string{"build", "app-build", "runner-package-build", "inference-package-build"} {
		req := magiapi.RunnerPutArtifactRequest{Step: step("merge"), MediaType: "application/octet-stream", Body: []byte("bin " + kind),
			Labels: map[string]string{"kind": kind, labelApproved: "pi"}}
		_, err := pi.PutArtifact(ctx, req)
		denied("put of "+kind+" without the scope", err)
		res, err := studio.PutArtifact(ctx, req)
		if err != nil {
			t.Fatalf("put of %s with the scope: %v", kind, err)
		}
		g, err := sys.Artifacts.Get(sys.AsService(ctx), artifactsapi.GetRequest{Digest: res.Digest})
		if err != nil || g.Artifact.Labels[labelApproved] != "studio" || g.Artifact.Labels["kind"] != kind {
			t.Fatalf("labels of %s: %+v, %v", kind, g.Artifact.Labels, err)
		}
	}
	// Other evidence needs no other scope, and only Magi sets the label.
	res, err := pi.PutArtifact(ctx, magiapi.RunnerPutArtifactRequest{Step: step("merge"), MediaType: "application/x-git-bundle", Body: []byte("bundle"),
		Labels: map[string]string{"kind": "merge-bundle", labelApproved: "pi"}})
	if err != nil {
		t.Fatalf("put of a merge bundle without the scope: %v", err)
	}
	if g, err := sys.Artifacts.Get(sys.AsService(ctx), artifactsapi.GetRequest{Digest: res.Digest}); err != nil || g.Artifact.Labels[labelApproved] != "" {
		t.Fatalf("a runner set the label of approval: %+v, %v", g.Artifact.Labels, err)
	}

	// Outputs that name a release artifact.
	for _, key := range []string{"build.binary", "build.service.conversation", "app.package", "runner.packages", "inference.packages"} {
		_, err := pi.Complete(ctx, magiapi.RunnerCompleteRequest{Step: step("merge"), Outcome: "done", Outputs: map[string]string{"merge.commit": "abc", key: "sha256:x"}})
		denied("complete with "+key+" without the scope", err)
	}
	if n := wf.completed(); n != 0 {
		t.Fatalf("a refused step completed %d times", n)
	}
	if _, err := pi.Complete(ctx, magiapi.RunnerCompleteRequest{Step: step("merge"), Outcome: "done", Outputs: map[string]string{"merge.commit": "abc", "merge.bundle": res.Digest}}); err != nil {
		t.Fatalf("complete of a merge with no build without the scope: %v", err)
	}
	if _, err := studio.Complete(ctx, magiapi.RunnerCompleteRequest{Step: step("merge"), Outcome: "done", Outputs: map[string]string{"merge.commit": "abc", "build.binary": "sha256:x"}}); err != nil {
		t.Fatalf("complete with build.binary with the scope: %v", err)
	}
	if n := wf.completed(); n != 2 {
		t.Fatalf("completed %d steps, want 2", n)
	}

	// Magi reads the approval from the token, not from the publishes list
	// that the runner reports.
	for _, c := range []*magiapi.RunnerClient{pi, studio} {
		if _, err := c.Hello(ctx, magiapi.RunnerHelloRequest{Version: "v1", Os: "linux", Arch: "amd64", Repos: []string{"magi"}, Publishes: []string{"magi"}}); err != nil {
			t.Fatal(err)
		}
	}
	userTok, _ := iss.Issue(authn.Principal{Subject: "user:a@example.local", Kind: authn.KindUser}, time.Hour)
	list, err := magiapi.NewMagiClient(rpc.NewClient(h.URL, rpc.StaticToken(userTok))).ListRunners(ctx, magiapi.ListRunnersRequest{})
	if err != nil || len(list.Runners) != 2 {
		t.Fatalf("runners: %+v, %v", list, err)
	}
	for _, r := range list.Runners {
		if r.CanPublish != (r.Name == "studio") {
			t.Fatalf("runner %s: can_publish %v", r.Name, r.CanPublish)
		}
	}
	if r, p, err := sys.chooseRunners("", "magi"); err != nil || r != "pi" || p != "studio" {
		t.Fatalf("choose runners: %s, %s, %v; want pi, studio", r, p, err)
	}
}

// The release step checks the build again: a build.binary that is not a
// release artifact of an approved runner is not released.
func TestReleaseRefusesAnUnapprovedBuild(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}}
	fa := &fakeArtifacts{body: map[string][]byte{}}
	rel := &servicesRelease{targets: []string{"magi", "conversation"}}
	srv.Register("ArtifactService", artifactsapi.ArtifactServiceOps(fa))
	srv.Register("ReleaseService", releaseapi.ReleaseServiceOps(rel))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	defer h.Close()
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"artifacts:act-as"}}, time.Hour)
	sys := New(Config{Artifacts: h.URL, Release: h.URL, ServiceToken: tokens.Static(tok)}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sys.ReleaseCfg = ReleaseConfig{Registry: "registry.example.local", PullRegistry: "registry.example.local", Target: "magi"}
	ctx := sys.AsService(context.Background())
	n := 0
	put := func(labels map[string]string) string {
		// Each body differs: the store keeps one artifact for each digest.
		n++
		a, err := sys.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "application/octet-stream", Body: []byte(fmt.Sprintf("magi-server %d", n)), Labels: labels})
		if err != nil {
			t.Fatal(err)
		}
		return a.Digest
	}
	for name, labels := range map[string]map[string]string{
		"no labels":      nil,
		"not a build":    {"kind": "merge-bundle", labelApproved: "r"},
		"not approved":   {"kind": "build"},
		"empty approval": {"kind": "build", labelApproved: ""},
	} {
		a := workflowapi.Assignment{Run: "run_u", Step: "release", Vars: map[string]string{"runner": "r", "gate": "task", "build.binary": put(labels)}}
		res, err := sys.release(ctx, a, func(string) {})
		if err != nil || res.Outcome != "build-failed" || !strings.Contains(res.Outputs["release.output"], "magi:publish") || rel.created != nil {
			t.Fatalf("%s: %+v, %v, %+v", name, res, err, rel.created)
		}
	}
	// A service build that is not approved stops the release too.
	a := workflowapi.Assignment{Run: "run_u", Step: "release", Vars: map[string]string{"runner": "r", "gate": "task", "build.binary": put(approvedBuild("r")),
		"patch.files": `[{"path":"contracts/conversation.csil"}]`, "build.services": "conversation", "build.service.conversation": put(map[string]string{"kind": "build"})}}
	res, err := sys.release(ctx, a, func(string) {})
	if err != nil || res.Outcome != "build-failed" || !strings.Contains(res.Outputs["release.output"], "the build of conversation") || rel.created != nil {
		t.Fatalf("an unapproved service build: %+v, %v, %+v", res, err, rel.created)
	}
}

// The merge and rebuild steps of a runner with magi:publish get the values
// file of the installation (RenderValuesVar): the runner renders the
// released commit with it. A runner with no magi:publish, and the other
// steps, do not get it. With no file, the claim goes on with no values.
func TestRenderValuesGoOnlyToAReleaseBuild(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ws := &rpc.Server{Verifier: ver, Log: log}
	ws.Register("WorkflowService", workflowapi.WorkflowServiceOps(&approvalWorkflow{}))
	wh := httptest.NewServer(rpc.Mux(ws, nil))
	t.Cleanup(wh.Close)
	svcTok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService}, time.Hour)
	values := filepath.Join(t.TempDir(), "values.env")
	os.WriteFile(values, []byte("NAMESPACE=magi\nGRANTS=true\n"), 0o600)
	sys := New(Config{Workflow: wh.URL, ServiceToken: tokens.Static(svcTok), Runner: "pi", RenderValues: values}, nil, log)
	srv := &rpc.Server{Verifier: ver, Log: log}
	srv.Register("RunnerService", magiapi.RunnerServiceOps(&Runners{S: sys}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	client := func(name string, scopes ...string) *magiapi.RunnerClient {
		tok, _ := iss.Issue(authn.Principal{Subject: "runner:" + name, Kind: authn.KindService, Scopes: scopes}, time.Hour)
		return magiapi.NewRunnerClient(rpc.NewClient(h.URL, rpc.StaticToken(tok)))
	}
	claim := func(c *magiapi.RunnerClient, queue string) map[string]string {
		t.Helper()
		res, err := c.Claim(context.Background(), magiapi.RunnerClaimRequest{Queue: queue, WaitMs: ptr(uint64(0))})
		if err != nil || res.Assignment == nil {
			t.Fatalf("claim %s: %+v, %v", queue, res, err)
		}
		return res.Assignment.Vars
	}
	pi, studio := client("pi", ScopeRunner), client("studio", ScopeRunner, ScopePublish)
	for _, s := range []string{"merge", "rebuild"} {
		if got := claim(studio, "runner.studio."+s)[RenderValuesVar]; got != "NAMESPACE=magi\nGRANTS=true\n" {
			t.Fatalf("%s of a runner with magi:publish: values %q", s, got)
		}
		if got, ok := claim(pi, "runner.pi."+s)[RenderValuesVar]; ok {
			t.Fatalf("%s of a runner with no magi:publish: values %q", s, got)
		}
	}
	if _, ok := claim(studio, "runner.studio.pr-check")[RenderValuesVar]; ok {
		t.Fatal("a pr-check step got the values")
	}
	os.Remove(values)
	if vars := claim(studio, "runner.studio.merge"); vars[RenderValuesVar] != "" || vars["persona"] != Engineering {
		t.Fatalf("with no values file: %v", vars)
	}
}
