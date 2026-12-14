package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/compose"
)

// fakeChecker is a checker command: a shell script that writes the result
// and keeps what it got (the task on standard input, the diff, the tree).
func fakeChecker(t *testing.T, result string) (command []string, seen string) {
	t.Helper()
	dir := t.TempDir()
	seen = filepath.Join(dir, "seen")
	script := filepath.Join(dir, "checker.sh")
	body := "#!/bin/sh\ncat > " + seen + ".task\ncp \"$2\" " + seen + ".diff\nls > " + seen + ".tree\ncat \"$3\" > " + seen + ".schema\n" +
		"cat > \"$1\" <<'JSON'\n" + result + "\nJSON\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	return []string{script, "{out}", "{diff}", "{schema}"}, seen
}

// After a loop stop, a failed check does not go to a new work round of the
// same model: the outcome is "guard-stop", and the backup step of Magi
// decides and tells the person. A passed check goes on as after a finish.
func TestCheckAfterLoopStop(t *testing.T) {
	res, _, fake := checkWithVars(t, `{"verdict": "approve", "findings": []}`, map[string]string{"apprentice.guard_stop": "true", "check_command": "false"})
	if res.Outcome != "guard-stop" || res.Outputs["apprentice.blocked"] != "true" {
		t.Fatalf("a failed check after a loop stop: %+v", res)
	}
	if hasReport(fake, "Task blocked") {
		t.Fatalf("the runner told the person; the backup step does that: %q", fake.posts)
	}
	// The task stops with no checked change: the patch of the work directory
	// is kept for the person and for the grade of an eval run.
	if p := string(fake.artifacts[res.Outputs["work.patch"]]); !strings.Contains(p, "+hello there") ||
		res.Outputs["work.patch.files"] != `[{"path":"greeting.txt","additions":1,"deletions":1}]` {
		t.Fatalf("the patch of the work that stopped: %q, files %q", p, res.Outputs["work.patch.files"])
	}
	res, _, _ = checkWithVars(t, `{"verdict": "approve", "findings": []}`, map[string]string{"check_command": "false"})
	if _, kept := res.Outputs["work.patch"]; res.Outcome != "fail-checks" || kept {
		t.Fatalf("a failed check after a finish: %+v", res)
	}
	// A checked change replaces the patch of an earlier round that stopped.
	res, _, _ = checkWithVars(t, `{"verdict": "approve", "findings": []}`, map[string]string{"apprentice.guard_stop": "true", "work.patch": "sha256:old"})
	if v, ok := res.Outputs["work.patch"]; res.Outcome != "pass" || !ok || v != "" || res.Outputs["patch"] == "" {
		t.Fatalf("a passed check after a loop stop: %+v", res)
	}
}

// keepWork stores the work directory as a patch against the base: files
// that git does not track yet are in it, and the index is as before.
func TestKeepWork(t *testing.T) {
	up, base, _ := evalUpstream(t)
	r, vars, fake, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say hello", "base": base[:7]})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	a := magiapi.RunnerAssignment{Run: "run_1", Step: "work", Claim: "c", Vars: vars}
	st := magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"}
	// No change: no patch, and an old value is removed.
	out := map[string]string{}
	r.keepWork(ctx, a, st, out)
	if v, ok := out["work.patch"]; !ok || v != "" {
		t.Fatalf("no change: %v", out)
	}
	if err := r.writeFile(ctx, "run_1", vars["workdir"]+"/new.txt", []byte("one\ntwo\n")); err != nil {
		t.Fatal(err)
	}
	r.keepWork(ctx, a, st, out)
	if p := string(fake.artifacts[out["work.patch"]]); !strings.Contains(p, "+++ b/new.txt") || !strings.Contains(p, "+two") ||
		out["work.patch.files"] != `[{"path":"new.txt","additions":2,"deletions":0}]` {
		t.Fatalf("patch = %q, files = %q", p, out["work.patch.files"])
	}
	res, err := r.exec(ctx, "run_1", vars["workdir"], "git status --porcelain", 60000)
	if err != nil || strings.TrimSpace(string(res.Stdout)) != "?? new.txt" {
		t.Fatalf("the index after the patch: %q, %v", res.Stdout, err)
	}
}

