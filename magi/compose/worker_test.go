package compose

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// lostClaimWorkflow says that the claim is not current, and counts the
// reports of the step.
type lostClaimWorkflow struct {
	workflowapi.WorkflowService
	completes atomic.Int32
}

func (w *lostClaimWorkflow) Heartbeat(context.Context, workflowapi.HeartbeatRequest) (workflowapi.Ack, error) {
	return workflowapi.Ack{}, rpc.Conflict("claim is not current")
}

func (w *lostClaimWorkflow) Complete(context.Context, workflowapi.CompleteRequest) (workflowapi.Run, error) {
	w.completes.Add(1)
	return workflowapi.Run{}, nil
}

// A worker that loses its claim stops the work and reports nothing: a
// different worker has the step (docs/decisions/0004).
func TestWorkerStopsWhenTheClaimIsLost(t *testing.T) {
	old := heartbeatEvery
	heartbeatEvery = 10 * time.Millisecond
	defer func() { heartbeatEvery = old }()
	wf := &lostClaimWorkflow{}
	sys, _, _ := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"WorkflowService": safeOps(workflowapi.WorkflowServiceOps(wf)),
	})
	stopped := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		sys.run(sys.AsService(context.Background()), workflowapi.Assignment{Run: "run_1", Step: "reply", Claim: "c1", Owner: turnOwner, Vars: map[string]string{dispatchVar: testDispatch(turnOwner, Assistant)}},
			func(ctx context.Context, _ workflowapi.Assignment, _ func(string)) (Result, error) {
				select {
				case <-ctx.Done():
					close(stopped)
					return Result{}, ctx.Err()
				case <-time.After(10 * time.Second):
					return Result{Outcome: "done"}, nil
				}
			})
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not stop after the claim was lost")
	}
	<-done
	if n := wf.completes.Load(); n != 0 {
		t.Fatalf("the worker reported the step %d times after it lost the claim", n)
	}
}

// restartWorkflow is a workflow service that is away for the first results
// of a step, and keeps the results that it gets.
type restartWorkflow struct {
	workflowapi.WorkflowService
	fails  atomic.Int32
	got    chan workflowapi.CompleteRequest
	failed chan struct{} // one signal for each result that it did not take
}

func (w *restartWorkflow) Heartbeat(context.Context, workflowapi.HeartbeatRequest) (workflowapi.Ack, error) {
	return workflowapi.Ack{Ok: true}, nil
}

func (w *restartWorkflow) Complete(_ context.Context, req workflowapi.CompleteRequest) (workflowapi.Run, error) {
	if w.fails.Add(-1) >= 0 {
		select {
		case w.failed <- struct{}{}:
		default:
		}
		return workflowapi.Run{}, rpc.Errorf(500, "the database is starting up")
	}
	w.got <- req
	return workflowapi.Run{}, nil
}

func restartWorker(t *testing.T, fails int32) (*System, *restartWorkflow, workflowapi.Assignment) {
	t.Helper()
	old := heartbeatEvery
	heartbeatEvery = 10 * time.Millisecond
	wf := &restartWorkflow{got: make(chan workflowapi.CompleteRequest, 4), failed: make(chan struct{}, 8)}
	wf.fails.Store(fails)
	sys, _, _ := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"WorkflowService": safeOps(workflowapi.WorkflowServiceOps(wf)),
	})
	// The step of the test ends before the time between heartbeats goes
	// back: the step reads it.
	t.Cleanup(func() {
		sys.WaitSteps(10 * time.Second)
		heartbeatEvery = old
	})
	return sys, wf, workflowapi.Assignment{Run: "run_1", Step: "release", Claim: "c1", Owner: turnOwner, Vars: map[string]string{dispatchVar: testDispatch(turnOwner, Assistant)}}
}

// The result of a step is not thrown away when the workflow service does
// not take it at that moment: the worker sends it until the service has it.
func TestWorkerSendsTheResultUntilItLands(t *testing.T) {
	sys, wf, a := restartWorker(t, 2)
	go sys.run(sys.AsService(context.Background()), a, func(context.Context, workflowapi.Assignment, func(string)) (Result, error) {
		return Result{Outcome: "done", Outputs: map[string]string{"release": "rel_1"}}, nil
	})
	select {
	case req := <-wf.got:
		if req.Outcome != "done" || req.Outputs["release"] != "rel_1" {
			t.Fatalf("result = %+v", req)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the result did not get to the workflow service")
	}
}

// Magi stops in the middle of a step (a release of Magi itself): the
// worker gives the step back, so that the next Magi gets it at once and
// the step keeps its attempts.
func TestWorkerThatStopsGivesTheStepBack(t *testing.T) {
	sys, wf, a := restartWorker(t, 0)
	ctx, stop := context.WithCancel(sys.AsService(context.Background()))
	started := make(chan struct{})
	go sys.run(ctx, a, func(ctx context.Context, _ workflowapi.Assignment, _ func(string)) (Result, error) {
		close(started)
		<-ctx.Done()
		return Result{}, ctx.Err()
	})
	<-started
	stop()
	select {
	case req := <-wf.got:
		if req.Outcome != stepGivenBack || req.Error != nil {
			t.Fatalf("result of a step of a Magi that stops = %+v", req)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the worker did not give the step back")
	}
}

// Magi stops while a worker sends a result: the worker sends it one more
// time with its own time.
func TestWorkerThatStopsStillSendsItsResult(t *testing.T) {
	sys, wf, a := restartWorker(t, 1)
	ctx, stop := context.WithCancel(sys.AsService(context.Background()))
	go sys.run(ctx, a, func(context.Context, workflowapi.Assignment, func(string)) (Result, error) {
		return Result{Outcome: "done"}, nil
	})
	// The first try failed: the worker waits a second before the next one,
	// and Magi stops in that second.
	select {
	case <-wf.failed:
	case <-time.After(10 * time.Second):
		t.Fatal("the worker did not send the result")
	}
	stop()
	select {
	case req := <-wf.got:
		if req.Outcome != "done" {
			t.Fatalf("result = %+v", req)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the result of a worker that stops did not get to the workflow service")
	}
}
