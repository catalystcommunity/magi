package compose

import (
	"context"
	"fmt"
	"strings"
	"time"

	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// The check of unattended tasks (docs/decisions/0020). A task that runs
// has, at each moment, a worker on its step, a time at which it goes on,
// or a person that it waits for and who was told. The lease finds a worker
// that is gone. This check finds the rest: a step that no worker takes,
// and a step that a worker holds for a long time with no news. Such a task
// would stay "running" for all time with nobody on it. The check does not
// decide for the person: it tells them, one time for each case.

const (
	// noWorkerAfter: a step that no worker took for this time is told. It
	// is longer than a restart of a runner with its update.
	noWorkerAfter = 10 * time.Minute
	// queueWait: a step that waits for a runner that is connected and
	// works on a different task is told only after this time. One runner
	// does one step of a kind at a time, so a wait behind a task is normal.
	queueWait = 3 * time.Hour
	// longStep: a step that a worker holds for this time with no status
	// line is told. The steps of the apprentice have the stall check; this
	// is for the other steps (a release that does not end, a check that
	// hangs).
	longStep = 3 * time.Hour
)

// stepQueue gives the queue of the current step of a run, with the names
// of its runners filled in, or "".
func (s *System) stepQueue(run workflowapi.Run) string {
	var d workflowapi.Definition
	switch run.Definition {
	case CodeChange:
		d = codeChangeDefinition(s.Cfg.Runner != "")
	case Investigation:
		d = investigationDefinition(s.Cfg.Runner != "")
	case Study:
		d = studyDefinition(s.Cfg.Runner != "")
	case TaskQueue:
		d = taskQueueDefinition()
	default:
		return ""
	}
	for _, st := range d.Steps {
		if st.Id == run.CurrentStep && st.Queue != nil {
			q := *st.Queue
			for _, name := range []string{"runner", "publisher"} {
				q = strings.ReplaceAll(q, "${"+name+"}", run.Vars[name])
			}
			return q
		}
	}
	return ""
}

// unattended says why nobody works on a run at now, or "". The text is for
// the person.
func (s *System) unattended(run workflowapi.Run, now time.Time) string {
	if run.Status != "running" || len(run.History) == 0 {
		return ""
	}
	st := run.History[len(run.History)-1]
	if st.Step != run.CurrentStep || st.StartedMs == 0 {
		return ""
	}
	switch st.Status {
	case "pending":
		wait := now.Sub(time.UnixMilli(int64(st.StartedMs)))
		if wait < noWorkerAfter {
			return ""
		}
		mins := wait.Round(time.Minute)
		queue := s.stepQueue(run)
		name, ok := strings.CutPrefix(queue, "runner.")
		if !ok {
			// A step of Magi itself, and Magi runs: this is a defect.
			return fmt.Sprintf("The step %s waits for %s and Magi did not start it. That is a defect of Magi. Cancel the task and start it again, or tell the operator.", st.Step, mins)
		}
		if i := strings.IndexByte(name, '.'); i >= 0 {
			name = name[:i]
		}
		info, on := s.fleet.get(name)
		switch {
		case !on:
			return fmt.Sprintf("The step %s waits for the runner %s for %s, and that runner is not connected. The task goes on when the runner is back. The work that is there stays on the runner.", st.Step, name, mins)
		case info.Busy && wait < queueWait:
			return ""
		case info.Busy:
			return fmt.Sprintf("The step %s waits for the runner %s for %s. The runner is connected and works on a different task.", st.Step, name, mins)
		}
		return fmt.Sprintf("The step %s waits for the runner %s for %s. The runner is connected and has no work, but it does not take the step. That is a defect of Magi. Cancel the task and start it again, or tell the operator.", st.Step, name, mins)
	case "claimed":
		if st.Step == stallSteps[run.Definition] {
			return "" // the stall check has this step
		}
		last := time.UnixMilli(int64(st.StartedMs))
		if n := len(st.Progress); n > 0 {
			if at := time.UnixMilli(int64(st.Progress[n-1].AtMs)); at.After(last) {
				last = at
			}
		}
		if quiet := now.Sub(last); quiet >= longStep {
			return fmt.Sprintf("The step %s runs for %s with no news (worker %s). Look at the task, or cancel it.", st.Step, quiet.Round(time.Minute), firstNonEmpty(deref(st.Worker), "not known"))
		}
	}
	return ""
}

// checkUnattended tells the owner of each task that nobody works on, one
// time for each attempt of a step. It gives the ids of the tasks that it
// told. The key of the notice makes one notice also after a restart of
// Magi. After a start of Magi the runners are not known for some minutes
// (they say hello each minute): the check waits for that time.
func (s *System) checkUnattended(ctx context.Context, now time.Time) []string {
	if !s.checksFrom.IsZero() && now.Sub(s.checksFrom) < runnerGone {
		return nil
	}
	ctx = s.AsService(ctx)
	var told []string
	open := map[string]bool{}
	for _, def := range taskKinds {
		res, err := s.Workflow.ListRuns(ctx, workflowapi.ListRunsRequest{Definition: ptr(def), Status: ptr("running"), Limit: ptr(uint64(200))})
		if err != nil {
			s.Log.Warn("unattended check: list", "definition", def, "err", err)
			continue
		}
		for _, run := range res.Runs {
			why := s.unattended(run, now)
			if why == "" {
				continue
			}
			key := attemptKey(run)
			open[key] = true
			s.stallMu.Lock()
			done := s.unattendedTold[key]
			s.stallMu.Unlock()
			if done {
				continue
			}
			title := "Task waits"
			if t := run.Vars["title"]; t != "" {
				title += ": " + clip(t, 100)
			}
			n, err := s.sendNotice(ctx, noticeReq{owner: run.Owner, persona: firstNonEmpty(run.Vars["persona"], Persona), stream: run.Vars["stream"],
				title: title, text: fmt.Sprintf("The task %q does not go on. %s", clip(run.Vars["title"], 100), why), urgency: "normal",
				key: "run-unattended:" + key, refs: []conversationapi.Ref{{Kind: "workflow-run", Ref: run.Id, Title: optional(run.Vars["title"])}}})
			if err != nil {
				// The next look tries again.
				s.Log.Warn("unattended check: notice", "run", run.Id, "err", err)
				continue
			}
			// A notice with no id is the notice of an earlier process.
			if n.Id != "" {
				s.Log.Warn("task unattended", "run", run.Id, "step", run.CurrentStep, "why", why)
				told = append(told, run.Id)
			}
			s.stallMu.Lock()
			if s.unattendedTold == nil {
				s.unattendedTold = map[string]bool{}
			}
			s.unattendedTold[key] = true
			s.stallMu.Unlock()
		}
	}
	s.stallMu.Lock()
	for key := range s.unattendedTold {
		if !open[key] {
			delete(s.unattendedTold, key)
		}
	}
	s.stallMu.Unlock()
	return told
}
