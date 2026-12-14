package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log/slog"
	"maps"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// startTaskSystem starts a System with a MagiService on the real HTTP
// transport. The workflow service records the starts.
func startTaskSystem(t *testing.T) (*System, *startWorkflow, *magiapi.MagiClient, *authn.Issuer) {
	t.Helper()
	s, wf := startSystem(t)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv.Register("MagiService", magiapi.MagiServiceOps(&Service{S: s}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	return s, wf, magiapi.NewMagiClient(rpc.NewClient(h.URL, nil)), iss
}

// startTaskCtx is the context of one caller.
func startTaskCtx(t *testing.T, iss *authn.Issuer, sub, kind string, scopes ...string) context.Context {
	t.Helper()
	tok, err := iss.Issue(authn.Principal{Subject: sub, Kind: kind, Scopes: scopes}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return rpc.WithToken(context.Background(), tok)
}

// The model field of StartTask needs an operator; an operator sets the var
// "model" of the run.
func TestStartTaskModel(t *testing.T) {
	_, wf, mc, iss := startTaskSystem(t)
	model := `{"name": "glm-5.3-coder", "max_tokens": 8000}`
	user := startTaskCtx(t, iss, "user:a@example.local", authn.KindUser)
	if _, err := mc.StartTask(user, magiapi.StartTaskRequest{Kind: CodeChange, Instructions: "A change.",
		Model: ptr(model)}); rpc.CodeOf(err) != 403 {
		t.Fatalf("a user without the operator scope: %v", err)
	}
	op := startTaskCtx(t, iss, "user:op@example.local", authn.KindUser, ScopeOperate)
	if _, err := mc.StartTask(op, magiapi.StartTaskRequest{Kind: CodeChange, Instructions: "A change.",
		Model: ptr(model)}); err != nil {
		t.Fatal(err)
	}
	if got := wf.last().Vars["model"]; got != model {
		t.Fatalf("model var = %q, want %q", got, model)
	}
	// Without a model, the var stays out.
	if _, err := mc.StartTask(op, magiapi.StartTaskRequest{Kind: CodeChange, Instructions: "Another change."}); err != nil {
		t.Fatal(err)
	}
	if v, ok := wf.last().Vars["model"]; ok {
		t.Fatalf("model var = %q, want none", v)
	}
}

// The cost limit of a model choice goes through the HTTP transport into the
// var "model" of the run, which the work step gives the apprentice
// (magi/runner, TestWorkStepCostLimit). A limit that is not a number of
// dollars above 0 is invalid.
func TestStartTaskCostLimit(t *testing.T) {
	_, wf, mc, iss := startTaskSystem(t)
	op := startTaskCtx(t, iss, "user:op@example.local", authn.KindUser, ScopeOperate)
	model := `{"name": "gemini-4-neon", "max_cost_usd": 2}`
	if _, err := mc.StartTask(op, magiapi.StartTaskRequest{Kind: CodeChange, Instructions: "A change.", Model: ptr(model)}); err != nil {
		t.Fatal(err)
	}
	if got := wf.last().Vars["model"]; got != model {
		t.Fatalf("model var = %q, want %q", got, model)
	}
	count := func() int {
		wf.mu.Lock()
		defer wf.mu.Unlock()
		return len(wf.start)
	}
	starts := count()
	for _, bad := range []string{`{"name": "gemini-4-neon", "max_cost_usd": 0}`, `{"name": "gemini-4-neon", "max_cost_usd": -1}`,
		`{"name": "gemini-4-neon", "max_cost_usd": "2"}`, `{"name": "gemini-4-neon", "max_cost_usd": null}`} {
		_, err := mc.StartTask(op, magiapi.StartTaskRequest{Kind: CodeChange, Instructions: "A change.", Model: ptr(bad)})
		if rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), "max_cost_usd must be a number of dollars above 0") {
			t.Fatalf("model %s: %v, want invalid", bad, err)
		}
	}
	if count() != starts {
		t.Fatalf("an invalid cost limit started a run")
	}
}

// The base field of StartTask needs an operator, must be a commit, and an
// operator sets the var "base" of the run.
func TestStartTaskBase(t *testing.T) {
	_, wf, mc, iss := startTaskSystem(t)
	base := "0123456789abcdef"
	user := startTaskCtx(t, iss, "user:a@example.local", authn.KindUser)
	if _, err := mc.StartTask(user, magiapi.StartTaskRequest{Kind: CodeChange, Instructions: "A change.",
		Base: ptr(base)}); rpc.CodeOf(err) != 403 {
		t.Fatalf("a user without the operator scope: %v", err)
	}
	op := startTaskCtx(t, iss, "user:op@example.local", authn.KindUser, ScopeOperate)
	// A value that is not hex of 7 to 40 characters is invalid.
	for _, bad := range []string{"01234", "0123456789abcdeZ", "0123456789abcdef0123456789abcdef0123456789abcdef"} {
		if _, err := mc.StartTask(op, magiapi.StartTaskRequest{Kind: CodeChange, Instructions: "A change.",
			Base: ptr(bad)}); rpc.CodeOf(err) != 400 {
			t.Fatalf("base %q: %v, want invalid", bad, err)
		}
	}
	if _, err := mc.StartTask(op, magiapi.StartTaskRequest{Kind: CodeChange, Instructions: "A change.",
		Base: ptr(base)}); err != nil {
		t.Fatal(err)
	}
	if got := wf.last().Vars["base"]; got != base {
		t.Fatalf("base var = %q, want %q", got, base)
	}
	// Without a base, the var stays out.
	if _, err := mc.StartTask(op, magiapi.StartTaskRequest{Kind: CodeChange, Instructions: "Another change."}); err != nil {
		t.Fatal(err)
	}
	if v, ok := wf.last().Vars["base"]; ok {
		t.Fatalf("base var = %q, want none", v)
	}
}

// The view of a task that waits has the prompt and the decisions of the
// step at which it waits, not of a fixed step of the definition. A task
// that does not wait for a person has none.
func TestTaskViewHasTheDecisionsOfItsStep(t *testing.T) {
	view := func(def, step, status string, vars map[string]string) magiapi.Task {
		return task(workflowapi.Run{Id: "run_1", Definition: def, Status: status, CurrentStep: step, Vars: vars})
	}
	for _, c := range []struct {
		def, step string
		decisions string
		prompt    string
	}{
		{CodeChange, "review", "approve revise reject", "Approve to merge"},
		{CodeChange, "blocked", "resume check reject", "The apprentice stopped"},
		{TaskQueue, "stopped", "retry skip stop", `The queue stopped at the task "Fix the docs": the code change failed.`},
	} {
		got := view(c.def, c.step, "waiting", map[string]string{"queue.title": "Fix the docs", "queue.why": "the code change failed."})
		if strings.Join(got.Decisions, " ") != c.decisions || !strings.Contains(deref(got.WaitingFor), c.prompt) {
			t.Fatalf("%s at %s: decisions %v, prompt %q", c.def, c.step, got.Decisions, deref(got.WaitingFor))
		}
	}
	if got := view(CodeChange, "work", "running", nil); got.WaitingFor != nil || len(got.Decisions) != 0 {
		t.Fatalf("a task that works: %+v", got)
	}
}

// The description of a task for a persona tells the summary of the last
// work round only, and the verdicts of the readers of the change. The
// summary of an earlier round tells a design that the later round removed.
func TestDescribeTaskTellsTheLastRoundAndTheReaders(t *testing.T) {
	note := func(s string) []workflowapi.Progress { return []workflowapi.Progress{{Note: s}} }
	run := workflowapi.Run{Id: "run_1", Definition: CodeChange, Status: "waiting", CurrentStep: "review",
		Vars: map[string]string{"title": "Add the list", "checker.verdict": "revise", "review.model_verdict": "approve"},
		History: []workflowapi.StepState{
			{Step: "work", Status: "done", Outcome: ptr("done"), Progress: note("apprentice finished after 9 steps: the list is in the knowledge system")},
			{Step: "check", Status: "done", Outcome: ptr("pass")},
			{Step: "review", Status: "done", Outcome: ptr("revise")},
			{Step: "work", Status: "done", Outcome: ptr("done"), Progress: note("apprentice finished after 5 steps: the list is in the artifact store. " + strings.Repeat("x", 600) + " END")},
			{Step: "check", Status: "done", Outcome: ptr("pass")},
			{Step: "review", Status: "waiting"},
		}}
	got := describeTask(run)
	for _, want := range []string{"an earlier round", "the list is in the artifact store", " END", "the checker found defects; the model review found no defect",
		"Do not say that the reviews passed", "Decisions: approve, revise, reject"} {
		if !strings.Contains(got, want) {
			t.Fatalf("no %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, "knowledge system") {
		t.Fatalf("the summary of the earlier round is in:\n%s", got)
	}
	run.Vars["checker.verdict"] = "approve"
	if got := describeTask(run); strings.Contains(got, "Do not say") || !strings.Contains(got, "the checker found no defect") {
		t.Fatalf("with two approvals:\n%s", got)
	}
	delete(run.Vars, "checker.verdict")
	delete(run.Vars, "review.model_verdict")
	if got := describeTask(run); strings.Contains(got, "Readers of the change") {
		t.Fatalf("with no reader:\n%s", got)
	}
}

// The persona text for the three states of the checker at the last check: a
// clean pass, findings that the worker answered and that no reader read
// again, and open findings.
func TestDescribeTaskTellsAnsweredFindings(t *testing.T) {
	run := workflowapi.Run{Id: "run_1", Definition: CodeChange, Status: "waiting", CurrentStep: "review",
		Vars: map[string]string{"title": "Add the list"}}
	const passed, open = "Do not say that the reviews passed.", "Do not say that the checker passed the change, and do not say that its findings are open."
	for _, c := range []struct {
		vars       map[string]string
		line       string
		has, hasNo []string
	}{
		{map[string]string{"checker.verdict": "approve"}, "Readers of the change at the last check: the checker found no defect.\n",
			nil, []string{"Do not say"}},
		{map[string]string{"checker.verdict": "answered", "checker.answered": "2"},
			"Readers of the change at the last check: the checker found defects in an earlier round; the worker answered them in round 2 " +
				"(the checker did not read the change again). No reader read the answers of the worker. " + open + "\n",
			nil, []string{passed}},
		{map[string]string{"checker.verdict": "revise"}, "Readers of the change at the last check: the checker found defects. " +
			"The findings are in the message that asked for the review. " + passed + "\n", nil, []string{open}},
		// An answer of the worker and an open finding of the model review.
		{map[string]string{"checker.verdict": "answered", "checker.answered": "3", "review.model_verdict": "revise"}, "",
			[]string{"the worker answered them in round 3 (the checker did not read the change again); the model review found defects.", passed, open}, nil},
	} {
		run.Vars = map[string]string{"title": "Add the list"}
		maps.Copy(run.Vars, c.vars)
		got := describeTask(run)
		if c.line != "" && !strings.Contains(got, c.line) {
			t.Fatalf("%v: no %q in:\n%s", c.vars, c.line, got)
		}
		for _, w := range c.has {
			if !strings.Contains(got, w) {
				t.Fatalf("%v: no %q in:\n%s", c.vars, w, got)
			}
		}
		for _, w := range c.hasNo {
			if strings.Contains(got, w) {
				t.Fatalf("%v: %q in:\n%s", c.vars, w, got)
			}
		}
	}
}

// The view of a task has the pull request address when the run has pr.url.
func TestTaskViewHasThePullRequest(t *testing.T) {
	view := func(def, step, status string, vars map[string]string) magiapi.Task {
		return task(workflowapi.Run{Id: "run_1", Definition: def, Status: status, CurrentStep: step, Vars: vars})
	}
	got := view(CodeChange, "pr-wait", "waiting", map[string]string{"pr.url": "https://github.com/o/r/pull/7"})
	if got.PullRequest == nil || *got.PullRequest != "https://github.com/o/r/pull/7" {
		t.Fatalf("pull request = %v, want %q", got.PullRequest, "https://github.com/o/r/pull/7")
	}
	// Without pr.url, PullRequest is nil.
	got = view(CodeChange, "work", "running", nil)
	if got.PullRequest != nil {
		t.Fatalf("pull request = %v, want nil", got.PullRequest)
	}
	// A succeeded task keeps its pull request.
	got = view(CodeChange, "done", "succeeded", map[string]string{"task.result": "published", "pr.url": "https://github.com/o/r/pull/7"})
	if got.Status != "published" {
		t.Fatalf("status = %q, want %q", got.Status, "published")
	}
	if got.PullRequest == nil || *got.PullRequest != "https://github.com/o/r/pull/7" {
		t.Fatalf("pull request = %v, want %q", got.PullRequest, "https://github.com/o/r/pull/7")
	}
}

// The view of a task has the merge-after task when the run has merge.after.
func TestTaskViewHasTheTaskOfTheMergeWait(t *testing.T) {
	view := func(def, step, status string, vars map[string]string) magiapi.Task {
		return task(workflowapi.Run{Id: "run_2", Definition: def, Status: status, CurrentStep: step, Vars: vars})
	}
	got := view(CodeChange, "merge-wait", "waiting", map[string]string{"merge.after": "run_1"})
	if got.MergeAfter == nil || *got.MergeAfter != "run_1" {
		t.Fatalf("merge after = %v, want %q", got.MergeAfter, "run_1")
	}
	// Without merge.after, MergeAfter is nil.
	got = view(CodeChange, "work", "running", nil)
	if got.MergeAfter != nil {
		t.Fatalf("merge after = %v, want nil", got.MergeAfter)
	}
}
