package runner

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/compose"
)

// The fake apprentice gives the instructions that it got as its summary.
const echoInstructions = `{"status": "finished", "outcome": "done", "summary": open(sys.argv[sys.argv.index("--instructions") + 1][1:]).read(), "steps": 1, "tool_calls": 1}`

// The work round after a merge conflict gets the facts of the conflict
// (the brief of the merge step), and the person learns that it rebases the
// change. A round with no conflict, and a question, get no brief.
func TestWorkStepGetsTheConflictBrief(t *testing.T) {
	brief := "THE MERGE MET A CONFLICT (conflict round 2 of 3).\nFiles with a conflict:\n- a.go\n"
	vars := map[string]string{"conflict.brief": brief, "conflict.rounds": "2", "default_branch": "main"}
	res, fake, _, _ := apprenticeStep(t, "work", echoInstructions, vars, Config{})
	if res.Outcome != "done" || !strings.Contains(res.Outputs["apprentice.summary"], "do it\n\n"+brief) {
		t.Fatalf("the instructions of the round = %q (%s)", res.Outputs["apprentice.summary"], res.Outcome)
	}
	if !hasNote(fake.posts, "The apprentice started. It rebases the change onto the newest main after a merge conflict (conflict round 2 of 3).") {
		t.Fatalf("posts = %q", fake.posts)
	}
	res, fake, _, _ = apprenticeStep(t, "work", echoInstructions, nil, Config{})
	if strings.Contains(res.Outputs["apprentice.summary"], "MERGE MET A CONFLICT") || hasNote(fake.posts, "rebases") {
		t.Fatalf("a round with no conflict: %q, posts %q", res.Outputs["apprentice.summary"], fake.posts)
	}
	res, _, _, _ = apprenticeStep(t, "investigate", echoInstructions, map[string]string{"conflict.brief": brief}, Config{})
	if strings.Contains(res.Outputs["apprentice.summary"], "MERGE MET A CONFLICT") {
		t.Fatalf("a question got the brief: %q", res.Outputs["apprentice.summary"])
	}
}

// An outside worker gets the brief after the task.
func TestWorkerTaskHasTheConflictBrief(t *testing.T) {
	brief := "THE MERGE MET A CONFLICT (conflict round 1 of 3).\n"
	got := workerTask(magiapi.RunnerAssignment{Vars: map[string]string{"title": "Raise the limit", "conflict.brief": brief}}, "")
	if !strings.Contains(got, "TASK:\n\nRaise the limit\n\n"+brief) {
		t.Fatalf("the task of the worker = %q", got)
	}
	if got := workerTask(magiapi.RunnerAssignment{Vars: map[string]string{"title": "Raise the limit"}}, ""); strings.Contains(got, "MERGE MET A CONFLICT") {
		t.Fatalf("a round with no conflict: %q", got)
	}
}

// The merge step of the runner meets a conflict with a commit that came to
// the default branch after the check. The work directory gets the newest
// default branch with the change applied as far as it applies, and the
// check after the work round shows the range diff in the review request.
// The rebased change then merges.
func TestMergeConflictOnTheRunner(t *testing.T) {
	needView(t)
	up, _, _ := evalUpstream(t)
	r, out, fake, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say hello"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	vars := map[string]string{"repo": "r", "title": "Say hello", "instructions": "Greet them.", "check_command": "true"}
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
	greeting := out["workdir"] + "/greeting.txt"
	if err := r.writeFile(ctx, "run_1", greeting, []byte("hello there\n")); err != nil {
		t.Fatal(err)
	}
	if res := step("check", r.check); res.Outcome != "pass" {
		t.Fatalf("check = %+v", res)
	}
	approved := vars["head_commit"]

	// A different task changed the same line first.
	other := t.TempDir()
	git(t, other, "clone", "-q", up, other)
	os.WriteFile(filepath.Join(other, "greeting.txt"), []byte("hello world\n"), 0o644)
	git(t, other, "commit", "-q", "-am", "Greet the world")
	git(t, other, "push", "-q", "origin", "HEAD:main")
	newBase := git(t, other, "rev-parse", "HEAD")

	res := step("merge", r.merge)
	if res.Outcome != "conflict" || vars["base_commit"] != newBase || vars["conflict.files"] != "greeting.txt" || vars["conflict.approved_head"] != approved {
		t.Fatalf("merge = %+v", res)
	}
	if !strings.Contains(vars["conflict.brief"], "Greet the world") || !hasNote(fake.posts, "there is a conflict in greeting.txt") {
		t.Fatalf("brief %q, posts %q", vars["conflict.brief"], fake.posts)
	}
	b, err := r.readFile(ctx, "run_1", greeting, 1<<20)
	if err != nil || !strings.Contains(string(b), "<<<<<<<") {
		t.Fatalf("greeting.txt = %q, %v", b, err)
	}

	// The work round resolves the conflict.
	if err := r.writeFile(ctx, "run_1", greeting, []byte("hello there, world\n")); err != nil {
		t.Fatal(err)
	}
	if res := step("check", r.check); res.Outcome != "pass" || vars["conflict.brief"] != "" {
		t.Fatalf("check after the rebase = %+v", res)
	}
	rd := string(fake.artifacts[vars["rebase.range_diff"]])
	if !strings.Contains(rd, "-hello world") || !hasNote(fake.posts, "This is a rebase after a merge conflict (conflict round 1 of 3)") {
		t.Fatalf("range diff %q, posts %q", rd, fake.posts)
	}
	if res := step("merge", r.merge); res.Outcome != "done" || vars["conflict.approved_head"] != "" {
		t.Fatalf("merge of the rebased change = %+v", res)
	}
}

