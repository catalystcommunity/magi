package server

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/workflow/api"
	"github.com/catalystcommunity/magi/primitives/workflow/store"
)

// Run and step statuses.
const (
	RunRunning   = "running"
	RunWaiting   = "waiting"
	RunSucceeded = "succeeded"
	RunFailed    = "failed"
	RunCancelled = "cancelled"

	StepPending   = "pending"
	StepClaimed   = "claimed"
	StepWaiting   = "waiting"
	StepDone      = "done"
	StepFailed    = "failed"
	StepCancelled = "cancelled"

	DefaultMaxAttempts = 3

	// OutcomeExpired ends an attempt whose lease ended with no heartbeat.
	OutcomeExpired = "expired"
	// OutcomeLost ends an attempt that its worker gave back: the worker
	// stops (a restart, an update) and cannot finish the step.
	OutcomeLost = "lost"
)

// MaxLost is how many times one entry of a step can lose its worker before
// the run fails. A worker that stopped is not a failure of the step: a
// restart of a part of the system must not use the attempts of the step.
// The limit stops a step that ends its worker each time. Tests change it.
var MaxLost uint64 = 10

// Validate checks a definition.
func Validate(d api.Definition) error {
	if d.Name == "" || len(d.Steps) == 0 {
		return rpc.Invalid("name and steps are required")
	}
	ids := map[string]bool{}
	for _, s := range d.Steps {
		if s.Id == "" || ids[s.Id] {
			return rpc.Invalid("step id %q is empty or not unique", s.Id)
		}
		ids[s.Id] = true
		switch s.Kind {
		case "task":
			if len(s.Deciders) > 0 || s.WaitMs != nil || s.WaitUntil != nil || s.TimeoutOutcome != nil {
				return rpc.Invalid("task step %q: deciders, wait_ms, wait_until, and timeout_outcome are for human steps", s.Id)
			}
			if s.Queue == nil || *s.Queue == "" {
				return rpc.Invalid("task step %q needs a queue", s.Id)
			}
			if strings.ContainsAny(queueVarRE.ReplaceAllString(*s.Queue, ""), "${}") {
				return rpc.Invalid("task step %q: a queue may name run variables only as ${name}", s.Id)
			}
		case "human":
			for _, d := range s.Deciders {
				if !deciderRE.MatchString(d) {
					return rpc.Invalid("step %q: decider %q must be a subject (user:..., service:...) or ${name}", s.Id, d)
				}
			}
			if s.TimeoutOutcome != nil && len(s.Outcomes) > 0 && !slices.Contains(s.Outcomes, *s.TimeoutOutcome) {
				return rpc.Invalid("step %q: timeout_outcome %q is not in outcomes", s.Id, *s.TimeoutOutcome)
			}
			if s.TimeoutOutcome != nil && s.WaitMs == nil && s.WaitUntil == nil {
				return rpc.Invalid("step %q: timeout_outcome needs wait_ms or wait_until", s.Id)
			}
			if s.WaitUntil != nil && !untilRE.MatchString(*s.WaitUntil) {
				return rpc.Invalid("step %q: wait_until must be Unix milliseconds or ${name}", s.Id)
			}
		default:
			return rpc.Invalid("step %q: kind must be task or human", s.Id)
		}
	}
	if !ids[d.Start] {
		return rpc.Invalid("start step %q does not exist", d.Start)
	}
	for _, s := range d.Steps {
		for out, target := range s.Next {
			if target != "" && !ids[target] {
				return rpc.Invalid("step %q: outcome %q goes to unknown step %q", s.Id, out, target)
			}
		}
	}
	return nil
}

func findStep(d *api.Definition, id string) *api.Step {
	for i := range d.Steps {
		if d.Steps[i].Id == id {
			return &d.Steps[i]
		}
	}
	return nil
}

func maxAttempts(s *api.Step) uint64 {
	if s.MaxAttempts == nil || *s.MaxAttempts == 0 {
		return DefaultMaxAttempts
	}
	return *s.MaxAttempts
}

func current(r *api.Run) *api.StepState {
	if len(r.History) == 0 {
		return nil
	}
	return &r.History[len(r.History)-1]
}

func finished(status string) bool {
	return status == RunSucceeded || status == RunFailed || status == RunCancelled
}

func ptr[T any](v T) *T { return &v }

// enter makes stepID the current step. It returns the task row to create for
// a task step. An empty stepID finishes the run as succeeded.
func enter(r *api.Run, d *api.Definition, stepID string, attempt uint64, now uint64) *store.Task {
	r.WaitingFor, r.WaitUntilMs = nil, nil
	if stepID == "" {
		r.Status, r.CurrentStep = RunSucceeded, ""
		return nil
	}
	s := findStep(d, stepID)
	st := api.StepState{Step: stepID, Attempt: attempt, Progress: []api.Progress{}, StartedMs: now}
	r.CurrentStep = stepID
	if s.Kind == "human" {
		st.Status, r.Status = StepWaiting, RunWaiting
		r.History = append(r.History, st)
		for _, dec := range s.Deciders {
			v, err := expandQueue(dec, r.Vars)
			if err != nil || !subjectRE.MatchString(v) {
				fail(r, fmt.Sprintf("step %s: decider %q is not a subject", stepID, dec))
				return nil
			}
			if !slices.Contains(r.WaitingFor, v) {
				r.WaitingFor = append(r.WaitingFor, v)
			}
		}
		if s.WaitMs != nil && *s.WaitMs > 0 {
			r.WaitUntilMs = ptr(now + *s.WaitMs)
		}
		if t, ok := waitUntil(s, r.Vars); ok && (r.WaitUntilMs == nil || t < *r.WaitUntilMs) {
			// A time in the past ends the wait on the next sweep.
			r.WaitUntilMs = ptr(max(t, 1))
		}
		return nil
	}
	queue, err := expandQueue(*s.Queue, r.Vars)
	if err != nil {
		st.Status = StepFailed
		r.History = append(r.History, st)
		fail(r, fmt.Sprintf("step %s: %v", stepID, err))
		return nil
	}
	st.Status, r.Status = StepPending, RunRunning
	r.History = append(r.History, st)
	idx := len(r.History) - 1
	return &store.Task{Key: r.Id + "/" + strconv.Itoa(idx), Run: r.Id, Index: idx, Step: stepID, Queue: queue, State: store.TaskSubmit}
}

