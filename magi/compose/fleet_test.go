package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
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
	releaseapi "github.com/catalystcommunity/magi/primitives/release/goapi"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

func TestChooseRunners(t *testing.T) {
	s := &System{Cfg: Config{Runner: "studio"}}
	now := uint64(time.Now().UnixMilli())
	s.fleet.seen(magiapi.RunnerInfo{Name: "studio", Repos: []string{"magi"}, Publishes: []string{"magi"}, CanPublish: true, SeenMs: now})
	s.fleet.seen(magiapi.RunnerInfo{Name: "pi", Repos: []string{"magi"}, Publishes: []string{}, SeenMs: now})
	s.fleet.seen(magiapi.RunnerInfo{Name: "gone", Repos: []string{"magi"}, SeenMs: now - uint64(time.Hour.Milliseconds())})
	cases := []struct{ runner, repo, wantRunner, wantPub, err string }{
		{"", "magi", "studio", "studio", ""},      // the default runner publishes itself
		{"pi", "magi", "pi", "studio", ""},        // pi cannot push: studio publishes
		{"gone", "magi", "", "", "not connected"}, // not seen recently
		{"pi", "other", "", "", "no repository"},
	}
	for _, c := range cases {
		r, p, err := s.chooseRunners(c.runner, c.repo)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s/%s: err = %v, want %q", c.runner, c.repo, err, c.err)
			}
			continue
		}
		if err != nil || r != c.wantRunner || p != c.wantPub {
			t.Errorf("%s/%s = %s, %s, %v; want %s, %s", c.runner, c.repo, r, p, err, c.wantRunner, c.wantPub)
		}
	}
	// Without a publisher, the start fails at once, not after the review.
	s2 := &System{Cfg: Config{Runner: "pi"}}
	s2.fleet.seen(magiapi.RunnerInfo{Name: "pi", Repos: []string{"magi"}, SeenMs: now})
	if _, _, err := s2.chooseRunners("", "magi"); err == nil || !strings.Contains(err.Error(), "can publish") {
		t.Fatalf("no publisher: %v", err)
	}
	// With PUBLISHER set, it wins.
	s.Cfg.Publisher = "studio"
	if _, p, _ := s.chooseRunners("pi", "magi"); p != "studio" {
		t.Fatalf("publisher = %s", p)
	}
	// A runner that says that it publishes, with a token that has no scope
	// magi:publish, is not a publisher: the default runner does the work,
	// and the approved runner publishes.
	s3 := &System{Cfg: Config{Runner: "laptop"}}
	s3.fleet.seen(magiapi.RunnerInfo{Name: "laptop", Repos: []string{"magi"}, Publishes: []string{"magi"}, SeenMs: now})
	if _, _, err := s3.chooseRunners("", "magi"); err == nil || !strings.Contains(err.Error(), "scope magi:publish") {
		t.Fatalf("an unapproved runner publishes: %v", err)
	}
	s3.fleet.seen(magiapi.RunnerInfo{Name: "studio", Repos: []string{"magi"}, Publishes: []string{"magi"}, CanPublish: true, SeenMs: now})
	if r, p, err := s3.chooseRunners("", "magi"); err != nil || r != "laptop" || p != "studio" {
		t.Fatalf("with an approved runner: %s, %s, %v", r, p, err)
	}
	// An approved runner that cannot push the repository is no publisher.
	s4 := &System{Cfg: Config{Runner: "pi"}}
	s4.fleet.seen(magiapi.RunnerInfo{Name: "pi", Repos: []string{"magi"}, Publishes: []string{}, CanPublish: true, SeenMs: now})
	if _, _, err := s4.chooseRunners("", "magi"); err == nil {
		t.Fatal("a runner without publish for the repository publishes")
	}
	// PUBLISHER that is connected without the scope: the task does not
	// start.
	s3.Cfg.Publisher = "laptop"
	if _, _, err := s3.chooseRunners("", "magi"); err == nil || !strings.Contains(err.Error(), "PUBLISHER") {
		t.Fatalf("an unapproved PUBLISHER: %v", err)
	}
}

