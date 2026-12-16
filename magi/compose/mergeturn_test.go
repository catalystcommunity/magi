package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// stepRun puts a code change into the fake workflow at a step.
func stepRun(sys *System, wf *eventWorkflow, id, status, step string, vars map[string]string) *workflowapi.Run {
	a := taskStep(sys, id, 0)
	for k, v := range vars {
		a.Vars[k] = v
	}
	run := &workflowapi.Run{Id: id, Definition: CodeChange, Owner: turnOwner, Status: status, CurrentStep: step, Vars: a.Vars}
	wf.w.mu.Lock()
	wf.byID[id] = run
	wf.ids = append(wf.ids, id)
	wf.w.mu.Unlock()
	return run
}

// Two changes with the gate "task" built from the same default branch:
// the second release took the first change out of Magi, or it was kept
// and its own change was not released. A change merges only when no
// other change of its repository holds the repository.
func TestOneChangeOfARepositoryMergesAtATime(t *testing.T) {
	sys, w, wf := eventEnv(t, nil)
	w.notices = &[]string{}
	sys.Cfg.Repo = "magi"
	ctx := sys.AsService(context.Background())
	turn := func(r *workflowapi.Run) Result {
		t.Helper()
		res, err := sys.mergeTurn(ctx, workflowapi.Assignment{Run: r.Id, Step: "merge-turn", Owner: r.Owner, Vars: r.Vars}, func(string) {})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// Runs that do not hold the repository: another repository, runs with
	// no hold, and a run that ended.
	stepRun(sys, wf, "run_widgets", "running", "release", map[string]string{turnHeld: "widgets"})
	stepRun(sys, wf, "run_ci", "running", "pr-merge", map[string]string{"gate": "ci"})
	stepRun(sys, wf, "run_review", "waiting", "review", nil)
	stepRun(sys, wf, "run_failed", "failed", "release", map[string]string{turnHeld: "magi"})
	me := stepRun(sys, wf, "run_me", "running", "merge-turn", nil)
	// No holder: the result "go" takes the turn, if the workflow service
	// finds no holder either; else the task waits.
	res := turn(me)
	if res.Outcome != "go" || res.Outputs[turnHeld] != "magi" || res.Exclusive != "turn.held=magi" ||
		res.Else == nil || res.Else.Outcome != "wait" || res.Else.Outputs["merge.waits"] != "1" {
		t.Fatalf("no holder: %+v", res)
	}
	for k, v := range res.Outputs {
		me.Vars[k] = v
	}
	// The run with the turn holds the repository for the next one, at
	// each step until its change is on the default branch.
	next := stepRun(sys, wf, "run_next", "running", "merge-turn", nil)
	for _, step := range []string{"merge", "release", "publish", "pr-merge", "pr-ci", "pr-wait", "pr-check", "cleanup"} {
		me.CurrentStep = step
		if res := turn(next); res.Outcome != "wait" || res.Outputs["merge.after"] != "run_me" || res.Exclusive != "" {
			t.Fatalf("holder at %s: %+v", step, res)
		}
	}
	// A change with the gate "ci" releases after the default branch: it
	// does not wait and takes no hold.
	ci := stepRun(sys, wf, "run_ci2", "running", "merge-turn", map[string]string{"gate": "ci"})
	if res := turn(ci); res.Outcome != "go" || res.Exclusive != "" || res.Outputs[turnHeld] != "" {
		t.Fatalf("gate ci: %+v", res)
	}
	// After 30 looks the person learns that the task waits, one time,
	// also when the 30th look ended with the other result.
	next.Vars["merge.after"], next.Vars["merge.waits"] = "run_me", "30"
	if res := turn(next); res.Outputs["merge.waits"] != "31" || res.Outputs["merge.noticed"] != "1" || len(*w.notices) != 1 || (*w.notices)[0] != "low" {
		t.Fatalf("notice after 30 looks: %+v, %v", res, *w.notices)
	}
	next.Vars["merge.waits"], next.Vars["merge.noticed"] = "30", "1"
	turn(next)
	if len(*w.notices) != 1 {
		t.Fatalf("a second notice: %v", *w.notices)
	}
	// The holder ends: the turn is free.
	me.Status = "succeeded"
	if res := turn(next); res.Outcome != "go" {
		t.Fatalf("after the holder: %+v", res)
	}
}

// exclusiveWorkflow refuses each exclusive result, as the workflow service
// does when a different run has the value.
type exclusiveWorkflow struct{ restartWorkflow }

func (w *exclusiveWorkflow) Complete(ctx context.Context, req workflowapi.CompleteRequest) (workflowapi.Run, error) {
	if req.Exclusive != nil {
		return workflowapi.Run{}, rpc.Conflict("the run run_other has %s", *req.Exclusive)
	}
	return w.restartWorkflow.Complete(ctx, req)
}

// The workflow service refuses the turn (a different process of Magi
// gave it to a different run at the same time): the step ends with its
// other result, at once.
func TestARefusedTurnWaits(t *testing.T) {
	old := heartbeatEvery
	heartbeatEvery = 10 * time.Millisecond
	wf := &exclusiveWorkflow{restartWorkflow{got: make(chan workflowapi.CompleteRequest, 4), failed: make(chan struct{}, 8)}}
	sys, _, _ := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"WorkflowService": safeOps(workflowapi.WorkflowServiceOps(wf)),
	})
	t.Cleanup(func() {
		sys.WaitSteps(10 * time.Second)
		heartbeatEvery = old
	})
	a := workflowapi.Assignment{Run: "run_1", Step: "merge-turn", Claim: "c1", Owner: turnOwner, Vars: map[string]string{dispatchVar: testDispatch(turnOwner, Assistant)}}
	go sys.run(sys.AsService(context.Background()), a, func(context.Context, workflowapi.Assignment, func(string)) (Result, error) {
		return Result{Outcome: "go", Outputs: map[string]string{turnHeld: "magi"}, Exclusive: "turn.held=magi",
			Else: &Result{Outcome: "wait", Outputs: map[string]string{"merge.waits": "1"}}}, nil
	})
	select {
	case req := <-wf.got:
		if req.Outcome != "wait" || req.Outputs["merge.waits"] != "1" || req.Exclusive != nil {
			t.Fatalf("result = %+v", req)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no result after the refusal")
	}
}

