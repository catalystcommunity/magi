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
// field for each repository, and whether each runner can publish (its
// token has the scope magi:publish).
func TestRunnersCommand(t *testing.T) {
	release := "v1.2.3"
	started := ptr(uint64(time.Now().Add(-12 * time.Second).UnixMilli()))
	t1 := time.UnixMilli(1770000000000).Format("15:04:05")
	t2 := time.UnixMilli(1770000060000).Format("15:04:05")

	f := &fakePages{
		runners: []magiapi.RunnerInfo{
			{
				Name:       "pi",
				Version:    "v1.2.3",
				Os:         "linux",
				Arch:       "arm64",
				Busy:       false,
				SeenMs:     1770000000000,
				Repos:      []string{"magi", "tools", "widgets"},
				Publishes:  []string{"widgets"},
				CanPublish: true,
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
		started: started,
	}

	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))

	out := capture(t, func() error { return c.run("runners", nil) })

	want := "runner release: v1.2.3\n" +
		"pi               v1.2.3         linux/arm64  idle  seen " + t1 + "  repos magi,tools,widgets  publishes widgets  can publish yes  gates magi=task,tools=-,widgets=ci\n" +
		"studio           v1.2.2         darwin/arm64  busy  seen " + t2 + "  repos shop  publishes   can publish no  gates shop=review\n" +
		"                 rolled back\n"

	if out != want {
		t.Fatalf("runners output mismatch\n got:\n%s\nwant:\n%s", out, want)
	}
}

// TestRunnersCommandEmptyPublishes verifies that an empty publishes list
// prints nothing after the field name.
func TestRunnersCommandEmptyPublishes(t *testing.T) {
	release := "v1.0.0"
	started := ptr(uint64(time.Now().Add(-12 * time.Second).UnixMilli()))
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
		started: started,
	}

	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))

	out := capture(t, func() error { return c.run("runners", nil) })

	if !strings.Contains(out, "publishes   can publish no  gates a=ci") {
		t.Fatalf("missing empty publishes with gate: %q", out)
	}
}

// TestRunnersCommandNoRunners verifies the output when no runners are
// connected and Magi started recently.
func TestRunnersCommandNoRunners(t *testing.T) {
	release := "v1.0.0"
	now := time.Now()
	started := ptr(uint64(now.Add(-12 * time.Second).UnixMilli()))
	f := &fakePages{
		runners: []magiapi.RunnerInfo{},
		release: &release,
		started: started,
	}

	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))

	out := capture(t, func() error { return c.run("runners", nil) })

	want := "runner release: v1.0.0\n" +
		"No runners are connected yet. Magi started 12 seconds ago. Runners say hello every 15 seconds. Look again in a moment.\n"
	if out != want {
		t.Fatalf("runners output mismatch\n got:\n%s\nwant:\n%s", out, want)
	}
}

// TestNoRunnersText verifies the helper noRunners with a fixed now.
func TestNoRunnersText(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)

	// nil started: no age info.
	if got := noRunners(nil, now); got != "No runners are connected." {
		t.Fatalf("nil started: %q", got)
	}

	// 29900 ms before now: 29 seconds, with "yet" text.
	s29 := ptr(uint64(now.Add(-29900 * time.Millisecond).UnixMilli()))
	got := noRunners(s29, now)
	want := "No runners are connected yet. Magi started 29 seconds ago. Runners say hello every 15 seconds. Look again in a moment."
	if got != want {
		t.Fatalf("29s: got %q, want %q", got, want)
	}

	// 30000 ms before now: 30 seconds, no "yet" text.
	s30 := ptr(uint64(now.Add(-30000 * time.Millisecond).UnixMilli()))
	got = noRunners(s30, now)
	want = "No runners are connected. Magi started 30 seconds ago. Runners say hello every 15 seconds."
	if got != want {
		t.Fatalf("30s: got %q, want %q", got, want)
	}
}
