package compose

import (
	"context"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	releaseapi "github.com/catalystcommunity/magi/primitives/release/goapi"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
	workflowserver "github.com/catalystcommunity/magi/primitives/workflow/server"
)

// Reopen of the fake workflow of evalRunServer: like the workflow service,
// it refuses a run that did not end.
func (f *evalWorkflow) Reopen(_ context.Context, r workflowapi.ReopenRequest) (workflowapi.Run, error) {
	if r.Id != f.run.Id {
		return workflowapi.Run{}, rpc.NotFound("no run %s", r.Id)
	}
	if f.run.Status != "succeeded" && f.run.Status != "failed" {
		return workflowapi.Run{}, rpc.Conflict("run is %s", f.run.Status)
	}
	f.reopened = append(f.reopened, r)
	f.run.Status, f.run.CurrentStep = "running", r.Step
	for k, v := range r.Vars {
		f.run.Vars[k] = v
	}
	return f.run, nil
}

// failedReleaseRun is a code change whose release rolled back after the
// keep step kept its merged commit.
func failedReleaseRun() workflowapi.Run {
	return workflowapi.Run{Id: "run_1", Definition: CodeChange, Owner: "user:a@example.local", Status: "succeeded",
		Vars: map[string]string{"repo": "magi", "title": "Add the list", "runner": "r1", "publisher": "r1", "gate": "task",
			"task.result": "release-rolled-back", "release.cause": "release rel_1 is rolled-back: preflight: the release controller does not answer",
			"merge.commit": "0123456789abcdef0123456789abcdef01234567", "merge.bundle": "sha256:merge", "release.kept_branch": "magi/run_1",
			turnHeld: "magi", "merge.after": "run_0"}}
}

// retry-release through the real HTTP transport with the generated Magi
// client: an operator starts the release of a task whose release failed
// again. The task takes the turn of its repository again at retry-turn.
func TestRetryReleaseThroughTheTransport(t *testing.T) {
	mc, iss, wf := evalRunSystem(t, failedReleaseRun())
	op := evalRunCtx(t, iss, "user:op@example.local")

	// The task tells the person how to release it again.
	got, err := mc.GetTask(op, magiapi.GetTaskRequest{Id: "run_1"})
	want := "Release failed: release rel_1 is rolled-back: preflight: the release controller does not answer. The change is kept on branch magi/run_1. Run magi retry-release run_1 after the cause is fixed."
	if err != nil || got.Status != "release-rolled-back" || deref(got.Error) != want {
		t.Fatalf("task before the retry: %+v, %v\nwant error %q", got, err, want)
	}

	task, err := mc.RetryRelease(op, magiapi.RetryReleaseRequest{Task: "run_1"})
	if err != nil {
		t.Fatalf("retry-release: %v", err)
	}
	if task.Status != "running" || task.CurrentStep != "retry-turn" || task.Error != nil {
		t.Fatalf("task after the retry: %+v", task)
	}
	if len(wf.reopened) != 1 {
		t.Fatalf("reopened %d times", len(wf.reopened))
	}
	r := wf.reopened[0]
	if r.Step != "retry-turn" || r.Vars[releaseRetries] != "1" || r.Vars[turnHeld] != "" || r.Vars["merge.after"] != "" ||
		!strings.Contains(deref(r.Reason), "user:op@example.local") {
		t.Fatalf("reopen request: %+v", r)
	}

	// The task runs now: a second call is refused with the reason.
	_, err = mc.RetryRelease(op, magiapi.RetryReleaseRequest{Task: "run_1"})
	var e *rpc.Error
	if !errors.As(err, &e) || e.Code != 409 || !strings.Contains(e.Message, "did not end (status running, step retry-turn)") {
		t.Fatalf("second retry: %v", err)
	}
	if len(wf.reopened) != 1 {
		t.Fatalf("the second call reopened the run")
	}
}