// A step after the default branch ends the hold; the steps before it
// keep it.
func TestStepsAfterTheDefaultBranchEndTheHold(t *testing.T) {
	h := clearsTurn(func(context.Context, workflowapi.Assignment, func(string)) (Result, error) {
		return Result{Outcome: "done"}, nil
	})
	for step, clears := range map[string]bool{"rollout": true, "pr-release": true, "release": false} {
		res, _ := h(context.Background(), workflowapi.Assignment{Step: step, Vars: map[string]string{turnHeld: "magi"}}, func(string) {})
		if v, ok := res.Outputs[turnHeld]; ok != clears || v != "" {
			t.Errorf("step %s: outputs %v", step, res.Outputs)
		}
	}
	res, _ := h(context.Background(), workflowapi.Assignment{Step: "rollout", Vars: map[string]string{}}, func(string) {})
	if _, ok := res.Outputs[turnHeld]; ok {
		t.Errorf("a run with no hold: outputs %v", res.Outputs)
	}
}

// prWaitWorkflow completes a step as the workflow service does: the
// outputs go into the vars of the run, and the run goes to the next step
// of the code-change workflow.
type prWaitWorkflow struct{ *eventWorkflow }

func (f prWaitWorkflow) Complete(_ context.Context, r workflowapi.CompleteRequest) (workflowapi.Run, error) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	run, ok := f.byID[r.Run]
	if !ok || run.CurrentStep != r.Step {
		return workflowapi.Run{}, rpc.Conflict("run %s is not at %s", r.Run, r.Step)
	}
	for k, v := range r.Outputs {
		run.Vars[k] = v
	}
	for _, st := range codeChangeDefinition(true).Steps {
		if st.Id == r.Step {
			run.CurrentStep = st.Next[r.Outcome]
		}
	}
	return *run, nil
}

