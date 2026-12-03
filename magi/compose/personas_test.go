package compose

import (
	"context"
	"strings"
	"testing"

	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
)

func TestTaskStatusTellsTheMergeWaitTarget(t *testing.T) {
	sys, _, wf := eventEnv(t, nil)
	ctx := sys.AsService(context.Background())

	// run_hold is running at step release (not merge-wait).
	stepRun(sys, wf, "run_hold", "running", "release", map[string]string{turnHeld: "magi"})

	// run_wait is at merge-wait, waiting for run_hold.
	wait := stepRun(sys, wf, "run_wait", "waiting", "merge-wait", map[string]string{"merge.after": "run_hold"})

	status := func(id string) string {
		a := taskStep(sys, id, 0)
		gate := &toolTurn{a: a, as: conversationLens{person: turnOwner, persona: Engineering}, utt: conversationapi.Utterance{Id: "utt_1", Stream: "str_1"}, ts: &turnState{pages: map[string]bool{}}, tools: profiles[Engineering].tools}
		return sys.toolGate(ctx, gate, "task_status", map[string]string{"task": id}).Out
	}

	// Check 1: merge-wait with merge.after set gives the line exactly once.
	out := status("run_wait")
	expected := "The task waits for the task run_hold of the same repository to reach the default branch, and it merges after it; no decision is necessary."
	if c := strings.Count(out, expected); c != 1 {
		t.Fatalf("expected %q exactly once, found %d times", expected, c)
	}

	// Check 2: the line ends with "; no decision is necessary."
	if !strings.HasSuffix(expected, "; no decision is necessary.") {
		t.Fatalf("expected line does not end with the decision clause")
	}

	// Check 4: the text starts with the task header and contains the other expected parts.
	if !strings.HasPrefix(out, "Task run_wait \"Fix the worker\": waiting, step merge-wait.") {
		t.Fatalf("task header mismatch: %s", out)
	}
	if !strings.Contains(out, "Waits for the person:") {
		t.Fatal("missing Waits for the person")
	}
	if !strings.Contains(out, "Decisions: check, stop.") {
		t.Fatal("missing Decisions")
	}

	// Check 6: merge-wait with empty merge.after gives no new line.
	wait.Vars["merge.after"] = ""
	out2 := status("run_wait")
	if strings.Contains(out2, "to reach the default branch") {
		t.Fatalf("empty merge.after should not have the new line: %s", out2)
	}

	// Wrong step: run_wait at cleanup with merge.after set gives no new line.
	wait.CurrentStep, wait.Status = "cleanup", "running"
	wait.Vars["merge.after"] = "run_hold"
	out3 := status("run_wait")
	if strings.Contains(out3, "to reach the default branch") {
		t.Fatalf("cleanup step should not have the new line: %s", out3)
	}

	// Wrong task: run_hold at running/release should not have the new line.
	out4 := status("run_hold")
	if strings.Contains(out4, "to reach the default branch") {
		t.Fatalf("run_hold should not have the new line: %s", out4)
	}
}
