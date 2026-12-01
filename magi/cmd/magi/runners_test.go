package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// TestRunnersCommand verifies that the runners command prints the gate
// field for each repository.
func TestRunnersCommand(t *testing.T) {
	release := "v1.2.3"
	t1 := time.UnixMilli(1770000000000).Format("15:04:05")
	t2 := time.UnixMilli(1770000060000).Format("15:04:05")

	f := &fakePages{
		runners: []magiapi.RunnerInfo{
			{
				Name:      "pi",
				Version:   "v1.2.3",
				Os:        "linux",
				Arch:      "arm64",
				Busy:      false,
				SeenMs:    1770000000000,
				Repos:     []string{"magi", "tools", "widgets"},
				Publishes: []string{"widgets"},
				RepoFacts: []magiapi.RepoFacts{
					{Name: "widgets", Gate: ptr("ci")},
					{Name: "magi", Gate: ptr("task")},
				},
			},
			{
				Name:        "studio",
				Version:     "v1.2.2",
				Os:          "darwin",
				Arch:        "arm64",
				Busy:        true,
				SeenMs:      1770000060000,
				Repos:       []string{"shop"},
				Publishes:   []string{},
				UpdateError: ptr("rolled back"),
				RepoFacts: []magiapi.RepoFacts{
					{Name: "shop", Gate: ptr("review")},
				},
			},
		},
		release: &release,
	}

	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))

	out := capture(t, func() error { return c.run("runners", nil) })

	want := "runner release: v1.2.3\n" +
		"pi               v1.2.3         linux/arm64  idle  seen " + t1 + "  repos magi,tools,widgets  publishes widgets  gates magi=task,tools=-,widgets=ci\n" +
		"studio           v1.2.2         darwin/arm64  busy  seen " + t2 + "  repos shop  publishes   gates shop=review\n" +
		"                 rolled back\n"

	if out != want {
		t.Fatalf("runners output mismatch\n got:\n%s\nwant:\n%s", out, want)
	}
}

// TestRunnersCommandEmptyPublishes verifies that an empty publishes list
// prints nothing after the field name.
func TestRunnersCommandEmptyPublishes(t *testing.T) {
	release := "v1.0.0"
	f := &fakePages{
		runners: []magiapi.RunnerInfo{
			{
				Name:      "x",
				Version:   "v1.0.0",
				Os:        "linux",
				Arch:      "amd64",
				Busy:      false,
				SeenMs:    1770000000000,
				Repos:     []string{"a"},
				Publishes: []string{},
				RepoFacts: []magiapi.RepoFacts{{Name: "a", Gate: ptr("ci")}},
			},
		},
		release: &release,
	}

	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))

	out := capture(t, func() error { return c.run("runners", nil) })

	if !strings.Contains(out, "publishes   gates a=ci") {
		t.Fatalf("missing empty publishes with gate: %q", out)
	}
}