func TestNumstat(t *testing.T) {
	got := numstat("3\t1\ta.go\n-\t-\timage.png\n0\t7\tdocs/a b.md\n\nnot a line\n")
	want := []magiapi.FileChange{{Path: "a.go", Additions: 3, Deletions: 1}, {Path: "image.png"}, {Path: "docs/a b.md", Deletions: 7}}
	if !slices.Equal(got, want) {
		t.Fatalf("numstat = %+v", got)
	}
}

// hasReport tells if the runner sent a notice with a title that has part.
func hasReport(f *fakeMagi, part string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.posts {
		if strings.Contains(p, part) {
			return true
		}
	}
	return false
}

// The third failed check is the outcome "give-up" with no notice: the
// backup step of Magi starts a round with the backup model, or it stops the
// task and tells the person.
func TestCheckGivesUpWithNoNotice(t *testing.T) {
	res, _, fake := checkWithVars(t, `{"verdict": "approve", "findings": []}`, map[string]string{"check.attempts": "2", "check_command": "false"})
	if res.Outcome != "give-up" || res.Outputs["task.result"] != "gave-up" || res.Outputs["check.attempts"] != "3" {
		t.Fatalf("the third failed check: %+v", res)
	}
	if hasReport(fake, "Task stopped") || hasReport(fake, "I stopped the task") {
		t.Fatalf("the runner told the person; the backup step does that: %q", fake.posts)
	}
	if p := string(fake.artifacts[res.Outputs["work.patch"]]); !strings.Contains(p, "+hello there") {
		t.Fatalf("the patch of the work that stopped: %q", p)
	}
}

func checkWithChecker(t *testing.T, result string, rounds string) (Result, string, *fakeMagi) {
	t.Helper()
	more := map[string]string{}
	if rounds != "" {
		more["checker.rounds"], more["checker.for"] = rounds, "none"
	}
	return checkWithVars(t, result, more)
}

func checkWithVars(t *testing.T, result string, more map[string]string) (Result, string, *fakeMagi) {
	t.Helper()
	return checkWith(t, result, more, nil)
}

// checkWith runs the check step with a fake checker. edit changes the
// runner before the step. The value "-" of a var removes the var.
func checkWith(t *testing.T, result string, more map[string]string, edit func(*Runner)) (Result, string, *fakeMagi) {
	t.Helper()
	up, base, _ := evalUpstream(t)
	r, out, fake, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say hello", "base": base[:7]})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.writeFile(context.Background(), "run_1", out["workdir"]+"/greeting.txt", []byte("hello there\n")); err != nil {
		t.Fatal(err)
	}
	var seen string
	needView(t)
	r.Cfg.Checker.Command, seen = fakeChecker(t, result)
	// The fake writes what it got next to its script.
	r.Cfg.Checker.Writable = []string{filepath.Dir(seen)}
	vars := map[string]string{"repo": "r", "title": "Say hello", "instructions": "Write the greeting.", "base": base[:7], "check_command": "true"}
	for k, v := range out {
		vars[k] = v
	}
	for k, v := range more {
		if vars[k] = v; v == "-" {
			delete(vars, k)
		}
	}
	if edit != nil {
		edit(r)
	}
	a := magiapi.RunnerAssignment{Run: "run_1", Step: "check", Claim: "c", Owner: "user:x@example.local", Vars: vars}
	res, err := r.check(context.Background(), a, magiapi.RunnerStep{Run: "run_1", Step: "check", Claim: "c"})
	if err != nil {
		t.Fatal(err)
	}
	return res, seen, fake
}

const checkerRevise = `{"verdict": "revise", "findings": [
 {"severity": "edge", "file": "greeting.txt", "line": 1, "sentence": "Write the greeting.", "problem": "A name of 5000 letters is cut.", "evidence": "a test"},
 {"severity": "requirement", "file": "greeting.txt", "line": 1, "sentence": "Write the greeting.",
 "problem": "The greeting has no name.", "evidence": "cat greeting.txt"}]}`

