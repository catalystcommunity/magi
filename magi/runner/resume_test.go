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
)

// countLines gives the number of lines of a file, 0 when it is not there.
func countLines(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return strings.Count(string(b), "\n")
}

// A check step that lost its worker runs again. For the same files it
// does not do again what is done: the check command, the checker. With
// different files, and in a new entry of the step, it does all its work.
func TestCheckStepGoesOnAfterItRunsAgain(t *testing.T) {
	up, base, _ := evalUpstream(t)
	r, out, fake, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say hello", "base": base[:7]})
	if err != nil {
		t.Fatal(err)
	}
	needView(t)
	ctx := context.Background()
	if err := r.writeFile(ctx, "run_1", out["workdir"]+"/greeting.txt", []byte("hello there\n")); err != nil {
		t.Fatal(err)
	}
	// The check command and the checker count their runs in files outside
	// the work directory.
	dir := t.TempDir()
	checkerRuns := filepath.Join(dir, "checker.count")
	script := filepath.Join(dir, "checker.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho run >> "+checkerRuns+"\ncat > /dev/null\ncat > \"$1\" <<'JSON'\n{\"verdict\": \"approve\", \"findings\": []}\nJSON\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.Cfg.Checker.Command, r.Cfg.Checker.Writable = []string{script, "{out}", "{diff}", "{schema}"}, []string{dir}
	counter := r.Boxes.Work("run_1") + "/check.count"
	vars := map[string]string{"repo": "r", "title": "Say hello", "instructions": "Write the greeting.", "base": base[:7],
		"check_command": "echo run >> " + counter}
	for k, v := range out {
		vars[k] = v
	}
	checkRuns := func() int {
		b, err := r.readFile(ctx, "run_1", counter, 1<<20)
		if err != nil {
			return 0
		}
		return strings.Count(string(b), "\n")
	}
	step := func(attempt uint64) Result {
		t.Helper()
		res, err := r.check(ctx, magiapi.RunnerAssignment{Run: "run_1", Step: "check", Claim: "c", Attempt: attempt, Owner: "user:x@example.local", Vars: vars},
			magiapi.RunnerStep{Run: "run_1", Step: "check", Claim: "c"})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	first := step(1)
	if first.Outcome != "pass" || checkRuns() != 1 || countLines(t, checkerRuns) != 1 {
		t.Fatalf("the first attempt: %+v, %d runs of the check command, %d of the checker", first.Outcome, checkRuns(), countLines(t, checkerRuns))
	}
	// The worker is lost after the checker: attempt 2 does none of the two
	// again, and it gives the same result.
	second := step(2)
	if second.Outcome != "pass" || checkRuns() != 1 || countLines(t, checkerRuns) != 1 {
		t.Fatalf("the second attempt: %+v, %d runs of the check command, %d of the checker", second.Outcome, checkRuns(), countLines(t, checkerRuns))
	}
	if second.Outputs["checker.verdict"] != "approve" || second.Outputs["head_commit"] != first.Outputs["head_commit"] || second.Outputs["patch"] != first.Outputs["patch"] ||
		second.Outputs["check.output"] != first.Outputs["check.output"] {
		t.Fatalf("the second attempt gives a different result:\n%v\n%v", first.Outputs, second.Outputs)
	}
	if !hasNote(fake.notes, "passed for these files before; it does not run again") || !hasNote(fake.notes, "The checker read these files before") {
		t.Fatalf("notes = %q", fake.notes)
	}
	// The worker is lost after the check command and before the checker
	// ended: attempt 2 runs only the checker.
	var rec checkRecord
	if !r.loadResume("run_1", "check", &rec) || rec.Checker == nil {
		t.Fatalf("the record of the check step: %+v", rec)
	}
	rec.Checker = nil
	r.saveResume("run_1", "check", rec)
	if res := step(2); res.Outcome != "pass" || checkRuns() != 1 || countLines(t, checkerRuns) != 2 {
		t.Fatalf("after a loss in the checker: %+v, %d runs of the check command, %d of the checker", res.Outcome, checkRuns(), countLines(t, checkerRuns))
	}
	// The files changed after the lost attempt: all runs again.
	if err := r.writeFile(ctx, "run_1", out["workdir"]+"/greeting.txt", []byte("hello, all\n")); err != nil {
		t.Fatal(err)
	}
	if res := step(2); res.Outcome != "pass" || checkRuns() != 2 || countLines(t, checkerRuns) != 3 {
		t.Fatalf("with different files: %+v, %d runs of the check command, %d of the checker", res.Outcome, checkRuns(), countLines(t, checkerRuns))
	}
	// A first attempt is a new entry of the step (a decision of a person
	// to check again): all runs again, also for the same files.
	if res := step(1); res.Outcome != "pass" || checkRuns() != 3 || countLines(t, checkerRuns) != 4 {
		t.Fatalf("a new entry of the step: %+v, %d runs of the check command, %d of the checker", res.Outcome, checkRuns(), countLines(t, checkerRuns))
	}
}

// A check command that failed is not kept: the next attempt runs it again.
func TestFailedCheckRunsAgain(t *testing.T) {
	up, base, _ := evalUpstream(t)
	r, out, _, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say hello", "base": base[:7]})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	counter := r.Boxes.Work("run_1") + "/check.count"
	vars := map[string]string{"repo": "r", "title": "Say hello", "base": base[:7], "check_command": "echo run >> " + counter + "; exit 1"}
	for k, v := range out {
		vars[k] = v
	}
	for attempt := uint64(1); attempt <= 2; attempt++ {
		res, err := r.check(ctx, magiapi.RunnerAssignment{Run: "run_1", Step: "check", Claim: "c", Attempt: attempt, Vars: vars}, magiapi.RunnerStep{Run: "run_1", Step: "check", Claim: "c"})
		if err != nil || res.Outcome != "fail-checks" {
			t.Fatalf("attempt %d: %+v, %v", attempt, res, err)
		}
	}
	if b, _ := r.readFile(ctx, "run_1", counter, 1<<20); strings.Count(string(b), "\n") != 2 {
		t.Fatalf("the failed check command ran %d times, want 2", strings.Count(string(b), "\n"))
	}
}

// A work step that lost its worker runs again with the plan that is
// there, and the apprentice learns that the work is not new. A first
// attempt asks the planner.
func TestWorkStepGoesOnAfterItRunsAgain(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	up, base, _ := evalUpstream(t)
	r, out, fake, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say hello", "base": base[:7]})
	if err != nil {
		t.Fatal(err)
	}
	needView(t)
	dir := t.TempDir()
	plannerRuns := filepath.Join(dir, "planner.count")
	planner := filepath.Join(dir, "planner.sh")
	if err := os.WriteFile(planner, []byte("#!/bin/sh\ncat > /dev/null\necho run >> "+plannerRuns+"\necho 'Acceptance checks'\necho '1. greeting.txt has hello.'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.Cfg.Planner.Command, r.Cfg.Planner.Writable = []string{planner}, []string{dir}
	// An apprentice that keeps the instructions that it got.
	pkg := filepath.Join(dir, "magi_apprentice")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	got := filepath.Join(dir, "instructions.txt")
	// The apprentice writes one tool call to its transcript, as the real
	// one does, line by line.
	script := "import json, sys\na = sys.argv\nopen(" + `"` + got + `"` + ", 'w').write(open(a[a.index('--instructions') + 1][1:]).read())\n" +
		"open(a[a.index('--transcript') + 1], 'a').write(json.dumps({'kind': 'tool_call', 'name': 'edit_file', 'arguments': '{\"path\": \"greeting.txt\"}'}) + '\\n')\n" +
		`print(json.dumps({"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}))` + "\n"
	if err := os.WriteFile(filepath.Join(pkg, "__main__.py"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r.Cfg.Apprentice.Python, r.Cfg.Apprentice.Path = python, dir
	r.changedHook = func(magiapi.RunnerAssignment) bool { return true }
	vars := map[string]string{"repo": "r", "title": "Say hello", "instructions": "Write the greeting."}
	for k, v := range out {
		vars[k] = v
	}
	step := func(attempt uint64) string {
		t.Helper()
		res, err := r.work(context.Background(), magiapi.RunnerAssignment{Run: "run_1", Step: "work", Claim: "c", Attempt: attempt, Vars: vars},
			magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"})
		if err != nil || res.Outcome != "done" {
			t.Fatalf("attempt %d: %+v, %v", attempt, res, err)
		}
		b, err := os.ReadFile(got)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	first := step(1)
	if countLines(t, plannerRuns) != 1 || strings.Contains(first, "THIS WORK STARTED BEFORE") || !strings.Contains(first, "1. greeting.txt has hello.") {
		t.Fatalf("the first attempt: %d runs of the planner, instructions %q", countLines(t, plannerRuns), first)
	}
	second := step(2)
	if countLines(t, plannerRuns) != 1 {
		t.Fatalf("the planner ran %d times; the second attempt must use the plan that is there", countLines(t, plannerRuns))
	}
	if !strings.HasPrefix(second, "THIS WORK STARTED BEFORE") || !strings.Contains(second, "Write the greeting.") || !strings.Contains(second, "1. greeting.txt has hello.") {
		t.Fatalf("the instructions of the second attempt: %q", second)
	}
	// The tool calls of the attempt before are in the instructions.
	if !strings.Contains(second, "The earlier attempt did these tool calls") || !strings.Contains(second, `- edit_file {"path": "greeting.txt"}`) {
		t.Fatalf("the second attempt does not know the tool calls of the first: %q", second)
	}
	if !hasNote(fake.notes, "It uses the plan that is there") {
		t.Fatalf("notes = %q", fake.notes)
	}
	// A new entry of the step (a new work round) asks the planner again,
	// and it gets no list of tool calls of an earlier round.
	if third := step(1); countLines(t, plannerRuns) != 2 || strings.Contains(third, "THIS WORK STARTED BEFORE") || strings.Contains(third, "earlier attempt") {
		t.Fatalf("a new entry: %d runs of the planner, instructions %q", countLines(t, plannerRuns), third)
	}
}

func TestEarlierSteps(t *testing.T) {
	p := filepath.Join(t.TempDir(), "t.jsonl")
	lines := []string{`{"kind": "model_request", "step": 1}`, `{"kind": "tool_call", "name": "read_file", "arguments": "{\"path\": \"a.go\"}"}`,
		`not json`, `{"kind": "tool_result", "name": "read_file"}`}
	for i := 0; i < 50; i++ {
		lines = append(lines, fmt.Sprintf(`{"kind": "tool_call", "name": "bash", "arguments": "{\"command\": \"go test %d\"}"}`, i))
	}
	os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	got := earlierSteps(p, 40)
	if n := strings.Count(got, "\n") + 1; n != 40 || strings.Contains(got, "read_file") || !strings.HasSuffix(got, `go test 49"}`) {
		t.Fatalf("%d lines:\n%s", n, got)
	}
	if earlierSteps(filepath.Join(t.TempDir(), "missing"), 40) != "" {
		t.Fatal("a missing transcript gives lines")
	}
}
