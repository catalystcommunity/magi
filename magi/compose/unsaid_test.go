package compose

import (
	"slices"
	"strings"
	"testing"
)

// The persona closed a Longhouse task, and its reply spoke only of a
// queue: the change is unsaid. A reply that names the record says it.
func TestUnsaidChanges(t *testing.T) {
	closed := map[string]any{"tool": "update_longhouse_task", "result": "Changed: magi runners shows the gate of each repository [done] for Jamie id 01a2\n  In the magi repository, th"}
	added := map[string]any{"tool": "add_longhouse_task", "result": "Created: Remove the test check that tests nothing [open] for Jamie in Magi polish id 01a3"}
	queue := map[string]any{"tool": "start_task_queue", "result": "Queue run_1 started for the Longhouse project \"Magi polish\": 3 open tasks."}
	notes := map[string]any{"tool": "remember", "by": "note-taker", "result": "Created: Magi knows-from hellos [open]"}
	refused := map[string]any{"tool": "update_longhouse_task", "refused": true, "result": "Changed: Something else [done]"}
	calls := []map[string]any{closed, added, queue, notes, refused}

	got := unsaid("The queue for Magi polish is already running (run_1).", calls)
	want := []string{"Changed: magi runners shows the gate of each repository [done] for Jamie id 01a2",
		"Created: Remove the test check that tests nothing [open] for Jamie in Magi polish id 01a3"}
	if !slices.Equal(got, want) {
		t.Fatalf("unsaid = %q", got)
	}
	// A reply that names both records, also in other words (two thirds of
	// the long words of a title).
	for _, reply := range []string{
		`I closed "magi runners shows the gate of each repository" and added "Remove the test check that tests nothing".`,
		"Done: the magi runners gate task for each repository is closed, and I added a task to remove the test check that tests nothing.",
	} {
		if got := unsaid(reply, calls); len(got) != 0 {
			t.Errorf("%q: unsaid %q", reply, got)
		}
	}
	// Some words of a long title are not enough.
	if got := unsaid("I closed the gate task.", []map[string]any{closed}); len(got) != 1 {
		t.Errorf("a few words named it: %q", got)
	}
	// The correction lists at most three changes; the line that Magi adds
	// is no check note, so the history keeps it.
	note := unsaidNote([]string{"Changed: a [done]", "Changed: b [done]", "Changed: c [done]", "Changed: d [done]", "Changed: e [done]"})
	if !strings.Contains(note, "c [done]; and 2 more") || strings.Contains(note, "d [done]") {
		t.Errorf("note = %q", note)
	}
	if line := alsoDone([]string{"Changed: a [done]"}); checkNote.MatchString(line) || !strings.Contains(line, "(Also done: Changed: a [done])") {
		t.Errorf("also done = %q", line)
	}
}