// The first findings of the checker go back to the apprentice as the output
// of a failed check. The checker gets the task, the diff, and the tree.
func TestCheckerFindingsGoToTheApprenticeOnce(t *testing.T) {
	res, seen, _ := checkWithChecker(t, checkerRevise, "")
	if res.Outcome != "fail-checks" || res.Outputs["checker.rounds"] != "1" || res.Outputs["check.attempts"] != "0" {
		t.Fatalf("result = %+v", res)
	}
	// Only the finding about a requirement goes to the apprentice.
	if o := res.Outputs["check_output"]; !strings.Contains(o, "1. greeting.txt:1: The greeting has no name.") ||
		!strings.Contains(o, "Task: Write the greeting.") || !strings.Contains(o, "Evidence: cat greeting.txt") || strings.Contains(o, "5000") {
		t.Fatalf("check_output = %q", o)
	}
	read := func(suffix string) string {
		b, err := os.ReadFile(seen + suffix)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	// The first pass of a task has no comments of review.
	if task := read(".task"); !strings.Contains(task, "TASK:\n\nSay hello\n\nWrite the greeting.") || strings.Contains(task, reviewHeading) {
		t.Fatalf("task = %q", task)
	}
	if d := read(".diff"); !strings.Contains(d, "+hello there") {
		t.Fatalf("diff = %q", d)
	}
	if tree := read(".tree"); !strings.Contains(tree, "greeting.txt") || strings.Contains(tree, "CHANGE.diff") {
		t.Fatalf("tree = %q", tree)
	}
	if !strings.Contains(read(".schema"), `"verdict"`) {
		t.Fatal("no schema")
	}
}

// After one round of corrections the findings are a hint for the person:
// the task goes to the review.
func TestCheckerFindingsAreAHintAfterOneRound(t *testing.T) {
	res, _, fake := checkWithChecker(t, checkerRevise, "1")
	if res.Outcome != "pass" || res.Outputs["checker.verdict"] != "revise" || res.Outputs["check_output"] != "" {
		t.Fatalf("result = %+v", res)
	}
	if !hasNote(fake.posts, "The checker still finds these defects after one round of corrections:\n1. greeting.txt:1: The greeting has no name.") ||
		!hasNote(fake.posts, "The checker also names these smaller defects (unusual inputs, weak tests):\n1. greeting.txt:1: A name of 5000 letters is cut.") {
		t.Fatalf("reports = %q", fake.posts)
	}
}

// An approval and a failed checker both let the task go to the review.
func TestCheckerApprovalAndFailure(t *testing.T) {
	res, _, fake := checkWithChecker(t, `{"verdict": "approve", "findings": []}`, "")
	if res.Outcome != "pass" || res.Outputs["checker.verdict"] != "approve" || !hasNote(fake.posts, "The checker found no defect in the requirements of the task.") {
		t.Fatalf("approve: %+v %q", res, fake.posts)
	}
	// A finding that is not about a requirement does not start a work round.
	res, _, fake = checkWithChecker(t, `{"verdict": "revise", "findings": [{"severity": "edge", "file": "greeting.txt", "line": 1,
 "sentence": "Write the greeting.", "problem": "A name of 5000 letters is cut.", "evidence": "a test"}]}`, "")
	if res.Outcome != "pass" || res.Outputs["checker.verdict"] != "approve" || !hasNote(fake.posts, "1. greeting.txt:1: A name of 5000 letters is cut.") {
		t.Fatalf("edge only: %+v %q", res, fake.posts)
	}
	res, _, fake = checkWithChecker(t, `not json`, "")
	if res.Outcome != "pass" || res.Outputs["checker.verdict"] != "" || !hasNote(fake.posts, "The checker failed: the result of the checker is not JSON") {
		t.Fatalf("failure: %+v %q", res, fake.posts)
	}
}

// A check that passes after the round of corrections of the checker tells
// the verdicts of the readers in its last note: a person who reads the task
// and the coding eval must not see a clean pass.
func TestCheckPassNotesTheVerdictsOfTheReaders(t *testing.T) {
	res, _, fake := checkWithChecker(t, checkerRevise, "1")
	want := "Checks passed. Readers of the change: the checker found defects. Waiting for review."
	if res.Outcome != "pass" || len(fake.notes) == 0 || fake.notes[len(fake.notes)-1] != want {
		t.Fatalf("checker: %s, notes %q", res.Outcome, fake.notes)
	}
	// The eval run note is still there, before the note of the readers.
	if !hasNote(fake.notes, "Eval run (base ") {
		t.Fatalf("no note of the eval run: %q", fake.notes)
	}
	python, path := fakeApprentice(t, `{"verdict": "revise", "summary": "The model review found a blocker."}`)
	res, _, fake = checkWith(t, checkerRevise, map[string]string{"checker.rounds": "1", "checker.for": "none"}, func(r *Runner) {
		r.Cfg.Apprentice.Python, r.Cfg.Apprentice.Path, r.Cfg.Apprentice.ReviewModel = python, path, "qwen-review"
	})
	want = "Checks passed. Readers of the change: the checker found defects; the model review found defects. Waiting for review."
	if res.Outcome != "pass" || res.Outputs["review.model_verdict"] != "revise" || len(fake.notes) == 0 || fake.notes[len(fake.notes)-1] != want {
		t.Fatalf("checker and model review: %+v, notes %q", res, fake.notes)
	}
}

// The three states of the checker at a pass give three notes: a clean pass,
// findings that the worker answered and the checker did not read again, and
// findings that are open at the review.
func TestCheckPassNotesAnsweredFindings(t *testing.T) {
	last := func(f *fakeMagi) string {
		if len(f.notes) == 0 {
			return ""
		}
		return f.notes[len(f.notes)-1]
	}
	const approve = `{"verdict": "approve", "findings": []}`
	// A clean pass of the checker, also after its findings went back.
	for _, rounds := range []string{"", "1"} {
		res, _, fake := checkWithVars(t, approve, map[string]string{"checker.rounds": rounds, "checker.for": "none", "work.round": "2"})
		want := "Checks passed. Readers of the change: the checker found no defect. Waiting for review."
		if res.Outcome != "pass" || res.Outputs["checker.verdict"] != "approve" || last(fake) != want {
			t.Fatalf("clean, rounds %q: %+v, notes %q", rounds, res, fake.notes)
		}
	}
	// The checker sent its findings back, the worker answered them in round
	// 2, and the checker did not read the change of round 2.
	res, _, fake := checkWithVars(t, `not json`, map[string]string{"checker.rounds": "1", "checker.for": "none", "work.round": "2"})
	want := "Checks passed. Readers of the change: the checker found defects in an earlier round; the worker answered them in round 2 " +
		"(the checker did not read the change again). Waiting for review."
	if res.Outcome != "pass" || res.Outputs["checker.verdict"] != "answered" || res.Outputs["checker.answered"] != "2" || last(fake) != want {
		t.Fatalf("answered: %+v, notes %q", res, fake.notes)
	}
	// A run that started before the work step counted its rounds.
	res, _, fake = checkWithVars(t, `not json`, map[string]string{"checker.rounds": "1", "checker.for": "none"})
	want = "Checks passed. Readers of the change: the checker found defects in an earlier round; the worker answered them in a later round " +
		"(the checker did not read the change again). Waiting for review."
	if res.Outputs["checker.verdict"] != "answered" || last(fake) != want {
		t.Fatalf("answered with no round: %+v, notes %q", res, fake.notes)
	}
	// The findings went back for an earlier comment of a person: the worker
	// did not answer findings of this comment.
	res, _, fake = checkWithVars(t, `not json`, map[string]string{"checker.rounds": "1", "checker.for": "none", "review.comment": "add the name", "work.round": "3"})
	if res.Outcome != "pass" || res.Outputs["checker.verdict"] != "" || last(fake) != "Checks passed. Waiting for review." {
		t.Fatalf("a new comment: %+v, notes %q", res, fake.notes)
	}
	// The checker read the change again and still finds defects: they are open.
	res, _, fake = checkWithVars(t, checkerRevise, map[string]string{"checker.rounds": "1", "checker.for": "none", "work.round": "2"})
	want = "Checks passed. Readers of the change: the checker found defects. Waiting for review."
	if res.Outcome != "pass" || res.Outputs["checker.verdict"] != "revise" || last(fake) != want {
		t.Fatalf("open: %+v, notes %q", res, fake.notes)
	}
	// Answered findings are not an approval: a person reviews the pull request.
	res, _, _ = checkWith(t, `not json`, map[string]string{"base": "-", "gate": GateCI, "checker.rounds": "1", "checker.for": "none", "work.round": "2"}, nil)
	if res.Outcome != "gated" || res.Outputs["gate"] != GateReview || res.Outputs["checker.verdict"] != "answered" {
		t.Fatalf("gate ci with answered findings: %+v", res)
	}
}

// A note tells only the readers that ran: with no checker command the
// note has no words for the checker.
func TestCheckPassNotesNoCheckerThatDidNotRun(t *testing.T) {
	res, _, fake := checkWith(t, checkerRevise, nil, func(r *Runner) { r.Cfg.Checker.Command = nil })
	if res.Outcome != "pass" || res.Outputs["checker.verdict"] != "" || len(fake.notes) == 0 ||
		fake.notes[len(fake.notes)-1] != "Checks passed. Waiting for review." || hasNote(fake.notes, "Readers of the change") {
		t.Fatalf("no reader: %s, notes %q", res.Outcome, fake.notes)
	}
	python, path := fakeApprentice(t, `{"verdict": "approve", "summary": "The model review found no blocker."}`)
	res, _, fake = checkWith(t, checkerRevise, nil, func(r *Runner) {
		r.Cfg.Checker.Command = nil
		r.Cfg.Apprentice.Python, r.Cfg.Apprentice.Path, r.Cfg.Apprentice.ReviewModel = python, path, "qwen-review"
	})
	want := "Checks passed. Readers of the change: the model review found no defect. Waiting for review."
	if res.Outcome != "pass" || len(fake.notes) == 0 || fake.notes[len(fake.notes)-1] != want {
		t.Fatalf("model review only: %s, notes %q", res.Outcome, fake.notes)
	}
}

// checkUpstream is an upstream whose check (tools/check.sh) calls a script
// of the repository (tools/lint.sh).
func checkUpstream(t *testing.T) string {
	t.Helper()
	up, work := t.TempDir(), t.TempDir()
	git(t, up, "init", "-q", "--bare", "--initial-branch=main", up)
	git(t, work, "clone", "-q", up, work)
	if err := os.MkdirAll(filepath.Join(work, "tools"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"greeting.txt": "hi\n", "tools/check.sh": "#!/bin/sh\nset -e\nsh tools/lint.sh\n",
		"tools/lint.sh": "#!/bin/sh\nexit 0\n"} {
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "start")
	git(t, work, "push", "-q", "origin", "HEAD:main")
	return up
}

// A change that edits a file of its own check gets a line for the
// reviewers: in the review request, in the task of the model review, and
// in the body of the pull request. A change of other files gets no line.
func TestCheckTellsAChangeThatEditsItsOwnCheck(t *testing.T) {
	needView(t)
	up := checkUpstream(t)
	// run appends a line to file, and runs the check step with the gate.
	// It gives the vars after the step.
	run := func(file, gate string) (Result, *fakeMagi, map[string]string) {
		t.Helper()
		r, out, fake, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say hello"})
		if err != nil {
			t.Fatal(err)
		}
		r.Cfg.Checker.Command = nil
		// The fake model review gives its task back in the summary.
		python, path := fakeApprentice(t, `{"verdict": "approve", "summary": "PROMPT[" + open([a for a in sys.argv if a.startswith('@')][0][1:]).read() + "]"}`)
		r.Cfg.Apprentice.Python, r.Cfg.Apprentice.Path, r.Cfg.Apprentice.ReviewModel = python, path, "qwen-review"
		ctx := context.Background()
		// An append keeps the mode of the script.
		if res, err := r.exec(ctx, "run_1", out["workdir"], "echo '# changed' >> "+file, 60000); err != nil || res.ExitCode != 0 {
			t.Fatalf("edit %s: %v %s", file, err, res.Stderr)
		}
		vars := map[string]string{"repo": "r", "title": "Say hello", "instructions": "Greet them.", "check_command": "./tools/check.sh", "gate": gate}
		for k, v := range out {
			vars[k] = v
		}
		res, err := r.check(ctx, magiapi.RunnerAssignment{Run: "run_1", Step: "check", Claim: "c", Owner: "user:x@example.local", Vars: vars},
			magiapi.RunnerStep{Run: "run_1", Step: "check", Claim: "c"})
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range res.Outputs {
			vars[k] = v
		}
		return res, fake, vars
	}
	review := "approve, revise with a comment, or reject."
	for _, c := range []struct{ file, gate, outcome, request string }{
		{"tools/check.sh", GateTask, "pass", review},
		{"tools/lint.sh", GateTask, "pass", review},
		{"tools/lint.sh", GateReview, "gated", "I open a pull request for the change."},
	} {
		want := "This change edits its own check: " + c.file + ". Check that the check is not weaker."
		res, fake, vars := run(c.file, c.gate)
		if res.Outcome != c.outcome || res.Outputs["check.own"] != want {
			t.Fatalf("%s (gate %s): %+v", c.file, c.gate, res)
		}
		if !hasReport(fake, c.request+"\n\n"+want) {
			t.Errorf("%s (gate %s): the review request has no line: %q", c.file, c.gate, fake.posts)
		}
		if !hasReport(fake, "PROMPT[Say hello\n\nGreet them.\n\n"+want+"]") {
			t.Errorf("%s (gate %s): the task of the model review has no line: %q", c.file, c.gate, fake.posts)
		}
		if b := prBody(vars, "run_1", vars["head_commit"]); !strings.Contains(b, "\n\n"+want+"\n\n") {
			t.Errorf("%s (gate %s): the pull request has no line: %q", c.file, c.gate, b)
		}
	}
	res, fake, vars := run("greeting.txt", GateTask)
	if v, ok := res.Outputs["check.own"]; res.Outcome != "pass" || !ok || v != "" {
		t.Fatalf("greeting.txt: %+v", res)
	}
	if !hasReport(fake, review) || !hasReport(fake, "PROMPT[Say hello\n\nGreet them.]") || hasReport(fake, "edits its own check") {
		t.Errorf("greeting.txt: %q", fake.posts)
	}
	if b := prBody(vars, "run_1", vars["head_commit"]); !strings.Contains(b, "## Instructions") || strings.Contains(b, "edits its own check") {
		t.Errorf("greeting.txt: the pull request: %q", b)
	}
}

// The files of a check: the files that the check command names, the
// scripts that they name, and the configuration of CI.
func TestCheckFiles(t *testing.T) {
	script := "#!/usr/bin/env bash\nroot=$(cd \"$(dirname \"$0\")/..\" && pwd)\npython3 tools/arch-check.py || fail x\n" +
		"tools/gen-check.sh || fail y\n\"$root/tools/test-db.sh\" -- true\nfor t in a b; do python3 evals/coding/$t.py; done\n" +
		"(cd primitives/apprentice && python3 -m unittest discover -s tests -q)\n"
	changed := []string{".github/workflows/ci.yml", ".reactorcide/jobs.yaml", "Makefile", "evals/coding/a.py", "magi/x.go",
		"tools/arch-check.py", "tools/check.sh", "tools/gen-check.sh", "tools/other.sh", "tools/test-db.sh"}
	for _, c := range []struct {
		command string
		want    []string
	}{
		{"./tools/check.sh", []string{".github/workflows/ci.yml", ".reactorcide/jobs.yaml", "tools/arch-check.py", "tools/check.sh",
			"tools/gen-check.sh", "tools/test-db.sh"}},
		{"bash tools/check.sh --all", []string{".github/workflows/ci.yml", ".reactorcide/jobs.yaml", "tools/arch-check.py",
			"tools/check.sh", "tools/gen-check.sh", "tools/test-db.sh"}},
		{"make check", []string{".github/workflows/ci.yml", ".reactorcide/jobs.yaml", "Makefile", "tools/arch-check.py",
			"tools/gen-check.sh", "tools/test-db.sh"}},
	} {
		if got := checkFiles(commandFiles(c.command), script, changed); !slices.Equal(got, c.want) {
			t.Errorf("%q: %q, want %q", c.command, got, c.want)
		}
	}
	if got := checkFiles(commandFiles("./tools/check.sh"), script, []string{"magi/x.go", "tools/other.sh", "docs/check.md"}); len(got) != 0 {
		t.Errorf("other files: %q", got)
	}
}

// needView skips a test on a Linux host where bubblewrap cannot make a
// view (not installed, or no user namespaces).
func needView(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "linux" {
		return
	}
	if err := exec.Command("bwrap", "--unshare-all", "--ro-bind", "/", "/", "true").Run(); err != nil {
		t.Skipf("bubblewrap cannot make a view on this host: %v", err)
	}
}

// The checker command does not see the home directory of the user or the
// variables of the runner. It sees its work directory and the paths of the
// configuration.
func TestCheckerViewHidesTheHome(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the view is for Linux")
	}
	needView(t)
	home, state, tools := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MAGI_TEST_RUNNER_SECRET", "runner-secret")
	for path, body := range map[string]string{
		filepath.Join(home, ".ssh", "id"):          "private key",
		filepath.Join(home, ".agent", "login"):     "sign-in",
		filepath.Join(home, "bin", "real-checker"): "#!/bin/sh\n. \"$1\"\n",
		filepath.Join(tools, "version"):            "tool 1",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// The command is a link in a directory that the view does not have.
	link := filepath.Join(home, "link-checker")
	if err := os.Symlink(filepath.Join(home, "bin", "real-checker"), link); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(state, "checker-1")
	if err := os.MkdirAll(filepath.Join(dir, "tree"), 0o700); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "probe.sh")
	probe := `{
echo "home: $(ls -A "$HOME" | tr '\n' ' ')"
cat "$HOME/.ssh/id" 2>/dev/null && echo "READ THE KEY"
echo "login: $(cat "$HOME/.agent/login")"
echo "tool: $(cat ` + tools + `/version)"
echo "secret: [$MAGI_TEST_RUNNER_SECRET] flag: [$CHECKER_FLAG] home: [$HOME]"
echo "token: [$CHECKER_TOKEN]"
touch ` + tools + `/new 2>/dev/null && echo "WROTE THE TOOLS"
touch "$HOME/.agent/refreshed" && echo "wrote the sign-in directory"
touch /usr/magi-test 2>/dev/null && echo "WROTE /usr"
} > ` + dir + `/out 2>&1
exit 0
`
	if err := os.WriteFile(script, []byte(probe), 0o700); err != nil {
		t.Fatal(err)
	}
	r := &Runner{}
	r.Cfg.Checker.Writable = []string{filepath.Join(home, ".agent")}
	r.Cfg.Checker.ReadOnly = []string{tools}
	r.Cfg.Checker.Env = map[string]string{"CHECKER_FLAG": "on"}
	if err := os.WriteFile(filepath.Join(state, "token"), []byte("file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.Cfg.Checker.EnvFiles = map[string]string{"CHECKER_TOKEN": filepath.Join(state, "token")}
	argv, env, err := r.checkerCommand(dir, []string{link, script})
	if err != nil {
		t.Fatal(err)
	}
	// The value of a file is not in the argument list, which each user of
	// the host can read.
	if strings.Contains(strings.Join(argv, " "), "file-token") {
		t.Errorf("the token is in the arguments: %q", argv)
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = filepath.Join(dir, "tree"), env
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "out"))
	got := string(b)
	for _, want := range []string{"login: sign-in", "tool: tool 1", "secret: [] flag: [on] home: [" + home + "]", "wrote the sign-in directory", "token: [file-token]"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
	for _, bad := range []string{"READ THE KEY", "private key", "WROTE", ".ssh", "link-checker"} {
		if strings.Contains(got, bad) {
			t.Errorf("%q in:\n%s", bad, got)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".agent", "refreshed")); err != nil {
		t.Errorf("the writable path did not keep the file: %v", err)
	}
	r.Cfg.Checker.EnvFiles = map[string]string{"CHECKER_TOKEN": filepath.Join(state, "none")}
	if _, _, err := r.checkerCommand(dir, []string{link}); err == nil {
		t.Error("a missing token file was accepted")
	}
	r.Cfg.Checker.EnvFiles = nil
	// A relative path of the configuration is an error.
	r.Cfg.Checker.ReadOnly = []string{"tools"}
	if _, _, err := r.checkerCommand(dir, []string{link}); err == nil {
		t.Error("a relative path was accepted")
	}
}

// A checker with no result file prints the result. Claude Code prints an
// object with the result in "structured_output".
func TestParseCheckerResult(t *testing.T) {
	res, err := parseCheckerResult([]byte(`{"type": "result", "is_error": false, "result": "done",
		"structured_output": {"verdict": "revise", "findings": [{"severity": "requirement", "file": "a.go", "line": 3,
		"sentence": "s", "problem": "p", "evidence": "e"}]}}`))
	if err != nil || res.Verdict != "revise" || len(res.Findings) != 1 || res.Findings[0].File != "a.go" {
		t.Fatalf("%+v %v", res, err)
	}
	res, err = parseCheckerResult([]byte(`{"verdict": "approve", "findings": []}`))
	if err != nil || res.Verdict != "approve" {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := parseCheckerResult([]byte(`{"is_error": true, "result": "Credit balance is too low"}`)); err == nil || !strings.Contains(err.Error(), "Credit balance") {
		t.Fatalf("an error result: %v", err)
	}
	if _, err := parseCheckerResult([]byte("I checked the change.")); err == nil {
		t.Fatal("text is not a result")
	}
}

// reviewHeading starts the comments of the person in the task text.
const reviewHeading = "The person changed the task in review (each item is a requirement, later comments win over earlier ones):"

// conflictAfterApprove is the vars of the round after a merge conflict:
// the person sent the change back with a comment that added a requirement,
// and then approved it with only the title of the task ("Say hello").
func conflictAfterApprove() map[string]string {
	list := compose.AddReviewComment("", compose.ReviewComment{Decision: "revise", Text: "Build the confirm button O7 in this change."})
	list = compose.AddReviewComment(list, compose.ReviewComment{Decision: "approve", Text: "Say hello"})
	return map[string]string{compose.ReviewCommentsVar: list, "review.comment": "Say hello",
		"conflict.brief": "Other tasks merged first. Rebase the change onto the newest main."}
}

// The added requirement of a revise comment is part of the task for the
// checker of the round after an approve and a merge conflict, and the plain
// approve message is not.
func TestCheckerGetsTheReviewCommentsAfterAConflict(t *testing.T) {
	_, seen, _ := checkWithVars(t, `{"verdict": "approve", "findings": []}`, conflictAfterApprove())
	b, err := os.ReadFile(seen + ".task")
	if err != nil {
		t.Fatal(err)
	}
	task := string(b)
	if !strings.Contains(task, "Write the greeting.\n\n"+reviewHeading+"\n\nComment 1 (revise):\nBuild the confirm button O7 in this change.\n") ||
		strings.Contains(task, "(approve)") || strings.Contains(task, "Comment 2") {
		t.Fatalf("task = %q", task)
	}
}

// A review comment of a person starts a new round of the checker: when
// the apprentice did not do the items of the comment, the checker sends
// the change back one time, and the next pass goes to the person.
func TestCheckerGetsANewRoundAfterAReviewComment(t *testing.T) {
	comment := map[string]string{"review.comment": "Keep the name in the greeting."}
	mark := commentMark(comment)
	res, _, _ := checkWithVars(t, checkerRevise, map[string]string{"checker.rounds": "1", "checker.for": "none", "review.comment": comment["review.comment"]})
	if res.Outcome != "fail-checks" || res.Outputs["checker.for"] != mark || mark == "none" {
		t.Fatalf("after a comment: %s, for %q (mark %q)", res.Outcome, res.Outputs["checker.for"], mark)
	}
	res, _, _ = checkWithVars(t, checkerRevise, map[string]string{"checker.rounds": "1", "checker.for": mark, "review.comment": comment["review.comment"]})
	if res.Outcome != "pass" || res.Outputs["checker.verdict"] != "revise" {
		t.Fatalf("the second pass after the comment: %s, verdict %q", res.Outcome, res.Outputs["checker.verdict"])
	}
}
