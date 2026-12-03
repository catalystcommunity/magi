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
