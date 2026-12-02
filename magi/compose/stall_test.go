package compose

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

func (f *eventWorkflow) Cancel(_ context.Context, r workflowapi.CancelRequest) (workflowapi.Run, error) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	run := f.byID[r.Id]
	run.Status, run.CurrentStep = "cancelled", ""
	run.Error = r.Reason
	return *run, nil
}

func (f *eventWorkflow) Heartbeat(context.Context, workflowapi.HeartbeatRequest) (workflowapi.Ack, error) {
	return workflowapi.Ack{Ok: true}, nil
}

// working puts a task of the engineering persona in the fake workflow,
// with an apprentice that wrote the status lines.
func working(sys *System, wf *eventWorkflow, id string, at time.Time, lines ...string) *workflowapi.Run {
	a := taskStep(sys, id, 0)
	st := workflowapi.StepState{Step: "work", Attempt: 1, Status: "claimed", StartedMs: uint64(at.Add(-time.Hour).UnixMilli()), Progress: []workflowapi.Progress{}}
	for i, l := range lines {
		st.Progress = append(st.Progress, workflowapi.Progress{AtMs: uint64(at.Add(time.Duration(i) * time.Second).UnixMilli()), Note: l})
	}
	run := &workflowapi.Run{Id: id, Definition: CodeChange, Owner: turnOwner, Status: "running", CurrentStep: "work", Vars: a.Vars,
		History: []workflowapi.StepState{{Step: "prepare", Attempt: 1, Status: "done"}, st}}
	wf.w.mu.Lock()
	wf.byID[id] = run
	wf.ids = append(wf.ids, id)
	wf.w.mu.Unlock()
	return run
}

// A task that repeats one action stops within the configured time, with a
// reason that the persona can read, and the persona gets the event
// (docs/decisions/0012).
func TestStallCheckStopsATaskThatRepeats(t *testing.T) {
	sys, w, wf := eventEnv(t, nil)
	sys.Cfg.Stall.Repeat, sys.Cfg.Stall.After = 3, 10*time.Minute
	now := time.Now()
	var loop, fine []string
	for i := range 4 {
		loop = append(loop, fmt.Sprintf("step %d, %d tool calls: bash go test ./... (failed); bash go test ./... (failed)", 10+i, 20+2*i))
		fine = append(fine, fmt.Sprintf("step %d, %d tool calls: edit file%d.go; bash go test ./... (failed)", 10+i, 20+2*i, i))
	}
	looping := working(sys, wf, "run_loop", now, loop...)
	healthy := working(sys, wf, "run_fine", now, fine...)
	// The step waits for a runner: no apprentice works, so it is not late.
	queued := working(sys, wf, "run_queued", now.Add(-2*time.Hour))
	queued.History[1].Status = "pending"

	stopped := sys.checkStalls(context.Background(), now.Add(5*time.Second))
	if len(stopped) != 1 || stopped[0] != "run_loop" {
		t.Fatalf("stopped %v", stopped)
	}
	if looping.Status != "cancelled" || !strings.Contains(deref(looping.Error), "same actions") || !strings.Contains(deref(looping.Error), "go test") {
		t.Fatalf("the task that repeats: %s %q", looping.Status, deref(looping.Error))
	}
	if healthy.Status != "running" || queued.Status != "running" {
		t.Fatal("the check stopped a task that works or waits")
	}
	// The person gets the reason, and the persona gets the event.
	told := false
	for _, u := range w.utts {
		told = told || (u.AuthorKind == "persona" && strings.Contains(u.Text, "same actions"))
	}
	evs := wf.events()
	if !told || len(evs) != 1 || evs[0].Vars["event.source"] != "run_loop" {
		t.Fatalf("told %v, events %d", told, len(evs))
	}
}

// A task whose apprentice writes no status line stops after the
// configured time. The time starts when the check first sees the work,
// and a task can have its own time.
func TestStallCheckStopsAQuietTask(t *testing.T) {
	sys, _, wf := eventEnv(t, nil)
	sys.Cfg.Stall.After = 10 * time.Minute
	now := time.Now()
	quiet := working(sys, wf, "run_quiet", now)
	tight := working(sys, wf, "run_tight", now)
	tight.Vars["stall_ms"] = "60000"
	talks := working(sys, wf, "run_talks", now)

	if got := sys.checkStalls(context.Background(), now); len(got) != 0 {
		t.Fatalf("stopped at the first look: %v", got)
	}
	// Two minutes: only the task with the tight time is late.
	if got := sys.checkStalls(context.Background(), now.Add(2*time.Minute)); len(got) != 1 || got[0] != "run_tight" {
		t.Fatalf("after 2 minutes: %v", got)
	}
	talks.History[1].Progress = append(talks.History[1].Progress, workflowapi.Progress{AtMs: uint64(now.Add(9 * time.Minute).UnixMilli()), Note: "step 3, 6 tool calls: edit a.go"})
	got := sys.checkStalls(context.Background(), now.Add(11*time.Minute))
	if len(got) != 1 || got[0] != "run_quiet" || !strings.Contains(deref(quiet.Error), "no status line") {
		t.Fatalf("after 11 minutes: %v %q", got, deref(quiet.Error))
	}
	if talks.Status != "running" {
		t.Fatal("the check stopped a task that wrote a status line")
	}
}

