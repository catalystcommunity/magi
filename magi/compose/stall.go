package compose

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// The stall check (docs/decisions/0012) looks at each task whose
// apprentice works: a code change, and a question (an investigation).
// The apprentice writes a status line (a progress note of the step) each
// few tool calls. A task with no new line for too long, or whose lines
// repeat, is stalled. The guards of the apprentice find a loop from the
// inside; this check finds a process that hangs, and a loop that the
// guards miss.
//
// The check first asks the runner to end the step of a stalled code
// change: the runner stops the apprentice and keeps the work, and the
// workflow goes on as after a stop of a guard (the checks decide, then
// the backup model, then a person). When the runner does not end the step
// in time, and for a question, the check cancels the task, and the
// persona that started it gets the event.

// stallLimits are the settings of the stall check.
type stallLimits struct {
	// Every is the time between two looks (MAGI_STALL_EVERY, default 1m).
	Every time.Duration
	// After: a task with no status line for this time is stopped
	// (MAGI_STALL_AFTER, default 30m). The run variable stall_ms of a
	// task replaces it for that task.
	After time.Duration
	// Repeat: a task whose last Repeat status lines have the same
	// actions is stopped (MAGI_STALL_REPEAT, default 6). The run variable
	// stall_repeat replaces it.
	Repeat int
}

func (s *System) stallLimits() stallLimits {
	l := s.Cfg.Stall
	if l.Every <= 0 {
		l.Every = time.Minute
	}
	if l.After <= 0 {
		l.After = 30 * time.Minute
	}
	if l.Repeat <= 0 {
		l.Repeat = 6
	}
	return l
}

// stopGrace is the time that a runner has to end a step after the stall
// check asked for it. The runner gets the request with its next heartbeat
// (each 30 seconds). It then stops the apprentice, stores the change of
// the work directory, and uploads the transcript.
const stopGrace = 5 * time.Minute

// stallStop is one request to a runner to end a step with its work kept.
type stallStop struct {
	// key names the attempt of the step, as in stallSeen.
	key string
	why string
	at  time.Time
}

// attemptKey names one attempt of the current step of a run.
func attemptKey(run workflowapi.Run) string {
	return fmt.Sprintf("%s/%d/%d", run.Id, len(run.History), run.History[len(run.History)-1].Attempt)
}

// stopAsked gives the reason when the stall check asked the runner to end
// the step that it works on now, or "". The request is for one attempt of
// one step: a later work round of the same run does not get it.
func (s *System) stopAsked(ctx context.Context, runID, step string) string {
	s.stallMu.Lock()
	req, ok := s.stallStop[runID]
	s.stallMu.Unlock()
	if !ok {
		return ""
	}
	run, err := s.Workflow.GetRun(ctx, workflowapi.GetRunRequest{Id: runID})
	if err != nil || run.Status != "running" || run.CurrentStep != step || len(run.History) == 0 || attemptKey(run) != req.key {
		return ""
	}
	return req.why
}

// stallSteps has the step that the check looks at for each kind of task:
// the step of the apprentice. The other steps are short, or they wait for
// a person.
var stallSteps = map[string]string{CodeChange: "work", Investigation: "investigate", Study: "study"}

// A question has a limit of 15 minutes in the apprentice (the runner sets
// it). The stall check finds the apprentice that hangs, so its limit for a
// question is a little above that. A person waits for the answer.
const questionStall = 20 * time.Minute

// questionWait: a question that no runner takes for this time is stopped
// (the runner is off, or it is busy for a long time). A code change can
// wait for a runner; a person who asked a question waits for an answer.
const questionWait = 15 * time.Minute

// actions gives the part of a status line that says what the apprentice
// did, with no counters ("step 12, 30 tool calls: ").
func actions(note string) string {
	if i := strings.Index(note, " tool calls: "); i >= 0 && strings.HasPrefix(note, "step ") {
		return note[i+len(" tool calls: "):]
	}
	return note
}

// stalled says why a run is stalled at now, or "". seen is the time when
// the check first saw the step with a worker: the start time of a step is
// the time when it went to the queue, and a step can wait there.
func stalled(run workflowapi.Run, lim stallLimits, seen, now time.Time) string {
	stallStep := stallSteps[run.Definition]
	if run.Status != "running" || stallStep == "" || run.CurrentStep != stallStep || len(run.History) == 0 {
		return ""
	}
	st := run.History[len(run.History)-1]
	if st.Step != stallStep || st.Status != "claimed" {
		// The step waits for a worker: no apprentice runs.
		return ""
	}
	after, repeat := lim.After, lim.Repeat
	if (run.Definition == Investigation || run.Definition == Study) && after > questionStall {
		after = questionStall
	}
	if ms, err := strconv.ParseInt(run.Vars["stall_ms"], 10, 64); err == nil && ms > 0 {
		after = time.Duration(ms) * time.Millisecond
	}
	if n, err := strconv.Atoi(run.Vars["stall_repeat"]); err == nil && n > 1 {
		repeat = n
	}
	last := seen
	if n := len(st.Progress); n > 0 {
		if at := time.UnixMilli(int64(st.Progress[n-1].AtMs)); at.After(last) {
			last = at
		}
	}
	if quiet := now.Sub(last); quiet > after {
		return fmt.Sprintf("the apprentice wrote no status line for %s (the limit is %s)", quiet.Round(time.Second), after)
	}
	var lines []string
	for _, p := range st.Progress {
		if strings.HasPrefix(p.Note, "step ") {
			lines = append(lines, actions(p.Note))
		}
	}
	if len(lines) >= repeat {
		same := true
		for _, l := range lines[len(lines)-repeat:] {
			same = same && l == lines[len(lines)-1]
		}
		if same {
			return fmt.Sprintf("the last %d status lines of the apprentice have the same actions: %s", repeat, clip(lines[len(lines)-1], 200))
		}
	}
	return ""
}

