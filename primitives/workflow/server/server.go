// Package server implements WorkflowService.
package server

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corndogs "github.com/CatalystCommunity/corndogs/clients/corndogs"
	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/workflow/api"
	"github.com/catalystcommunity/magi/primitives/workflow/store"
)

// reservedPrefix starts the names of variables that only the workflow
// service writes.
const reservedPrefix = "workflow."

// StartKeysVar is the variable that has the names of the variables that
// the run started with, one on each line.
const StartKeysVar = reservedPrefix + "start"

// protectedOutput returns a key of outputs that a step must not write: a
// variable that the run started with, or a variable of the workflow
// service. It returns "" when all keys are permitted. An output with the
// value that the variable has changes nothing and is permitted. A run from
// before StartKeysVar has no protected start variables.
func protectedOutput(vars, outputs map[string]string) string {
	start := strings.Split(vars[StartKeysVar], "\n")
	for _, k := range slices.Sorted(maps.Keys(outputs)) {
		if strings.HasPrefix(k, reservedPrefix) || slices.Contains(start, k) && vars[k] != outputs[k] {
			return k
		}
	}
	return ""
}

// Scopes.
const (
	ScopeAdmin  = "workflow:admin"
	ScopeActAs  = "workflow:act-as"
	ScopeWorker = "workflow:worker"
	ScopeDecide = "workflow:decide"
)

const (
	maxWait          = 30 * time.Second
	defaultLeaseMs   = 60_000
	minLeaseMs       = 1_000
	maxLeaseMs       = 3_600_000
	defaultListLimit = 50
	maxListLimit     = 500
)

// Service implements api.WorkflowService.
type Service struct {
	Store *store.Store
	Queue Queue
	Log   *slog.Logger
	// ClaimPoll is the first interval between queue polls in claim while
	// the queue is empty. Each empty poll doubles it, up to ClaimPollMax.
	// Default 1s. A submit of this service wakes a claim at once; the poll
	// finds the tasks that the queue makes claimable by itself (time-outs
	// and backoffs in Corndogs) and the submits of other replicas.
	ClaimPoll time.Duration
	// ClaimPollMax is the longest interval between queue polls in claim.
	// Default 5s.
	ClaimPollMax time.Duration
	// WatchPoll is the interval between database reads in watch-run. Default 500ms.
	WatchPoll time.Duration
	// QueueCheck is the feature check of the queue. When it is set, the
	// queue is not ready until WaitQueue passed it. Nil means ready.
	QueueCheck func(context.Context) error
	// QueueRetry is the first wait after a failed QueueCheck. Each wait
	// doubles, up to 15 seconds. Default 1s.
	QueueRetry time.Duration

	mu      sync.Mutex
	defs    map[string]*api.Definition
	queueOK atomic.Bool
	waits   claimWaits
}

// claimWaits wakes the claims that wait on a queue when this service
// submits a task to it. About 64 claims wait at the same time, and a poll
// of each every 200 ms kept Corndogs busy with empty claims (2026-12-23).
type claimWaits struct {
	mu sync.Mutex
	m  map[string]*claimWait
}

// claimWait is the waiters of one queue. ch closes at the next wake.
type claimWait struct {
	ch chan struct{}
	n  int
}

func (w *claimWaits) join(queue string) *claimWait {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.m == nil {
		w.m = map[string]*claimWait{}
	}
	e := w.m[queue]
	if e == nil {
		e = &claimWait{ch: make(chan struct{})}
		w.m[queue] = e
	}
	e.n++
	return e
}

// leave removes a waiter. The entry of a queue goes away with its last
// waiter, so the names of old queues do not stay in memory.
func (w *claimWaits) leave(queue string, e *claimWait) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if e.n--; e.n == 0 {
		delete(w.m, queue)
	}
}

// next returns the channel that closes at the next wake of the queue.
func (w *claimWaits) next(e *claimWait) <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return e.ch
}

// wake wakes all claims that wait on queue. Only one of them gets the
// task; the others wait again.
func (w *claimWaits) wake(queue string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if e := w.m[queue]; e != nil {
		close(e.ch)
		e.ch = make(chan struct{})
	}
}

var _ api.WorkflowService = (*Service)(nil)

// errQueueWait is the readiness error while WaitQueue did not pass.
var errQueueWait = errors.New("the feature check of the queue did not pass yet")

