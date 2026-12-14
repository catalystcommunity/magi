package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/compose"
)

// keepRun runs the keep step of run_1 with vars.
func keepRun(t *testing.T, r *Runner, vars map[string]string) Result {
	t.Helper()
	res, err := r.keep(context.Background(), magiapi.RunnerAssignment{Run: "run_1", Step: "keep", Vars: vars}, magiapi.RunnerStep{Run: "run_1", Step: "keep"})
	if err != nil {
		t.Fatalf("keep: %v", err)
	}
	return res
}

// After a failed release, the keep step pushes the merged commit to the
// branch magi/<run> of the forge, opens no pull request, and tells the
// person how to release it again. The default branch does not change.
func TestKeepPushesTheMergedCommit(t *testing.T) {
	old := gh
	t.Cleanup(func() { gh = old })
	gh = func(_ context.Context, args ...string) ([]byte, error) {
		t.Errorf("keep called gh %v", args)
		return nil, fmt.Errorf("no gh")
	}
	for _, prs := range []bool{false, true} {
		r, fake := reportRunner(t, map[string]Repo{"r": {Upstream: "git@github.com:o/r.git", DefaultBranch: "main", Publish: true, PullRequests: prs}})
		vars, up := publishUpstream(t, r, fake)
		vars["gate"], vars["task.result"] = "task", "release-rolled-back"
		vars["release.cause"] = "release rel_1 is rolled-back: preflight: the release controller does not answer"
		mainBefore := git(t, up, "rev-parse", "refs/heads/main")

		res := keepRun(t, r, vars)
		if res.Outcome != "done" || res.Outputs["release.kept_branch"] != "magi/run_1" || res.Outputs["task.result"] != "" {
			t.Fatalf("pull requests %v: keep = %+v", prs, res)
		}
		if got := git(t, up, "rev-parse", "refs/heads/magi/run_1"); got != vars["merge.commit"] {
			t.Fatalf("pull requests %v: magi/run_1 is %s, want the merged commit %s", prs, got, vars["merge.commit"])
		}
		if got := git(t, up, "rev-parse", "refs/heads/main"); got != mainBefore {
			t.Fatalf("pull requests %v: keep moved main to %s", prs, got)
		}
		want := "Release failed: release rel_1 is rolled-back: preflight: the release controller does not answer. The change is kept on branch magi/run_1. Run magi retry-release run_1 after the cause is fixed."
		if !hasNote(fake.posts, want) {
			t.Fatalf("pull requests %v: posts %q", prs, fake.posts)
		}
		// A second keep (a retry that failed again) replaces the branch.
		if res := keepRun(t, r, vars); res.Outputs["release.kept_branch"] != "magi/run_1" {
			t.Fatalf("pull requests %v: second keep = %+v", prs, res)
		}
	}
}

// A release step that stopped with an error set no result: keep makes the
// task a failed release, so retry-release can start it again.
func TestKeepAfterAReleaseError(t *testing.T) {
	r, fake := reportRunner(t, map[string]Repo{"r": {Upstream: "git@github.com:o/r.git", DefaultBranch: "main", Publish: true}})
	vars := publishRepo(t, r, fake)
	vars["task.result"] = "merged"
	res := keepRun(t, r, vars)
	if res.Outputs["task.result"] != "release-failed" || res.Outputs["release.kept_branch"] != "magi/run_1" || !strings.Contains(res.Outputs["release.cause"], "release step failed") {
		t.Fatalf("keep = %+v", res)
	}
	if !hasNote(fake.posts, "Release failed: the release step failed with an error (see the step release of the task). The change is kept on branch magi/run_1.") {
		t.Fatalf("posts %q", fake.posts)
	}
}

// A runner that cannot push tells the person, and the task goes on to
// cleanup: the merge bundle still has the commit.
func TestKeepThatCannotPush(t *testing.T) {
	r, fake := reportRunner(t, map[string]Repo{"r": {Upstream: "git@github.com:o/r.git", DefaultBranch: "main"}})
	vars := publishRepo(t, r, fake)
	vars["task.result"], vars["release.cause"] = "build-failed", "the release build failed."
	res := keepRun(t, r, vars)
	if res.Outcome != "done" || res.Outputs["release.kept_branch"] != "" || !strings.Contains(res.Outputs["keep.error"], "does not publish") {
		t.Fatalf("keep = %+v", res)
	}
	if !hasNote(fake.posts, "Release failed: the release build failed. I could not keep the change on branch magi/run_1: runner  does not publish r.") {
		t.Fatalf("posts %q", fake.posts)
	}
}

