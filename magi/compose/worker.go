package compose

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// Result is the outcome of one task step.
type Result struct {
	Outcome string
	Outputs map[string]string
	// Exclusive ("key=value") asks the workflow service to take this
	// result only when no other active run has that var value. When it
	// refuses (conflict), the step ends with Else.
	Exclusive string
	Else      *Result
}

// Handler does the work of one claimed task step.
type Handler func(ctx context.Context, a workflowapi.Assignment, note func(string)) (Result, error)

const lease = 2 * time.Minute

// heartbeatEvery is the time between two heartbeats of a step (a test
// makes it short).
var heartbeatEvery = lease / 3

// claimRetry is the wait after a claim that failed (a test makes it short).
var claimRetry = 3 * time.Second

// Work claims steps from queue until ctx ends.
func (s *System) Work(ctx context.Context, queue string, h Handler) {
	host, _ := os.Hostname()
	worker := fmt.Sprintf("magi/%s/%s", host, queue)
	for ctx.Err() == nil {
		sctx := s.AsService(ctx)
		resp, err := s.Workflow.Claim(sctx, workflowapi.ClaimRequest{
			Queue: queue, Worker: worker, WaitMs: ptr(uint64(20000)), LeaseMs: ptr(uint64(lease.Milliseconds())),
		})
		// The health of Magi's own calls (depwatch.go): claims that keep
		// failing are an incident.
		s.noteClaim(ctx, queue, err)
		if err != nil {
			s.Log.Warn("claim failed", "queue", queue, "err", err)
			sleep(ctx, claimRetry)
			continue
		}
		if resp.Assignment == nil {
			continue
		}
		s.run(sctx, *resp.Assignment, h)
	}
}

// WaitSteps waits until the steps that this process works on ended, for
// d at most. A Magi that stops calls it before it ends: a step gives
// itself back, or sends its result one more time, and that must get out.
func (s *System) WaitSteps(d time.Duration) {
	done := make(chan struct{})
	go func() { s.steps.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		s.Log.Warn("a step did not end in time; its lease will expire")
	}
}

func (s *System) run(ctx context.Context, a workflowapi.Assignment, h Handler) {
	s.steps.Add(1)
	defer s.steps.Done()
	log := s.Log.With("run", a.Run, "step", a.Step, "attempt", a.Attempt)
	// Work that continues runs with its dispatch, or not at all
	// (docs/decisions/0007).
	if !s.permitted(ctx, a) {
		return
	}
	hctx, stop := context.WithCancel(ctx)
	defer stop()
	var lost atomic.Bool
	every := heartbeatEvery
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-hctx.Done():
				return
			case <-t.C:
				// A heartbeat that hangs must not stop the next ones.
				bctx, done := context.WithTimeout(ctx, max(every, 5*time.Second))
				_, err := s.Workflow.Heartbeat(bctx, workflowapi.HeartbeatRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, LeaseMs: ptr(uint64(lease.Milliseconds()))})
				done()
				if err != nil {
					log.Warn("heartbeat failed", "err", err)
					// The claim is not current: a different worker has the
					// step now. Stop, so that two workers do not do the work.
					if rpc.CodeOf(err) == http.StatusConflict {
						lost.Store(true)
						stop()
						return
					}
				}
			}
		}
	}()
	note := func(msg string) {
		if _, err := s.Workflow.Progress(ctx, workflowapi.ProgressRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Note: msg}); err != nil {
			log.Warn("progress failed", "err", err)
		}
	}
	log.Info("step started")
	res, err := h(hctx, a, note)
	if lost.Load() {
		log.Warn("the claim was lost; the step stopped and reports nothing")
		return
	}
	if ctx.Err() != nil {
		// Magi stops: the step is not done and did not fail. Give it back,
		// so that the next worker, possibly the next version of Magi, gets
		// it at once and not at the end of the lease.
		bctx, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer done()
		if _, err := s.Workflow.Complete(bctx, workflowapi.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: stepGivenBack}); err != nil {
			log.Warn("stopped before the step finished; could not give the step back, so its lease will expire", "err", err)
			return
		}
		log.Warn("stopped before the step finished; gave the step back")
		return
	}
	req := workflowapi.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: res.Outcome, Outputs: res.Outputs}
	if res.Exclusive != "" {
		req.Exclusive = ptr(res.Exclusive)
	}
	if err != nil {
		log.Error("step failed", "err", err)
		req.Outcome, req.Error = "fail", ptr(err.Error())
	}
	// Send the result until the workflow service has it or refuses it: a
	// result that is thrown away is work that is done again. The heartbeats
	// go on in this time; they end hctx when the claim is lost.
	start := time.Now()
	for wait := time.Second; ; wait = min(2*wait, 15*time.Second) {
		cctx, done := context.WithTimeout(hctx, time.Minute)
		_, err := s.Workflow.Complete(cctx, req)
		done()
		if err == nil {
			log.Info("step finished", "outcome", req.Outcome)
			return
		}
		switch {
		case req.Exclusive != nil && res.Else != nil && rpc.CodeOf(err) == http.StatusConflict:
			// A different run has the value: the other result.
			log.Info("exclusive result refused; the other result", "exclusive", *req.Exclusive, "err", err)
			req.Outcome, req.Outputs, req.Exclusive = res.Else.Outcome, res.Else.Outputs, nil
			continue
		case rpc.Refused(err):
			log.Error("complete refused", "err", err)
			return
		case ctx.Err() != nil:
			// Magi stops with a result in its hands. One try with its own
			// time: without it the next worker does the step again.
			bctx, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			_, err := s.Workflow.Complete(bctx, req)
			done()
			log.Warn("Magi stops; sent the result one more time", "outcome", req.Outcome, "err", err)
			return
		case lost.Load():
			log.Warn("the claim was lost before the workflow service got the result", "outcome", req.Outcome)
			return
		case time.Since(start) > completeFor:
			log.Error("gave the result up: the workflow service did not take it", "outcome", req.Outcome, "after", completeFor, "err", err)
			return
		}
		log.Warn("complete failed; trying again", "err", err)
		sleep(hctx, wait)
	}
}

// completeFor is how long a worker sends the result of a step. After it
// the step loses its claim and runs again.
var completeFor = 30 * time.Minute

// stepGivenBack is the outcome of a step that its worker gives back when
// the worker stops (the workflow service: OutcomeLost).
const stepGivenBack = "lost"

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
