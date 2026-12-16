package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/model"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
	sourceapi "github.com/catalystcommunity/magi/primitives/source/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// testDispatch is the dispatch of work that owner starts through persona
// with no egress rules.
func testDispatch(owner, persona string) string {
	return (&System{}).newDispatch(owner, persona, "", "").encode()
}

const grantRules = `{"secrets": [
  {"placeholder": "magi-secret-github", "secret": "gh", "hosts": ["api.example.local"], "place": "header:authorization", "personas": ["persona:engineering"], "env": "GH_TOKEN"}
], "rules": [], "default": "block"}`

const twoGrantRules = `{"secrets": [
  {"placeholder": "magi-secret-github", "secret": "gh", "hosts": ["api.example.local"], "place": "header:authorization", "personas": ["persona:engineering"], "env": "GH_TOKEN"},
  {"placeholder": "magi-secret-pypi", "secret": "pypi", "hosts": ["pypi.example.local"], "place": "header:authorization", "env": "PYPI_TOKEN"}
], "rules": [], "default": "block"}`

func loadRules(t *testing.T, text string) *EgressRules {
	t.Helper()
	r, err := LoadEgressRules(rulesFile(t, text))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestRestoreNarrowsTheDispatch(t *testing.T) {
	const owner = "user:a@example.local"
	s := &System{EgressRules: loadRules(t, grantRules)}
	d := s.newDispatch(owner, Engineering, "str_1", "utt_1")
	if !slices.Equal(d.Grants, []string{"magi-secret-github"}) || !slices.Contains(d.Tools, "start_code_change") {
		t.Fatalf("dispatch %+v", d)
	}
	vars := map[string]string{dispatchVar: d.encode(), "persona": Engineering}

	if _, err := s.restore(owner, map[string]string{}); !errors.Is(err, errNoDispatch) {
		t.Fatalf("no dispatch: %v", err)
	}
	if _, err := s.restore(owner, map[string]string{dispatchVar: "{"}); err == nil {
		t.Fatal("a dispatch that cannot be read must not run")
	}
	if _, err := s.restore("user:b@example.local", vars); err == nil {
		t.Fatal("the dispatch of a different principal must not run")
	}
	if _, err := s.restore(owner, map[string]string{dispatchVar: d.encode(), "persona": Assistant}); err == nil {
		t.Fatal("the dispatch of a different persona must not run")
	}
	au, err := s.restore(owner, vars)
	if err != nil || !au.has("magi-secret-github") || au.Principal != owner {
		t.Fatalf("restore: %+v %v", au, err)
	}

	// A tool that the persona does not have now is gone. A tool that the
	// dispatch did not have does not come.
	d2 := d
	d2.Tools = []string{"start_code_change", "launch_rocket"}
	au, err = s.restore(owner, map[string]string{dispatchVar: d2.encode()})
	if err != nil || !slices.Equal(au.Tools, []string{"start_code_change"}) {
		t.Fatalf("tools: %+v %v", au.Tools, err)
	}

	// The policy gives one more grant now: work that started before does
	// not get it.
	s.EgressRules = loadRules(t, twoGrantRules)
	au, err = s.restore(owner, vars)
	if err != nil || au.has("magi-secret-pypi") || !au.has("magi-secret-github") {
		t.Fatalf("a later grant: %+v %v", au.Grants, err)
	}
	if env := s.taskEnv(owner, "pr-merge", vars, map[string]string{}); len(env) != 1 || env["GH_TOKEN"] != "magi-secret-github" {
		t.Fatalf("task env: %v", env)
	}

	// The grant is revoked: the work does not continue.
	s.EgressRules = loadRules(t, `{"secrets": [], "rules": [], "default": "block"}`)
	if _, err := s.restore(owner, vars); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("revoked grant: %v", err)
	}
	if env := s.taskEnv(owner, "pr-merge", vars, map[string]string{}); len(env) != 0 {
		t.Fatalf("task env after the grant was revoked: %v", env)
	}
	// The policy cannot be read.
	s.EgressRules = nil
	if _, err := s.restore(owner, vars); err == nil {
		t.Fatal("grants with no policy must not run")
	}
}

