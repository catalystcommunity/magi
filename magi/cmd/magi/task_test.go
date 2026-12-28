package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
)

func TestTaskCommandShowsThePullRequest(t *testing.T) {
	f := &fakePages{
		task: magiapi.Task{
			Id:          "run_1",
			Kind:        "code-change",
			Title:       "Add the list",
			Status:      "waiting",
			CurrentStep: "pr-wait",
			Branch:      ptr("magi/run_1"),
			PullRequest: ptr("https://github.com/o/r/pull/7"),
			WaitingFor:  ptr("Merge it there."),
			Decisions:   []string{"check", "merged"},
			Error:       ptr("one check failed"),
			Steps:       []magiapi.TaskStep{},
			Refs:        []magiapi.Ref{},
		},
	}
	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))

	out := capture(t, func() error { return c.run("task", []string{"run_1"}) })
	want := "run_1  Add the list\n" +
		"  status waiting, step pr-wait, branch magi/run_1\n" +
		"  pull request: https://github.com/o/r/pull/7\n" +
		"  waiting for a decision (check, merged): Merge it there.\n" +
		"  error: one check failed\n"
	if out != want {
		t.Fatalf("task output mismatch\n got:\n%q\nwant:\n%q", out, want)
	}

	// Without a pull request, the line is absent.
	f.task.PullRequest = nil
	out = capture(t, func() error { return c.run("task", []string{"run_1"}) })
	if strings.Contains(out, "pull request") {
		t.Fatalf("task output should not contain pull request line: %q", out)
	}
}

func TestTaskCommandShowsTheTaskOfTheMergeWait(t *testing.T) {
	f := &fakePages{
		task: magiapi.Task{
			Id:          "run_2",
			Kind:        "code-change",
			Title:       "Add the list",
			Status:      "waiting",
			CurrentStep: "merge-wait",
			Branch:      ptr("magi/run_2"),
			MergeAfter:  ptr("run_1"),
			PullRequest: ptr("https://github.com/o/r/pull/7"),
			WaitingFor:  ptr("Another task holds the repository."),
			Decisions:   []string{"check", "stop"},
			Steps:       []magiapi.TaskStep{},
			Refs:        []magiapi.Ref{},
		},
	}
	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))

	// At merge-wait with merge.after set, the waits-for line appears.
	out := capture(t, func() error { return c.run("task", []string{"run_2"}) })
	want := "run_2  Add the list\n" +
		"  status waiting, step merge-wait, branch magi/run_2\n" +
		"  waits for task run_1 to reach the default branch\n" +
		"  pull request: https://github.com/o/r/pull/7\n" +
		"  waiting for a decision (check, stop): Another task holds the repository.\n"
	if out != want {
		t.Fatalf("task output mismatch\n got:\n%q\nwant:\n%q", out, want)
	}

	// When the run does not wait at merge-wait, the line is absent.
	f.task.Status = "running"
	f.task.CurrentStep = "merge-turn"
	out = capture(t, func() error { return c.run("task", []string{"run_2"}) })
	if strings.Contains(out, "waits for task") {
		t.Fatalf("task output should not contain waits-for line: %q", out)
	}

	// At a different waiting step, the line is absent.
	f.task.Status = "waiting"
	f.task.CurrentStep = "review"
	out = capture(t, func() error { return c.run("task", []string{"run_2"}) })
	if strings.Contains(out, "waits for task") {
		t.Fatalf("task output should not contain waits-for line: %q", out)
	}

	// At merge-wait with no merge.after, the line is absent.
	f.task.Status = "waiting"
	f.task.CurrentStep = "merge-wait"
	f.task.MergeAfter = nil
	out = capture(t, func() error { return c.run("task", []string{"run_2"}) })
	if strings.Contains(out, "waits for task") {
		t.Fatalf("task output should not contain waits-for line: %q", out)
	}
}

