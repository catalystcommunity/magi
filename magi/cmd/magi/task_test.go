package main

import (
	"context"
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