// A caller with no operator scope is refused with code 403.
func TestRetryReleaseNeedsAnOperator(t *testing.T) {
	mc, iss, wf := evalRunSystem(t, failedReleaseRun())
	tok, err := iss.Issue(authn.Principal{Subject: "user:a@example.local", Kind: authn.KindUser}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	_, err = mc.RetryRelease(rpc.WithToken(context.Background(), tok), magiapi.RetryReleaseRequest{Task: "run_1"})
	var e *rpc.Error
	if !errors.As(err, &e) || e.Code != 403 || len(wf.reopened) != 0 {
		t.Fatalf("a person without the operator scope: %v, %d reopens", err, len(wf.reopened))
	}
}

// retry-release of a task in a different state is refused with a clear
// text, and the run does not change.
func TestRetryReleaseRefusesOtherStates(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*workflowapi.Run)
		want   string
	}{
		"waits at review": {func(r *workflowapi.Run) { r.Status, r.CurrentStep = "waiting", "review" },
			"task run_1 did not end (status waiting, step review); retry-release starts only a task whose release failed"},
		"published": {func(r *workflowapi.Run) { r.Vars["task.result"] = "published" },
			`task run_1 ended "published"; retry-release starts only a task whose release failed`},
		"rejected": {func(r *workflowapi.Run) { delete(r.Vars, "task.result") },
			`task run_1 ended "succeeded"; retry-release starts only a task whose release failed`},
		"cancelled": {func(r *workflowapi.Run) { r.Status = "cancelled" },
			"task run_1 did not end (status cancelled"},
		"no merge": {func(r *workflowapi.Run) { delete(r.Vars, "merge.bundle") },
			"task run_1 has no merged commit to release"},
		"no runner": {func(r *workflowapi.Run) { delete(r.Vars, "runner") },
			"task run_1 ran with no runner"},
		"pull request gate": {func(r *workflowapi.Run) { r.Vars["gate"] = "ci" },
			`task run_1 has the gate "ci"`},
		"investigation": {func(r *workflowapi.Run) { r.Definition = Investigation },
			"task run_1 is a " + Investigation + ", not a code change"},
	} {
		t.Run(name, func(t *testing.T) {
			run := failedReleaseRun()
			c.change(&run)
			mc, iss, wf := evalRunSystem(t, run)
			_, err := mc.RetryRelease(evalRunCtx(t, iss, "user:op@example.local"), magiapi.RetryReleaseRequest{Task: "run_1"})
			var e *rpc.Error
			if !errors.As(err, &e) || e.Code != 409 || !strings.Contains(e.Message, c.want) {
				t.Fatalf("err = %v, want 409 with %q", err, c.want)
			}
			if len(wf.reopened) != 0 {
				t.Fatalf("the run was reopened")
			}
		})
	}
	// Each failed release state can be retried.
	for _, result := range RetryResults {
		run := failedReleaseRun()
		run.Vars["task.result"] = result
		if why := retryRefusal(run); why != "" {
			t.Errorf("%s: %s", result, why)
		}
	}
	// A run that failed in a step of the retry can be retried again.
	run := failedReleaseRun()
	run.Status = "failed"
	if why := retryRefusal(run); why != "" {
		t.Errorf("failed run: %s", why)
	}
}

// With runners, a failed release goes to the keep step on the publishing
// runner, and the steps of retry-release lead to the release or the merge.
// Without runners, nothing changes.
func TestCodeChangeKeepsAFailedRelease(t *testing.T) {
	for _, runners := range []bool{true, false} {
		d := codeChangeDefinition(runners)
		if err := workflowserver.Validate(d); err != nil {
			t.Fatalf("runners %v: %v", runners, err)
		}
		steps := map[string]workflowapi.Step{}
		for _, st := range d.Steps {
			steps[st.Id] = st
		}
		want := "cleanup"
		if runners {
			want = "keep"
		}
		rel, m := steps["release"].Next, steps["merge"].Next
		if rel["rolled-back"] != want || rel["build-failed"] != want || rel["fail"] != want || m["build-failed"] != want {
			t.Fatalf("runners %v: release next %v, merge next %v", runners, rel, m)
		}
		// A change of a pull request is on the default branch already.
		if pr := steps["pr-release"].Next; pr["rolled-back"] != "cleanup" {
			t.Fatalf("runners %v: pr-release next %v", runners, pr)
		}
		_, hasKeep := steps["keep"]
		if hasKeep != runners {
			t.Fatalf("runners %v: keep step %v", runners, hasKeep)
		}
	}
	steps := map[string]workflowapi.Step{}
	for _, st := range codeChangeDefinition(true).Steps {
		steps[st.Id] = st
	}
	k, rt, rw, r := steps["keep"], steps["retry-turn"], steps["retry-wait"], steps["retry"]
	if deref(k.Queue) != "runner.${publisher}.keep" || k.Next["done"] != "cleanup" || k.Next["fail"] != "cleanup" {
		t.Fatalf("keep = %+v", k)
	}
	if deref(rt.Queue) != "magi.merge-turn" || rt.Next["go"] != "retry" || rt.Next["wait"] != "retry-wait" {
		t.Fatalf("retry-turn = %+v", rt)
	}
	if rw.Kind != "human" || rw.Next["check"] != "retry-turn" || rw.Next["stop"] != "cleanup" || deref(rw.TimeoutOutcome) != "check" {
		t.Fatalf("retry-wait = %+v", rw)
	}
	if deref(r.Queue) != "runner.${runner}.retry" || r.Next["release"] != "release" || r.Next["merge"] != "merge" || r.Next["fail"] != "cleanup" {
		t.Fatalf("retry = %+v", r)
	}
}

