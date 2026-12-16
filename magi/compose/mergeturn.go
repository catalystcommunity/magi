package compose

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"

	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// A change with the gate "task" merges onto the newest default branch,
// builds, and releases before it goes to the default branch. Two such
// changes of one repository at the same time build from the same
// default branch: each build lacks the change of the other. The release
// that comes second replaces the first one and takes its change out of
// the running Magi, or it is kept (releasedAfter) and its own change is
// not released. So such a change merges only when no other one of its
// repository holds the repository: then its merge has the change before
// it.
//
// A run holds the repository from its turn until its change is on the
// default branch (rollout and pr-release clear the var turn.held), until
// its merge has a conflict (MergeConflict clears it), or until the run
// ends. The workflow service gives the turn: it takes the
// result "go" only when no other active run has turn.held for the
// repository, and it checks one such result at a time (exclusive), also
// when two processes of Magi run at once in a rollout. The task that
// waits says which task holds the repository, and the person can stop
// either.
//
// A run that goes to pr-wait (it waits for a person or the CI of the
// forge) keeps the hold only when its release step released its change
// into the running system (release.status "succeeded"): then its change
// runs in Magi, and a merge without it would take it out. A run whose
// release step released nothing ends the hold there (prWaitTurn): nothing
// of its change runs, so a merge of a different change takes nothing out.
// Its hold would only stop the other changes of the repository, also a
// change that removes the cause of the wait. On 2026-12-16 run A of
// linkchain waited in pr-wait for a forge CI that failed on a flaky test
// of the default branch. Run B of linkchain fixed that test and waited in
// merge-wait for the turn of A, and a person had to cancel A.

// turnHeld is the var of a run that holds its repository.
const turnHeld = "turn.held"

// afterMain are the steps of Magi after the change is on the default
// branch: they end the hold.
var afterMain = []string{"pr-release", "rollout"}

// mergeTurnNotice is the count of looks after which the person learns
// that a task waits for the turn (one look each minute).
const mergeTurnNotice = 30

// mergeTurn gives the run the turn of its repository ("go"), or it tells
// the run to wait for the run that holds the repository ("wait").
func (s *System) mergeTurn(ctx context.Context, a workflowapi.Assignment, note func(string)) (Result, error) {
	// merge-turn: a change that releases before the default branch (the
	// gate "task") takes the turn for its merge. rebuild-turn: a change
	// that releases after it (the gates "ci" and "review") takes the turn
	// for its build of the newest default branch. retry-turn: a retry of a
	// failed release (retry.go) takes the turn like merge-turn.
	releases := "release"
	if a.Step == "rebuild-turn" {
		releases = "pr-release"
	}
	if !releasesAt(releases, a.Vars["gate"]) {
		if a.Step == "rebuild-turn" {
			return Result{Outcome: "skip"}, nil
		}
		return Result{Outcome: "go"}, nil
	}
	repo := firstNonEmpty(a.Vars["repo"], s.Cfg.Repo)
	holder, err := s.mergeHolder(ctx, a.Run, repo)
	if err != nil {
		return Result{}, err
	}
	wait := func(holder workflowapi.Run) *Result {
		waits, _ := strconv.Atoi(a.Vars["merge.waits"])
		waits++
		if holder.Id != "" && a.Vars["merge.after"] != holder.Id {
			note(fmt.Sprintf("The task %s of this repository is between its merge and the default branch (step %s). This change merges after it, so that its build has that change.", holder.Id, holder.CurrentStep))
		}
		out := map[string]string{"merge.after": holder.Id, "merge.waits": fmt.Sprint(waits)}
		// At the 30th look or later, one time: a look that ended with the
		// other result (Else) sends no notice.
		if waits >= mergeTurnNotice && a.Vars["merge.noticed"] == "" {
			out["merge.noticed"] = "1"
			s.report(ctx, a, "low", "Task waits for another task",
				fmt.Sprintf("The task %q waits for the task %s of the same repository: that change must reach the default branch first. Decide that task, or stop one of the two.",
					clip(a.Vars["title"], 100), firstNonEmpty(holder.Id, a.Vars["merge.after"])))
		}
		return &Result{Outcome: "wait", Outputs: out}
	}
	if holder.Id != "" {
		return *wait(holder), nil
	}
	// The look found no holder, but a different process of Magi can give
	// the turn now: the workflow service decides.
	waits, _ := strconv.Atoi(a.Vars["merge.waits"])
	return Result{Outcome: "go", Outputs: map[string]string{turnHeld: repo, "merge.after": "", "merge.waits": "", "merge.noticed": ""},
		Exclusive: turnHeld + "=" + repo,
		Else:      &Result{Outcome: "wait", Outputs: map[string]string{"merge.after": a.Vars["merge.after"], "merge.waits": fmt.Sprint(waits + 1)}}}, nil
}

// mergeHolder gives a different active run that holds the repository, or
// a Run with no id.
func (s *System) mergeHolder(ctx context.Context, self, repo string) (workflowapi.Run, error) {
	res, err := s.Workflow.ListRuns(ctx, workflowapi.ListRunsRequest{Definition: ptr(CodeChange), Active: ptr(true),
		Var: ptr(turnHeld + "=" + repo), Limit: ptr(uint64(2))})
	if err != nil {
		return workflowapi.Run{}, fmt.Errorf("list runs: %w", err)
	}
	for _, r := range res.Runs {
		if r.Id != self {
			return r, nil
		}
	}
	return workflowapi.Run{}, nil
}

// clearsTurn ends the hold of a run on its repository in a step after
// the default branch.
func clearsTurn(h Handler) Handler {
	return func(ctx context.Context, a workflowapi.Assignment, note func(string)) (Result, error) {
		res, err := h(ctx, a, note)
		if err == nil && a.Vars[turnHeld] != "" && slices.Contains(afterMain, a.Step) {
			if res.Outputs == nil {
				res.Outputs = map[string]string{}
			}
			res.Outputs[turnHeld] = ""
		}
		return res, err
	}
}

// prWaitTurn gives the outputs of a step of a runner that ends with the
// outcome, with turn.held "" when the step goes to pr-wait and the release
// step of the run released nothing. The release step gives release.status
// "succeeded" only after a release of the change rolled out (waitRelease).
// It skips with no release: for a repository that the runner does not
// build (no build.binary), with no release configuration, and when a newer
// release of Magi stays (release.kept). The steps that go to pr-wait
// (publish, pr-merge, pr-check) are steps of a runner.
func (s *System) prWaitTurn(ctx context.Context, run, step, outcome string, outputs map[string]string) (map[string]string, error) {
	if !slices.ContainsFunc(codeChangeDefinition(true).Steps, func(st workflowapi.Step) bool {
		return st.Id == step && st.Kind == "task" && st.Next[outcome] == "pr-wait"
	}) {
		return outputs, nil
	}
	r, err := s.Workflow.GetRun(ctx, workflowapi.GetRunRequest{Id: run})
	if err != nil {
		return nil, fmt.Errorf("get run %s: %w", run, err)
	}
	if r.Definition != CodeChange || r.Vars[turnHeld] == "" || r.Vars["release.status"] == "succeeded" {
		return outputs, nil
	}
	out := maps.Clone(outputs)
	if out == nil {
		out = map[string]string{}
	}
	out[turnHeld] = ""
	return out, nil
}
