package compose

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/authntest"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// With runners, the environment and the apprentice of a study are on the
// runner of the run, and the learn step is on Magi. Each failure goes to
// the learn step, which tells the person.
func TestStudyQueues(t *testing.T) {
	want := map[string]string{"prepare": "runner.${runner}.prepare", "study": "runner.${runner}.study",
		"learn": "magi.learn", "cleanup": "runner.${runner}.cleanup"}
	d := studyDefinition(true)
	if d.Name != Study || d.Start != "prepare" {
		t.Fatalf("definition %s starts at %s", d.Name, d.Start)
	}
	for _, st := range d.Steps {
		if st.Kind != "task" || deref(st.Queue) != want[st.Id] {
			t.Errorf("step %s: kind %s, queue %s, want a task on %s", st.Id, st.Kind, deref(st.Queue), want[st.Id])
		}
		delete(want, st.Id)
	}
	if len(want) != 0 {
		t.Errorf("steps that are not there: %v", want)
	}
	for _, st := range d.Steps[:2] {
		if st.Next["fail"] != "learn" {
			t.Errorf("step %s: a failure goes to %q, want learn", st.Id, st.Next["fail"])
		}
	}
	if d.Steps[1].Next["done"] != "learn" || d.Steps[2].Next["done"] != "cleanup" {
		t.Errorf("steps = %+v", d.Steps)
	}
	if q := deref(studyDefinition(false).Steps[1].Queue); q != "apprentice" {
		t.Errorf("with no runners the apprentice queue = %s", q)
	}
	// The prompt names each section that the learn step reads.
	for _, name := range studySections {
		if !strings.Contains(strings.ToLower(studyPrompt), "## "+name+"\n") {
			t.Errorf("the study prompt has no section %q", name)
		}
	}
}

const studyBriefText = `# Project brief

## What it is
Widgets is a shop for garden widgets.
Its users are garden clubs.

## Parts
- **widgets-api**: the HTTP service that sells widgets.
- widgets-cli: a command-line tool
  for the stock.

## Notes of the apprentice
- This is not a section of the brief.

## Build and test
1. ` + "`make build`" + `
2. ` + "`make test`" + `

## Files:
* api/: the HTTP service.
`

func TestParseBrief(t *testing.T) {
	b := parseBrief(studyBriefText)
	want := brief{
		"what it is":     {"Widgets is a shop for garden widgets.", "Its users are garden clubs."},
		"parts":          {"widgets-api: the HTTP service that sells widgets.", "widgets-cli: a command-line tool for the stock."},
		"build and test": {"`make build`", "`make test`"},
		"files":          {"api/: the HTTP service."},
	}
	if len(b) != len(want) {
		t.Fatalf("sections = %v", b)
	}
	for k, v := range want {
		if !slices.Equal(b[k], v) {
			t.Errorf("%s = %q, want %q", k, b[k], v)
		}
	}
}

// A brief in a slightly other format still parses: a list item
// "Section name: text", and a bold heading line. A bold line that is not a
// section ends the section before it, as a heading does.
func TestParseBriefOtherFormats(t *testing.T) {
	for _, c := range []struct{ name, text string }{
		{"list items", `Here is the brief of Widgets.

- What it is: Widgets is a shop for garden widgets.
- **Parts**: widgets-api, the HTTP service.
  - widgets-cli: a command-line tool
    for the stock.
- Build and test:
  - ` + "`make test`" + `
* Files: api/ has the HTTP service.
`},
		{"bold headings", `**What it is**
Widgets is a shop for garden widgets.

**Parts:**
- widgets-api, the HTTP service.
- widgets-cli: a command-line tool
  for the stock.

**Notes of the apprentice**
- This is not a section of the brief.

**Build and test**: ` + "`make test`" + `

__Files__
- api/ has the HTTP service.
`},
	} {
		b := parseBrief(c.text)
		want := brief{
			"what it is":     {"Widgets is a shop for garden widgets."},
			"parts":          {"widgets-api, the HTTP service.", "widgets-cli: a command-line tool for the stock."},
			"build and test": {"`make test`"},
			"files":          {"api/ has the HTTP service."},
		}
		if len(b) != len(want) {
			t.Errorf("%s: sections = %q", c.name, b)
			continue
		}
		for k, v := range want {
			if !slices.Equal(b[k], v) {
				t.Errorf("%s: %s = %q, want %q", c.name, k, b[k], v)
			}
		}
	}
	// In a brief with "##" headings, an item that starts with the name of a
	// section stays an item of its section, and a bold line is a line of
	// the item before it.
	b := parseBrief("## Files\n- Deploy: deploy/base has the manifests.\n**Stack**\n- api/: the HTTP service.\n")
	if want := []string{"Deploy: deploy/base has the manifests. Stack", "api/: the HTTP service."}; len(b) != 1 || !slices.Equal(b["files"], want) {
		t.Fatalf("a brief with headings = %q, want only files %q", b, want)
	}
}