// A run that goes to pr-wait ends its hold when its release step released
// nothing of its change (linkchain: the runner does not build it, so the
// release step skips). Else a flaky forge CI of the default branch held
// the turn, and the change that fixed the test waited for it (2026-12-16).
// A run of magi whose change was released before the default branch keeps
// the hold at pr-wait. The runner ends the step through the HTTP transport
// with the generated runner client.
func TestPRWaitEndsTheHoldOfAChangeThatDoesNotRunInMagi(t *testing.T) {
	w := &turnWorld{keys: map[string]string{}, runs: map[string]workflowapi.Run{}}
	wf := &eventWorkflow{turnWorkflow: turnWorkflow{w: w}, byID: map[string]*workflowapi.Run{}}
	sys, _, _ := adminEnv(t, Config{Runner: "pi"}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ConversationService": safeOps(conversationapi.ConversationServiceOps(w)),
		"WorkflowService":     safeOps(workflowapi.WorkflowServiceOps(prWaitWorkflow{wf})),
	})
	sys.Cfg.Repo = "magi"
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv.Register("RunnerService", magiapi.RunnerServiceOps(&Runners{S: sys}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	tok, err := iss.Issue(authn.Principal{Subject: "runner:pi", Kind: authn.KindService, Scopes: []string{ScopeRunner}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	runner := magiapi.NewRunnerClient(rpc.NewClient(h.URL, rpc.StaticToken(tok)))
	ctx := sys.AsService(context.Background())
	turn := func(r *workflowapi.Run) Result {
		t.Helper()
		res, err := sys.mergeTurn(ctx, workflowapi.Assignment{Run: r.Id, Step: "merge-turn", Owner: r.Owner, Vars: r.Vars}, func(string) {})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// The forge CI of the pull request failed: pr-merge goes to pr-wait.
	toPRWait := func(r *workflowapi.Run) {
		t.Helper()
		if _, err := runner.Complete(context.Background(), magiapi.RunnerCompleteRequest{Step: magiapi.RunnerStep{Run: r.Id, Step: "pr-merge", Claim: "claim_" + r.Id},
			Outcome: "checks-failed", Outputs: map[string]string{"pr.ci": "failed"}}); err != nil {
			t.Fatal(err)
		}
		if r.CurrentStep != "pr-wait" || r.Vars["pr.ci"] != "failed" {
			t.Fatalf("run %s: step %s, vars %v", r.Id, r.CurrentStep, r.Vars)
		}
	}

	// linkchain: the release step skipped, and nothing of the change runs.
	a := stepRun(sys, wf, "run_a", "running", "pr-merge", map[string]string{"repo": "linkchain", "gate": "task", turnHeld: "linkchain"})
	b := stepRun(sys, wf, "run_b", "running", "merge-turn", map[string]string{"repo": "linkchain", "gate": "task"})
	// Before pr-wait, A holds the repository.
	if res := turn(b); res.Outcome != "wait" || res.Outputs["merge.after"] != "run_a" {
		t.Fatalf("linkchain before pr-wait: %+v", res)
	}
	toPRWait(a)
	if v, ok := a.Vars[turnHeld]; !ok || v != "" {
		t.Fatalf("linkchain at pr-wait: turn.held %q (set %v)", v, ok)
	}
	if res := turn(b); res.Outcome != "go" || res.Outputs[turnHeld] != "linkchain" || res.Exclusive != "turn.held=linkchain" {
		t.Fatalf("linkchain after pr-wait: %+v", res)
	}

	// magi: release rel_1 rolled out the change before the default branch.
	m := stepRun(sys, wf, "run_m", "running", "pr-merge", map[string]string{"repo": "magi", "gate": "task", turnHeld: "magi",
		"release.id": "rel_1", "release.status": "succeeded"})
	n := stepRun(sys, wf, "run_n", "running", "merge-turn", map[string]string{"repo": "magi", "gate": "task"})
	toPRWait(m)
	if m.Vars[turnHeld] != "magi" {
		t.Fatalf("magi at pr-wait: turn.held %q", m.Vars[turnHeld])
	}
	if res := turn(n); res.Outcome != "wait" || res.Outputs["merge.after"] != "run_m" || res.Exclusive != "" {
		t.Fatalf("magi after pr-wait: %+v", res)
	}
}

// After the merge of its pull request, a change with the gate "ci" or
// "review" takes the turn for its build of the newest default branch. A
// change with the gate "task" released before: it skips.
func TestRebuildTakesTheTurn(t *testing.T) {
	sys, _, wf := eventEnv(t, nil)
	sys.Cfg.Repo = "magi"
	ctx := sys.AsService(context.Background())
	at := func(r *workflowapi.Run) Result {
		t.Helper()
		res, err := sys.mergeTurn(ctx, workflowapi.Assignment{Run: r.Id, Step: "rebuild-turn", Owner: r.Owner, Vars: r.Vars}, func(string) {})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	for gate, want := range map[string]string{"ci": "go", "review": "go", "task": "skip", "": "skip"} {
		r := stepRun(sys, wf, "run_"+gate+"x", "running", "rebuild-turn", map[string]string{"gate": gate})
		if res := at(r); res.Outcome != want || (want == "go") != (res.Exclusive == "turn.held=magi") {
			t.Errorf("gate %q: %+v", gate, res)
		}
	}
	// A change with the gate "task" that holds the repository: the
	// change with the gate "ci" waits for it.
	stepRun(sys, wf, "run_holder", "waiting", "pr-ci", map[string]string{turnHeld: "magi"})
	r := stepRun(sys, wf, "run_ci", "running", "rebuild-turn", map[string]string{"gate": "ci"})
	if res := at(r); res.Outcome != "wait" || res.Outputs["merge.after"] != "run_holder" {
		t.Fatalf("with a holder: %+v", res)
	}
}
