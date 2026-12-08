package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	magiapi "github.com/catalystcommunity/magi/magi/api"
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
