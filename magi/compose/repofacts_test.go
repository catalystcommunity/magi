package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
)

const conventional = `^(feat|fix|docs|style|refactor|test|chore|ci)(\([a-z0-9-]+\))?: \S`

func widgetsFacts() magiapi.RepoFacts {
	return magiapi.RepoFacts{Name: "widgets", Description: ptr("The widgets shop: a Go API and a web app."),
		TitlePattern: ptr(conventional), TitleRule: ptr("A conventional commit subject, for example \"fix: remove the gap\".")}
}

// A runner tells the facts of its repositories in its hello, and
// list-runners gives them back: through the real HTTP transport.
func TestRunnerTellsRepoFacts(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	tok := func(sub, kind string, scopes ...string) context.Context {
		s, err := iss.Issue(authn.Principal{Subject: sub, Kind: kind, Scopes: scopes}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return rpc.WithToken(context.Background(), s)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	asrv := &rpc.Server{Verifier: ver, Log: log}
	asrv.Register("ArtifactService", artifactsapi.ArtifactServiceOps(&fakeArtifacts{body: map[string][]byte{}}))
	ah := httptest.NewServer(rpc.Mux(asrv, nil))
	t.Cleanup(ah.Close)
	svcTok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"artifacts:act-as"}}, time.Hour)
	sys := New(Config{Artifacts: ah.URL, ServiceToken: tokens.Static(svcTok)}, nil, log)
	srv := &rpc.Server{Verifier: ver, Log: log}
	srv.Register("MagiService", magiapi.MagiServiceOps(&Service{S: sys}))
	srv.Register("RunnerService", magiapi.RunnerServiceOps(&Runners{S: sys}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	rc := magiapi.NewRunnerClient(rpc.NewClient(h.URL, nil))
	mc := magiapi.NewMagiClient(rpc.NewClient(h.URL, nil))

	long := strings.Repeat("word ", 200)
	_, err := rc.Hello(tok("runner:r1", authn.KindService, ScopeRunner), magiapi.RunnerHelloRequest{Version: "v1", Os: "linux", Arch: "amd64",
		Repos: []string{"magi", "widgets", "tools"}, Publishes: []string{"magi"}, Status: ptr("update waiting: 2 runs in flight"), RepoFacts: []magiapi.RepoFacts{
			widgetsFacts(),
			{Name: "tools", Description: &long, TitlePattern: ptr("(")},
			{Name: "other", Description: ptr("A repository that the runner does not have.")},
		}})
	if err != nil {
		t.Fatal(err)
	}
	res, err := mc.ListRunners(tok("user:a@example.local", authn.KindUser), magiapi.ListRunnersRequest{})
	if err != nil || len(res.Runners) != 1 {
		t.Fatalf("%+v, %v", res, err)
	}
	// The runners list tells why the runner waits.
	if st := deref(res.Runners[0].Status); st != "update waiting: 2 runs in flight" {
		t.Fatalf("status = %q", st)
	}
	facts := map[string]magiapi.RepoFacts{}
	for _, f := range res.Runners[0].RepoFacts {
		facts[f.Name] = f
	}
	if w := facts["widgets"]; deref(w.Description) != "The widgets shop: a Go API and a web app." || deref(w.TitlePattern) != conventional || !strings.Contains(deref(w.TitleRule), "conventional") {
		t.Fatalf("widgets = %+v", w)
	}
	// A long text is cut, and a pattern that is no regular expression is
	// not kept.
	if tl := facts["tools"]; len(deref(tl.Description)) > repoFactsMax+3 || deref(tl.Description) == "" || tl.TitlePattern != nil {
		t.Fatalf("tools = %+v", tl)
	}
	if _, ok := facts["other"]; ok {
		t.Fatal("Magi kept facts of a repository that the runner does not have")
	}
}

func factsSystem(default_ string, runners ...magiapi.RunnerInfo) *System {
	s := &System{Cfg: Config{Runner: default_, Repo: "magi"}}
	for _, r := range runners {
		r.SeenMs = uint64(time.Now().UnixMilli())
		s.fleet.seen(r)
	}
	return s
}

// The title of a task must agree with the rule of its repository. The
// error tells the rule, so that a model can give a title that agrees.
func TestTitleRuleOfARepository(t *testing.T) {
	s := factsSystem("studio", magiapi.RunnerInfo{Name: "studio", Repos: []string{"magi", "widgets"}, RepoFacts: []magiapi.RepoFacts{widgetsFacts()}})
	if err := s.titleRule("widgets", "fix: remove the gap between the blocks"); err != nil {
		t.Fatal(err)
	}
	err := s.titleRule("widgets", "Remove the gap between the blocks")
	if err == nil || !strings.Contains(err.Error(), "did not start") || !strings.Contains(err.Error(), `for example "fix: remove the gap"`) {
		t.Fatalf("err = %v", err)
	}
	// A repository with no rule takes each title.
	if err := s.titleRule("magi", "Remove the gap"); err != nil {
		t.Fatal(err)
	}
	// With a pattern and no words for it, the error gives the pattern.
	s = factsSystem("studio", magiapi.RunnerInfo{Name: "studio", Repos: []string{"widgets"}, RepoFacts: []magiapi.RepoFacts{{Name: "widgets", TitlePattern: ptr(`^fix: `)}}})
	if err := s.titleRule("widgets", "x"); err == nil || !strings.Contains(err.Error(), "^fix: ") {
		t.Fatalf("err = %v", err)
	}
}

// A persona turn gets the repositories when there is more than one.
func TestRepoContext(t *testing.T) {
	one := factsSystem("studio", magiapi.RunnerInfo{Name: "studio", Repos: []string{"magi"}})
	if c := one.repoContext(); c != "" {
		t.Fatalf("one repository: %q", c)
	}
	two := factsSystem("studio",
		magiapi.RunnerInfo{Name: "pi", Repos: []string{"magi"}},
		magiapi.RunnerInfo{Name: "studio", Repos: []string{"magi", "widgets"}, RepoFacts: []magiapi.RepoFacts{widgetsFacts()}})
	want := "- magi\n- widgets: The widgets shop: a Go API and a web app. Rule for the title of a task: A conventional commit subject, for example \"fix: remove the gap\".\n"
	if c := two.repoContext(); c != want {
		t.Fatalf("context = %q", c)
	}
}

// The gate of a task is the rule of its repository on the runner that
// publishes it, or what the task asks for when the repository permits it.
func TestGateOfATask(t *testing.T) {
	shop := widgetsFacts()
	shop.Gate, shop.Gates = ptr("review"), []string{"task", "review", "ci"}
	s := factsSystem("pi",
		// This runner does work in the repository and knows nothing of its
		// pull requests.
		magiapi.RunnerInfo{Name: "pi", Repos: []string{"magi", "widgets"}, RepoFacts: []magiapi.RepoFacts{{Name: "widgets", Gate: ptr("task"), Gates: []string{"task"}}}},
		magiapi.RunnerInfo{Name: "studio", Repos: []string{"magi", "widgets"}, Publishes: []string{"magi", "widgets"},
			RepoFacts: []magiapi.RepoFacts{shop, {Name: "magi", Gate: ptr("task"), Gates: []string{"task", "review"}}}})
	for _, c := range []struct{ repo, asked, want, err string }{
		{"widgets", "", "review", ""},
		{"widgets", "ci", "ci", ""},
		{"widgets", "task", "task", ""},
		{"magi", "", "task", ""},
		{"magi", "review", "review", ""},
		{"magi", "ci", "", "the repository magi does not permit the approval \"ci\" (it permits task, review)"},
		{"widgets", "sometimes", "", "is not known"},
	} {
		got, err := s.taskGate("studio", c.repo, c.asked)
		if got != c.want || (err == nil) != (c.err == "") || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s %q: %q, %v", c.repo, c.asked, got, err)
		}
	}
	// With no runner that tells a gate, the task ends at its review step.
	if got, err := s.taskGate("", "magi", ""); got != "" || err != nil {
		t.Errorf("no publisher: %q, %v", got, err)
	}
	// The persona reads the gate of the runner that publishes.
	if g := s.repoGate("widgets"); g != "review" {
		t.Errorf("gate of widgets = %q", g)
	}
	if c := s.repoContext(); !strings.Contains(c, "Approval: a person reviews the pull request of a change on the forge of the repository (GitHub or VCSStar).") ||
		!strings.Contains(c, "- magi Approval: a person approves a change in Magi, at the review step of the task.") {
		t.Errorf("context = %q", c)
	}
	// A gate that Magi does not know is not kept.
	kept := keepRepoFacts([]magiapi.RepoFacts{{Name: "widgets", Gate: ptr("vote"), Gates: []string{"vote", "ci"}}}, []string{"widgets"})
	if kept[0].Gate != nil || !slices.Equal(kept[0].Gates, []string{"ci"}) {
		t.Errorf("kept = %+v", kept[0])
	}
}

