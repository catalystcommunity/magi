package runner

import (
	"context"
	"fmt"
	"slices"
	"strings"

	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/compose"
	sourceapi "github.com/catalystcommunity/magi/primitives/source/api"
)

// keep pushes the merged commit of a task whose release failed to the
// branch magi/<run> of the upstream, as publish does for a pull request,
// but it opens no pull request. Cleanup then removes the environment, and
// the approved change stays for retry-release (compose/retry.go). A
// failure to push does not stop the task: the person learns it, and the
// merge bundle of the task still has the commit.
func (r *Runner) keep(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (Result, error) {
	out := map[string]string{}
	result, cause := a.Vars["task.result"], a.Vars["release.cause"]
	if !slices.Contains(compose.RetryResults, result) {
		// The release step stopped with an error ("fail"), so it set no
		// result: the task result is still the one of the merge.
		result, cause = "release-failed", "the release step failed with an error (see the step release of the task)"
		out["task.result"], out["release.cause"] = result, cause
	}
	cause = firstNonEmpty(cause, result)
	commit, branch := a.Vars["merge.commit"], compose.KeptBranch(a.Run)
	if commit == "" || a.Vars["merge.bundle"] == "" {
		r.report(ctx, st, "normal", "Release failed", "Release failed: "+strings.TrimRight(cause, ". ")+". The task has no merged commit to keep.")
		return Result{Outcome: "skipped", Outputs: out}, nil
	}
	p, err := r.keepPush(ctx, a, st, branch)
	if err == nil && !p.Pushed {
		err = fmt.Errorf("%s", deref(p.Message))
	}
	if err != nil {
		out["keep.error"] = tail(err.Error(), 500)
		r.report(ctx, st, "normal", "Release failed", fmt.Sprintf("Release failed: %s. I could not keep the change on branch %s: %s. The merged commit %.12s is still in the merge bundle of the task.",
			strings.TrimRight(cause, ". "), branch, tail(err.Error(), 500), commit))
		return Result{Outcome: "done", Outputs: out}, nil
	}
	r.note(ctx, st, fmt.Sprintf("Kept the merged commit %.12s on branch %s of the upstream.", p.Commit, branch))
	out["release.kept_branch"], out["keep.error"] = branch, ""
	r.report(ctx, st, "normal", "Release failed", compose.KeptReleaseText(cause, a.Run))
	return Result{Outcome: "done", Outputs: out}, nil
}

// keepPush is the push of keep, for a runner that publishes the repository.
func (r *Runner) keepPush(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep, branch string) (sourceapi.PublishResult, error) {
	_, repo, err := r.repo(a)
	if err != nil {
		return sourceapi.PublishResult{}, err
	}
	if !repo.Publish {
		return sourceapi.PublishResult{}, fmt.Errorf("runner %s does not publish %s", r.Cfg.Name, a.Vars["repo"])
	}
	return r.pushMerged(ctx, a, st, branch)
}

// retry is the first step of retry-release on the runner of the task. It
// gets an environment with the kept commit (merge.commit): the environment
// of the task when it is still there, else a new one. The commit comes
// from the merge bundle of the task: it is the commit that keep pushed to
// magi/<run>, and the runner of the work need not be the publishing runner
// that has that branch. "release": the commit is still a fast-forward of
// the newest default branch, and the build of the merge step is good, so
// the release step runs again. "merge": the default branch moved (or the
// build failed), and the merge step rebases the commit and builds it; a
// clean rebase needs no new review.
func (r *Runner) retry(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (Result, error) {
	name, repo, err := r.repo(a)
	if err != nil {
		return Result{}, err
	}
	commit := a.Vars["merge.commit"]
	if !compose.IsCommit(commit) || a.Vars["merge.bundle"] == "" {
		return Result{}, fmt.Errorf("the task has no kept commit (merge.commit %q, merge.bundle %q)", commit, a.Vars["merge.bundle"])
	}
	sync, err := r.Source.Sync(sourceCtx(ctx), sourceapi.SyncRequest{Repo: name})
	if err != nil {
		return Result{}, fmt.Errorf("sync %s: %w", name, err)
	}
	r.note(ctx, st, "Upstream sync: "+sync.Status)
	if sync.Status == "diverged" || sync.Status == "ahead" {
		return Result{}, fmt.Errorf("the mirror of %s is %s from its upstream; fix it by hand", name, sync.Status)
	}
	env := a.Run
	if r.Boxes.Exists(env) {
		r.note(ctx, st, "The environment "+env+" of the task is still there; the retry uses it.")
	} else {
		if err := r.startEnv(ctx, st, env); err != nil {
			return Result{}, err
		}
		r.note(ctx, st, fmt.Sprintf("Environment %s is ready on runner %s.", env, r.Cfg.Name))
	}
	w := r.Boxes.Work(env)
	bundle, err := r.Source.Bundle(sourceCtx(ctx), sourceapi.BundleRequest{Repo: name, Refs: []string{repo.DefaultBranch}})
	if err != nil {
		return Result{}, err
	}
	if err := r.writeFile(ctx, env, w+"/upstream.bundle", bundle.Bundle); err != nil {
		return Result{}, err
	}
	mb, err := r.Magi.GetArtifact(ctx, magiapi.RunnerGetArtifactRequest{Step: st, Digest: a.Vars["merge.bundle"]})
	if err != nil {
		return Result{}, fmt.Errorf("get merge bundle: %w", err)
	}
	if err := r.writeFile(ctx, env, w+"/kept.bundle", mb.Body); err != nil {
		return Result{}, err
	}
	branch := firstNonEmpty(a.Vars["branch"], "task/"+a.Run)
	res, err := r.exec(ctx, env, w, retryScript(w, repo.DefaultBranch, commit, branch, r.Cfg.Author.Name, r.Cfg.Author.Email), 120000)
	if err != nil {
		return Result{}, err
	}
	if res.ExitCode != 0 {
		return Result{}, fmt.Errorf("prepare the retry with the kept commit %.12s: %s", commit, tail(string(res.Stdout)+string(res.Stderr), 2000))
	}
	got := retryFacts(string(res.Stdout))
	// The merged state again: the release step and the keep step set the
	// result of this round. base_commit is the default branch under the
	// change, so that a conflict of the merge step gives the change alone.
	out := map[string]string{"environment": env, "workdir": w + "/repo", "branch": branch, "default_branch": repo.DefaultBranch,
		"base_commit": got["base"], "head_commit": commit, "task.result": "merged", "release.cause": ""}
	switch {
	case got["fast-forward"] == "yes" && a.Vars["task.result"] != "build-failed":
		r.note(ctx, st, fmt.Sprintf("The kept commit %.12s is a fast-forward of the newest %s (%.12s). The release runs again with the build of the merge step.", commit, repo.DefaultBranch, got["upstream"]))
		r.post(ctx, st, fmt.Sprintf("I start the release of %q again from the kept commit %.12s.", a.Vars["title"], commit))
		return Result{Outcome: "release", Outputs: out}, nil
	case got["fast-forward"] == "yes":
		r.note(ctx, st, "The build of the merge step failed, so the merge step builds the kept commit again.")
	default:
		r.note(ctx, st, fmt.Sprintf("%s moved after the merge (now %.12s), so the kept commit %.12s is not a fast-forward. The merge step rebases it onto the newest %s.", repo.DefaultBranch, got["upstream"], commit, repo.DefaultBranch))
	}
	r.post(ctx, st, fmt.Sprintf("I merge %q again onto the newest %s from the kept commit %.12s, and then release it.", a.Vars["title"], repo.DefaultBranch, commit))
	return Result{Outcome: "merge", Outputs: out}, nil
}

// retryScript puts the kept commit in the repository of the work directory
// work (a new clone when there is none) and checks it out on branch. The
// upstream bundle (<work>/upstream.bundle) has the newest default branch;
// the kept bundle (<work>/kept.bundle) is the merge bundle of the task.
// The output is retryFacts: the base of the change on the newest default
// branch, that branch, and whether the commit is a fast-forward of it.
func retryScript(work, defaultBranch, commit, branch, authorName, authorEmail string) string {
	up := "refs/remotes/upstream/" + defaultBranch
	return fmt.Sprintf(`set -e
w=%[1]s
if [ ! -d "$w/repo/.git" ]; then
  git clone -q -b %[2]s "$w/upstream.bundle" "$w/repo"
  git -C "$w/repo" config user.name %[5]s
  git -C "$w/repo" config user.email %[6]s
fi
cd "$w/repo"
git fetch -q "$w/upstream.bundle" %[7]s
git fetch -q "$w/kept.bundle" '+refs/heads/*:refs/magi/kept/*'
commit=$(git rev-parse --verify %[3]s^{commit})
git checkout -q -f -B %[4]s "$commit"
echo "base $(git merge-base "$commit" %[8]s)"
echo "upstream $(git rev-parse --verify %[8]s)"
if git merge-base --is-ancestor %[8]s "$commit"; then echo "fast-forward yes"; else echo "fast-forward no"; fi`,
		shellQuote(work), shellQuote(defaultBranch), shellQuote(commit), shellQuote(branch), shellQuote(authorName), shellQuote(authorEmail),
		shellQuote("+refs/heads/"+defaultBranch+":"+up), shellQuote(up))
}

// retryFacts reads the "name value" lines of retryScript.
func retryFacts(output string) map[string]string {
	facts := map[string]string{}
	for _, l := range strings.Split(output, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), " "); ok {
			facts[k] = v
		}
	}
	return facts
}