// A question to an apprentice has the same check, with a shorter time: a
// person waits for the answer. A question that no runner takes is stopped
// too, and the person gets the reason in each case.
func TestStallCheckStopsAQuestion(t *testing.T) {
	sys, w, wf := eventEnv(t, nil)
	now := time.Now()
	question := func(id, step, status string, started, line time.Time) *workflowapi.Run {
		run := working(sys, wf, id, line, "step 3, 6 tool calls: read watch.rs")
		run.Definition, run.CurrentStep = Investigation, step
		run.Vars["title"], run.Vars["mode"] = "Restart limits", QuestionMode
		run.History[1].Step, run.History[1].Status, run.History[1].StartedMs = step, status, uint64(started.UnixMilli())
		return run
	}
	// The apprentice wrote its last line 25 minutes ago: more than the
	// limit of a question, less than the limit of a code change.
	quiet := question("run_q_quiet", "investigate", "claimed", now.Add(-40*time.Minute), now.Add(-25*time.Minute))
	fine := question("run_q_fine", "investigate", "claimed", now.Add(-10*time.Minute), now.Add(-2*time.Minute))
	// No runner took these steps.
	waits := question("run_q_waits", "investigate", "pending", now.Add(-20*time.Minute), now.Add(-20*time.Minute))
	fresh := question("run_q_fresh", "prepare", "pending", now.Add(-5*time.Minute), now.Add(-5*time.Minute))
	change := working(sys, wf, "run_change", now.Add(-25*time.Minute), "step 3, 6 tool calls: edit a.go")

	// The first look starts the clock of the steps that work.
	if stopped := sys.checkStalls(context.Background(), now.Add(-21*time.Minute)); len(stopped) != 0 {
		t.Fatalf("the first look stopped %v", stopped)
	}
	stopped := sys.checkStalls(context.Background(), now)
	if len(stopped) != 2 || quiet.Status != "cancelled" || waits.Status != "cancelled" {
		t.Fatalf("stopped %v: quiet %s, waits %s", stopped, quiet.Status, waits.Status)
	}
	if fine.Status != "running" || fresh.Status != "running" || change.Status != "running" {
		t.Fatalf("stopped a task that works or just started: %s %s %s", fine.Status, fresh.Status, change.Status)
	}
	if !strings.Contains(deref(quiet.Error), "no status line") || !strings.Contains(deref(waits.Error), "no runner took the question") {
		t.Fatalf("reasons: %q, %q", deref(quiet.Error), deref(waits.Error))
	}
	// The person gets each reason (as a message and as a notice).
	for _, why := range []string{"no status line", "no runner took the question"} {
		told := false
		for _, u := range w.utts {
			told = told || (u.AuthorKind == "persona" && strings.Contains(u.Text, "I stopped the question \"Restart limits\"") &&
				strings.Contains(u.Text, why) && strings.Contains(u.Text, "There is no answer"))
		}
		if !told {
			t.Fatalf("the person did not get the reason %q", why)
		}
	}
}