// Only the words of the person make the checks the only gate of a change.
func TestSaysChecksApprove(t *testing.T) {
	for text, want := range map[string]bool{
		"Fix the footer of the shop, PR that through CI and tell me when it's deployed.": true,
		"Fix the typo and merge it when the tests pass.":                                 true,
		"Fix the typo. No review needed.":                                                true,
		"Fix the typo, I don't need to review this one.":                                 true,
		"Fix the typo and auto-merge it.":                                                true,
		"Fix the typo without my approval.":                                              true,
		"Fix the typo in the footer of the shop.":                                        false,
		"Please make the product cards a little wider.":                                  false,
		"Review the cart code and fix what you find.":                                    false,
	} {
		if got := saysChecksApprove(text); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}

// With no runner in the call, the default runner does the work when it
// has the repository. When it has not, a runner that has it does the
// work, and with no such runner the error names the repositories.
func TestChooseRunnerByRepository(t *testing.T) {
	s := factsSystem("studio",
		magiapi.RunnerInfo{Name: "studio", Repos: []string{"magi"}},
		magiapi.RunnerInfo{Name: "mac", Repos: []string{"magi", "widgets"}})
	for repo, want := range map[string]string{"magi": "studio", "widgets": "mac"} {
		if got, err := s.chooseRunner("", repo); err != nil || got != want {
			t.Fatalf("%s: %q, %v", repo, got, err)
		}
	}
	if _, err := s.chooseRunner("", "gadgets"); err == nil || !strings.Contains(err.Error(), "The repositories are: magi, widgets") {
		t.Fatalf("err = %v", err)
	}
	// The default runner is not connected now: it keeps the task.
	away := factsSystem("studio", magiapi.RunnerInfo{Name: "mac", Repos: []string{"widgets"}})
	if got, err := away.chooseRunner("", "magi"); err != nil || got != "studio" {
		t.Fatalf("%q, %v", got, err)
	}
}

func TestDescribeRunnersShowsRepositories(t *testing.T) {
	got := describeRunners([]magiapi.RunnerInfo{{Name: "studio", Os: "linux", Arch: "amd64", Version: "v1", Repos: []string{"magi", "widgets"}, Publishes: []string{"magi"}, CanPublish: true}}, time.Time{}, time.Now())
	if want := "- studio: linux/amd64, idle, version v1. Repositories: magi (publishes), widgets\n"; got != want {
		t.Fatalf("%q", got)
	}
	// A runner whose token has no scope magi:publish does not publish, also
	// when its configuration can push.
	got = describeRunners([]magiapi.RunnerInfo{{Name: "pi", Os: "linux", Arch: "arm64", Version: "v1", Repos: []string{"magi"}, Publishes: []string{"magi"}}}, time.Time{}, time.Now())
	if want := "- pi: linux/arm64, idle, version v1. Repositories: magi (cannot publish: its token has no scope magi:publish)\n"; got != want {
		t.Fatalf("%q", got)
	}
	// A runner whose update waits tells why.
	got = describeRunners([]magiapi.RunnerInfo{{Name: "studio", Os: "linux", Arch: "amd64", Version: "v1", Busy: true, Status: ptr("update waiting: 2 runs in flight")}}, time.Time{}, time.Now())
	if want := "- studio: linux/amd64, busy (update waiting: 2 runs in flight), version v1\n"; got != want {
		t.Fatalf("%q", got)
	}
}

// TestNoRunnersRightAfterStart checks the text when Magi started less than
// 30 seconds ago and no runner said hello.
func TestNoRunnersRightAfterStart(t *testing.T) {
	now := time.Now()
	s := factsSystem("studio")
	s.started = now.Add(-12 * time.Second)
	got, _ := s.describeSystem(context.Background(), "user:kim@example.local", "runners", "", now)
	want := "No runners are connected yet. Magi started 12 seconds ago. Runners say hello every 15 seconds. Look again in a moment."
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// At T+29.9s the text has "Magi started 29 seconds ago".
	now2 := time.Now().Add(-29*time.Second - 900*time.Millisecond)
	s2 := factsSystem("studio")
	s2.started = now2.Add(-29*time.Second - 900*time.Millisecond)
	got2, _ := s2.describeSystem(context.Background(), "user:kim@example.local", "runners", "", now2)
	want2 := "No runners are connected yet. Magi started 29 seconds ago. Runners say hello every 15 seconds. Look again in a moment."
	if got2 != want2 {
		t.Fatalf("got %q, want %q", got2, want2)
	}
}

// TestNoRunnersLaterKeepsText checks the text when Magi has run for 30
// seconds or more, or when started is zero.
func TestNoRunnersLaterKeepsText(t *testing.T) {
	now := time.Now()
	// At exactly 30s the old text is used.
	s := factsSystem("studio")
	s.started = now.Add(-30 * time.Second)
	got, _ := s.describeSystem(context.Background(), "user:kim@example.local", "runners", "", now)
	want := "No runners are connected. Tasks run on Magi itself."
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// At 10 minutes the old text is the same.
	s2 := factsSystem("studio")
	s2.started = now.Add(-10 * time.Minute)
	got2, _ := s2.describeSystem(context.Background(), "user:kim@example.local", "runners", "", now)
	if got2 != want {
		t.Fatalf("got %q, want %q", got2, want)
	}
	// A zero started (New did not make it) gives the old text.
	s3 := &System{}
	got3, _ := s3.describeSystem(context.Background(), "user:kim@example.local", "runners", "", now)
	if got3 != want {
		t.Fatalf("got %q, want %q", got3, want)
	}
}

// TestListRunnersTool checks the tool output when Magi started recently.
func TestListRunnersTool(t *testing.T) {
	now := time.Now()
	s := factsSystem("studio")
	s.started = now.Add(-12 * time.Second)
	ctx := context.Background()
	res := s.toolGate(ctx, gateTurn("user:a@example.local", "list_runners"), "list_runners", map[string]string{})
	want := "No runners are connected yet. Magi started 12 seconds ago. Runners say hello every 15 seconds. Look again in a moment."
	if res.Out != want {
		t.Fatalf("got %q, want %q", res.Out, want)
	}
}

// "I'll start a code change" with no call: the person waits for a task
// that does not exist.
func TestFalseClaimOfATaskThatWillStart(t *testing.T) {
	eng := profiles[Engineering].tools
	started := []map[string]any{{"tool": "start_code_change", "result": "Task run_1 started."}}
	for _, tc := range []struct {
		reply string
		calls []map[string]any
		want  string
	}{
		{"The investigation is done. I'll start a code change to add the option, and then I'll run the test 50 times.", nil, "start_code_change"},
		{"I will start a task for that fix now.", nil, "start_code_change"},
		{"I'm going to open a follow-up task for the second part.", nil, "start_code_change"},
		{"I'll start a code change to add the option.", started, ""},
		{"Do you want me to start a code change for it?", nil, ""},
		{"I'll tell you when the task is ready for review.", nil, ""},
	} {
		if got := falseClaim(tc.reply, tc.calls, eng); got != tc.want {
			t.Errorf("falseClaim(%q) = %q, want %q", tc.reply, got, tc.want)
		}
	}
}

// TestListRunnersGivesStart verifies that ListRunners returns the
// started_ms field when the system has a start time.
func TestListRunnersGivesStart(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	tok := func(sub, kind string, scopes ...string) context.Context {
		s, err := iss.Issue(authn.Principal{Subject: sub, Kind: kind, Scopes: scopes}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return rpc.WithToken(context.Background(), s)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	asrv := &rpc.Server{Verifier: ver, Log: log}
	asrv.Register("ArtifactService", artifactsapi.ArtifactServiceOps(&fakeArtifacts{body: map[string][]byte{}}))
	ah := httptest.NewServer(rpc.Mux(asrv, nil))
	t.Cleanup(ah.Close)
	svcTok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"artifacts:act-as"}}, time.Hour)
	sys := New(Config{Artifacts: ah.URL, ServiceToken: tokens.Static(svcTok)}, nil, log)
	sys.started = time.UnixMilli(1770000000000)
	srv := &rpc.Server{Verifier: ver, Log: log}
	srv.Register("MagiService", magiapi.MagiServiceOps(&Service{S: sys}))
	srv.Register("RunnerService", magiapi.RunnerServiceOps(&Runners{S: sys}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	mc := magiapi.NewMagiClient(rpc.NewClient(h.URL, nil))

	res, err := mc.ListRunners(tok("user:a@example.local", authn.KindUser), magiapi.ListRunnersRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Runners) != 0 {
		t.Fatalf("expected no runners, got %d", len(res.Runners))
	}
	if res.StartedMs == nil {
		t.Fatal("StartedMs is nil")
	}
	if *res.StartedMs != 1770000000000 {
		t.Fatalf("StartedMs = %d, want 1770000000000", *res.StartedMs)
	}
}

// TestListRunnersNilStart verifies that ListRunners returns nil
// StartedMs when the system has no start time.
func TestListRunnersNilStart(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	tok := func(sub, kind string, scopes ...string) context.Context {
		s, err := iss.Issue(authn.Principal{Subject: sub, Kind: kind, Scopes: scopes}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return rpc.WithToken(context.Background(), s)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	asrv := &rpc.Server{Verifier: ver, Log: log}
	asrv.Register("ArtifactService", artifactsapi.ArtifactServiceOps(&fakeArtifacts{body: map[string][]byte{}}))
	ah := httptest.NewServer(rpc.Mux(asrv, nil))
	t.Cleanup(ah.Close)
	svcTok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"artifacts:act-as"}}, time.Hour)
	sys := New(Config{Artifacts: ah.URL, ServiceToken: tokens.Static(svcTok)}, nil, log)
	sys.started = time.Time{} // zero it: no start time known
	srv := &rpc.Server{Verifier: ver, Log: log}
	srv.Register("MagiService", magiapi.MagiServiceOps(&Service{S: sys}))
	srv.Register("RunnerService", magiapi.RunnerServiceOps(&Runners{S: sys}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	mc := magiapi.NewMagiClient(rpc.NewClient(h.URL, nil))

	res, err := mc.ListRunners(tok("user:a@example.local", authn.KindUser), magiapi.ListRunnersRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if res.StartedMs != nil {
		t.Fatalf("StartedMs = %d, want nil", *res.StartedMs)
	}
}