// The prompt asks for the brief in the file BRIEF.md and for a short final
// message, not for the brief in the final message.
func TestStudyPromptAsksForTheFile(t *testing.T) {
	for _, want := range []string{"Write the brief to the file BRIEF.md at the root of the repository clone", "Create the file, or replace it when it is there.",
		"each with a \"##\" heading", "end with a short final message", "Do not put the brief in the final message.", "Do not change other files."} {
		if !strings.Contains(studyPrompt, want) {
			t.Errorf("the study prompt has no %q", want)
		}
	}
	if strings.Contains(studyPrompt, "Your answer is the brief") || strings.Contains(studyPrompt, "Do not change files.") {
		t.Errorf("the study prompt still asks for the brief in the answer:\n%s", studyPrompt)
	}
}

func TestUnsafeStatement(t *testing.T) {
	const up = "git.example.local"
	for _, c := range []struct{ text, want string }{
		{"The admin listens on 10.1.2.3.", "an IP address"},
		{"The cache is at fd00::1 on the node.", "an IP address"},
		{"It runs on 2001:0db8:0000:0000:0000:ff00:0042:8329.", "an IP address"},
		{"The chart pulls from https://registry.example.local/widgets.", "a URL with a host other than the upstream"},
		{"See https://docs.example.com/widgets for the guide.", "a URL with a host other than the upstream"},
		{"Production runs at shop.widgets.internal.", "a private host name"},
		{"Ask ops@example.com for access.", "an e-mail address"},
		{"The CI uses ghp_abcdefghijklmnopqrstuvwxyz0123456789.", "a word that looks like a secret"},
		{"Set API_KEY=abc123 in the environment.", "a word that looks like a secret"},
		{"The key is Q2hhbmdlTWUxMjM0NTY3ODkwYWJjZGVmZ2hpams.", "a word that looks like a secret"},
		{"-----BEGIN RSA PRIVATE KEY----- is in the repository.", "a word that looks like a secret"},
	} {
		if got := unsafeStatement(c.text, up); got != c.want {
			t.Errorf("%q: %q, want %q", c.text, got, c.want)
		}
	}
	for _, ok := range []string{
		"The repository is at https://git.example.local/team/widgets.git.",
		"The upstream mirror is git.example.local.",
		"Widgets is written in Rust and uses std::fs and tokio::net.",
		"The main code is in primitives/apprentice/magi_apprentice/supervisor.py.",
		"Version 1.4.2 is the current release.",
		"The meeting is at 10:30.",
		"Runners use a token with the scope magi:runner.",
	} {
		if got := unsafeStatement(ok, up); got != "" {
			t.Errorf("%q was dropped: %s", ok, got)
		}
	}
	// With no upstream, each URL is dropped.
	if got := unsafeStatement("See https://git.example.local/team/widgets.", ""); got != "a URL with a host other than the upstream" {
		t.Errorf("no upstream: %q", got)
	}
}