// QueueReady returns an error until the feature check of the queue passed.
func (s *Service) QueueReady() error {
	if s.QueueCheck != nil && !s.queueOK.Load() {
		return errQueueWait
	}
	return nil
}

// WaitQueue runs QueueCheck until it passes, and returns nil then. A queue
// that restarts does not answer for some seconds. In that time the service
// is not ready, but it does not stop: a container that stops again and
// again makes the release controller roll back a release (2026-12-23).
// WaitQueue returns the error of an answer that a feature is missing,
// because each later try gets the same answer. It returns ctx.Err() when
// ctx ends first.
func (s *Service) WaitQueue(ctx context.Context) error {
	wait := cmp(s.QueueRetry, time.Second)
	for {
		err := s.QueueCheck(ctx)
		switch {
		case err == nil:
			s.queueOK.Store(true)
			if s.Log != nil {
				s.Log.Info("queue ready")
			}
			return nil
		case corndogs.IsUnsupported(err):
			return err
		case ctx.Err() != nil:
			return ctx.Err()
		}
		if s.Log != nil {
			s.Log.Warn("queue feature check failed", "err", err, "retry_in", wait.String())
		}
		if !sleep(ctx, wait) {
			return ctx.Err()
		}
		wait = min(2*wait, 15*time.Second)
	}
}

func newID(prefix string) string {
	b := make([]byte, 15)
	rand.Read(b)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

func now() uint64 { return uint64(store.Now()) }

func storeErr(err error, what string) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return rpc.NotFound("%s not found", what)
	case errors.Is(err, store.ErrSkip):
		return nil
	}
	return err
}

func actAs(p authn.Principal) bool { return p.Has(ScopeAdmin) || p.Has(ScopeActAs) }

func canRead(p authn.Principal, r *api.Run) bool {
	return r.Owner == p.Subject || actAs(p) || p.Has(ScopeDecide) || p.Has(ScopeWorker) || slices.Contains(r.WaitingFor, p.Subject)
}

func worker(ctx context.Context) error {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return err
	}
	if !p.Has(ScopeWorker) && !p.Has(ScopeAdmin) {
		return rpc.Denied("scope %s required", ScopeWorker)
	}
	return nil
}

// definition returns a pinned definition revision. Revisions never change.
func (s *Service) definition(ctx context.Context, name string, rev uint64) (*api.Definition, error) {
	k := name + "@" + strconv.FormatUint(rev, 10)
	s.mu.Lock()
	d := s.defs[k]
	s.mu.Unlock()
	if d != nil {
		return d, nil
	}
	def, err := s.Store.GetDefinition(ctx, name, rev)
	if err != nil {
		return nil, storeErr(err, "definition "+k)
	}
	s.mu.Lock()
	if s.defs == nil {
		s.defs = map[string]*api.Definition{}
	}
	s.defs[k] = &def
	s.mu.Unlock()
	return &def, nil
}

func (s *Service) PutDefinition(ctx context.Context, req api.Definition) (api.Definition, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return req, err
	}
	if err := Validate(req); err != nil {
		return req, err
	}
	for i := range req.Steps {
		if req.Steps[i].Next == nil {
			req.Steps[i].Next = map[string]string{}
		}
	}
	return s.Store.PutDefinition(ctx, req, p.Subject, func(owner string) error {
		if owner != p.Subject && !actAs(p) {
			return rpc.Denied("definition %s belongs to %s", req.Name, owner)
		}
		return nil
	})
}

func (s *Service) GetDefinition(ctx context.Context, req api.GetDefinitionRequest) (api.Definition, error) {
	if _, err := rpc.Caller(ctx); err != nil {
		return api.Definition{}, err
	}
	d, err := s.Store.GetDefinition(ctx, req.Name, 0)
	return d, storeErr(err, "definition "+req.Name)
}