func TestCodeChangeQueues(t *testing.T) {
	d := codeChangeDefinition(true)
	want := map[string]string{"prepare": "runner.${runner}.prepare", "work": "runner.${runner}.work", "merge": "runner.${runner}.merge",
		"publish": "runner.${publisher}.publish", "pr-check": "runner.${publisher}.pr-check", "release": "magi.release", "rollout": "magi.rollout", "cleanup": "runner.${runner}.cleanup",
		"backup": "magi.backup", "check": "runner.${runner}.check"}
	seen := map[string]bool{}
	for _, st := range d.Steps {
		seen[st.Id] = true
	}
	for id := range want {
		if !seen[id] {
			t.Errorf("no step %s", id)
		}
	}
	for _, st := range d.Steps {
		if q, ok := want[st.Id]; ok && deref(st.Queue) != q {
			t.Errorf("%s queue = %s, want %s", st.Id, deref(st.Queue), q)
		}
	}
}

// A blocked work round waits for a person, and each decision leads on: a
// check failure there would start another work round on its own.
func TestCodeChangeBlockedStep(t *testing.T) {
	d := codeChangeDefinition(true)
	steps := map[string]workflowapi.Step{}
	for _, st := range d.Steps {
		steps[st.Id] = st
	}
	// A work that the model could not finish goes to the backup step first:
	// it starts a round with the backup model, or it hands on to the person
	// (blocked) or stops the task (give-up).
	for from, outcome := range map[string]string{"work": "blocked", "check": "give-up"} {
		if got := steps[from].Next[outcome]; got != "backup" {
			t.Fatalf("%s %s -> %q, want backup", from, outcome, got)
		}
	}
	if got := steps["check"].Next["guard-stop"]; got != "backup" {
		t.Fatalf("check guard-stop -> %q, want backup", got)
	}
	if !maps.Equal(steps["backup"].Next, map[string]string{"work": "work", "blocked": "blocked", "give-up": "cleanup"}) {
		t.Fatalf("backup next = %v", steps["backup"].Next)
	}
	// A failure of the environment needs a person, not a different model.
	if steps["work"].Next["environment"] != "blocked" || steps["check"].Next["blocked"] != "blocked" {
		t.Fatalf("environment failures: work %v, check %v", steps["work"].Next, steps["check"].Next)
	}
	b := steps["blocked"]
	if b.Kind != "human" || !slices.Equal(b.Outcomes, []string{"resume", "check", "reject"}) {
		t.Fatalf("blocked step = %+v", b)
	}
	if !maps.Equal(b.Next, map[string]string{"resume": "work", "check": "check", "reject": "cleanup"}) {
		t.Fatalf("blocked next = %v", b.Next)
	}
}

// The person approved the change at the review step: the pull request is
// merged with no second question, and the task waits only when the merge
// fails.
func TestPullRequestMergesAfterApproval(t *testing.T) {
	steps := map[string]workflowapi.Step{}
	for _, st := range codeChangeDefinition(true).Steps {
		steps[st.Id] = st
	}
	if got := steps["publish"].Next["proposed"]; got != "pr-merge" {
		t.Fatalf("publish proposed -> %q, want pr-merge", got)
	}
	if m := steps["pr-merge"]; m.Kind != "task" || m.Next["merged"] != "pr-check" || m.Next["fail"] != "pr-wait" {
		t.Fatalf("pr-merge = %+v", m)
	}
	if w := steps["pr-wait"]; w.Kind != "human" || w.Next["merge"] != "pr-merge" {
		t.Fatalf("pr-wait = %+v", w)
	}
}