// stopWorkflow records the runs that Magi cancels.
type stopWorkflow struct {
	workflowapi.WorkflowService
	mu        sync.Mutex
	cancelled []workflowapi.CancelRequest
	completes int
	runs      map[string]workflowapi.Run
}

func (w *stopWorkflow) Cancel(_ context.Context, r workflowapi.CancelRequest) (workflowapi.Run, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.cancelled = append(w.cancelled, r)
	run := w.runs[r.Id]
	run.Id, run.Status = r.Id, "cancelled"
	return run, nil
}

func (w *stopWorkflow) Complete(context.Context, workflowapi.CompleteRequest) (workflowapi.Run, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.completes++
	return workflowapi.Run{}, nil
}

func (w *stopWorkflow) Heartbeat(context.Context, workflowapi.HeartbeatRequest) (workflowapi.Ack, error) {
	return workflowapi.Ack{Ok: true}, nil
}

func (w *stopWorkflow) GetRun(_ context.Context, r workflowapi.GetRunRequest) (workflowapi.Run, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	run, ok := w.runs[r.Id]
	if !ok {
		return run, rpc.NotFound("no run %s", r.Id)
	}
	return run, nil
}

// noEnvironments is an execution service with no environment: the
// environment of a flow is then the sandbox of a runner, by its run.
type noEnvironments struct{ executionapi.ExecutionService }

func (noEnvironments) Get(_ context.Context, r executionapi.GetRequest) (executionapi.Environment, error) {
	return executionapi.Environment{}, rpc.NotFound("no environment %s", r.Id)
}

func stopEnv(t *testing.T, cfg Config) (*System, *stopWorkflow) {
	wf := &stopWorkflow{runs: map[string]workflowapi.Run{}}
	sys, _, _ := adminEnv(t, cfg, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"WorkflowService":  safeOps(workflowapi.WorkflowServiceOps(wf)),
		"ExecutionService": safeOps(executionapi.ExecutionServiceOps(noEnvironments{})),
	})
	return sys, wf
}

// Work with no dispatch does not run, and there is no fallback identity
// (docs/decisions/0007).
func TestWorkWithNoDispatchDoesNotRun(t *testing.T) {
	sys, wf := stopEnv(t, Config{})
	ran := false
	h := func(context.Context, workflowapi.Assignment, func(string)) (Result, error) {
		ran = true
		return Result{Outcome: "done"}, nil
	}
	for _, vars := range []map[string]string{
		{"persona": Engineering},
		{"persona": Engineering, dispatchVar: testDispatch("user:b@example.local", Engineering)},
	} {
		sys.run(sys.AsService(context.Background()), workflowapi.Assignment{Run: "run_1", Step: "work", Claim: "c1", Owner: turnOwner, Vars: vars}, h)
	}
	if ran {
		t.Fatal("work with no dispatch of its owner ran")
	}
	if len(wf.cancelled) != 2 || wf.completes != 0 || !strings.Contains(deref(wf.cancelled[0].Reason), "no dispatch") {
		t.Fatalf("cancelled %+v, completes %d", wf.cancelled, wf.completes)
	}
}

// A grant is revoked while a task runs: the next step of the task is
// refused, for a worker of Magi and for a runner (docs/decisions/0007).
func TestRevokedGrantStopsTheNextStep(t *testing.T) {
	sys, wf := stopEnv(t, Config{EgressRules: loadRules(t, grantRules)})
	vars := map[string]string{"persona": Engineering, "title": "Fix it",
		dispatchVar: sys.newDispatch(turnOwner, Engineering, "", "").encode()}
	a := workflowapi.Assignment{Run: "run_1", Step: "check", Claim: "c1", Owner: turnOwner, Vars: vars}
	steps := 0
	h := func(context.Context, workflowapi.Assignment, func(string)) (Result, error) {
		steps++
		return Result{Outcome: "done"}, nil
	}
	sctx := sys.AsService(context.Background())
	sys.run(sctx, a, h)
	if steps != 1 || len(wf.cancelled) != 0 || wf.completes != 1 {
		t.Fatalf("with the grant: steps %d, cancelled %d, completes %d", steps, len(wf.cancelled), wf.completes)
	}

	sys.EgressRules = loadRules(t, `{"secrets": [], "rules": [], "default": "block"}`)
	a.Step, a.Claim = "pr-merge", "c2"
	sys.run(sctx, a, h)
	if steps != 1 {
		t.Fatal("the step ran after the grant was revoked")
	}
	if len(wf.cancelled) != 1 || !strings.Contains(deref(wf.cancelled[0].Reason), "revoked") {
		t.Fatalf("cancelled %+v", wf.cancelled)
	}
	// The check of a runner claim is the same function.
	if sys.permitted(sctx, a) || len(wf.cancelled) != 2 {
		t.Fatal("a runner got a step after the grant was revoked")
	}
}