// retry-turn takes the turn of the repository like merge-turn: a retry
// that releases must not build on a default branch that another task
// changes at the same time.
func TestRetryTurnTakesTheTurn(t *testing.T) {
	sys, _, _ := releaseTestEnv(t, &stepRelease{})
	a := workflowapi.Assignment{Run: "run_1", Step: "retry-turn", Vars: map[string]string{"repo": "magi", "gate": "task"}}
	res, err := sys.mergeTurn(sys.AsService(context.Background()), a, func(string) {})
	if err != nil || res.Outcome != "go" || res.Exclusive != turnHeld+"=magi" || res.Outputs[turnHeld] != "magi" {
		t.Fatalf("retry-turn: %+v, %v", res, err)
	}
}

// The release of a retry (the kept commit is a fast-forward, so the retry
// step goes to the release step) is a new release: the release of the
// first attempt, which rolled back, has the reason of the run, and the
// step must not resume it.
func TestRetriedReleaseRunsAgain(t *testing.T) {
	reg := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer reg.Close()
	host := strings.TrimPrefix(reg.URL, "http://")
	base, _ := random.Image(64, 1)
	baseRef, _ := name.NewTag(host+"/base:1", name.Insecure)
	if err := remote.Write(baseRef, base); err != nil {
		t.Fatal(err)
	}
	rel := &servicesRelease{targets: []string{"magi"}}
	rel.releases = []releaseapi.Release{{Id: "rel_1", Status: "rolled-back", Reason: ptr("run:run_r"), CreatedMs: 1,
		Items: []releaseapi.ReleaseItem{{Target: "magi", Status: "rolled-back", Message: ptr("preflight: the release controller does not answer")}}}}
	sys, _, _ := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ArtifactService": safeOps(artifactsapi.ArtifactServiceOps(&fakeArtifacts{body: map[string][]byte{}})),
		"ReleaseService":  safeOps(releaseapi.ReleaseServiceOps(rel)),
	})
	sys.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	sys.ReleaseCfg = ReleaseConfig{Registry: host, PullRegistry: "pull.example.local", BaseImage: baseRef.String(), Target: "magi"}
	ctx := sys.AsService(context.Background())
	bin, err := sys.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "application/octet-stream", Body: []byte("magi-server"), Labels: approvedBuild("r1")})
	if err != nil {
		t.Fatal(err)
	}
	a := workflowapi.Assignment{Run: "run_r", Step: "release", Vars: map[string]string{"runner": "r1", "gate": "task", "build.binary": bin.Digest,
		"patch.files": `[{"path":"magi/compose/x.go"}]`}}

	// The first attempt finds its release, which rolled back.
	res, err := sys.release(ctx, a, func(string) {})
	if err != nil || res.Outcome != "rolled-back" || res.Outputs["task.result"] != "release-rolled-back" || rel.created != nil ||
		res.Outputs["release.cause"] != "release rel_1 is rolled-back: preflight: the release controller does not answer" {
		t.Fatalf("first attempt: %+v, %v", res, err)
	}
	// The retry starts a new release with its own reason.
	a.Vars[releaseRetries] = "1"
	res, err = sys.release(ctx, a, func(string) {})
	if err != nil || res.Outcome != "done" || res.Outputs["task.result"] != "released" || res.Outputs["release.id"] != "rel_new" {
		t.Fatalf("retry: %+v, %v", res, err)
	}
	if rel.created == nil || deref(rel.created.Reason) != "run:run_r/retry-1" {
		t.Fatalf("the retry did not create a new release: %+v", rel.created)
	}
}

func TestKeptReleaseText(t *testing.T) {
	got := KeptReleaseText("the release controller did not answer for 10m0s.", "run_x")
	want := "Release failed: the release controller did not answer for 10m0s. The change is kept on branch magi/run_x. Run magi retry-release run_x after the cause is fixed."
	if got != want {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	if releaseReason(map[string]string{}, "run_x") != "run:run_x" || releaseReason(map[string]string{releaseRetries: "2"}, "run_x") != "run:run_x/retry-2" {
		t.Fatal("release reasons")
	}
}

// A persona reads that a retry waits for the task that holds the
// repository, and the text of a failed release with its kept branch.
func TestTaskStatusOfARetry(t *testing.T) {
	run := failedReleaseRun()
	run.Status, run.CurrentStep, run.Vars["merge.after"] = "waiting", "retry-wait", "run_hold"
	want := "The task waits for the task run_hold of the same repository to reach the default branch, and it releases after it; no decision is necessary."
	if out := describeTask(run); !strings.Contains(out, want) {
		t.Fatalf("retry-wait: %s", out)
	}
	run = failedReleaseRun()
	if out := describeTask(run); !strings.Contains(out, "Error: Release failed: release rel_1 is rolled-back") || !strings.Contains(out, "Run magi retry-release run_1") {
		t.Fatalf("failed release: %s", out)
	}
	// With no kept branch (the push failed), the task does not say that the
	// change is kept.
	delete(run.Vars, "release.kept_branch")
	if out := describeTask(run); strings.Contains(out, "kept on branch") {
		t.Fatalf("no kept branch: %s", out)
	}
}