func TestPublicUpstream(t *testing.T) {
	for in, want := range map[string]string{
		"https://kim:tok3n@git.example.local/team/widgets.git": "https://git.example.local/team/widgets.git",
		"https://git.example.local/team/widgets.git":           "https://git.example.local/team/widgets.git",
		"git@git.example.local:team/widgets.git":               "git.example.local:team/widgets.git",
		"ssh://git@git.example.local:2222/team/widgets.git":    "ssh://git.example.local:2222/team/widgets.git",
		"/srv/git/widgets.git":                                 "/srv/git/widgets.git",
	} {
		if got := PublicUpstream(in); got != want {
			t.Errorf("PublicUpstream(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"https://git.example.local/team/widgets.git":    "git.example.local",
		"git.example.local:team/widgets.git":            "git.example.local",
		"ssh://git.example.local:2222/team/widgets.git": "git.example.local",
		"/srv/git/widgets.git":                          "",
	} {
		if got := upstreamHost(in); got != want {
			t.Errorf("upstreamHost(%q) = %q, want %q", in, got, want)
		}
	}
}

// studyWorkflow records the starts and gives the running studies.
type studyWorkflow struct {
	workflowapi.WorkflowService
	mu      sync.Mutex
	running []workflowapi.Run
	start   []workflowapi.StartRequest
	// ended are the runs that GetRun gives. The fake has no Reopen: a
	// retry-release that is not refused fails.
	ended []workflowapi.Run
	// listErr is the error of each ListRuns.
	listErr error
}

func (f *studyWorkflow) ListRuns(_ context.Context, r workflowapi.ListRunsRequest) (workflowapi.ListRunsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return workflowapi.ListRunsResponse{}, f.listErr
	}
	// The ended studies for the readers of an answer. The fake does not
	// filter the status and the var: the caller must check them.
	if deref(r.Definition) == Study && deref(r.Status) == "succeeded" {
		out := []workflowapi.Run{}
		for _, run := range f.ended {
			if run.Definition == Study {
				out = append(out, run)
			}
		}
		return workflowapi.ListRunsResponse{Runs: out}, nil
	}
	if r.Status == nil {
		var out []workflowapi.Run
		for _, run := range f.ended {
			if run.Definition == deref(r.Definition) {
				out = append(out, run)
			}
		}
		return workflowapi.ListRunsResponse{Runs: out}, nil
	}
	if deref(r.Definition) != Study || deref(r.Status) != "running" {
		return workflowapi.ListRunsResponse{Runs: []workflowapi.Run{}}, nil
	}
	return workflowapi.ListRunsResponse{Runs: slices.Clone(f.running)}, nil
}

func (f *studyWorkflow) Start(_ context.Context, r workflowapi.StartRequest) (workflowapi.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.start = append(f.start, r)
	return workflowapi.Run{Id: "run_study", Definition: r.Definition, Owner: deref(r.Owner), Status: "running", Vars: r.Vars}, nil
}

func (f *studyWorkflow) GetRun(_ context.Context, r workflowapi.GetRunRequest) (workflowapi.Run, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, run := range f.ended {
		if run.Id == r.Id {
			return run, nil
		}
	}
	return workflowapi.Run{}, rpc.NotFound("no run %s", r.Id)
}

func (f *studyWorkflow) starts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.start)
}