// The egress proxy puts in a secret only for the flow of a task whose
// dispatch has the grant.
func TestSecretRulesFollowTheDispatch(t *testing.T) {
	sys, wf := stopEnv(t, Config{EgressRules: loadRules(t, grantRules), EgressProxy: &EgressProxy{Addr: "egress:3128", Key: []byte("0123456789abcdef0123456789abcdef")}})
	with := sys.newDispatch(turnOwner, Engineering, "", "").encode()
	wf.runs["run_with"] = workflowapi.Run{Id: "run_with", Owner: turnOwner, CurrentStep: "pr-merge", Vars: map[string]string{"persona": Engineering, dispatchVar: with}}
	// This task started when no rule gave the grant.
	wf.runs["run_before"] = workflowapi.Run{Id: "run_before", Owner: turnOwner, CurrentStep: "pr-merge", Vars: map[string]string{"persona": Engineering, dispatchVar: testDispatch(turnOwner, Engineering)}}
	wf.runs["run_none"] = workflowapi.Run{Id: "run_none", Owner: turnOwner, CurrentStep: "pr-merge", Vars: map[string]string{"persona": Engineering}}
	e := &Egress{S: sys}
	rules := func(run string) int {
		f := flowOf(turnOwner, "GET", "https://api.example.local/x")
		f.Environment = run
		return len(e.secretRules(context.Background(), f))
	}
	if n := rules("run_with"); n != 1 {
		t.Fatalf("a task with the grant got %d secret rules", n)
	}
	if n := rules("run_before"); n != 0 {
		t.Fatalf("a task that started before the grant got %d secret rules", n)
	}
	if n := rules("run_none"); n != 0 {
		t.Fatalf("a task with no dispatch got %d secret rules", n)
	}
}