// laterRound is a task after its first work round and its check: the
// change of the task (greeting.txt "hello there") is a commit on the task
// branch. The fake apprentice gives its instructions as its summary, and
// the fake checker approves and keeps its prompt (seen + ".task").
type laterRound struct {
	r     *Runner
	vars  map[string]string
	fake  *fakeMagi
	seen  string
	other string // a clone of the upstream for the commits of other tasks
}

// An eval run (eval) starts at the older commit of the upstream.
func startLaterRound(t *testing.T, eval bool) *laterRound {
	t.Helper()
	needView(t)
	up, base, _ := evalUpstream(t)
	pv := map[string]string{"repo": "r", "title": "Say hello"}
	if eval {
		pv["base"] = base[:7]
	}
	r, out, fake, err := prepareVars(t, up, pv)
	if err != nil {
		t.Fatal(err)
	}
	lr := &laterRound{r: r, fake: fake, other: t.TempDir(),
		vars: map[string]string{"repo": "r", "title": "Say hello", "instructions": "Greet them.", "check_command": "true"}}
	maps.Copy(lr.vars, pv)
	maps.Copy(lr.vars, out)
	git(t, lr.other, "clone", "-q", up, lr.other)
	r.Cfg.Apprentice.Python, r.Cfg.Apprentice.Path = fakeApprentice(t, echoInstructions)
	r.Cfg.Checker.Command, lr.seen = fakeChecker(t, `{"verdict": "approve", "findings": []}`)
	r.Cfg.Checker.Writable = []string{filepath.Dir(lr.seen)}
	lr.write(t, "greeting.txt", "hello there\n")
	// The first round starts on the newest default branch already.
	if res := lr.step(t, "work", r.work); res.Outcome != "done" || hasNote(fake.notes, "moved after the earlier round") {
		t.Fatalf("the first round = %+v, notes %q", res, fake.notes)
	} else if _, ok := res.Outputs["base_commit"]; ok {
		t.Fatalf("the first round set the base: %+v", res.Outputs)
	}
	if res := lr.step(t, "check", r.check); res.Outcome != "pass" {
		t.Fatalf("check = %+v", res)
	}
	return lr
}

func (lr *laterRound) step(t *testing.T, name string, h handler) Result {
	t.Helper()
	res, err := h(context.Background(), magiapi.RunnerAssignment{Run: "run_1", Step: name, Claim: "c", Attempt: 1, Owner: "user:x@example.local", Vars: lr.vars},
		magiapi.RunnerStep{Run: "run_1", Step: name, Claim: "c"})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	maps.Copy(lr.vars, res.Outputs)
	return res
}

func (lr *laterRound) write(t *testing.T, path, body string) {
	t.Helper()
	if err := lr.r.writeFile(context.Background(), "run_1", lr.vars["workdir"]+"/"+path, []byte(body)); err != nil {
		t.Fatal(err)
	}
}