func (s *Service) Start(ctx context.Context, req api.StartRequest) (api.Run, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.Run{}, err
	}
	owner := p.Subject
	if req.Owner != nil && *req.Owner != "" && *req.Owner != owner {
		if !actAs(p) {
			return api.Run{}, rpc.Denied("scope %s required to set owner", ScopeActAs)
		}
		owner = *req.Owner
	}
	def, err := s.Store.GetDefinition(ctx, req.Definition, 0)
	if err != nil {
		return api.Run{}, storeErr(err, "definition "+req.Definition)
	}
	t := now()
	vars := map[string]string{}
	maps.Copy(vars, req.Vars)
	// The variables that a run starts with tell for whom and where it
	// works. A step must not change them (protectedOutput).
	keys := slices.Sorted(maps.Keys(vars))
	for _, k := range keys {
		if strings.HasPrefix(k, reservedPrefix) {
			return api.Run{}, rpc.Invalid("variable %q: names that start with %q are for the workflow service", k, reservedPrefix)
		}
	}
	vars[StartKeysVar] = strings.Join(keys, "\n")
	run := api.Run{Id: newID("run_"), Definition: def.Name, Revision: def.Revision, Owner: owner,
		Vars: vars, History: []api.StepState{}, CreatedMs: t, UpdatedMs: t}
	var tasks []store.Task
	if task := enter(&run, &def, def.Start, 1, t); task != nil {
		tasks = append(tasks, *task)
	}
	key := ""
	if req.Key != nil {
		key = *req.Key
	}
	r, existed, err := s.Store.CreateRun(ctx, run, key, tasks)
	if err != nil {
		return r, err
	}
	if existed {
		if r.Definition != req.Definition {
			return r, rpc.Conflict("key %q was used for a run of %s", key, r.Definition)
		}
		return r, nil
	}
	s.flush(ctx, tasks)
	return r, nil
}

func (s *Service) GetRun(ctx context.Context, req api.GetRunRequest) (api.Run, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.Run{}, err
	}
	r, err := s.Store.GetRun(ctx, req.Id)
	if err == nil && !canRead(p, &r) {
		err = store.ErrNotFound
	}
	return r, storeErr(err, "run "+req.Id)
}

func (s *Service) ListRuns(ctx context.Context, req api.ListRunsRequest) (api.ListRunsResponse, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.ListRunsResponse{}, err
	}
	owner := p.Subject
	if actAs(p) {
		owner = ""
	}
	limit := defaultListLimit
	if req.Limit != nil && *req.Limit > 0 {
		limit = int(min(*req.Limit, maxListLimit))
	}
	deref := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	decider := ""
	if req.WaitingForMe != nil && *req.WaitingForMe {
		decider = p.Subject
	}
	f := store.RunFilter{Owner: owner, Status: deref(req.Status), Definition: deref(req.Definition), Decider: decider, Limit: limit,
		Active: req.Active != nil && *req.Active}
	if req.Var != nil {
		v := *req.Var
		key, value, ok := strings.Cut(v, "=")
		if !ok || key == "" {
			return api.ListRunsResponse{}, rpc.Invalid("var must be key=value, not %q", v)
		}
		f.VarKey, f.VarValue = key, value
	}
	runs, err := s.Store.ListRuns(ctx, f)
	return api.ListRunsResponse{Runs: runs}, err
}

func (s *Service) WatchRun(ctx context.Context, req api.WatchRunRequest) (api.Run, error) {
	wait := maxWait
	if req.WaitMs != nil {
		wait = min(time.Duration(*req.WaitMs)*time.Millisecond, maxWait)
	}
	deadline := time.Now().Add(wait)
	poll := cmp(s.WatchPoll, 500*time.Millisecond)
	for {
		r, err := s.GetRun(ctx, api.GetRunRequest{Id: req.Id})
		if err != nil || r.UpdatedMs > req.AfterMs || !time.Now().Before(deadline) {
			return r, err
		}
		if !sleep(ctx, min(poll, time.Until(deadline))) {
			return r, nil
		}
	}
}