func TestTaskCommandShowsTheTaskOfTheRebuildWait(t *testing.T) {
	f := &fakePages{
		task: magiapi.Task{
			Id:          "run_2",
			Kind:        "code-change",
			Title:       "Add the list",
			Status:      "waiting",
			CurrentStep: "rebuild-wait",
			Branch:      ptr("magi/run_2"),
			MergeAfter:  ptr("run_1"),
			PullRequest: ptr("https://github.com/o/r/pull/7"),
			WaitingFor:  ptr("Another task holds the repository."),
			Decisions:   []string{"check", "stop"},
			Steps:       []magiapi.TaskStep{},
			Refs:        []magiapi.Ref{},
		},
	}
	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))

	// At rebuild-wait with merge.after set, the waits-for line appears.
	out := capture(t, func() error { return c.run("task", []string{"run_2"}) })
	want := "run_2  Add the list\n" +
		"  status waiting, step rebuild-wait, branch magi/run_2\n" +
		"  waits for task run_1 to reach the default branch\n" +
		"  pull request: https://github.com/o/r/pull/7\n" +
		"  waiting for a decision (check, stop): Another task holds the repository.\n"
	if out != want {
		t.Fatalf("task output mismatch\n got:\n%q\nwant:\n%q", out, want)
	}

	// When the run does not wait at rebuild-wait, the line is absent.
	f.task.Status = "running"
	f.task.CurrentStep = "rebuild-turn"
	out = capture(t, func() error { return c.run("task", []string{"run_2"}) })
	if strings.Contains(out, "waits for task") {
		t.Fatalf("task output should not contain waits-for line: %q", out)
	}

	// At a different waiting step, the line is absent.
	f.task.Status = "waiting"
	f.task.CurrentStep = "review"
	out = capture(t, func() error { return c.run("task", []string{"run_2"}) })
	if strings.Contains(out, "waits for task") {
		t.Fatalf("task output should not contain waits-for line: %q", out)
	}

	// At rebuild-wait with no merge.after, the line is absent.
	f.task.Status = "waiting"
	f.task.CurrentStep = "rebuild-wait"
	f.task.MergeAfter = nil
	out = capture(t, func() error { return c.run("task", []string{"run_2"}) })
	if strings.Contains(out, "waits for task") {
		t.Fatalf("task output should not contain waits-for line: %q", out)
	}
}

// A failed step shows the end of its output: the last 40 lines, and how
// to see the rest. -full shows all lines. A step with no output shows
// only its notes.
func TestTaskCommandShowsTheOutputOfAFailedStep(t *testing.T) {
	var lines []string
	for i := 1; i <= 45; i++ {
		lines = append(lines, fmt.Sprintf("line %d", i))
	}
	f := &fakePages{
		task: magiapi.Task{
			Id: "run_3", Kind: "code-change", Title: "Change the controller", Status: "build-failed", CurrentStep: "cleanup",
			Steps: []magiapi.TaskStep{
				{Step: "merge", Status: "done", Outcome: ptr("build-failed"), Notes: []string{"Building magi-server."},
					Output: ptr(strings.Join(lines, "\n") + "\n")},
				{Step: "cleanup", Status: "done", Outcome: ptr("done"), Notes: []string{}},
			},
			Refs: []magiapi.Ref{},
		},
	}
	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))

	out := capture(t, func() error { return c.run("task", []string{"run_3"}) })
	want := "  - merge    done      build-failed\n" +
		"      Building magi-server.\n" +
		"      output (the last 40 lines; magi task -full run_3 shows 5 more):\n" +
		"      | line 6\n"
	if !strings.Contains(out, want) || !strings.Contains(out, "      | line 45\n  - cleanup") || strings.Contains(out, "| line 5\n") {
		t.Fatalf("task output:\n%s", out)
	}
	if n := strings.Count(out, "      | "); n != 40 {
		t.Fatalf("%d output lines, want 40:\n%s", n, out)
	}

	out = capture(t, func() error { return c.run("task", []string{"-full", "run_3"}) })
	if !strings.Contains(out, "      output:\n      | line 1\n") || strings.Count(out, "      | ") != 45 {
		t.Fatalf("task -full output:\n%s", out)
	}

	f.task.Steps[0].Output = nil
	out = capture(t, func() error { return c.run("task", []string{"run_3"}) })
	if strings.Contains(out, "output") {
		t.Fatalf("a step with no output:\n%s", out)
	}
}