// A change with the gate "ci" or "review" has no review step in the task:
// it goes from the checks to a pull request. With "review" the task waits
// for a person on GitHub: an approval lets Magi merge, and a review sends
// the change back to the apprentice. Such a change releases after the
// merge of its pull request.
func TestGatesOfACodeChange(t *testing.T) {
	steps := map[string]workflowapi.Step{}
	for _, st := range codeChangeDefinition(true).Steps {
		steps[st.Id] = st
	}
	if c := steps["check"]; c.Next["pass"] != "review" || c.Next["gated"] != "merge-turn" {
		t.Fatalf("check = %v", c.Next)
	}
	// Each way to the merge goes through the turn of the repository.
	if r, m := steps["review"], steps["merge-turn"]; r.Next["approve"] != "merge-turn" || deref(m.Queue) != "magi.merge-turn" ||
		!maps.Equal(m.Next, map[string]string{"go": "merge", "wait": "merge-wait"}) {
		t.Fatalf("review = %v, merge-turn = %+v", r.Next, m)
	}
	if w := steps["merge-wait"]; w.Next["check"] != "merge-turn" || deref(w.WaitMs) != 60*1000 || deref(w.TimeoutOutcome) != "check" {
		t.Fatalf("merge-wait = %+v", w)
	}
	if p := steps["publish"]; p.Next["proposed"] != "pr-merge" || p.Next["awaits-review"] != "pr-wait" {
		t.Fatalf("publish = %v", p.Next)
	}
	if w := steps["pr-wait"]; w.Next["check"] != "pr-check" || deref(w.WaitMs) != 2*60*1000 || deref(w.TimeoutOutcome) != "check" {
		t.Fatalf("pr-wait = %+v", w)
	}
	if c := steps["pr-check"]; !maps.Equal(c.Next, map[string]string{"merged": "rebuild-turn", "closed": "cleanup", "open": "pr-wait", "approved": "pr-merge", "revise": "work"}) {
		t.Fatalf("pr-check = %v", c.Next)
	}
	// After the merge of its pull request, a change builds the newest
	// default branch with the turn of its repository, and releases it.
	if rt, rb, w := steps["rebuild-turn"], steps["rebuild"], steps["rebuild-wait"]; deref(rt.Queue) != "magi.merge-turn" ||
		!maps.Equal(rt.Next, map[string]string{"go": "rebuild", "wait": "rebuild-wait", "skip": "pr-release"}) ||
		deref(rb.Queue) != "runner.${runner}.rebuild" || rb.Next["done"] != "pr-release" || rb.Next["skipped"] != "pr-release" || rb.Next["build-failed"] != "cleanup" ||
		w.Next["check"] != "rebuild-turn" || deref(w.WaitMs) != 60*1000 {
		t.Fatalf("rebuild-turn = %+v, rebuild = %+v, rebuild-wait = %+v", rt, rb, w)
	}
	r := steps["pr-release"]
	if deref(r.Queue) != "magi.release" || r.Next["done"] != "rollout" || r.Next["skipped"] != "rollout" || r.Next["rolled-back"] != "cleanup" {
		t.Fatalf("pr-release = %+v", r)
	}
	// One of the two release steps releases a change, by its gate.
	for gate, step := range map[string]string{"": "release", "task": "release", "ci": "pr-release", "review": "pr-release"} {
		other := map[string]string{"release": "pr-release", "pr-release": "release"}[step]
		if !releasesAt(step, gate) || releasesAt(other, gate) {
			t.Errorf("gate %q: release %v, pr-release %v", gate, releasesAt("release", gate), releasesAt("pr-release", gate))
		}
	}
}