func cmp(v, def time.Duration) time.Duration {
	if v <= 0 {
		return def
	}
	return v
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (s *Service) Claim(ctx context.Context, req api.ClaimRequest) (api.ClaimResponse, error) {
	if err := worker(ctx); err != nil {
		return api.ClaimResponse{}, err
	}
	if req.Queue == "" || req.Worker == "" {
		return api.ClaimResponse{}, rpc.Invalid("queue and worker are required")
	}
	var wait time.Duration
	if req.WaitMs != nil {
		wait = min(time.Duration(*req.WaitMs)*time.Millisecond, maxWait)
	}
	lease := uint64(defaultLeaseMs)
	if req.LeaseMs != nil && *req.LeaseMs > 0 {
		lease = max(min(*req.LeaseMs, maxLeaseMs), minLeaseMs)
	}
	if err := s.QueueReady(); err != nil {
		return api.ClaimResponse{}, rpc.Unavailable("the queue is not ready")
	}
	e := s.waits.join(req.Queue)
	defer s.waits.leave(req.Queue, e)
	deadline := time.Now().Add(wait)
	first := cmp(s.ClaimPoll, time.Second)
	most := max(cmp(s.ClaimPollMax, 5*time.Second), first)
	poll := first
	for {
		// The channel comes before the claim: a submit after an empty
		// claim and before the wait closes it, and the wait ends at once.
		woke := s.waits.next(e)
		d, err := s.Queue.Claim(ctx, req.Queue)
		if err != nil {
			// The error of the queue client can name the queue host.
			if s.Log != nil {
				s.Log.Warn("queue claim failed", "queue", req.Queue, "err", err)
			}
			return api.ClaimResponse{}, rpc.Unavailable("the queue did not answer")
		}
		if d != nil {
			poll = first
			a, err := s.accept(ctx, req, d, lease)
			if err != nil || a != nil {
				return api.ClaimResponse{Assignment: a}, err
			}
			continue
		}
		left := time.Until(deadline)
		if left <= 0 {
			return api.ClaimResponse{}, nil
		}
		t := time.NewTimer(min(poll, left))
		select {
		case <-ctx.Done():
			t.Stop()
			return api.ClaimResponse{}, nil
		case <-woke:
			t.Stop()
		case <-t.C:
			poll = min(2*poll, most)
		}
	}
}

// accept records a queue claim on its run. It returns nil when the queue
// task is stale; then the queue task is closed if the step is over.
func (s *Service) accept(ctx context.Context, req api.ClaimRequest, d *Delivery, lease uint64) (*api.Assignment, error) {
	var a *api.Assignment
	closeTask := true
	if i := strings.LastIndexByte(d.Key, '/'); i > 0 {
		_, _, err := s.Store.UpdateRun(ctx, d.Key[:i], func(tx *store.RunTx, r *api.Run) error {
			t, err := tx.Task(d.Key, "")
			if err != nil || t == nil {
				return errors.Join(err, store.ErrSkip)
			}
			st := &r.History[t.Index]
			if t.State == store.TaskClaimed {
				closeTask = false // a duplicate of a live claim; the owner closes it
				return store.ErrSkip
			}
			if (t.State != store.TaskSubmit && t.State != store.TaskQueued) || st.Status != StepPending || finished(r.Status) {
				return store.ErrSkip
			}
			t.State, t.UUID, t.Revision = store.TaskClaimed, d.UUID, d.Revision
			t.Claim, t.Worker, t.LeaseUntil = newID("clm_"), req.Worker, store.Now()+int64(lease)
			tx.Put(*t)
			st.Status, st.Worker = StepClaimed, &req.Worker
			vars := map[string]string{}
			maps.Copy(vars, r.Vars)
			a = &api.Assignment{Run: r.Id, Step: t.Step, Attempt: st.Attempt, Claim: t.Claim, Owner: r.Owner, Vars: vars}
			return nil
		})
		if err != nil && !errors.Is(err, store.ErrSkip) && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}
	if a == nil && closeTask {
		if err := s.Queue.Finish(ctx, req.Queue, d.Ticket); err != nil && s.Log != nil {
			s.Log.Warn("close stale queue task", "key", d.Key, "err", err)
		}
	}
	return a, nil
}

// claimed locks the task of a claim and checks that the claim is current.
func claimed(tx *store.RunTx, r *api.Run, step, claim string) (*store.Task, error) {
	if claim == "" {
		return nil, rpc.Invalid("claim is required")
	}
	t, err := tx.Task("", claim)
	if err != nil {
		return nil, err
	}
	// A lease that is over does not end the claim: the sweep does. Until
	// then the result of the worker is good.
	if t == nil || t.State != store.TaskClaimed || t.Step != step || finished(r.Status) {
		return nil, rpc.Conflict("claim is not current")
	}
	return t, nil
}

func (s *Service) Heartbeat(ctx context.Context, req api.HeartbeatRequest) (api.Ack, error) {
	if err := worker(ctx); err != nil {
		return api.Ack{}, err
	}
	lease := uint64(defaultLeaseMs)
	if req.LeaseMs != nil && *req.LeaseMs > 0 {
		lease = max(min(*req.LeaseMs, maxLeaseMs), minLeaseMs)
	}
	ok, err := s.Store.Heartbeat(ctx, req.Run, req.Step, req.Claim, store.Now()+int64(lease))
	if err == nil && !ok {
		err = rpc.Conflict("claim is not current")
	}
	return api.Ack{Ok: ok}, err
}

func (s *Service) Progress(ctx context.Context, req api.ProgressRequest) (api.Ack, error) {
	if err := worker(ctx); err != nil {
		return api.Ack{}, err
	}
	_, _, err := s.Store.UpdateRun(ctx, req.Run, func(tx *store.RunTx, r *api.Run) error {
		t, err := claimed(tx, r, req.Step, req.Claim)
		if err != nil {
			return err
		}
		st := &r.History[t.Index]
		if c := req.CostUsd; c != nil && (!(*c >= 0) || math.IsInf(*c, 1)) {
			return rpc.Invalid("cost_usd must be a number of dollars, 0 or more")
		}
		st.Progress = append(st.Progress, api.Progress{AtMs: now(), Note: req.Note, Ref: req.Ref, CostUsd: req.CostUsd})
		return nil
	})
	return api.Ack{Ok: err == nil}, storeErr(err, "run "+req.Run)
}

func (s *Service) Complete(ctx context.Context, req api.CompleteRequest) (api.Run, error) {
	if err := worker(ctx); err != nil {
		return api.Run{}, err
	}
	if req.Outcome == "" {
		return api.Run{}, rpc.Invalid("outcome is required")
	}
	var tasks []store.Task
	r, _, err := s.Store.UpdateRun(ctx, req.Run, func(tx *store.RunTx, r *api.Run) error {
		t, err := claimed(tx, r, req.Step, req.Claim)
		if err != nil {
			return err
		}
		def, err := s.definition(ctx, r.Definition, r.Revision)
		if err != nil {
			return err
		}
		step := findStep(def, t.Step)
		engine := req.Outcome == "fail" || req.Outcome == "retry" || req.Outcome == OutcomeLost
		if !engine && !outcomeAllowed(step, req.Outcome) {
			return rpc.Invalid("outcome %q is not allowed for step %s", req.Outcome, step.Id)
		}
		status := StepDone
		if engine {
			status = StepFailed
		}
		if k := protectedOutput(r.Vars, req.Outputs); k != "" {
			return rpc.Invalid("output %q would change a variable that the run started with", k)
		}
		if req.Exclusive != nil {
			key, value, ok := strings.Cut(*req.Exclusive, "=")
			if !ok || key == "" || value == "" || req.Outputs[key] != value {
				return rpc.Invalid("exclusive must be key=value, with the same value in outputs, not %q", *req.Exclusive)
			}
			other, err := tx.Holder(r.Definition, key, value)
			if err != nil {
				return err
			}
			if other != "" {
				return rpc.Conflict("the run %s has %s", other, *req.Exclusive)
			}
		}
		ts := now()
		endStep(&r.History[t.Index], status, req.Outcome, ts)
		maps.Copy(r.Vars, req.Outputs)
		t.State = store.TaskFinish
		tasks = append(tasks, *t)
		errText := ""
		if req.Error != nil {
			errText = *req.Error
		}
		if nt := advance(r, def, req.Outcome, errText, ts); nt != nil {
			tasks = append(tasks, *nt)
		}
		for _, t := range tasks {
			tx.Put(t)
		}
		return nil
	})
	if err != nil {
		return r, storeErr(err, "run "+req.Run)
	}
	s.flush(ctx, tasks)
	return r, nil
}

func (s *Service) Decide(ctx context.Context, req api.DecideRequest) (api.Run, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.Run{}, err
	}
	if req.Outcome == "" {
		return api.Run{}, rpc.Invalid("outcome is required")
	}
	var tasks []store.Task
	r, _, err := s.Store.UpdateRun(ctx, req.Run, func(tx *store.RunTx, r *api.Run) error {
		if r.Owner != p.Subject && !actAs(p) && !p.Has(ScopeDecide) && !slices.Contains(r.WaitingFor, p.Subject) {
			return rpc.Denied("only the run owner, a decider of the step, or scope %s may decide", ScopeDecide)
		}
		cur := current(r)
		if r.Status != RunWaiting || cur == nil || cur.Step != req.Step || cur.Status != StepWaiting {
			return rpc.Conflict("step %s is not waiting for a decision", req.Step)
		}
		def, err := s.definition(ctx, r.Definition, r.Revision)
		if err != nil {
			return err
		}
		if !outcomeAllowed(findStep(def, req.Step), req.Outcome) {
			return rpc.Invalid("outcome %q is not allowed for step %s", req.Outcome, req.Step)
		}
		if k := protectedOutput(r.Vars, req.Vars); k != "" {
			return rpc.Invalid("var %q would change a variable that the run started with", k)
		}
		ts := now()
		endStep(cur, StepDone, req.Outcome, ts)
		cur.DecidedBy, cur.Comment = &p.Subject, req.Comment
		maps.Copy(r.Vars, req.Vars)
		if req.Comment != nil {
			r.Vars[req.Step+".comment"] = *req.Comment
		}
		if nt := advance(r, def, req.Outcome, "", ts); nt != nil {
			tasks = append(tasks, *nt)
			tx.Put(*nt)
		}
		return nil
	})
	if err != nil {
		return r, storeErr(err, "run "+req.Run)
	}
	s.flush(ctx, tasks)
	return r, nil
}

