package compose

import (
	"context"
	"fmt"
	"strings"
	"testing"

	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// longFailingLog is a check log of 5000 lines. Line 1200 names the failing
// test and line 1201 is the file:line of the error. The last line is the
// FAIL line of the check script.
func longFailingLog() string {
	var b strings.Builder
	for i := 1; i < 5000; i++ {
		switch i {
		case 1200:
			b.WriteString("--- FAIL: TestX (0.01s)\n")
		case 1201:
			b.WriteString("    x_test.go:42: got 1, want 2\n")
		default:
			fmt.Fprintf(&b, "== go vet + test: module %d\n", i)
		}
	}
	b.WriteString("FAIL: go modules (database tests)\n")
	return b.String()
}

func TestShownCheckOutputKeepsTheFailingLines(t *testing.T) {
	log := longFailingLog()
	got := ShownCheckOutput(log, 6000)
	for _, want := range []string{"--- FAIL: TestX (0.01s)\n", "    x_test.go:42: got 1, want 2\n", "FAIL: go modules (database tests)\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("the shown output has no %q:\n%s", want, got)
		}
	}
	// The file:line is a failure line too: 3 lines of context come after
	// it. Then a mark for the lines up to the end part.
	if !strings.HasPrefix(got, "[... 1199 lines ...]\n--- FAIL: TestX (0.01s)\n    x_test.go:42: got 1, want 2\n"+
		"== go vet + test: module 1202\n== go vet + test: module 1203\n== go vet + test: module 1204\n[... 3596 lines ...]\n") {
		t.Fatalf("the start of the shown output:\n%s", got[:300])
	}
	if !strings.HasSuffix(got, log[len(log)-6000:]) {
		t.Fatalf("the shown output does not end with the end of the log")
	}
}

func TestShownCheckOutputWithNoFailureLineIsTheEnd(t *testing.T) {
	log := strings.Replace(strings.Replace(longFailingLog(), "--- FAIL: TestX", "--- PASS: TestX", 1), "x_test.go:42:", "x_test.go 42", 1)
	if got := ShownCheckOutput(log, 6000); got != log[len(log)-6000:] {
		t.Fatalf("the shown output is not the end of the log:\n%s", got[:300])
	}
	if got := ShownCheckOutput("FAIL: short\n", 6000); got != "FAIL: short\n" {
		t.Fatalf("a short output = %q", got)
	}
}

// The failure lines take at most n bytes, also when the log has many.
func TestShownCheckOutputLimitsTheFailingLines(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 5000; i++ {
		fmt.Fprintf(&b, "panic: failure number %d\n", i)
	}
	got := ShownCheckOutput(b.String(), 6000)
	if !strings.HasPrefix(got, "panic: failure number 0\n") || len(got) > 2*6000+100 {
		t.Fatalf("the shown output has %d bytes, start %q", len(got), got[:100])
	}
	if !strings.Contains(got, "[... ") {
		t.Fatalf("the shown output has no mark of the omitted lines")
	}
}

// failingCheckExecution runs a check command that fails with a long log.
type failingCheckExecution struct {
	checkExecution
	log string
}

func (f *failingCheckExecution) Exec(context.Context, executionapi.ExecRequest) (executionapi.ExecResult, error) {
	return executionapi.ExecResult{ExitCode: 1, Stdout: []byte(f.log), Stderr: []byte{}}, nil
}

// The check step of Magi sends the failing lines and the end of a long log
// back to the apprentice, and keeps the full log in the artifact.
func TestCheckShowsTheFailingLinesOfALongLog(t *testing.T) {
	log := longFailingLog()
	arts := &fakeArtifacts{body: map[string][]byte{}}
	sys, _, _ := adminEnv(t, Config{CheckCommand: "./tools/check.sh"}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ExecutionService": executionapi.ExecutionServiceOps(&failingCheckExecution{log: log}),
		"ArtifactService":  artifactsapi.ArtifactServiceOps(arts),
	})
	ctx := sys.AsService(context.Background())
	a := workflowapi.Assignment{Run: "run_1", Step: "check", Owner: "user:a@example.local", Vars: map[string]string{
		"repo": "magi", "title": "Fix the worker", "environment": "env_1", "workdir": "/work/repo", "branch": "magi/run_1"}}
	res, err := sys.check(ctx, a, func(string) {})
	if err != nil || res.Outcome != "fail-checks" {
		t.Fatalf("%+v, %v", res, err)
	}
	shown := res.Outputs["check_output"]
	for _, want := range []string{"--- FAIL: TestX (0.01s)", "x_test.go:42: got 1, want 2", "FAIL: go modules (database tests)", "[... 1199 lines ...]"} {
		if !strings.Contains(shown, want) {
			t.Fatalf("check_output has no %q:\n%s", want, shown)
		}
	}
	full, err := sys.taskOutput(ctx, workflowapi.Run{Id: "run_1", Vars: res.Outputs}, "check.output", 1<<20)
	if err != nil || full.Text != log {
		t.Fatalf("the check.output artifact is not the full log: %d bytes, %v", len(full.Text), err)
	}
}

// The task text of a task with a failed check shows the failing lines of
// the stored check output and its end.
func TestTaskStatusShowsTheFailingLinesOfTheCheck(t *testing.T) {
	// The services of eventEnv and an artifact store.
	w := &turnWorld{keys: map[string]string{}, runs: map[string]workflowapi.Run{}}
	wf := &eventWorkflow{turnWorkflow: turnWorkflow{w: w}, byID: map[string]*workflowapi.Run{}}
	arts := &fakeArtifacts{body: map[string][]byte{}}
	sys, _, _ := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ConversationService": safeOps(conversationapi.ConversationServiceOps(w)),
		"WorkflowService":     safeOps(workflowapi.WorkflowServiceOps(wf)),
		"ArtifactService":     artifactsapi.ArtifactServiceOps(arts),
	})
	ctx := sys.AsService(context.Background())
	run := stepRun(sys, wf, "run_1", "running", "work", map[string]string{"check.output": putArtifact(t, arts, "text/plain", longFailingLog())})
	failed := "fail-checks"
	run.History = []workflowapi.StepState{{Step: "check", Attempt: 1, Status: "done", Outcome: &failed}}

	gate := &toolTurn{a: taskStep(sys, "run_1", 0), as: conversationLens{person: turnOwner, persona: Engineering},
		utt: conversationapi.Utterance{Id: "utt_1", Stream: "str_1"}, ts: &turnState{pages: map[string]bool{}}, tools: profiles[Engineering].tools}
	out := sys.toolGate(ctx, gate, "task_status", map[string]string{"task": "run_1"}).Out
	for _, want := range []string{"Failing lines and end of the last check output:\n[... 1199 lines ...]\n--- FAIL: TestX (0.01s)\n    x_test.go:42: got 1, want 2\n",
		"FAIL: go modules (database tests)"} {
		if !strings.Contains(out, want) {
			t.Fatalf("task_status has no %q:\n%s", want, out)
		}
	}
}