// sh runs script in the work directory of the task.
func (lr *laterRound) sh(t *testing.T, script string) string {
	t.Helper()
	res, err := lr.r.exec(context.Background(), "run_1", lr.vars["workdir"], script, 60000)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("%s: %+v, %v", script, res, err)
	}
	return strings.TrimSpace(string(res.Stdout))
}

// land puts a commit of an other task on the default branch, and gives its
// hash.
func (lr *laterRound) land(t *testing.T, path, body, subject string) string {
	t.Helper()
	git(t, lr.other, "pull", "-q", "--ff-only", "origin", "main")
	os.WriteFile(filepath.Join(lr.other, path), []byte(body), 0o644)
	git(t, lr.other, "add", "-A")
	git(t, lr.other, "commit", "-q", "-m", subject)
	git(t, lr.other, "push", "-q", "origin", "HEAD:main")
	return git(t, lr.other, "rev-parse", "HEAD")
}

// A revise round starts on the newest default branch: the commit that
// landed after the first round is in the tree, the commit of the task is on
// top of it, and the uncommitted work stays uncommitted. The checker learns
// the base of the tree and the commits of main that the tree does not have.
// The review diff has only the change of the task.
func TestLaterRoundStartsOnTheNewestDefaultBranch(t *testing.T) {
	lr := startLaterRound(t, false)
	newMain := lr.land(t, "other.txt", "other\n", "Other task")
	lr.write(t, "draft.txt", "draft\n")
	lr.vars["review.comment"] = "Say it louder."
	res := lr.step(t, "work", lr.r.work)
	if res.Outcome != "done" || res.Outputs["base_commit"] != newMain {
		t.Fatalf("the revise round = %+v, want the base %s", res, newMain)
	}
	if !hasNote(lr.fake.notes, "main moved after the earlier round. The commits of the task are now on the newest main ("+newMain[:12]+").") {
		t.Fatalf("notes = %q", lr.fake.notes)
	}
	if got := lr.sh(t, "git merge-base --is-ancestor "+newMain+" HEAD && cat other.txt greeting.txt && git log -1 --format=%s && git status --porcelain"); got != "other\nhello there\nSay hello\n?? draft.txt" {
		t.Fatalf("the tree of the revise round: %q", got)
	}
	if strings.Contains(res.Outputs["apprentice.summary"], "MOVED") {
		t.Fatalf("a round that rebased got the note of a conflict: %q", res.Outputs["apprentice.summary"])
	}

	later := lr.land(t, "later.txt", "later\n", "Add the later file")
	if res := lr.step(t, "check", lr.r.check); res.Outcome != "pass" || lr.vars["base_commit"] != newMain {
		t.Fatalf("check = %+v, base %s", res, lr.vars["base_commit"])
	}
	prompt, err := os.ReadFile(lr.seen + ".task")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"The tree of the change starts at commit " + newMain[:12] + " of main.",
		"the tree does not have them (short hash and subject):\n" + lr.sh(t, "git log -1 --format='%h %s' "+later) + "\nDo not report that code is missing"} {
		if !strings.Contains(string(prompt), want) {
			t.Fatalf("the checker prompt has no %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(string(prompt), "Other task") {
		t.Fatalf("the checker prompt lists a commit that the tree has:\n%s", prompt)
	}
	patch := string(lr.fake.artifacts[lr.vars["patch"]])
	if !strings.Contains(patch, "+hello there") || !strings.Contains(patch, "+++ b/draft.txt") || strings.Contains(patch, "other.txt") || strings.Contains(patch, "later.txt") {
		t.Fatalf("the review diff = %q", patch)
	}
}

// A rebase that meets a conflict is aborted: the tree, its commits, and its
// uncommitted work stay as they were, and the worker learns that main moved
// and which files conflict. The note is for this round only.
func TestLaterRoundKeepsTheTreeWhenTheRebaseConflicts(t *testing.T) {
	lr := startLaterRound(t, false)
	base, head := lr.vars["base_commit"], lr.vars["head_commit"]
	newMain := lr.land(t, "greeting.txt", "hello world\n", "Greet the world")
	lr.write(t, "draft.txt", "draft\n")
	lr.vars["check_output"] = "FAIL: TestGreeting"
	res := lr.step(t, "work", lr.r.work)
	if _, ok := res.Outputs["base_commit"]; ok || res.Outcome != "done" || lr.vars["base_commit"] != base {
		t.Fatalf("the round = %+v, base %s", res, lr.vars["base_commit"])
	}
	if _, ok := res.Outputs[mainMoved]; ok {
		t.Fatalf("the note is an output: %+v", res.Outputs)
	}
	for _, want := range []string{"main MOVED. Commits landed on main after the base of this task (" + base[:12] + "). The newest main is commit " + newMain[:12] + ".",
		"Files with a conflict:\n- greeting.txt\n"} {
		if !strings.Contains(res.Outputs["apprentice.summary"], want) {
			t.Fatalf("the instructions have no %q:\n%s", want, res.Outputs["apprentice.summary"])
		}
	}
	if !hasNote(lr.fake.notes, "main moved after the earlier round, and the rebase of the task onto it ("+newMain[:12]+") met a conflict in greeting.txt. The round works on the old tree.") {
		t.Fatalf("notes = %q", lr.fake.notes)
	}
	got := lr.sh(t, `git rev-parse HEAD; cat greeting.txt; git status --porcelain; ls -d "$(git rev-parse --git-path rebase-merge)" 2>/dev/null || echo no rebase`)
	if want := head + "\nhello there\n?? draft.txt\nno rebase"; got != want {
		t.Fatalf("the tree after the conflict: %q, want %q", got, want)
	}
	if !hasNote(lr.fake.notes, "The worker did not rebase the task onto the newest main ("+newMain[:12]+"). The change stays on the old base.") {
		t.Fatalf("notes = %q", lr.fake.notes)
	}
}

// workerRuns makes the fake apprentice of the later rounds run script in
// the work directory of the task, as a worker that follows the note that
// main moved.
func (lr *laterRound) workerRuns(t *testing.T, script string) {
	t.Helper()
	dir := lr.r.Boxes.WorkDir("run_1") + "/repo"
	lr.r.Cfg.Apprentice.Python, lr.r.Cfg.Apprentice.Path = fakeApprentice(t, fmt.Sprintf(
		`(__import__("subprocess").run(["sh", "-ec", %q], cwd=%q, check=True, stdout=__import__("subprocess").DEVNULL), %s)[1]`, script, dir, echoInstructions))
}

// The worker of a round whose rebase met a conflict rebases the change and
// resolves the conflict, as the note tells it. The round then has the new
// base, the uncommitted work stays uncommitted, and the change merges at
// the merge step with no extra round. The review diff has only the change
// of the task.
func TestWorkerResolvesTheConflictOfTheRebase(t *testing.T) {
	lr := startLaterRound(t, false)
	newMain := lr.land(t, "greeting.txt", "hello world\n", "Greet the world")
	lr.write(t, "draft.txt", "draft\n")
	lr.vars["check_output"] = "FAIL: TestGreeting"
	lr.workerRuns(t, `git add -A
git -c commit.gpgsign=false commit -q --no-verify -m '`+compose.WIPSubject+`'
if git -c commit.gpgsign=false rebase -q refs/remotes/upstream/main; then exit 1; fi
printf 'hello there, world\n' > greeting.txt
git add -A && git -c commit.gpgsign=false -c core.editor=true rebase --continue`)
	res := lr.step(t, "work", lr.r.work)
	if res.Outcome != "done" || res.Outputs["base_commit"] != newMain {
		t.Fatalf("the round = %+v, want the base %s", res, newMain)
	}
	if !strings.Contains(res.Outputs["apprentice.summary"], "Rebase the change onto the newest main") {
		t.Fatalf("the worker got no note: %q", res.Outputs["apprentice.summary"])
	}
	if !hasNote(lr.fake.notes, "The worker rebased the task onto the newest main ("+newMain[:12]+").") {
		t.Fatalf("notes = %q", lr.fake.notes)
	}
	if got := lr.sh(t, "git merge-base --is-ancestor "+newMain+" HEAD && cat greeting.txt && git log -1 --format=%s && git status --porcelain"); got != "hello there, world\nSay hello\n?? draft.txt" {
		t.Fatalf("the tree after the round: %q", got)
	}
	if res := lr.step(t, "check", lr.r.check); res.Outcome != "pass" {
		t.Fatalf("check = %+v", res)
	}
	patch := string(lr.fake.artifacts[lr.vars["patch"]])
	if !strings.Contains(patch, "-hello world\n+hello there, world") || !strings.Contains(patch, "+++ b/draft.txt") {
		t.Fatalf("the review diff = %q", patch)
	}
	if got := lr.sh(t, "git log --format=%s "+newMain+"..HEAD"); got != "Say hello\nSay hello" {
		t.Fatalf("the commits of the task on the new base: %q", got)
	}
}

// A rebase that the worker did not complete is aborted after the round: the
// check step commits on the branch, not in the middle of a rebase. The tree
// keeps the old base, and the temporary commit of the uncommitted work is
// uncommitted work again.
func TestIncompleteRebaseOfTheWorkerIsAborted(t *testing.T) {
	lr := startLaterRound(t, false)
	base, head := lr.vars["base_commit"], lr.vars["head_commit"]
	newMain := lr.land(t, "greeting.txt", "hello world\n", "Greet the world")
	lr.write(t, "draft.txt", "draft\n")
	lr.vars["check_output"] = "FAIL: TestGreeting"
	lr.workerRuns(t, `git add -A
git -c commit.gpgsign=false commit -q --no-verify -m '`+compose.WIPSubject+`'
if git -c commit.gpgsign=false rebase -q refs/remotes/upstream/main; then exit 1; fi`)
	res := lr.step(t, "work", lr.r.work)
	if _, ok := res.Outputs["base_commit"]; ok || res.Outcome != "done" || lr.vars["base_commit"] != base {
		t.Fatalf("the round = %+v, base %s", res, lr.vars["base_commit"])
	}
	if !hasNote(lr.fake.notes, "The worker did not complete the rebase of the task onto the newest main ("+newMain[:12]+"). The runner aborted it, and the change stays on the old base.") {
		t.Fatalf("notes = %q", lr.fake.notes)
	}
	got := lr.sh(t, `git rev-parse HEAD; cat greeting.txt; git status --porcelain; ls -d "$(git rev-parse --git-path rebase-merge)" 2>/dev/null || echo no rebase`)
	if want := head + "\nhello there\n?? draft.txt\nno rebase"; got != want {
		t.Fatalf("the tree after the round: %q, want %q", got, want)
	}
}

// An eval run stays on its base in each round: its grade needs the tree of
// that base. The default branch has a newer commit, and the runner does not
// try to rebase onto it.
func TestLaterRoundOfAnEvalRunStaysOnItsBase(t *testing.T) {
	lr := startLaterRound(t, true)
	head := lr.vars["head_commit"]
	lr.vars["review.comment"] = "Say it louder."
	res := lr.step(t, "work", lr.r.work)
	if _, ok := res.Outputs["base_commit"]; ok || res.Outcome != "done" {
		t.Fatalf("the round = %+v", res)
	}
	if hasNote(lr.fake.notes, "moved after the earlier round") || strings.Contains(res.Outputs["apprentice.summary"], "MOVED") {
		t.Fatalf("the runner tried a rebase: notes %q, summary %q", lr.fake.notes, res.Outputs["apprentice.summary"])
	}
	if got := lr.sh(t, "git rev-parse HEAD; cat greeting.txt"); got != head+"\nhello there" {
		t.Fatalf("the tree of the eval run: %q", got)
	}
}

// The work round whose rebase met a conflict gives the note to the
// apprentice and to an outside worker.
func TestWorkersGetTheNoteThatMainMoved(t *testing.T) {
	note := "main MOVED. Commits landed on main after the base of this task.\nFiles with a conflict:\n- a.go\n"
	res, _, _, _ := apprenticeStep(t, "work", echoInstructions, map[string]string{mainMoved: note}, Config{})
	if !strings.Contains(res.Outputs["apprentice.summary"], "do it\n\n"+note) {
		t.Fatalf("the instructions of the round = %q", res.Outputs["apprentice.summary"])
	}
	if got := workerTask(magiapi.RunnerAssignment{Vars: map[string]string{"title": "Raise the limit", mainMoved: note}}, ""); !strings.Contains(got, "TASK:\n\nRaise the limit\n\n"+note) {
		t.Fatalf("the task of the worker = %q", got)
	}
	if got := workerTask(magiapi.RunnerAssignment{Vars: map[string]string{"title": "Raise the limit"}}, ""); strings.Contains(got, "MOVED") {
		t.Fatalf("a round with no conflict: %q", got)
	}
}