func (s *Service) Cancel(ctx context.Context, req api.CancelRequest) (api.Run, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.Run{}, err
	}
	var tasks []store.Task
	r, _, err := s.Store.UpdateRun(ctx, req.Id, func(tx *store.RunTx, r *api.Run) error {
		if r.Owner != p.Subject && !actAs(p) {
			return store.ErrNotFound
		}
		if r.Status == RunCancelled {
			return store.ErrSkip
		}
		if finished(r.Status) {
			return rpc.Conflict("run is %s", r.Status)
		}
		if cur := current(r); cur != nil && cur.EndedMs == nil {
			endStep(cur, StepCancelled, "", now())
		}
		r.Status, r.CurrentStep, r.WaitingFor, r.WaitUntilMs = RunCancelled, "", nil, nil
		msg := "cancelled by " + p.Subject
		if req.Reason != nil && *req.Reason != "" {
			msg += ": " + *req.Reason
		}
		r.Error = &msg
		open, err := tx.OpenTasks()
		for _, t := range open {
			t.State = store.TaskFinish
			tasks = append(tasks, t)
			tx.Put(t)
		}
		return err
	})
	if errors.Is(err, store.ErrSkip) {
		return s.Store.GetRun(ctx, req.Id)
	}
	if err != nil {
		return r, storeErr(err, "run "+req.Id)
	}
	s.flush(ctx, tasks)
	return r, nil
}