// RetryRelease of the fake starts the release of its task again, and
// refuses an other task as Magi refuses a task in an other state.
func (f *fakePages) RetryRelease(_ context.Context, r magiapi.RetryReleaseRequest) (magiapi.Task, error) {
	f.got = append(f.got, r.Task)
	if r.Task != f.task.Id {
		return magiapi.Task{}, rpc.Conflict("task %s did not end (status waiting, step review); retry-release starts only a task whose release failed", r.Task)
	}
	t := f.task
	t.Status, t.CurrentStep = "running", "retry-turn"
	return t, nil
}

// retry-release starts the release of a task again and prints the task.
// A refusal prints the reason of Magi.
func TestRetryReleaseCommand(t *testing.T) {
	f := &fakePages{task: magiapi.Task{Id: "run_1", Kind: "code-change", Title: "Add the list", Status: "release-rolled-back",
		CurrentStep: "", Branch: ptr("task/run_1"), Steps: []magiapi.TaskStep{}, Refs: []magiapi.Ref{}}}
	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))

	out := capture(t, func() error { return c.run("retry-release", []string{"run_1"}) })
	want := "run_1  Add the list\n  status running, step retry-turn, branch task/run_1\n"
	if out != want || len(f.got) != 1 || f.got[0] != "run_1" {
		t.Fatalf("output %q (want %q), asked %v", out, want, f.got)
	}
	err := c.run("retry-release", []string{"run_2"})
	if err == nil || !strings.Contains(err.Error(), "retry-release starts only a task whose release failed") {
		t.Fatalf("refusal: %v", err)
	}
	if err := c.run("retry-release", nil); err == nil || err.Error() != "retry-release ID" {
		t.Fatalf("no id: %v", err)
	}
}

func (f *fakePages) StartStudy(_ context.Context, r magiapi.StartStudyRequest) (magiapi.Task, error) {
	f.studies = append(f.studies, r)
	return magiapi.Task{Id: "run_study", Kind: "study", Title: "Study of " + r.Repo, Status: "running", Steps: []magiapi.TaskStep{}, Refs: []magiapi.Ref{}}, nil
}

// study starts a study and prints the task id; -readers is a list
// separated by commas.
func TestStudyCommand(t *testing.T) {
	f := &fakePages{}
	c := jsonCLI(t, f)
	out := capture(t, func() error {
		return c.run("study", []string{"shop", "-readers", "user:kim@example.local, group:family,"})
	})
	if out != "run_study\n" {
		t.Fatalf("output = %q", out)
	}
	if len(f.studies) != 1 || f.studies[0].Repo != "shop" || strings.Join(f.studies[0].Readers, " ") != "user:kim@example.local group:family" {
		t.Fatalf("requests = %+v", f.studies)
	}
	// With no -readers, the request has none: Magi makes the caller the reader.
	capture(t, func() error { return c.run("study", []string{"shop"}) })
	if len(f.studies) != 2 || f.studies[1].Readers != nil {
		t.Fatalf("requests = %+v", f.studies)
	}
	for _, args := range [][]string{nil, {"-readers", "user:kim@example.local"}, {"shop", "garden"}} {
		if err := c.run("study", args); err == nil || err.Error() != "study REPO [-readers a,b,...]" {
			t.Errorf("study %q: %v", args, err)
		}
	}
	if len(f.studies) != 2 {
		t.Fatalf("a bad command started a study: %+v", f.studies)
	}
}