// unanswered says why a question waits too long for a runner at now, or
// "". The steps on a runner before the answer are prepare and investigate.
func unanswered(run workflowapi.Run, now time.Time) string {
	if run.Definition != Investigation || run.Status != "running" || len(run.History) == 0 {
		return ""
	}
	st := run.History[len(run.History)-1]
	if (st.Step != "prepare" && st.Step != "investigate") || st.Status == "claimed" || st.StartedMs == 0 {
		return ""
	}
	if wait := now.Sub(time.UnixMilli(int64(st.StartedMs))); wait > questionWait {
		return fmt.Sprintf("no runner took the question for %s (runner %s)", wait.Round(time.Minute), firstNonEmpty(run.Vars["runner"], "of Magi"))
	}
	return ""
}

// checkStalls looks at each task that is stalled at now. It asks the
// runner of a code change to end the step, and it cancels the other
// tasks. It gives the ids of the tasks that it cancelled: their owner
// gets a notice, and the persona that started the task gets the event
// (events.go).
func (s *System) checkStalls(ctx context.Context, now time.Time) []string {
	ctx = s.AsService(ctx)
	var runs []workflowapi.Run
	for def := range stallSteps {
		res, err := s.Workflow.ListRuns(ctx, workflowapi.ListRunsRequest{Definition: ptr(def), Status: ptr("running"), Limit: ptr(uint64(200))})
		if err != nil {
			s.Log.Warn("stall check: list", "definition", def, "err", err)
			continue
		}
		runs = append(runs, res.Runs...)
	}
	lim := s.stallLimits()
	var stopped []string
	s.stallMu.Lock()
	defer s.stallMu.Unlock()
	if s.stallSeen == nil {
		s.stallSeen = map[string]time.Time{}
	}
	if s.stallStop == nil {
		s.stallStop = map[string]stallStop{}
	}
	working := map[string]bool{}
	for _, run := range runs {
		why := unanswered(run, now)
		if why == "" {
			if run.CurrentStep != stallSteps[run.Definition] || len(run.History) == 0 || run.History[len(run.History)-1].Status != "claimed" {
				continue
			}
			// One time for each attempt of the step.
			key := attemptKey(run)
			working[key] = true
			if _, ok := s.stallSeen[key]; !ok {
				s.stallSeen[key] = now
			}
			why = stalled(run, lim, s.stallSeen[key], now)
			if why != "" && run.Definition == CodeChange && strings.HasPrefix(deref(run.History[len(run.History)-1].Worker), "runner:") {
				// A runner can end the step and keep the work. A cancelled
				// run loses the work, and it gets no backup model.
				req, asked := s.stallStop[run.Id]
				if !asked || req.key != key {
					s.stallStop[run.Id] = stallStop{key: key, why: why, at: now}
					s.Log.Warn("task stalled; the runner must end the step", "run", run.Id, "why", why)
					continue
				}
				if now.Sub(req.at) < stopGrace {
					continue
				}
				why = fmt.Sprintf("%s. The runner did not end the step in %s", req.why, stopGrace)
			}
		}
		if why == "" {
			continue
		}
		reason := "Magi stopped the task: " + why
		got, err := s.Workflow.Cancel(ctx, workflowapi.CancelRequest{Id: run.Id, Reason: &reason})
		if err != nil {
			s.Log.Warn("stall check: cancel", "run", run.Id, "err", err)
			continue
		}
		s.Log.Warn("task stalled", "run", run.Id, "why", why)
		// A runner removes its own environments when it sees that the run
		// ended, and it stops the apprentice when the claim is lost.
		if id := got.Vars["environment"]; id != "" && got.Vars["runner"] == "" && s.Execution != nil {
			if _, err := s.Execution.Destroy(ctx, executionapi.DestroyRequest{Id: id}); err != nil {
				s.Log.Warn("destroy environment", "env", id, "err", err)
			}
		}
		if run.Definition == Investigation {
			// A question has no branch and no review: the person only
			// waits for the answer, so they must know that none comes.
			s.report(ctx, workflowapi.Assignment{Run: got.Id, Owner: got.Owner, Vars: got.Vars}, "normal", "No answer",
				"I stopped the question \""+clip(got.Vars["title"], 100)+"\": "+why+". There is no answer. Ask again if you still want to know.")
		} else if run.Definition == Study {
			s.report(ctx, workflowapi.Assignment{Run: got.Id, Owner: got.Owner, Vars: got.Vars}, "normal", "Study stopped",
				"I stopped the study: "+why+". Magi learned nothing from it.")
		} else {
			s.report(ctx, workflowapi.Assignment{Run: got.Id, Owner: got.Owner, Vars: got.Vars}, "normal", "Task stopped",
				"I stopped the task: "+why+". The branch stays for reference.")
		}
		stopped = append(stopped, run.Id)
	}
	for key := range s.stallSeen {
		if !working[key] {
			delete(s.stallSeen, key)
		}
	}
	for id, req := range s.stallStop {
		if !working[req.key] {
			delete(s.stallStop, id)
		}
	}
	return stopped
}

