package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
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
	sys := New(Config{Artifacts: ah.URL, ServiceToken: svcTok}, nil, log)
	srv := &rpc.Server{Verifier: ver, Log: log}
	srv.Register("MagiService", magiapi.MagiServiceOps(&Service{S: sys}))
	srv.Register("RunnerService", magiapi.RunnerServiceOps(&Runners{S: sys}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	rc := magiapi.NewRunnerClient(rpc.NewClient(h.URL, nil))
	mc := magiapi.NewMagiClient(rpc.NewClient(h.URL, nil))

	long := strings.Repeat("word ", 200)
	_, err := rc.Hello(tok("runner:r1", authn.KindService, ScopeRunner), magiapi.RunnerHelloRequest{Version: "v1", Os: "linux", Arch: "amd64",
		Repos: []string{"magi", "widgets", "tools"}, Publishes: []string{"magi"}, RepoFacts: []magiapi.RepoFacts{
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
	got := describeRunners([]magiapi.RunnerInfo{{Name: "studio", Os: "linux", Arch: "amd64", Version: "v1", Repos: []string{"magi", "widgets"}, Publishes: []string{"magi"}}})
	if want := "- studio: linux/amd64, idle, version v1. Repositories: magi (publishes), widgets\n"; got != want {
		t.Fatalf("%q", got)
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