// retryRepo makes an upstream with one commit on main, and a work
// directory of a retry with the upstream bundle and the merge bundle of a
// change on top of it. It gives the work directory, the upstream, the
// commit of main, and the merged commit.
func retryRepo(t *testing.T) (w, up, base, merged string) {
	t.Helper()
	up = t.TempDir()
	git(t, up, "init", "-q", "--bare", "--initial-branch=main", up)
	src := t.TempDir()
	git(t, src, "clone", "-q", up, src)
	os.WriteFile(filepath.Join(src, "a.txt"), []byte("a\n"), 0o644)
	git(t, src, "add", "-A")
	git(t, src, "commit", "-q", "-m", "start")
	git(t, src, "push", "-q", "origin", "HEAD:main")
	base = git(t, src, "rev-parse", "HEAD")
	git(t, src, "checkout", "-q", "-b", candidate("run_1"))
	os.WriteFile(filepath.Join(src, "b.txt"), []byte("b\n"), 0o644)
	git(t, src, "add", "-A")
	git(t, src, "commit", "-q", "-m", "change")
	merged = git(t, src, "rev-parse", "HEAD")
	w = t.TempDir()
	git(t, src, "bundle", "create", "-q", filepath.Join(w, "kept.bundle"), "origin/main.."+candidate("run_1"))
	git(t, up, "bundle", "create", "-q", filepath.Join(w, "upstream.bundle"), "main")
	return w, up, base, merged
}

// runRetryScript runs retryScript in w with plain bash, as the sandbox
// does, and gives its facts.
func runRetryScript(t *testing.T, w, merged string) map[string]string {
	t.Helper()
	cmd := exec.Command("bash", "-c", retryScript(w, "main", merged, "task/run_1", "Magi's runner", "magi@example.local"))
	cmd.Dir = w
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("retry script: %v\n%s", err, out)
	}
	return retryFacts(string(out))
}

// The retry script puts the kept commit in a new clone. While main does
// not move, the commit is a fast-forward. After main moved, the same work
// directory says so, and the base of the change is the old main: a merge
// conflict then shows only the change.
func TestRetryScriptFindsTheFastForward(t *testing.T) {
	w, up, base, merged := retryRepo(t)
	got := runRetryScript(t, w, merged)
	if got["fast-forward"] != "yes" || got["base"] != base || got["upstream"] != base {
		t.Fatalf("facts = %v", got)
	}
	repo := filepath.Join(w, "repo")
	if head := git(t, repo, "rev-parse", "HEAD"); head != merged {
		t.Fatalf("HEAD = %s, want the kept commit %s", head, merged)
	}
	if b := git(t, repo, "rev-parse", "--abbrev-ref", "HEAD"); b != "task/run_1" {
		t.Fatalf("branch %s", b)
	}
	if name := git(t, repo, "config", "user.name"); name != "Magi's runner" {
		t.Fatalf("user.name %q", name)
	}

	// Another task changes main.
	other := t.TempDir()
	git(t, other, "clone", "-q", up, other)
	os.WriteFile(filepath.Join(other, "c.txt"), []byte("c\n"), 0o644)
	git(t, other, "add", "-A")
	git(t, other, "commit", "-q", "-m", "other")
	git(t, other, "push", "-q", "origin", "HEAD:main")
	moved := git(t, other, "rev-parse", "HEAD")
	git(t, up, "bundle", "create", "-q", filepath.Join(w, "upstream.bundle"), "main")
	// A file that the earlier round left does not stop the checkout.
	os.WriteFile(filepath.Join(repo, "b.txt"), []byte("left\n"), 0o644)
	got = runRetryScript(t, w, merged)
	if got["fast-forward"] != "no" || got["base"] != base || got["upstream"] != moved {
		t.Fatalf("facts after main moved = %v", got)
	}
	if head := git(t, repo, "rev-parse", "HEAD"); head != merged {
		t.Fatalf("HEAD = %s, want the kept commit %s", head, merged)
	}
}

