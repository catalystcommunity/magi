package compose

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// A release can fail for a cause outside the change: on 2026-12-13 the
// preflight of Magi could not reach the release controller, the task
// ended "release-rolled-back", the cleanup step removed the environment,
// and no branch kept the approved, merged commit. So after a failed
// release the keep step of the publishing runner pushes the merged commit
// to the branch magi/<run> of the forge (no pull request), and the
// operator call retry-release starts the release of that commit again
// when the cause is fixed.

// RetryResults are the task results after which retry-release can start
// the release of a task again.
var RetryResults = []string{"release-rolled-back", "release-failed", "release-unknown", "build-failed"}

// KeptBranch is the branch of the forge that keeps the merged commit of a
// run after a failed release. Publish pushes the branch of a pull request
// to the same name.
func KeptBranch(run string) string { return "magi/" + run }

// KeptReleaseText tells the person that the release failed, where the
// change is, and how to start the release again.
func KeptReleaseText(cause, run string) string {
	return fmt.Sprintf("Release failed: %s. The change is kept on branch %s. Run magi retry-release %s after the cause is fixed.",
		trimStop(cause), KeptBranch(run), run)
}

// trimStop removes the full stop at the end of a cause: the text adds its
// own.
func trimStop(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '.' || s[len(s)-1] == ' ' || s[len(s)-1] == '\n') {
		s = s[:len(s)-1]
	}
	return s
}

// releaseRetries is the var with the count of retry-release calls of a run.
const releaseRetries = "release.retries"

// releaseReason is the reason of the release of a run. The release step
// finds an earlier release by it when Magi restarted during the release.
// A retry needs a new reason: with the old one, the step would find the
// release that rolled back and report it again.
func releaseReason(vars map[string]string, run string) string {
	if n := vars[releaseRetries]; n != "" && n != "0" {
		return "run:" + run + "/retry-" + n
	}
	return "run:" + run
}

// retryRefusal tells why retry-release cannot start the release of run
// again, or "" when it can.
func retryRefusal(run workflowapi.Run) string {
	result := run.Vars["task.result"]
	switch {
	case run.Definition != CodeChange:
		return fmt.Sprintf("task %s is a %s, not a code change", run.Id, run.Definition)
	case run.Status != "succeeded" && run.Status != "failed":
		return fmt.Sprintf("task %s did not end (status %s, step %s); retry-release starts only a task whose release failed", run.Id, run.Status, run.CurrentStep)
	case !slices.Contains(RetryResults, result):
		return fmt.Sprintf("task %s ended %q; retry-release starts only a task whose release failed (%v)", run.Id, firstNonEmpty(result, run.Status), RetryResults)
	case run.Vars["runner"] == "":
		return fmt.Sprintf("task %s ran with no runner; only a runner keeps the merged commit of a failed release", run.Id)
	case !releasesAt("release", run.Vars["gate"]):
		return fmt.Sprintf("task %s has the gate %q: its change reached the default branch through its pull request, and its release was the step pr-release, which this call does not start again", run.Id, run.Vars["gate"])
	case run.Vars["merge.commit"] == "" || run.Vars["merge.bundle"] == "":
		return fmt.Sprintf("task %s has no merged commit to release (the release failed before the merge step finished)", run.Id)
	}
	return ""
}

// RetryRelease is the operator call retry-release.
func (m *Service) RetryRelease(ctx context.Context, req magiapi.RetryReleaseRequest) (magiapi.Task, error) {
	if err := m.S.isOperator(ctx); err != nil {
		return magiapi.Task{}, err
	}
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.Task{}, err
	}
	sctx := m.S.AsService(ctx)
	run, err := m.S.Workflow.GetRun(sctx, workflowapi.GetRunRequest{Id: req.Task})
	if err != nil {
		return magiapi.Task{}, err
	}
	if why := retryRefusal(run); why != "" {
		return magiapi.Task{}, rpc.Conflict("%s", why)
	}
	if err := m.S.readOnlyRefusal(run.Vars["repo"], "a release"); err != nil {
		return magiapi.Task{}, err
	}
	n, _ := strconv.Atoi(run.Vars[releaseRetries])
	// The run gives back the turn of its repository when it ends, but its
	// var stays. retry-turn takes the turn again: with the old var, the
	// run would hold the repository next to the run that holds it now.
	vars := map[string]string{releaseRetries: strconv.Itoa(n + 1), turnHeld: "", "merge.after": "", "merge.waits": "", "merge.noticed": ""}
	why := fmt.Sprintf("retry-release for %s (retry %d) after %s", caller.Subject, n+1, run.Vars["task.result"])
	// The workflow service refuses a run that did not end, so of two calls
	// at the same time only one starts the release.
	run, err = m.S.Workflow.Reopen(sctx, workflowapi.ReopenRequest{Id: run.Id, Step: "retry-turn", Vars: vars, Reason: &why})
	if err != nil {
		return magiapi.Task{}, err
	}
	m.S.Log.Info("release retried", "run", run.Id, "by", caller.Subject, "retry", n+1)
	m.S.post(sctx, workflowapi.Assignment{Run: run.Id, Owner: run.Owner, Vars: run.Vars},
		fmt.Sprintf("%s started the release of %q again from the kept commit %.12s.", caller.Subject, run.Vars["title"], run.Vars["merge.commit"]))
	return task(run), nil
}