// A turn has only the tools of its dispatch, and the work that it starts
// gets a dispatch for the same principal.
func TestTurnUsesAndPassesItsDispatch(t *testing.T) {
	m := &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		if n == 1 {
			return toolCall("add_todo", addMilk), nil
		}
		return model.Message{Role: "assistant", Content: "Done."}, nil
	}
	sys, w, a := turnEnv(t, "Put milk on my list.", m)
	if _, err := run(sys, context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if w.todoStarts() != 1 {
		t.Fatalf("to-do starts: %d", w.todoStarts())
	}
	var got string
	for _, st := range w.starts {
		if st.Definition == Todo {
			got = st.Vars[dispatchVar]
		}
	}
	au, err := sys.restore(turnOwner, map[string]string{dispatchVar: got})
	if err != nil || au.Persona != Assistant || au.Cause != "utt_1" || au.Stream != "str_1" {
		t.Fatalf("dispatch of the to-do: %q %+v %v", got, au, err)
	}

	// The dispatch of this turn does not have add_todo.
	m2 := &scriptModel{reply: m.reply}
	sys, w, a = turnEnv(t, "Put milk on my list.", m2)
	d := sys.newDispatch(turnOwner, Assistant, "str_1", "utt_1")
	d.Tools = slices.DeleteFunc(d.Tools, func(n string) bool { return n == "add_todo" })
	a.Vars[dispatchVar] = d.encode()
	if _, err := run(sys, context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if w.todoStarts() != 0 {
		t.Fatal("a turn used a tool that its dispatch does not have")
	}
}

// A grant rule is a permission with no secret: the tasks of its persona
// get the grant and its variable, and the proxy gets no rule for it. A
// runner reads the variable to know if a task may use a credential that
// the runner has (the token of a forge).
func TestGrantRuleIsAPermissionWithNoSecret(t *testing.T) {
	const rules = `{"secrets": [
  {"placeholder": "magi-secret-github", "secret": "gh", "hosts": ["api.example.local"], "place": "header:authorization", "personas": ["persona:engineering"], "env": "GH_TOKEN"},
  {"placeholder": "magi-grant-forge", "personas": ["persona:engineering"], "env": "FORGE_TOKEN"}
], "rules": [], "default": "block"}`
	r := loadRules(t, rules)
	s := &System{EgressRules: r}
	if got := s.grantsNow(turnOwner, Engineering, anyStep, false); !slices.Equal(got, []string{"magi-grant-forge", "magi-secret-github"}) {
		t.Fatalf("the grants of the engineering persona: %v", got)
	}
	if got := s.grantsNow(turnOwner, Assistant, anyStep, false); len(got) != 0 {
		t.Fatalf("the grants of a different persona: %v", got)
	}
	// The task of a turn with the grant has the variable; the dispatch of a
	// different persona does not.
	with := map[string]string{"persona": Engineering, dispatchVar: s.newDispatch(turnOwner, Engineering, "", "").encode()}
	if env := s.taskEnv(turnOwner, "pr-merge", with, map[string]string{}); env["FORGE_TOKEN"] != "magi-grant-forge" || env["GH_TOKEN"] != "magi-secret-github" {
		t.Fatalf("the variables of a task with the grant: %v", env)
	}
	// The grant of a forge is not the GitHub rule: the task has it at each
	// step.
	if env := s.taskEnv(turnOwner, "work", with, map[string]string{}); len(env) != 1 || env["FORGE_TOKEN"] != "magi-grant-forge" {
		t.Fatalf("the variables of a task with the grant at work: %v", env)
	}
	none := map[string]string{"persona": Assistant, dispatchVar: s.newDispatch(turnOwner, Assistant, "", "").encode()}
	if env := s.taskEnv(turnOwner, "pr-merge", none, map[string]string{}); len(env) != 0 {
		t.Fatalf("the variables of a task with no grant: %v", env)
	}
	// The proxy gets the secret rule only.
	got := r.secretRules(flowOf(turnOwner, "GET", "https://api.example.local/x"), func() string { return Engineering })
	if len(got) != 1 || got[0].Placeholder != "magi-secret-github" {
		t.Fatalf("the rules for the proxy: %+v", got)
	}
	// A grant with a secret, a host, or no variable is not a grant.
	for _, bad := range []string{
		`{"placeholder": "magi-grant-forge", "secret": "x", "env": "FORGE_TOKEN"}`,
		`{"placeholder": "magi-grant-forge", "hosts": ["forge.example.local"], "env": "FORGE_TOKEN"}`,
		`{"placeholder": "magi-grant-forge", "place": "header:authorization", "env": "FORGE_TOKEN"}`,
		`{"placeholder": "magi-grant-forge"}`,
	} {
		if _, err := LoadEgressRules(rulesFile(t, `{"secrets": [`+bad+`], "rules": [], "default": "block"}`)); err == nil || !strings.Contains(err.Error(), "a grant (magi-grant-...)") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

// githubDispatch is the dispatch of a task that persona starts, with the
// per-task grant of GitHub when github is true.
func githubDispatch(s *System, owner, persona string, github bool) string {
	d := s.newDispatch(owner, persona, "", "")
	d.GitHub = github
	return d.encode()
}

// The GitHub rule only where a step or the task needs it: the egress
// proxy and the runner get it through the HTTP transport at pr-merge, and
// at the other steps only for a task with the per-task grant. The other
// rules do not change with the step.
func TestGitHubRuleOnlyAtItsStepsOrWithTheTaskGrant(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	tok := func(sub, kind string, scopes ...string) string {
		s, err := iss.Issue(authn.Principal{Subject: sub, Kind: kind, Scopes: scopes}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	serve := func(name string, ops map[string]func(context.Context, []byte) ([]byte, error)) string {
		srv := &rpc.Server{Verifier: ver, Log: log}
		srv.Register(name, ops)
		h := httptest.NewServer(rpc.Mux(srv, nil))
		t.Cleanup(h.Close)
		return h.URL
	}
	wf := &stopWorkflow{runs: map[string]workflowapi.Run{}}
	sys := New(Config{Workflow: serve("WorkflowService", safeOps(workflowapi.WorkflowServiceOps(wf))),
		Execution:    serve("ExecutionService", safeOps(executionapi.ExecutionServiceOps(noEnvironments{}))),
		EgressRules:  loadRules(t, twoGrantRules),
		EgressProxy:  &EgressProxy{Addr: "egress:3128", Key: []byte("0123456789abcdef0123456789abcdef")},
		ServiceToken: tokens.Static(tok("service:magi", authn.KindService, "workflow:act-as", "execution:act-as"))}, nil, log)
	srv := &rpc.Server{Verifier: ver, Log: log}
	srv.Register("EgressAskService", magiapi.EgressAskServiceOps(&Egress{S: sys}))
	srv.Register("RunnerService", magiapi.RunnerServiceOps(&Runners{S: sys}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	defer h.Close()
	ask := magiapi.NewEgressAskClient(rpc.NewClient(h.URL, nil))
	rc := magiapi.NewRunnerClient(rpc.NewClient(h.URL, nil))
	proxyCtx := rpc.WithToken(context.Background(), tok("service:egress", authn.KindService, ScopeEgress))
	runnerCtx := rpc.WithToken(context.Background(), tok("runner:r1", authn.KindService, ScopeRunner))

	task := func(id, persona, step string, github bool) {
		wf.runs[id] = workflowapi.Run{Id: id, Owner: turnOwner, CurrentStep: step,
			Vars: map[string]string{"persona": persona, dispatchVar: githubDispatch(sys, turnOwner, persona, github)}}
	}
	// rules gives the placeholders of the secret rules for a flow of the
	// sandbox of the task.
	rules := func(run string) []string {
		t.Helper()
		f := flowOf(turnOwner, "GET", "https://api.example.local/x")
		f.Environment = run
		res, err := ask.SecretRules(proxyCtx, magiapi.EgressSecretRulesRequest{Plugin: "placeholders", Flow: f})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range res.Rules {
			out = append(out, r.Placeholder)
		}
		slices.Sort(out)
		return out
	}
	// env gives the variables that the runner gets for the sandbox at step.
	env := func(run, step string) map[string]string {
		t.Helper()
		acc, err := rc.EgressAccess(runnerCtx, magiapi.RunnerStep{Run: run, Step: step, Claim: "c"})
		if err != nil || acc.Proxy == nil {
			t.Fatalf("egress access of %s at %s: %+v %v", run, step, acc, err)
		}
		return acc.Proxy.Env
	}
	both := []string{"magi-secret-github", "magi-secret-pypi"}

	task("run_1", Engineering, "work", false)
	if got := rules("run_1"); !slices.Equal(got, []string{"magi-secret-pypi"}) {
		t.Fatalf("the rules of a task at work with no per-task grant: %v", got)
	}
	if e := env("run_1", "prepare"); e["GH_TOKEN"] != "" || e["PYPI_TOKEN"] != "magi-secret-pypi" {
		t.Fatalf("the sandbox of prepare with no per-task grant: %v", e)
	}
	task("run_1", Engineering, "pr-merge", false)
	if got := rules("run_1"); !slices.Equal(got, both) {
		t.Fatalf("the rules of the same task at pr-merge: %v", got)
	}
	if e := env("run_1", "pr-merge"); e["GH_TOKEN"] != "magi-secret-github" {
		t.Fatalf("the variables of pr-merge: %v", e)
	}

	task("run_2", Engineering, "work", true)
	if got := rules("run_2"); !slices.Equal(got, both) {
		t.Fatalf("the rules of a task at work with the per-task grant: %v", got)
	}
	if e := env("run_2", "prepare"); e["GH_TOKEN"] != "magi-secret-github" {
		t.Fatalf("the sandbox of prepare with the per-task grant: %v", e)
	}

	// The per-task grant does not go past the policy: the GitHub rule is
	// for the engineering persona only.
	task("run_3", Persona, "work", true)
	if got := rules("run_3"); !slices.Equal(got, []string{"magi-secret-pypi"}) {
		t.Fatalf("the rules of a task of a different persona with the per-task grant: %v", got)
	}
	task("run_3", Persona, "pr-merge", true)
	if got := rules("run_3"); !slices.Equal(got, []string{"magi-secret-pypi"}) {
		t.Fatalf("the rules of a task of a different persona at pr-merge: %v", got)
	}
}

// A secret rule for a GitHub host is the GitHub rule also with a different
// variable or with none; a rule of a different host is not.
func TestGitHubRuleByVariableOrHost(t *testing.T) {
	for rule, want := range map[string]bool{
		`{"placeholder": "magi-secret-a", "secret": "a", "hosts": ["api.example.local"], "place": "any", "env": "GH_TOKEN"}`: true,
		`{"placeholder": "magi-secret-a", "secret": "a", "hosts": ["api.github.com"], "place": "any"}`:                       true,
		`{"placeholder": "magi-secret-a", "secret": "a", "hosts": ["GitHub.com"], "place": "any", "env": "GIT_TOKEN"}`:       true,
		`{"placeholder": "magi-secret-a", "secret": "a", "hosts": ["github.com.example.local"], "place": "any"}`:             false,
		`{"placeholder": "magi-grant-forge", "env": "FORGE_TOKEN"}`:                                                          false,
	} {
		r := loadRules(t, `{"secrets": [`+rule+`], "rules": [], "default": "block"}`)
		s := &System{EgressRules: r}
		if got := r.Secrets[0].github(); got != want {
			t.Errorf("%s: github %v, want %v", rule, got, want)
		}
		if got := len(s.grantsNow(turnOwner, Engineering, "work", false)); (got == 0) != want {
			t.Errorf("%s: %d grants at work", rule, got)
		}
	}
}

// recordExecution records the request of each environment and makes none.
type recordExecution struct {
	executionapi.ExecutionService
	mu      sync.Mutex
	creates []executionapi.CreateRequest
}

func (f *recordExecution) Create(_ context.Context, r executionapi.CreateRequest) (executionapi.Environment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates = append(f.creates, r)
	return executionapi.Environment{}, rpc.Unavailable("no environments in this test")
}

type oneRepo struct{ sourceapi.SourceService }

func (oneRepo) GetRepo(_ context.Context, r sourceapi.GetRepoRequest) (sourceapi.Repository, error) {
	return sourceapi.Repository{Name: r.Name, DefaultBranch: "main"}, nil
}

func (oneRepo) Sync(context.Context, sourceapi.SyncRequest) (sourceapi.SyncResult, error) {
	return sourceapi.SyncResult{Status: "up-to-date"}, nil
}

// The environment that prepare of Magi makes has GH_TOKEN only with the
// per-task grant.
func TestPrepareGivesGitHubOnlyWithTheTaskGrant(t *testing.T) {
	ex := &recordExecution{}
	sys, _, _ := adminEnv(t, Config{Repo: "magi", EgressRules: loadRules(t, twoGrantRules)}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ExecutionService": safeOps(executionapi.ExecutionServiceOps(ex)),
		"SourceService":    safeOps(sourceapi.SourceServiceOps(oneRepo{})),
	})
	ctx := sys.AsService(context.Background())
	for _, github := range []bool{false, true} {
		vars := map[string]string{"repo": "magi", "persona": Engineering, dispatchVar: githubDispatch(sys, turnOwner, Engineering, github)}
		if _, err := sys.prepare(ctx, workflowapi.Assignment{Run: "run_1", Step: "prepare", Owner: turnOwner, Vars: vars}, func(string) {}); err == nil || !strings.Contains(err.Error(), "create environment") {
			t.Fatalf("prepare: %v", err)
		}
		e := ex.creates[len(ex.creates)-1].Spec.Env
		if e["PYPI_TOKEN"] != "magi-secret-pypi" || e["GOFLAGS"] != "-mod=mod" {
			t.Fatalf("the environment of prepare: %v", e)
		}
		if got := e["GH_TOKEN"] != ""; got != github {
			t.Fatalf("per-task grant %v: the environment of prepare has GH_TOKEN %v: %v", github, got, e)
		}
	}
}

// The engineering persona gives one task the GitHub token at each step
// with start_code_change. A different persona is refused, and no task
// starts.
func TestStartCodeChangeGivesTheTaskGrant(t *testing.T) {
	s, _ := invSystem(t)
	ctx := s.AsService(context.Background())
	if _, err := s.Workflow.PutDefinition(ctx, codeChangeDefinition(true)); err != nil {
		t.Fatal(err)
	}
	person := fmt.Sprintf("user:grant-%d@example.local", time.Now().UnixNano())
	start := func(persona string, args map[string]string) (toolResult, []workflowapi.Run) {
		t.Helper()
		st, err := s.Conversation.OpenStream(ctx, conversationapi.OpenStreamRequest{Persona: persona, Person: &person})
		if err != nil {
			t.Fatal(err)
		}
		u, err := s.Conversation.Post(ctx, conversationapi.PostRequest{Stream: st.Id, Text: "Read the open issues of the repository and fix the footer.", Author: &person, AuthorKind: ptr("human")})
		if err != nil {
			t.Fatal(err)
		}
		a := workflowapi.Assignment{Run: "run_turn", Step: "reply", Attempt: 1, Owner: person, Vars: map[string]string{
			"stream": st.Id, "persona": persona, "utterance": u.Id, dispatchVar: s.newDispatch(person, persona, st.Id, u.Id).encode()}}
		turn := &toolTurn{a: a, as: conversationLens{person: person, persona: persona}, utt: u,
			ts: &turnState{pages: map[string]bool{}, effects: map[string]effect{}}, tools: profiles[persona].tools}
		res := s.toolGate(ctx, turn, "start_code_change", args)
		runs, err := s.Workflow.ListRuns(ctx, workflowapi.ListRunsRequest{Definition: ptr(CodeChange)})
		if err != nil {
			t.Fatal(err)
		}
		var mine []workflowapi.Run
		for _, r := range runs.Runs {
			if r.Owner == person && r.Vars["utterance"] == u.Id {
				mine = append(mine, r)
			}
		}
		return res, mine
	}
	args := func(github string) map[string]string {
		out := map[string]string{"title": "Fix the footer", "instructions": "Read the open issues about the footer and fix it."}
		if github != "" {
			out["github"] = github
		}
		return out
	}

	res, runs := start(Engineering, args("true"))
	if res.Refused || len(runs) != 1 || !strings.Contains(res.Out, "The task can use the GitHub token in each step.") {
		t.Fatalf("with the per-task grant: %+v, runs %d", res, len(runs))
	}
	if au, err := s.restore(person, runs[0].Vars); err != nil || !au.GitHub {
		t.Fatalf("the dispatch of the task: %+v %v: want the per-task grant", au, err)
	}
	if env := s.taskEnv(person, "work", runs[0].Vars, map[string]string{}); env["GH_TOKEN"] != "magi-secret-github" {
		t.Fatalf("the variables of the task with the grant at work: %v", env)
	}

	res, runs = start(Engineering, args(""))
	if res.Refused || len(runs) != 1 || strings.Contains(res.Out, "GitHub token") {
		t.Fatalf("with no per-task grant: %+v, runs %d", res, len(runs))
	}
	if env := s.taskEnv(person, "work", runs[0].Vars, map[string]string{}); len(env) != 0 {
		t.Fatalf("the variables of the task with no grant at work: %v", env)
	}
	if env := s.taskEnv(person, "pr-merge", runs[0].Vars, map[string]string{}); env["GH_TOKEN"] != "magi-secret-github" {
		t.Fatalf("the variables of the task with no grant at pr-merge: %v", env)
	}

	res, runs = start(Persona, args("true"))
	if !res.Refused || len(runs) != 0 || !strings.Contains(res.Out, "Only the engineering persona can give a task the GitHub token.") {
		t.Fatalf("a different persona with the per-task grant: %+v, runs %d", res, len(runs))
	}
}
