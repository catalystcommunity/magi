package server

import (
	"context"
	"time"

	api "github.com/catalystcommunity/magi/primitives/workflow/api"
	"github.com/catalystcommunity/magi/primitives/workflow/store"
)

// Sweep intervals. Every replica runs the sweep; row locks keep the work
// single. Tests change them.
var (
	sweepEvery = 500 * time.Millisecond
	// settleMs lets the request that wrote a task do its own queue call first.
	settleMs int64 = 1_000
	// staleMs is the age of a queued task before the sweep checks the queue
	// for a claim that was never recorded.
	staleMs int64 = 30_000
	// blindAfter is the time without a good pass after which the sweep was
	// blind: the service started, or the database did not answer. In that
	// time the heartbeats of the workers failed too, so a lease that is
	// over tells nothing about its worker.
	blindAfter = 5 * time.Second
	// expireGrace is the time that the workers get after a blind time to
	// send a heartbeat, before the sweep ends a lease. It is longer than
	// the time between two heartbeats of a worker.
	expireGrace = 90 * time.Second
	// sweepHook runs in a pass after the read of the tasks (a test makes
	// the database slow with it).
	sweepHook func()
)

// flush sends the queue work of tasks that a transition wrote. Failures stay
// in the table for the sweep. Before the feature check of the queue passed,
// all of the work stays there: the sweep starts after the check.
func (s *Service) flush(ctx context.Context, tasks []store.Task) {
	if s.QueueReady() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	for _, t := range tasks {
		s.work(ctx, t.Key)
	}
}

// work moves one task row toward the queue state that it records.
// A task that becomes claimable in the queue wakes the claims that wait on
// its queue.
func (s *Service) work(ctx context.Context, key string) {
	wake := ""
	err := s.Store.WithTask(ctx, key, func(t store.Task) (store.Task, error) {
		switch t.State {
		case store.TaskSubmit:
			tk, err := s.Queue.Submit(ctx, t.Queue, t.Key)
			if err != nil {
				return t, err
			}
			wake = t.Queue
			t.State, t.UUID, t.Revision = store.TaskQueued, tk.UUID, tk.Revision
		case store.TaskFinish:
			if t.UUID == "" { // the submit outcome is unknown; a keyed submit replays it
				tk, err := s.Queue.Submit(ctx, t.Queue, t.Key)
				if err != nil {
					return t, err
				}
				t.UUID, t.Revision = tk.UUID, tk.Revision
			}
			if err := s.Queue.Finish(ctx, t.Queue, Ticket{UUID: t.UUID, Revision: t.Revision}); err != nil {
				return t, err
			}
			t.State = store.TaskDone
		case store.TaskQueued:
			// A claim that reached the queue but not the database leaves the
			// task held. Return it to pending.
			if tk, ok, err := s.Queue.Release(ctx, t.Queue, Ticket{UUID: t.UUID, Revision: t.Revision}); err != nil {
				return t, err
			} else if ok {
				wake = t.Queue
				t.Revision = tk.Revision
				if s.Log != nil {
					s.Log.Warn("released unrecorded claim", "key", t.Key)
				}
			}
		}
		return t, nil
	})
	// Also after a failed commit: the task is in the queue, and accept
	// takes a claim of a task that the database has in state submit.
	if wake != "" {
		s.waits.wake(wake)
	}
	if err != nil && s.Log != nil {
		s.Log.Warn("queue work", "key", key, "err", err)
	}
}

// expire ends a claim whose lease is over and offers the step again. It
// gives false when the database made it wait before it had the task: a
// database that is that slow kept the heartbeats of the workers out too,
// so the claim stays.
func (s *Service) expire(ctx context.Context, key, runID string) bool {
	var tasks []store.Task
	start, waited := time.Now(), false
	_, _, err := s.Store.UpdateRun(ctx, runID, func(tx *store.RunTx, r *api.Run) error {
		t, err := tx.Task(key, "")
		if err != nil || t == nil || t.State != store.TaskClaimed || t.LeaseUntil >= store.Now() {
			return errorOr(err, store.ErrSkip)
		}
		if time.Since(start) > blindAfter {
			waited = true
			return store.ErrSkip
		}
		def, err := s.definition(ctx, r.Definition, r.Revision)
		if err != nil {
			return err
		}
		t.State = store.TaskFinish
		tasks = append(tasks, *t)
		ts := now()
		endStep(&r.History[t.Index], StepFailed, OutcomeExpired, ts)
		if !finished(r.Status) {
			if nt := retry(r, def, "lease expired", true, ts); nt != nil {
				tasks = append(tasks, *nt)
			}
		}
		for _, t := range tasks {
			tx.Put(t)
		}
		return nil
	})
	if err != nil && storeErr(err, "") != nil && s.Log != nil {
		s.Log.Warn("expire claim", "key", key, "err", err)
	}
	s.flush(ctx, tasks)
	return !waited
}