// studyServer starts a System with a MagiService on the real HTTP
// transport. One runner is connected with the repositories shop and
// handbook; handbook is read-only.
func studyServer(t *testing.T) (*System, *studyWorkflow, *magiapi.MagiClient, *authntest.Issuer) {
	t.Helper()
	wf := &studyWorkflow{}
	iss := authntest.New(t)
	tok, err := iss.Issue(authn.Principal{Subject: studyOwner, Kind: authn.KindService, Scopes: []string{"workflow:admin"}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	srv := &rpc.Server{Verifier: iss.Verifier(t), Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv.Register("WorkflowService", workflowapi.WorkflowServiceOps(wf))
	s := &System{Log: slog.New(slog.DiscardHandler), Cfg: Config{ServiceToken: tokens.Static(tok), Runner: "studio", Admins: []string{"user:admin@example.local"}}}
	srv.Register("MagiService", magiapi.MagiServiceOps(&Service{S: s}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	s.Workflow = workflowapi.NewWorkflowClient(rpc.NewClient(h.URL, rpc.StaticToken(tok)))
	// A secret rule for each task: the dispatch of a study must not have it.
	s.EgressRules = loadRules(t, `{"secrets": [{"placeholder": "magi-secret-forge", "secret": "f", "hosts": ["git.example.local"], "place": "header:authorization", "env": "FORGE_TOKEN"}]}`)
	now := uint64(time.Now().UnixMilli())
	s.fleet.seen(magiapi.RunnerInfo{Name: "pi", Repos: []string{"shop"}, SeenMs: now})
	s.fleet.seen(magiapi.RunnerInfo{Name: "studio", Repos: []string{"shop", "handbook"}, SeenMs: now,
		RepoFacts: []magiapi.RepoFacts{{Name: "handbook", ReadOnly: ptr(true)}}})
	return s, wf, magiapi.NewMagiClient(rpc.NewClient(h.URL, nil)), iss
}

// start-study through the real HTTP transport with the generated client:
// an operator or an administrator starts it; the run has the fixed study
// prompt, question mode, the readers, and a dispatch with no grants.
func TestStartStudy(t *testing.T) {
	s, wf, mc, iss := studyServer(t)
	if len(s.newDispatch("user:op@example.local", "", "", "").Grants) == 0 {
		t.Fatal("the test needs a secret rule that a code change gets")
	}
	user := startTaskCtx(t, iss, "user:a@example.local", authn.KindUser)
	if _, err := mc.StartStudy(user, magiapi.StartStudyRequest{Repo: "shop"}); rpc.CodeOf(err) != 403 || !strings.Contains(err.Error(), "an operator call needs scope magi:operate") {
		t.Fatalf("a user without the operator scope: %v", err)
	}
	if wf.starts() != 0 {
		t.Fatal("a refused call started a study")
	}
	op := startTaskCtx(t, iss, "user:op@example.local", authn.KindUser, ScopeOperate)
	got, err := mc.StartStudy(op, magiapi.StartStudyRequest{Repo: "handbook", Readers: []string{"user:kim@example.local", " group:family ", "user:kim@example.local"}})
	if err != nil {
		t.Fatal(err)
	}
	if got.Id != "run_study" || got.Kind != Study || got.Title != "Study of handbook" {
		t.Fatalf("task = %+v", got)
	}
	r := wf.start[0]
	if r.Definition != Study || deref(r.Owner) != "user:op@example.local" {
		t.Fatalf("start = %+v", r)
	}
	want := map[string]string{"repo": "handbook", "runner": "studio", "mode": QuestionMode, "instructions": studyPrompt,
		"readers": "user:kim@example.local,group:family", "title": "Study of handbook"}
	for k, v := range want {
		if r.Vars[k] != v {
			t.Errorf("var %s = %q, want %q", k, r.Vars[k], v)
		}
	}
	var d dispatch
	if err := json.Unmarshal([]byte(r.Vars[dispatchVar]), &d); err != nil || d.Principal != "user:op@example.local" || len(d.Grants) != 0 {
		t.Fatalf("dispatch = %+v, %v", d, err)
	}
	// The default reader is the caller. An administrator with no scope
	// can start a study. A runner that is not the default can do it.
	s.Cfg.Runner = "elsewhere"
	admin := startTaskCtx(t, iss, "user:admin@example.local", authn.KindUser)
	if _, err := mc.StartStudy(admin, magiapi.StartStudyRequest{Repo: "shop"}); err != nil {
		t.Fatal(err)
	}
	if v := wf.start[1].Vars; v["readers"] != "user:admin@example.local" || v["runner"] != "pi" {
		t.Fatalf("vars = %v", v)
	}
	for _, c := range []struct {
		req  magiapi.StartStudyRequest
		want string
	}{
		{magiapi.StartStudyRequest{Repo: "garden"}, "no connected runner has the repository garden. The repositories are: handbook, shop"},
		{magiapi.StartStudyRequest{Repo: " "}, "a repository is required"},
		{magiapi.StartStudyRequest{Repo: "shop", Readers: []string{"kim"}}, `the reader "kim" is not a subject or a group`},
		{magiapi.StartStudyRequest{Repo: "shop", Readers: []string{"user:kim@example.local,user:lee@example.local"}}, "is not a subject or a group"},
	} {
		if _, err := mc.StartStudy(op, c.req); rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.req, err, c.want)
		}
	}
	if wf.starts() != 2 {
		t.Fatalf("starts = %d, want 2", wf.starts())
	}
}

// At most two studies run at one time: one that runs leaves room for a
// second, and two leave none.
func TestStartStudyLimit(t *testing.T) {
	_, wf, mc, iss := studyServer(t)
	op := startTaskCtx(t, iss, "user:op@example.local", authn.KindUser, ScopeOperate)
	wf.running = []workflowapi.Run{{Id: "run_a", Definition: Study, Owner: "user:other@example.local"}}
	if _, err := mc.StartStudy(op, magiapi.StartStudyRequest{Repo: "shop"}); err != nil {
		t.Fatalf("one study runs: %v", err)
	}
	wf.running = append(wf.running, workflowapi.Run{Id: "run_b", Definition: Study, Owner: "user:op@example.local"})
	if _, err := mc.StartStudy(op, magiapi.StartStudyRequest{Repo: "shop"}); rpc.CodeOf(err) != 409 ||
		!strings.Contains(err.Error(), "2 studies run now, and that is the limit") {
		t.Fatalf("two studies run: %v", err)
	}
	if wf.starts() != 1 {
		t.Fatalf("starts = %d, want 1", wf.starts())
	}
}

// Magi refuses a code change and a release for a read-only repository,
// with a message that says why. The repository of a different runner that
// is not read-only is not refused.
func TestCodeChangeRefusedOnReadOnlyRepository(t *testing.T) {
	s, wf := startSystem(t)
	now := uint64(time.Now().UnixMilli())
	s.fleet.seen(magiapi.RunnerInfo{Name: "studio", Repos: []string{"handbook", "magi"}, Publishes: []string{"magi"}, CanPublish: true, SeenMs: now,
		RepoFacts: []magiapi.RepoFacts{{Name: "handbook", ReadOnly: ptr(true)}, {Name: "magi", ReadOnly: ptr(false)}}})
	from := origin{dispatch: testDispatch("user:a@example.local", "")}
	_, err := s.startCodeChange(context.Background(), "user:a@example.local", from, "Fix the index", "Fix the index page.", "handbook", "", "", "", "")
	if rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), "the repository handbook is read-only on runner studio: it is for investigations and studies only, so Magi does not start a code change for it") {
		t.Fatalf("a code change on a read-only repository: %v", err)
	}
	if len(wf.start) != 0 {
		t.Fatal("the refused code change started")
	}
	if _, err := s.startCodeChange(context.Background(), "user:a@example.local", from, "Fix the worker", "Fix the worker.", "magi", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
}

// retry-release refuses a task of a read-only repository, through the real
// HTTP transport: a release is a change of what runs.
func TestRetryReleaseRefusedOnReadOnlyRepository(t *testing.T) {
	_, wf, mc, iss := studyServer(t)
	wf.ended = []workflowapi.Run{{Id: "run_rel", Definition: CodeChange, Status: "succeeded", Vars: map[string]string{
		"task.result": RetryResults[0], "runner": "studio", "repo": "handbook", "merge.commit": "0123456789abcdef", "merge.bundle": "sha256:b"}}}
	op := startTaskCtx(t, iss, "user:op@example.local", authn.KindUser, ScopeOperate)
	_, err := mc.RetryRelease(op, magiapi.RetryReleaseRequest{Task: "run_rel"})
	if rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), "the repository handbook is read-only on runner studio: it is for investigations and studies only, so Magi does not start a release for it") {
		t.Fatalf("retry-release on a read-only repository: %v", err)
	}
}