// Magi merges a pull request only with green checks: while a check runs,
// the task waits one minute and the merge step looks again. Failed checks
// and checks that do not finish leave the pull request to the person.
func TestPullRequestWaitsForChecks(t *testing.T) {
	steps := map[string]workflowapi.Step{}
	for _, st := range codeChangeDefinition(true).Steps {
		steps[st.Id] = st
	}
	m := steps["pr-merge"]
	if m.Next["pending"] != "pr-ci" || m.Next["checks-failed"] != "pr-wait" || m.Next["ci-timeout"] != "pr-wait" {
		t.Fatalf("pr-merge next = %v", m.Next)
	}
	ci := steps["pr-ci"]
	if ci.Kind != "human" || deref(ci.TimeoutOutcome) != "check" || ci.WaitMs == nil || *ci.WaitMs != 60_000 {
		t.Fatalf("pr-ci = %+v", ci)
	}
	if !maps.Equal(ci.Next, map[string]string{"check": "pr-merge", "closed": "cleanup"}) {
		t.Fatalf("pr-ci next = %v", ci.Next)
	}
	for _, title := range []string{"Checks failed", "Checks not done"} {
		if eventTitles[title] == "" {
			t.Errorf("the report %q starts no turn of the persona", title)
		}
	}
}

// After the merge the publishing runner looks for the deployment of the
// change, and the person learns the result. Without runners there is no
// such step.
func TestDeployStepFollowsTheRollout(t *testing.T) {
	steps := map[string]workflowapi.Step{}
	for _, st := range codeChangeDefinition(true).Steps {
		steps[st.Id] = st
	}
	for _, outcome := range []string{"done", "skipped", "fail"} {
		if got := steps["rollout"].Next[outcome]; got != "deploy" {
			t.Fatalf("rollout %s -> %q, want deploy", outcome, got)
		}
	}
	d := steps["deploy"]
	if deref(d.Queue) != "runner.${publisher}.deploy" {
		t.Fatalf("deploy queue = %q", deref(d.Queue))
	}
	if !maps.Equal(d.Next, map[string]string{"done": "cleanup", "skipped": "cleanup", "failed": "cleanup", "timeout": "cleanup", "pending": "deploy-wait"}) {
		t.Fatalf("deploy next = %v", d.Next)
	}
	w := steps["deploy-wait"]
	if w.Kind != "human" || deref(w.TimeoutOutcome) != "check" || w.WaitMs == nil || *w.WaitMs != 120_000 || w.Next["check"] != "deploy" || w.Next["stop"] != "cleanup" {
		t.Fatalf("deploy-wait = %+v", w)
	}
	for _, title := range []string{"Deployed", "Deploy failed", "Not deployed"} {
		if eventTitles[title] == "" {
			t.Errorf("the report %q starts no turn of the persona", title)
		}
	}
	for _, st := range codeChangeDefinition(false).Steps {
		for outcome, next := range st.Next {
			if next == "deploy" && st.Id != "deploy-wait" {
				t.Errorf("without runners, %s %s goes to deploy, which no worker runs", st.Id, outcome)
			}
		}
	}
}