var queueVarRE = regexp.MustCompile(`\$\{([A-Za-z0-9_.-]+)\}`)

var (
	subjectRE = regexp.MustCompile(`^(user|service|runner):[^\s${}]{1,250}$`)
	deciderRE = regexp.MustCompile(`^((user|service|runner):[^\s${}]{1,250}|\$\{[A-Za-z0-9_.-]+\})$`)
)

var untilRE = regexp.MustCompile(`^([0-9]{1,16}|\$\{[A-Za-z0-9_.-]+\})$`)

// waitUntil gives the time of wait_until. A variable that is empty or not
// a number gives no time.
func waitUntil(s *api.Step, vars map[string]string) (uint64, bool) {
	if s.WaitUntil == nil {
		return 0, false
	}
	v := *s.WaitUntil
	if m := queueVarRE.FindStringSubmatch(v); m != nil {
		v = strings.TrimSpace(vars[m[1]])
	}
	t, err := strconv.ParseUint(v, 10, 64)
	if err != nil || t == 0 {
		return 0, false
	}
	return t, true
}

// timeoutOutcome is the outcome of a human step whose wait is over.
func timeoutOutcome(s *api.Step) string {
	if s.TimeoutOutcome != nil {
		return *s.TimeoutOutcome
	}
	return "timeout"
}

// expandQueue replaces each ${name} in a queue with the run variable name.
// A variable that is not set is an error.
func expandQueue(q string, vars map[string]string) (string, error) {
	var missing []string
	out := queueVarRE.ReplaceAllStringFunc(q, func(m string) string {
		name := queueVarRE.FindStringSubmatch(m)[1]
		v := vars[name]
		if v == "" {
			missing = append(missing, name)
		}
		return v
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("queue %q needs run variable %s", q, strings.Join(missing, ", "))
	}
	if strings.ContainsAny(out, "${}") {
		return "", fmt.Errorf("queue %q has a bad variable reference", q)
	}
	return out, nil
}

// fail ends the run as failed.
func fail(r *api.Run, msg string) {
	r.Status, r.CurrentStep, r.Error = RunFailed, "", &msg
	r.WaitingFor, r.WaitUntilMs = nil, nil
}

// tries counts the attempts of the current entry of the current step: the
// attempts that the step used, and the attempts that lost their worker.
// The current attempt has ended and is in the count.
func tries(r *api.Run) (used, lost uint64) {
	cur := current(r)
	for i := len(r.History) - 1; i >= 0; i-- {
		h := &r.History[i]
		if h.Step != cur.Step {
			break
		}
		if o := h.Outcome; h.Status == StepFailed && o != nil && (*o == OutcomeExpired || *o == OutcomeLost) {
			lost++
		} else {
			used++
		}
		if h.Attempt <= 1 {
			break
		}
	}
	return used, lost
}

// retry offers the current task step again, or fails the run when the step
// has used its attempts. An attempt that lost its worker (workerLost) has
// its own, larger limit.
func retry(r *api.Run, d *api.Definition, reason string, workerLost bool, now uint64) *store.Task {
	cur := current(r)
	s := findStep(d, cur.Step)
	used, lost := tries(r)
	switch {
	case workerLost && lost > MaxLost:
		fail(r, fmt.Sprintf("step %s: %s, and the step lost its worker %d times", s.Id, reason, lost))
		return nil
	case !workerLost && used >= maxAttempts(s):
		fail(r, fmt.Sprintf("step %s: %s after %d attempts", s.Id, reason, used))
		return nil
	}
	return enter(r, d, s.Id, cur.Attempt+1, now)
}

// advance applies outcome to the ended current step and moves the run on.
func advance(r *api.Run, d *api.Definition, outcome, errText string, now uint64) *store.Task {
	cur := current(r)
	s := findStep(d, cur.Step)
	// A worker that gave its step back did not do the step. That comes
	// before the map of the step: a definition cannot make it a result.
	if outcome == OutcomeLost && s.Kind == "task" {
		return retry(r, d, "the worker gave the step back", true, now)
	}
	target, mapped := s.Next[outcome]
	switch {
	case mapped:
		return enter(r, d, target, 1, now)
	case outcome == "retry" && s.Kind == "task":
		return retry(r, d, "retry requested", false, now)
	case outcome == "fail":
		msg := "step " + s.Id + " failed"
		if errText != "" {
			msg += ": " + errText
		}
		fail(r, msg)
		return nil
	}
	return enter(r, d, "", 0, now)
}

// endStep closes the current step state.
func endStep(st *api.StepState, status, outcome string, now uint64) {
	st.Status, st.EndedMs = status, &now
	if outcome != "" {
		st.Outcome = &outcome
	}
}

func outcomeAllowed(s *api.Step, outcome string) bool {
	return len(s.Outcomes) == 0 || slices.Contains(s.Outcomes, outcome)
}