// failedWindow is the age of a failure that the check still tells. An
// older failure is from before a long stop of Magi: the task list shows it.
const failedWindow = 24 * time.Hour

// checkFailed tells the owner of each task that failed, and gives the ids
// of the tasks that it told. A run fails when a step gave an error on each
// of its attempts, or gave an outcome that the definition does not have.
// Then no step sent a report, and the person waits for a task that is
// dead. The key of the notice makes one notice for each run, also after a
// restart of Magi. The notice is in the stream of the task, so the persona
// reads it when the person speaks next. No event starts a turn: the person
// decides whether Magi tries again, not the persona.
func (s *System) checkFailed(ctx context.Context, now time.Time) []string {
	ctx = s.AsService(ctx)
	var told []string
	listed := map[string]bool{}
	for _, def := range taskKinds {
		res, err := s.Workflow.ListRuns(ctx, workflowapi.ListRunsRequest{Definition: ptr(def), Status: ptr("failed"), Limit: ptr(uint64(50))})
		if err != nil {
			s.Log.Warn("failed check: list", "definition", def, "err", err)
			continue
		}
		for _, run := range res.Runs {
			if now.Sub(time.UnixMilli(int64(run.UpdatedMs))) > failedWindow {
				continue
			}
			listed[run.Id] = true
			s.stallMu.Lock()
			done := s.failedTold[run.Id]
			s.stallMu.Unlock()
			if done {
				continue
			}
			title := "Task failed"
			if t := run.Vars["title"]; t != "" {
				title += ": " + clip(t, 100)
			}
			n, err := s.sendNotice(ctx, noticeReq{owner: run.Owner, persona: firstNonEmpty(run.Vars["persona"], Persona), stream: run.Vars["stream"],
				title: title, text: failedText(run), urgency: "normal", key: "run-failed:" + run.Id,
				refs: []conversationapi.Ref{{Kind: "workflow-run", Ref: run.Id, Title: optional(run.Vars["title"])}}})
			if err != nil {
				// The next look tries again.
				s.Log.Warn("failed check: notice", "run", run.Id, "err", err)
				continue
			}
			// A notice with no id is the notice of an earlier process.
			if n.Id != "" {
				s.Log.Warn("task failed", "run", run.Id, "error", deref(run.Error))
				told = append(told, run.Id)
			}
			s.stallMu.Lock()
			if s.failedTold == nil {
				s.failedTold = map[string]bool{}
			}
			s.failedTold[run.Id] = true
			s.stallMu.Unlock()
		}
	}
	s.stallMu.Lock()
	for id := range s.failedTold {
		if !listed[id] {
			delete(s.failedTold, id)
		}
	}
	s.stallMu.Unlock()
	return told
}

// failedText tells the person that a task failed, with the step and the
// error of the run.
func failedText(run workflowapi.Run) string {
	what := "task"
	switch run.Definition {
	case Investigation:
		what = "question"
	case Study:
		what = "study"
	case TaskQueue:
		what = "queue"
	}
	at := ""
	if n := len(run.History); n > 0 {
		at = " at the step " + run.History[n-1].Step
	}
	text := fmt.Sprintf("The %s %q failed%s: %s. Magi does not try it again.", what, clip(run.Vars["title"], 100), at,
		strings.TrimRight(clip(firstNonEmpty(deref(run.Error), "no error text"), 400), "."))
	if run.Definition == CodeChange && run.Vars["branch"] != "" {
		text += " The branch " + run.Vars["branch"] + " stays for reference."
	}
	return text + " Tell me to start it again if you still want it."
}

// StallCheck runs the stall check, the check of failed tasks, and the
// check of unattended tasks until ctx ends.
func (s *System) StallCheck(ctx context.Context) {
	s.checksFrom = time.Now()
	t := time.NewTicker(s.stallLimits().Every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			s.checkStalls(ctx, now)
			s.checkFailed(ctx, now)
			s.checkUnattended(ctx, now)
			s.checkModelBack(ctx)
		}
	}
}