// The rollout of a task does not put its runner build over a release that
// was set after the task built it: that release is from newer code. A
// task whose build is the newest one makes it the release.
func TestRunnerRolloutKeepsANewerRelease(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}}
	fa := &fakeArtifacts{body: map[string][]byte{}}
	srv.Register("ArtifactService", artifactsapi.ArtifactServiceOps(fa))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	defer h.Close()
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"artifacts:act-as"}}, time.Hour)
	sys := New(Config{Artifacts: h.URL, ServiceToken: tokens.Static(tok)}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := sys.AsService(context.Background())
	// The merge step of a task stores its packages as evidence of the run.
	build := func(version string) workflowapi.Assignment {
		a, err := sys.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "application/gzip", Body: []byte("package of " + version)})
		if err != nil {
			t.Fatal(err)
		}
		pk, _ := json.Marshal(map[string]string{"linux/amd64": a.Digest})
		return workflowapi.Assignment{Run: "run_" + version, Vars: map[string]string{"runner.version": version, "runner.packages": string(pk)}}
	}
	var notes []string
	note := func(s string) { notes = append(notes, s) }
	current := func() string {
		rel, ok, err := sys.fleetRelease(ctx, runnerProgram)
		if err != nil || !ok {
			t.Fatalf("no runner release: %v", err)
		}
		return rel.Version
	}

	old := build("aaa111") // a task merges and builds
	time.Sleep(5 * time.Millisecond)
	// The operator (or a later task) sets a release from newer code.
	if _, err := sys.putFleetPackage(ctx, runnerProgram, "bbb222", "linux", "amd64", []byte("package of bbb222")); err != nil {
		t.Fatal(err)
	}
	if _, err := sys.setFleetRelease(ctx, runnerProgram, "bbb222"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	// The rollout of the first task comes after that: the release stays.
	res, err := sys.fleetRollout(ctx, runnerProgram, old, note)
	if err != nil || res.Outcome != "skipped" || res.Outputs["rollout.kept"] != "bbb222" || current() != "bbb222" {
		t.Fatalf("the rollout of an older build: %+v, %v, release %s", res, err, current())
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "was set after this task built its packages") {
		t.Fatalf("notes = %q", notes)
	}
	// A task that builds after the release makes its build the release.
	fresh := build("ccc333")
	time.Sleep(5 * time.Millisecond)
	res, err = sys.fleetRollout(ctx, runnerProgram, fresh, note)
	if err != nil || res.Outcome != "done" || res.Outputs["rollout.version"] != "ccc333" || current() != "ccc333" {
		t.Fatalf("the rollout of the newest build: %+v, %v, release %s", res, err, current())
	}
	// The same step a second time changes nothing.
	if res, err = sys.fleetRollout(ctx, runnerProgram, fresh, note); err != nil || res.Outcome != "skipped" || current() != "ccc333" {
		t.Fatalf("the rollout a second time: %+v, %v", res, err)
	}
}

// The release of Magi from the build of a task does not replace a release
// that succeeded after that build: it has code that the build does not
// have. The change still goes to the default branch (the step publish).
func TestReleaseKeepsANewerRelease(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}}
	fa := &fakeArtifacts{body: map[string][]byte{}}
	rel := &healthRelease{}
	srv.Register("ArtifactService", artifactsapi.ArtifactServiceOps(fa))
	srv.Register("ReleaseService", releaseapi.ReleaseServiceOps(rel))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	defer h.Close()
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"artifacts:act-as"}}, time.Hour)
	sys := New(Config{Artifacts: h.URL, Release: h.URL, ServiceToken: tokens.Static(tok)}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sys.ReleaseCfg = ReleaseConfig{Registry: "registry.example.local", PullRegistry: "registry.example.local", Target: "magi"}
	ctx := sys.AsService(context.Background())
	bin, err := sys.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "application/octet-stream", Body: []byte("magi-server of the task"), Labels: approvedBuild("r")})
	if err != nil {
		t.Fatal(err)
	}
	a := workflowapi.Assignment{Run: "run_old", Step: "pr-release", Vars: map[string]string{"runner": "r", "gate": "review", "build.binary": bin.Digest}}
	// A different task released after this build.
	rel.releases = []releaseapi.Release{
		{Id: "rel_before", Status: "succeeded", CreatedMs: bin.CreatedMs - 60_000},
		{Id: "rel_failed", Status: "rolled-back", CreatedMs: bin.CreatedMs + 30_000},
		{Id: "rel_newer", Status: "succeeded", CreatedMs: bin.CreatedMs + 60_000},
	}
	var notes []string
	res, err := sys.release(ctx, a, func(s string) { notes = append(notes, s) })
	if err != nil || res.Outcome != "skipped" || res.Outputs["release.kept"] != "rel_newer" {
		t.Fatalf("the release of an older build: %+v, %v", res, err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "rel_newer succeeded after this build") {
		t.Fatalf("notes = %q", notes)
	}
	// Only releases that succeeded after the build count.
	rel.releases = rel.releases[:2]
	if r, ok := sys.releasedAfter(ctx, bin.CreatedMs); ok {
		t.Fatalf("a release before the build, or one that failed, counts: %+v", r)
	}
}