// A failed release keeps the merged commit on the forge, cleanup removes
// the environment, and retry-release starts from that commit on the
// runner: in a new environment, the release step runs again while main
// does not move. After main moved, the task goes to the merge step, which
// rebases the commit with no new review.
func TestRetryOnTheRunner(t *testing.T) {
	needView(t)
	up, _, _ := evalUpstream(t)
	r, out, fake, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say goodbye"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	vars := map[string]string{"repo": "r", "title": "Say goodbye", "instructions": "Add a farewell.", "check_command": "true", "gate": "task"}
	for k, v := range out {
		vars[k] = v
	}
	step := func(name string, f func(context.Context, magiapi.RunnerAssignment, magiapi.RunnerStep) (Result, error)) Result {
		t.Helper()
		res, err := f(ctx, magiapi.RunnerAssignment{Run: "run_1", Step: name, Claim: "c", Attempt: 1, Owner: "user:x@example.local", Vars: vars},
			magiapi.RunnerStep{Run: "run_1", Step: name, Claim: "c"})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for k, v := range res.Outputs {
			vars[k] = v
		}
		return res
	}
	if err := r.writeFile(ctx, "run_1", out["workdir"]+"/farewell.txt", []byte("bye\n")); err != nil {
		t.Fatal(err)
	}
	if res := step("check", r.check); res.Outcome != "pass" {
		t.Fatalf("check = %+v", res)
	}
	if res := step("merge", r.merge); res.Outcome != "done" {
		t.Fatalf("merge = %+v", res)
	}
	merged := vars["merge.commit"]
	// The release rolled back (Magi's release step), so keep runs.
	vars["task.result"], vars["release.cause"] = "release-rolled-back", "release rel_1 is rolled-back"
	if res := step("keep", r.keep); res.Outputs["release.kept_branch"] != "magi/run_1" {
		t.Fatalf("keep = %+v", res)
	}
	if got := git(t, up, "rev-parse", "refs/heads/"+compose.KeptBranch("run_1")); got != merged {
		t.Fatalf("magi/run_1 = %s, want %s", got, merged)
	}
	step("cleanup", r.cleanup)
	if r.Boxes.Exists("run_1") {
		t.Fatal("cleanup left the environment")
	}

	// retry-release: main did not move, so the release runs again.
	if res := step("retry", r.retry); res.Outcome != "release" || vars["head_commit"] != merged || vars["task.result"] != "merged" {
		t.Fatalf("retry = %+v", res)
	}
	if !r.Boxes.Exists("run_1") || !hasNote(fake.notes, "is a fast-forward of the newest main") {
		t.Fatalf("no new environment, or notes %q", fake.notes)
	}
	head, err := r.exec(ctx, "run_1", vars["workdir"], "git rev-parse HEAD", 60000)
	if err != nil || strings.TrimSpace(string(head.Stdout)) != merged {
		t.Fatalf("HEAD of the new environment = %q, %v", head.Stdout, err)
	}

	// The release fails again, and another task changes main.
	vars["task.result"] = "release-rolled-back"
	other := t.TempDir()
	git(t, other, "clone", "-q", up, other)
	os.WriteFile(filepath.Join(other, "other.txt"), []byte("other\n"), 0o644)
	git(t, other, "add", "-A")
	git(t, other, "commit", "-q", "-m", "Another change")
	git(t, other, "push", "-q", "origin", "HEAD:main")
	moved := git(t, other, "rev-parse", "HEAD")
	// The environment is still there: the retry uses it.
	if res := step("retry", r.retry); res.Outcome != "merge" {
		t.Fatalf("retry after main moved = %+v", res)
	}
	if !hasNote(fake.notes, "the retry uses it") || !hasNote(fake.notes, "is not a fast-forward") {
		t.Fatalf("notes %q", fake.notes)
	}
	// The merge step rebases the kept commit onto the newest main.
	if res := step("merge", r.merge); res.Outcome != "done" {
		t.Fatalf("merge after the retry = %+v", res)
	}
	parent, err := r.exec(ctx, "run_1", vars["workdir"], "git rev-parse "+shellQuote(vars["merge.commit"]+"^"), 60000)
	if err != nil || strings.TrimSpace(string(parent.Stdout)) != moved || vars["merge.commit"] == merged {
		t.Fatalf("the rebased commit %s has parent %q, want %s (%v)", vars["merge.commit"], parent.Stdout, moved, err)
	}
	if vars["task.result"] != "merged" {
		t.Fatalf("task.result = %q", vars["task.result"])
	}
}