// list-tasks gives the studies with the code changes, the newest first,
// and get-task gives a study (magi tasks, magi task ID).
func TestListTasksHasStudies(t *testing.T) {
	_, wf, mc, iss := studyServer(t)
	wf.ended = []workflowapi.Run{
		{Id: "run_change", Definition: CodeChange, Status: "running", CurrentStep: "work", CreatedMs: 1, Vars: map[string]string{"title": "Fix the index"}},
		{Id: "run_question", Definition: Investigation, Status: "running", CreatedMs: 3, Vars: map[string]string{"title": "Why?"}},
		{Id: "run_study", Definition: Study, Status: "running", CurrentStep: "study", CreatedMs: 2, Vars: map[string]string{"title": "Study of shop", "repo": "shop"}},
	}
	user := startTaskCtx(t, iss, "user:a@example.local", authn.KindUser)
	res, err := mc.ListTasks(user, magiapi.ListTasksRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, task := range res.Tasks {
		ids = append(ids, task.Id+" "+task.Kind)
	}
	if !slices.Equal(ids, []string{"run_study study", "run_change code-change"}) {
		t.Fatalf("tasks = %q", ids)
	}
	if res, err := mc.ListTasks(user, magiapi.ListTasksRequest{Limit: ptr(uint64(1))}); err != nil || len(res.Tasks) != 1 || res.Tasks[0].Id != "run_study" {
		t.Fatalf("limit 1: %+v, %v", res.Tasks, err)
	}
	got, err := mc.GetTask(user, magiapi.GetTaskRequest{Id: "run_study"})
	if err != nil || got.Kind != Study || got.CurrentStep != "study" || deref(got.Repo) != "shop" {
		t.Fatalf("task = %+v, %v", got, err)
	}
}