// Reopen starts an ended run again at a step. The newest revision of the
// definition is the one that has the steps of a retry: a run that ended
// before that revision existed must still be able to use them.
func (s *Service) Reopen(ctx context.Context, req api.ReopenRequest) (api.Run, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.Run{}, err
	}
	if !actAs(p) {
		return api.Run{}, rpc.Denied("scope %s required to reopen a run", ScopeActAs)
	}
	if req.Step == "" {
		return api.Run{}, rpc.Invalid("step is required")
	}
	var tasks []store.Task
	r, _, err := s.Store.UpdateRun(ctx, req.Id, func(tx *store.RunTx, r *api.Run) error {
		if r.Status != RunSucceeded && r.Status != RunFailed {
			return rpc.Conflict("run is %s: only a run that succeeded or failed can be reopened", r.Status)
		}
		if k := protectedOutput(r.Vars, req.Vars); k != "" {
			return rpc.Invalid("variable %q is a variable that the run started with, or of the workflow service", k)
		}
		def, err := s.Store.GetDefinition(ctx, r.Definition, 0)
		if err != nil {
			return storeErr(err, "definition "+r.Definition)
		}
		if findStep(&def, req.Step) == nil {
			return rpc.Invalid("definition %s (revision %d) has no step %q", def.Name, def.Revision, req.Step)
		}
		ts := now()
		r.Revision, r.Error = def.Revision, nil
		maps.Copy(r.Vars, req.Vars)
		nt := enter(r, &def, req.Step, 1, ts)
		if cur := current(r); cur != nil && req.Reason != nil && *req.Reason != "" {
			cur.Progress = append(cur.Progress, api.Progress{AtMs: ts, Note: *req.Reason})
		}
		if nt != nil {
			tasks = append(tasks, *nt)
			tx.Put(*nt)
		}
		return nil
	})
	if err != nil {
		return r, storeErr(err, "run "+req.Id)
	}
	s.flush(ctx, tasks)
	return r, nil
}