// A stalled code change on a runner is not cancelled at once: the runner
// gets the request to end the step with the answer to its heartbeat, so
// that the work is kept and the workflow goes on. The request is for one
// attempt of one step. When the runner does not end the step in time, the
// check cancels the task as before.
func TestStallCheckAsksTheRunnerFirst(t *testing.T) {
	sys, _, wf := eventEnv(t, nil)
	sys.Cfg.Stall.Repeat = 3
	now := time.Now()
	var loop []string
	for i := range 4 {
		loop = append(loop, fmt.Sprintf("step %d, %d tool calls: bash go test ./... (failed)", 10+i, 20+2*i))
	}
	onRunner := func(id string) *workflowapi.Run {
		run := working(sys, wf, id, now, loop...)
		run.History[1].Worker = ptr("runner:r1")
		return run
	}
	ends, hangs := onRunner("run_ends"), onRunner("run_hangs")
	runner := &Runners{S: sys}
	rctx := authn.With(context.Background(), authn.Principal{Subject: "runner:r1", Kind: authn.KindService, Scopes: []string{ScopeRunner}})
	beat := func(run, step string) string {
		t.Helper()
		ack, err := runner.Heartbeat(rctx, magiapi.RunnerStep{Run: run, Step: step, Claim: "c"})
		if err != nil || !ack.Ok {
			t.Fatalf("heartbeat of %s: %+v %v", run, ack, err)
		}
		return deref(ack.Stop)
	}
	if why := beat("run_ends", "work"); why != "" {
		t.Fatalf("a stop request before the check looked: %q", why)
	}

	if stopped := sys.checkStalls(context.Background(), now.Add(5*time.Second)); len(stopped) != 0 {
		t.Fatalf("the check cancelled %v at the first look", stopped)
	}
	if ends.Status != "running" || hangs.Status != "running" {
		t.Fatalf("status %s, %s", ends.Status, hangs.Status)
	}
	if why := beat("run_ends", "work"); !strings.Contains(why, "same actions") || !strings.Contains(why, "go test") {
		t.Fatalf("the reason for the runner: %q", why)
	}
	// The request is for the work step of the run, and for no other run.
	if why := beat("run_ends", "prepare"); why != "" {
		t.Fatalf("a different step got the request: %q", why)
	}
	fine := working(sys, wf, "run_fine", now, "step 3, 6 tool calls: edit a.go")
	fine.History[1].Worker = ptr("runner:r1")
	if why := beat("run_fine", "work"); why != "" {
		t.Fatalf("a task that works got the request: %q", why)
	}

	// The runner ended the step, and a new work round started before the
	// next look of the check: the new round does not get the old request.
	wf.w.mu.Lock()
	ends.History[1].Status = "done"
	ends.History = append(ends.History, workflowapi.StepState{Step: "work", Attempt: 1, Status: "claimed", Worker: ptr("runner:r1"),
		StartedMs: uint64(now.UnixMilli()), Progress: []workflowapi.Progress{}})
	wf.w.mu.Unlock()
	if why := beat("run_ends", "work"); why != "" {
		t.Fatalf("the next work round got the request: %q", why)
	}

	// Inside the time for the runner the check waits. After it, the check
	// cancels the task that still has the same step.
	if stopped := sys.checkStalls(context.Background(), now.Add(stopGrace-time.Minute)); len(stopped) != 0 {
		t.Fatalf("the check cancelled %v before the time of the runner ended", stopped)
	}
	if _, ok := sys.stallStop["run_ends"]; ok {
		t.Fatal("the request of an ended step stays")
	}
	stopped := sys.checkStalls(context.Background(), now.Add(stopGrace+time.Minute))
	if len(stopped) != 1 || stopped[0] != "run_hangs" || hangs.Status != "cancelled" {
		t.Fatalf("after the time of the runner: %v, status %s", stopped, hangs.Status)
	}
	if e := deref(hangs.Error); !strings.Contains(e, "same actions") || !strings.Contains(e, "did not end the step") {
		t.Fatalf("the reason of the cancel: %q", e)
	}
	if ends.Status != "running" {
		t.Fatalf("the task whose runner ended the step: %s", ends.Status)
	}
}

// A run that failed on an error of a step sent no report: the check tells
// the owner one time, with the step and the error. A restart of Magi does
// not tell it again. An old failure stays quiet.
func TestFailedCheckTellsThePerson(t *testing.T) {
	sys, w, wf := eventEnv(t, nil)
	w.notices = &[]string{}
	old := repeatMargin
	repeatMargin = 50 * time.Millisecond
	defer func() { repeatMargin = old }()
	now := time.Now()
	failed := func(id string, at time.Time) *workflowapi.Run {
		run := working(sys, wf, id, at)
		run.Status, run.CurrentStep, run.UpdatedMs = "failed", "", uint64(at.UnixMilli())
		run.Error = ptr("step work: attempt 3: vsock connect: i/o timeout.")
		run.Vars["branch"] = "task/" + id
		return run
	}
	failed("run_dead", now.Add(-2*time.Minute))
	failed("run_old", now.Add(-3*24*time.Hour))
	working(sys, wf, "run_fine", now, "step 3, 6 tool calls: edit a.go")

	told := sys.checkFailed(context.Background(), now)
	if len(told) != 1 || told[0] != "run_dead" {
		t.Fatalf("told %v", told)
	}
	if len(*w.notices) != 1 || (*w.notices)[0] != "normal" {
		t.Fatalf("notices: %v", *w.notices)
	}
	var text string
	for _, u := range w.utts {
		if u.Modality == "notice" {
			text = u.Text
		}
	}
	for _, want := range []string{`The task "Fix the worker" failed at the step work`, "vsock connect: i/o timeout. Magi does not try it again", "The branch task/run_dead stays"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the notice has no %q: %q", want, text)
		}
	}
	// The person decides about a new try: no turn of the persona starts.
	if ev := wf.events(); len(ev) != 0 {
		t.Fatalf("events: %+v", ev)
	}
	// The next look, and the first look after a restart, tell nothing new.
	time.Sleep(60 * time.Millisecond)
	if told := sys.checkFailed(context.Background(), now); len(told) != 0 {
		t.Fatalf("the second look told %v", told)
	}
	sys.failedTold = nil
	sys.checkFailed(context.Background(), now)
	if len(*w.notices) != 1 {
		t.Fatalf("after a restart: notices %v", *w.notices)
	}
}

// The reason of a queue that stopped has the error of the code change.
func TestQueueChildTellsTheError(t *testing.T) {
	state, why := queueChild(workflowapi.Run{Id: "run_c", Status: "failed", Error: ptr("step publish: no runner.")})
	if state != "failed" || why != "the code change run_c is failed (step publish: no runner)." {
		t.Fatalf("%s: %q", state, why)
	}
}