func errorOr(err, def error) error {
	if err != nil {
		return err
	}
	return def
}

// Sweep runs until ctx ends. It retries queue work, expires leases, and
// recovers lost claims. After a blind time it does not expire leases for
// expireGrace: a restart of this service or of its database must not take
// the steps from workers that are alive.
func (s *Service) Sweep(ctx context.Context) {
	tick := time.NewTicker(sweepEvery)
	defer tick.Stop()
	var lastGood, graceUntil time.Time
	for {
		now := time.Now()
		if lastGood.IsZero() || now.Sub(lastGood) > blindAfter {
			graceUntil = now.Add(expireGrace)
			if s.Log != nil && !lastGood.IsZero() {
				s.Log.Warn("the sweep was blind; leases get time before they expire", "blind", now.Sub(lastGood).Round(time.Second), "grace", expireGrace)
			}
		}
		if s.sweep(ctx, !now.Before(graceUntil)) {
			lastGood = time.Now()
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// SweepOnce does one pass of the sweep.
func (s *Service) SweepOnce(ctx context.Context) { s.sweep(ctx, true) }

// sweep does one pass. It tells if the pass was good: it could read the
// tasks, and the database did not make it wait. Only the time of the
// database counts: a queue that is slow says nothing about the heartbeats
// of the workers. With expire false it leaves the leases that are over.
func (s *Service) sweep(ctx context.Context, expire bool) bool {
	start := time.Now()
	due, err := s.Store.Due(ctx, settleMs, staleMs, 64, expire)
	if err != nil {
		if s.Log != nil && ctx.Err() == nil {
			s.Log.Warn("sweep", "err", err)
		}
		return false
	}
	if sweepHook != nil {
		sweepHook()
	}
	// A database that answers after a long time was away for the workers
	// too: the list of leases that are over is from before their next
	// heartbeats. A pass that waited ends no lease, and it is not a good
	// pass, also when it had nothing to do.
	good := time.Since(start) <= blindAfter
	for _, t := range due {
		if t.State != store.TaskClaimed {
			s.work(ctx, t.Key)
		} else if good {
			good = s.expire(ctx, t.Key, t.Run)
		}
	}
	over, err := s.Store.WaitOver(ctx, 64)
	if err != nil {
		if s.Log != nil && ctx.Err() == nil {
			s.Log.Warn("sweep waits", "err", err)
		}
		return false
	}
	for _, id := range over {
		s.timeout(ctx, id)
	}
	return good
}

// timeout ends a human step whose wait is over with its timeout outcome.
func (s *Service) timeout(ctx context.Context, runID string) {
	var tasks []store.Task
	_, _, err := s.Store.UpdateRun(ctx, runID, func(tx *store.RunTx, r *api.Run) error {
		cur := current(r)
		if r.Status != RunWaiting || cur == nil || cur.Status != StepWaiting || r.WaitUntilMs == nil || *r.WaitUntilMs > now() {
			return store.ErrSkip
		}
		def, err := s.definition(ctx, r.Definition, r.Revision)
		if err != nil {
			return err
		}
		ts := now()
		out := timeoutOutcome(findStep(def, cur.Step))
		endStep(cur, StepDone, out, ts)
		cur.DecidedBy = ptr("workflow:timeout")
		if nt := advance(r, def, out, "", ts); nt != nil {
			tasks = append(tasks, *nt)
			tx.Put(*nt)
		}
		return nil
	})
	if err != nil && storeErr(err, "") != nil && s.Log != nil {
		s.Log.Warn("wait timeout", "run", runID, "err", err)
	}
	s.flush(ctx, tasks)
}
