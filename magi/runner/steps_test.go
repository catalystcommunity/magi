package runner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
	"github.com/catalystcommunity/magi/primitives/execution/sandbox"
)

// The note of an environment with the egress proxy (a VM or bubblewrap)
// tells that the network goes
// through the proxy. A worker read "no network card" once and did not try
// a download.
func TestEnvNetworkNote(t *testing.T) {
	linux := &sandbox.VM{Kernel: "vmlinux"}
	mac := &sandbox.VM{Template: "template"}
	cases := []struct {
		vm    *sandbox.VM
		proxy bool
		want  string
	}{
		{mac, true, "The environment is a macOS VM. Its network goes through the egress proxy at 127.0.0.1:3128: the hosts that the egress policy allows are reachable."},
		{mac, false, "The environment is a macOS VM with no network (no egress proxy)."},
		{linux, true, "The environment is a VM. Its network goes through the egress proxy: the hosts that the egress policy allows are reachable."},
		{linux, false, "The environment is a VM with no network (no egress proxy)."},
		{nil, true, "The environment has its network through the egress proxy: the hosts that the egress policy allows are reachable."},
		{nil, false, "The environment uses the network of the runner machine (no egress proxy)."},
	}
	for _, c := range cases {
		got := envNetworkNote(c.vm, c.proxy)
		if got != c.want {
			t.Errorf("note (vm %+v, proxy %v) = %q, want %q", c.vm, c.proxy, got, c.want)
		}
		if c.proxy && (strings.Contains(got, "no network") || !strings.Contains(got, "reachable")) {
			t.Errorf("the note of an environment with the egress proxy reads as no network: %q", got)
		}
	}
}

func hasNote(notes []string, want string) bool {
	for _, n := range notes {
		if strings.Contains(n, want) {
			return true
		}
	}
	return false
}

// fakeApprentice writes a Python package that stands in for
// `python -m magi_apprentice run`: it prints the JSON result line that the
// test wants. It also writes the arguments that it got to args.txt in the
// package, so that a test can check the flags of the call.
func fakeApprentice(t *testing.T, result string) (python, path string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	d := t.TempDir()
	pkg := filepath.Join(d, "magi_apprentice")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "import json, os, sys\n" +
		"d = os.path.dirname(os.path.abspath(__file__))\n" +
		"open(os.path.join(d, 'args.txt'), 'w').write('\\n'.join(sys.argv[1:]))\n" +
		"open(os.path.join(d, 'env.txt'), 'w').write('\\n'.join(k + '=' + v for k, v in sorted(os.environ.items()) if k.startswith('MAGI_APPRENTICE_')))\n" +
		"print(json.dumps(" + result + "))\n"
	if err := os.WriteFile(filepath.Join(pkg, "__main__.py"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return python, d
}

// workStep runs the work step with a fake apprentice. It returns the outputs
// and the notes that the runner sent.
func workStep(t *testing.T, result string) (map[string]string, []string) {
	t.Helper()
	outputs, notes, _ := workStepVars(t, result, nil)
	return outputs, notes
}

// workStepVars also sets vars of the assignment, and gives the arguments that
// the apprentice got.
func workStepVars(t *testing.T, result string, vars map[string]string) (map[string]string, []string, string) {
	t.Helper()
	res, notes, args := workStepResult(t, result, vars)
	return res.Outputs, notes, args
}

// workStepResult runs the work step and gives the whole result.
func workStepResult(t *testing.T, result string, vars map[string]string) (Result, []string, string) {
	t.Helper()
	return workStepConfig(t, result, vars, Config{})
}

// workStepConfig also takes the runner configuration (StateDir is set here).
func workStepConfig(t *testing.T, result string, vars map[string]string, cfg Config) (Result, []string, string) {
	t.Helper()
	res, fake, args, _ := apprenticeStep(t, "work", result, vars, cfg)
	return res, fake.notes, args
}

// apprenticeStep runs the step of the apprentice with the name step (work,
// or investigate for a question). It also gives the fake of Magi, and the
// arguments and the MAGI_APPRENTICE_ variables that the apprentice got.
func apprenticeStep(t *testing.T, step, result string, vars map[string]string, cfg Config) (Result, *fakeMagi, string, string) {
	t.Helper()
	python, path := fakeApprentice(t, result)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	fake := &fakeMagi{artifacts: map[string][]byte{}}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}, MaxBody: 64 << 20}
	srv.Register("RunnerService", magiapi.RunnerServiceOps(fake))
	ts := httptest.NewServer(rpc.Mux(srv, nil))
	defer ts.Close()
	tok, _ := iss.Issue(authn.Principal{Subject: "runner:test", Kind: authn.KindService, Scopes: []string{"magi:runner"}}, time.Hour)
	cfg.StateDir = t.TempDir()
	r := &Runner{Cfg: cfg, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Magi: magiapi.NewRunnerClient(rpc.NewClient(ts.URL, rpc.StaticToken(tok)))}
	r.Cfg.Apprentice.Python, r.Cfg.Apprentice.Path = python, path
	r.changedHook = func(a magiapi.RunnerAssignment) bool { return a.Vars["test.changed"] == "true" }
	if vars == nil {
		vars = map[string]string{}
	}
	for k, v := range map[string]string{"environment": "e", "workdir": "/work/repo", "instructions": "do it"} {
		vars[k] = v
	}
	res, err := r.work(context.Background(),
		magiapi.RunnerAssignment{Run: "run_w", Step: step, Vars: vars},
		magiapi.RunnerStep{Run: "run_w", Step: step, Claim: "c"})
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(path, "magi_apprentice", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	return res, fake, read("args.txt"), read("env.txt")
}

// A question (the investigate step) runs the apprentice in question mode:
// no check, no review, no supervisor, no lessons, and shorter limits. The
// summary is the answer, and the runner posts nothing to the person: the
// answer step of Magi tells them.
func TestInvestigateStep(t *testing.T) {
	var cfg Config
	cfg.Apprentice.SupervisorModel, cfg.Apprentice.ReviewModel, cfg.Apprentice.WorkReview, cfg.Apprentice.Tester = "sup", "rev", true, true
	cfg.Apprentice.MaxSteps = 400
	vars := map[string]string{"mode": "question", "title": "Chain limit", "check_command": "./tools/check.sh", "lessons": "a lesson"}
	res, fake, args, env := apprenticeStep(t, "investigate",
		`{"status": "finished", "outcome": "done", "summary": "The limit is 4 (events.go:70).", "steps": 5, "tool_calls": 9}`, vars, cfg)
	if res.Outcome != "done" || res.Outputs["apprentice.summary"] != "The limit is 4 (events.go:70)." || res.Outputs["apprentice.status"] != "finished" {
		t.Fatalf("result = %+v", res)
	}
	if !strings.Contains(args, "--question") || !strings.Contains(args, "--title\nChain limit") {
		t.Errorf("arguments = %q", args)
	}
	for _, flag := range []string{"--check-command", "--lessons", "--supervisor-model", "--review-model", "--tester", "--max-steps", "--review-comment", "--base-commit"} {
		if strings.Contains(args, flag) {
			t.Errorf("a question got %s: %q", flag, args)
		}
	}
	if !strings.Contains(env, "MAGI_APPRENTICE_MAX_STEPS=60") || !strings.Contains(env, "MAGI_APPRENTICE_MAX_SECONDS=900") {
		t.Errorf("limits = %q", env)
	}
	if len(fake.posts) != 0 {
		t.Errorf("the runner posted to the person: %q", fake.posts)
	}
	if _, ok := res.Outputs["plan.tried"]; ok {
		t.Errorf("a question got a plan: %+v", res.Outputs)
	}
	// A stop at a limit or by a guard goes on with what the apprentice
	// found; the runner sends no "Task blocked" report.
	res, fake, _, _ = apprenticeStep(t, "investigate",
		`{"status": "loop", "outcome": "blocked", "summary": "I found a.go:1 and then repeated a command.", "steps": 9, "tool_calls": 9}`, vars, cfg)
	if res.Outcome != "blocked" || res.Outputs["apprentice.summary"] == "" || res.Outputs["apprentice.blocked"] != "" || len(fake.posts) != 0 {
		t.Fatalf("blocked: result = %+v, posts = %q", res, fake.posts)
	}
	// An error is the outcome "fail" with the outputs, not a failed step
	// with no outputs: the answer step then tells the person why.
	res, _, _, _ = apprenticeStep(t, "investigate",
		`{"status": "error", "outcome": "fail", "summary": "The model call failed.", "steps": 1, "tool_calls": 0, "error": "HTTP 500"}`, vars, cfg)
	if res.Outcome != "fail" || res.Outputs["apprentice.error"] != "HTTP 500" {
		t.Fatalf("error: result = %+v", res)
	}
	// The same code is a change with the step name work and no mode.
	_, fake, args, env = apprenticeStep(t, "work", `{"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}`, nil, cfg)
	if strings.Contains(args, "--question") || !strings.Contains(env, "MAGI_APPRENTICE_MAX_STEPS=150") || len(fake.posts) == 0 {
		t.Errorf("work: arguments = %q, env = %q, posts = %q", args, env, fake.posts)
	}
}

// A guard stop or a gone endpoint is the outcome "blocked", not a failed
// step: the work stays, and the backup step of Magi decides and tells the
// person. The error goes to the outputs.
func TestWorkStepBlocked(t *testing.T) {
	res, fake, _, _ := apprenticeStep(t, "work", `{"status": "blocked_provider", "outcome": "blocked", "summary": "The model call failed.",
		"steps": 1, "tool_calls": 0, "error": "HTTP 429: BudgetLimitError"}`, nil, Config{})
	notes := fake.notes
	if res.Outcome != "blocked" || res.Outputs["apprentice.blocked"] != "true" || res.Outputs["apprentice.steps"] != "1" ||
		res.Outputs["apprentice.error"] != "HTTP 429: BudgetLimitError" || res.Outputs["apprentice.status"] != "blocked_provider" {
		t.Fatalf("result = %+v", res)
	}
	if !hasNote(notes, "apprentice blocked_provider after 1 steps, 0 tool calls: The model call failed.") {
		t.Errorf("notes = %q", notes)
	}
	if hasReport(fake, "Task blocked") {
		t.Errorf("the runner told the person; the backup step does that: %q", fake.posts)
	}
	// A done round clears the flag of an earlier blocked round.
	res, _, _ = workStepResult(t, `{"status": "finished", "outcome": "done", "summary": "done", "steps": 2, "tool_calls": 2}`,
		map[string]string{"apprentice.blocked": "true"})
	if v, ok := res.Outputs["apprentice.blocked"]; res.Outcome != "done" || !ok || v != "" {
		t.Fatalf("result = %+v", res)
	}
}

// A loop stop or a stall with a change in the work tree goes to the check. With no
// change, a person decides.
func TestWorkStepLoopWithChangeGoesToCheck(t *testing.T) {
	const loop = `{"status": "loop", "outcome": "blocked", "summary": "The same call 5 times.", "steps": 9, "tool_calls": 9}`
	res, notes, _ := workStepResult(t, loop, map[string]string{"test.changed": "true"})
	if res.Outcome != "done" || res.Outputs["apprentice.guard_stop"] != "true" || res.Outputs["apprentice.blocked"] != "" ||
		!hasNote(notes, "The apprentice stopped in a loop, and the environment has a change. The checks decide about the change.") {
		t.Fatalf("result = %+v, notes = %q", res, notes)
	}
	res, _, _ = workStepResult(t, loop, nil)
	if res.Outcome != "blocked" || res.Outputs["apprentice.guard_stop"] != "" {
		t.Fatalf("a loop with no change: %+v", res)
	}
	res, _, _ = workStepResult(t, `{"status": "stalled", "outcome": "blocked", "summary": "s", "steps": 9, "tool_calls": 9}`,
		map[string]string{"test.changed": "true"})
	if res.Outcome != "done" || res.Outputs["apprentice.guard_stop"] != "true" {
		t.Fatalf("a stall with a change: %+v", res)
	}
	res, _, _ = workStepResult(t, `{"status": "stalled", "outcome": "blocked", "summary": "s", "steps": 9, "tool_calls": 9}`, nil)
	if res.Outcome != "blocked" || res.Outputs["apprentice.guard_stop"] != "" {
		t.Fatalf("a stall with no change: %+v", res)
	}
	// A finished round clears the mark of an earlier round.
	res, _, _ = workStepResult(t, `{"status": "finished", "outcome": "done", "summary": "done", "steps": 2, "tool_calls": 2}`,
		map[string]string{"apprentice.guard_stop": "true"})
	if v, ok := res.Outputs["apprentice.guard_stop"]; !ok || v != "" {
		t.Fatalf("result = %+v", res)
	}
}

// The work step counts its rounds (work.round): the note of the check step
// names the round in which the worker answered the findings of the checker.
// A blocked round is a round too.
func TestWorkStepCountsTheRounds(t *testing.T) {
	const done = `{"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}`
	res, _, _ := workStepResult(t, done, nil)
	if res.Outcome != "done" || res.Outputs["work.round"] != "1" {
		t.Fatalf("the first round: %+v", res)
	}
	res, _, _ = workStepResult(t, done, map[string]string{"work.round": "1"})
	if res.Outcome != "done" || res.Outputs["work.round"] != "2" {
		t.Fatalf("the second round: %+v", res)
	}
	res, _, _ = workStepResult(t, `{"status": "blocked_provider", "outcome": "blocked", "summary": "s", "steps": 1, "tool_calls": 0}`,
		map[string]string{"work.round": "2"})
	if res.Outcome != "blocked" || res.Outputs["work.round"] != "3" {
		t.Fatalf("a blocked round: %+v", res)
	}
}

// After a blocked round the apprentice gets the comment of the "blocked"
// decision; after a review, the review comment.
func TestWorkStepRoundComment(t *testing.T) {
	vars := map[string]string{"review.comment": "fix the test", "blocked.comment": "use the cache", "apprentice.blocked": "true"}
	_, _, args := workStepResult(t, `{"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}`, vars)
	if !strings.Contains(args, "--review-comment\nuse the cache") {
		t.Errorf("arguments after a blocked round = %q", args)
	}
	vars = map[string]string{"review.comment": "fix the test", "blocked.comment": "use the cache", "apprentice.blocked": ""}
	_, _, args = workStepResult(t, `{"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}`, vars)
	if !strings.Contains(args, "--review-comment\nfix the test") {
		t.Errorf("arguments after a review = %q", args)
	}
}

// The work step turns the usage of the apprentice into outputs and a note
// with the cost.
func TestWorkStepCostOutputs(t *testing.T) {
	outputs, notes := workStep(t, `{"status": "finished", "summary": "done", "steps": 3, "tool_calls": 7,
		"usage": {"prompt_tokens": 1200, "completion_tokens": 300, "cached_tokens": 400, "cost": 0.031,
			"models": [{"role": "run", "model": "gemini-4-neon", "prompt_tokens": 1200, "completion_tokens": 300, "cached_tokens": 400, "cost": 0.031}]}}`)
	if outputs["apprentice.cost_usd"] != "0.031" {
		t.Errorf("cost_usd = %q", outputs["apprentice.cost_usd"])
	}
	if outputs["apprentice.prompt_tokens"] != "1200" {
		t.Errorf("prompt_tokens = %q", outputs["apprentice.prompt_tokens"])
	}
	if outputs["apprentice.completion_tokens"] != "300" || outputs["apprentice.cached_tokens"] != "400" {
		t.Errorf("completion_tokens = %q, cached_tokens = %q", outputs["apprentice.completion_tokens"], outputs["apprentice.cached_tokens"])
	}
	if !hasNote(notes, "apprentice finished after 3 steps, 7 tool calls (cost $0.031); gemini-4-neon: 1.2k prompt (400 cached), 300 completion, $0.031: done") {
		t.Errorf("no note with the cost: %q", notes)
	}
}

// The apprentice logs the dollars of the round after each paid model call
// (spent_usd). Each note of the step carries the newest value, so a round
// that the runner loses keeps its spend in the task. The words in a
// progress note (a command) are no spend.
func TestWorkStepSendsTheSpend(t *testing.T) {
	logs := `{"time":"t","level":"INFO","msg":'progress: working: a model call'}
{"time":"t","level":"INFO","msg":'spent_usd: 0.250000'}
{"time":"t","level":"INFO","msg":'progress: step 5, 5 tool calls: bash echo "spent_usd: 9"'}
{"time":"t","level":"INFO","msg":'spent_usd: 0.700000'}
{"time":"t","level":"INFO","msg":'progress: step 10, 10 tool calls: bash ls'}
`
	_, fake, _, _ := apprenticeStep(t, "work", "(sys.stderr.write(\"\"\""+logs+"\"\"\"), "+
		`{"status": "finished", "outcome": "done", "summary": "done", "steps": 12, "tool_calls": 12, "usage": {"cost": 0.9}})[1]`, nil, Config{})
	got := map[string]string{}
	for i, n := range fake.notes {
		if fake.costs[i] != nil {
			got[n] = fmt.Sprintf("%.2f", *fake.costs[i])
		} else {
			got[n] = "none"
		}
	}
	want := map[string]string{"working: a model call": "none", `step 5, 5 tool calls: bash echo "spent_usd: 9`: "0.25",
		"step 10, 10 tool calls: bash ls": "0.70", "apprentice finished after 12 steps, 12 tool calls (cost $0.900): done": "0.90"}
	for n, c := range want {
		if got[n] != c {
			t.Errorf("note %q: cost %q, want %q (all: %v)", n, got[n], c, got)
		}
	}
}

// The work step gives the apprentice the model var with the cost limit of
// StartTask (magi/compose, TestStartTaskCostLimit). A round that stops at
// the limit goes to the checks with its work, and its note tells the cost.
func TestWorkStepCostLimit(t *testing.T) {
	model := `{"name": "gemini-4-neon", "max_cost_usd": 2}`
	res, notes, args := workStepResult(t, `{"status": "cost_limit", "outcome": "done",
		"summary": "Stopped: cost limit: 1.99 of 2.00 dollars.", "steps": 30, "tool_calls": 41,
		"usage": {"prompt_tokens": 600000, "completion_tokens": 9000, "cached_tokens": 400000, "cost": 1.994,
			"models": [{"role": "run", "model": "gemini-4-neon", "prompt_tokens": 600000, "completion_tokens": 9000, "cached_tokens": 400000, "cost": 1.994}]}}`,
		map[string]string{"model": model})
	if !strings.Contains(args+"\n", "--model\n"+model+"\n") {
		t.Errorf("arguments = %q", args)
	}
	if res.Outcome != "done" || res.Outputs["apprentice.status"] != "cost_limit" || res.Outputs["apprentice.cost_usd"] != "1.994" {
		t.Errorf("result = %+v", res)
	}
	if !hasNote(notes, "apprentice cost_limit after 30 steps, 41 tool calls (cost $1.994); gemini-4-neon: 600k prompt (400k cached), 9.0k completion, $1.994: "+
		"Stopped: cost limit: 1.99 of 2.00 dollars.") {
		t.Errorf("no note with the cost: %q", notes)
	}
}

// A provider that reports no cost leaves the cost output and the cost of the
// round in the note out. The tokens stay, and the model costs $0.
func TestWorkStepWithoutCost(t *testing.T) {
	outputs, notes := workStep(t, `{"status": "finished", "summary": "done", "steps": 2, "tool_calls": 4,
		"usage": {"prompt_tokens": 900, "completion_tokens": 100,
			"models": [{"role": "run", "model": "local", "prompt_tokens": 900, "completion_tokens": 100}]}}`)
	for _, k := range []string{"apprentice.cost_usd", "apprentice.cached_tokens"} {
		if v, ok := outputs[k]; ok {
			t.Errorf("%s is set without a value: %q", k, v)
		}
	}
	if outputs["apprentice.prompt_tokens"] != "900" || outputs["apprentice.completion_tokens"] != "100" {
		t.Errorf("prompt_tokens = %q, completion_tokens = %q", outputs["apprentice.prompt_tokens"], outputs["apprentice.completion_tokens"])
	}
	for _, n := range notes {
		if strings.Contains(n, "cost") || strings.Contains(n, "cached") {
			t.Errorf("note tells a cost or cached tokens without one: %q", n)
		}
	}
	if !hasNote(notes, "apprentice finished after 2 steps, 4 tool calls; local: 900 prompt, 100 completion, $0: done") {
		t.Errorf("no note without the cost: %q", notes)
	}
}

// A local model reports cost 0. Its token use is in the outputs and in the
// note all the same. The numbers are of one long coding-eval case.
func TestWorkStepLocalModelTokens(t *testing.T) {
	outputs, notes := workStep(t, `{"status": "finished", "summary": "done", "steps": 80, "tool_calls": 120,
		"usage": {"prompt_tokens": 11289783, "completion_tokens": 56741, "cached_tokens": 10979488, "cost": 0,
			"models": [{"role": "run", "model": "qwen3.6-35b-a3b", "prompt_tokens": 11289783, "completion_tokens": 56741,
				"cached_tokens": 10979488, "cost": 0}]}}`)
	want := map[string]string{"apprentice.prompt_tokens": "11289783", "apprentice.completion_tokens": "56741",
		"apprentice.cached_tokens": "10979488"}
	for k, v := range want {
		if outputs[k] != v {
			t.Errorf("%s = %q, want %q", k, outputs[k], v)
		}
	}
	if v, ok := outputs["apprentice.cost_usd"]; ok {
		t.Errorf("cost_usd is set with cost 0: %q", v)
	}
	if !hasNote(notes, "apprentice finished after 80 steps, 120 tool calls; qwen3.6-35b-a3b: 11.3M prompt (11.0M cached), 57k completion, $0: done") {
		t.Errorf("no note with the tokens: %q", notes)
	}
}

// The note tells each model of the round alone, the model of the run first:
// the cost of the round is the cost of the paid model, and the tokens of
// the free review model do not count in it. The outputs keep the totals of
// the round. The numbers are of a live run on gemini-4-neon.
func TestWorkStepUsageOfEachModel(t *testing.T) {
	outputs, notes := workStep(t, `{"status": "finished", "summary": "done", "steps": 14, "tool_calls": 24,
		"usage": {"prompt_tokens": 550000, "completion_tokens": 61600, "cached_tokens": 375000, "cost": 0.389, "models": [
			{"role": "run", "model": "gemini-4-neon", "prompt_tokens": 432000, "completion_tokens": 7600, "cached_tokens": 375000, "cost": 0.389},
			{"role": "review", "model": "qwen3.6-35b-a3b", "prompt_tokens": 118000, "completion_tokens": 54000, "cached_tokens": 0, "cost": 0}]}}`)
	want := map[string]string{"apprentice.cost_usd": "0.389", "apprentice.prompt_tokens": "550000",
		"apprentice.completion_tokens": "61600", "apprentice.cached_tokens": "375000"}
	for k, v := range want {
		if outputs[k] != v {
			t.Errorf("%s = %q, want %q", k, outputs[k], v)
		}
	}
	if !hasNote(notes, "apprentice finished after 14 steps, 24 tool calls (cost $0.389); gemini-4-neon: 432k prompt (375k cached), "+
		"7.6k completion, $0.389; review qwen3.6-35b-a3b: 118k prompt, 54k completion, $0: done") {
		t.Errorf("no note with the usage of each model: %q", notes)
	}
}

// A result with no usage gives no token outputs and no tokens in the note.
func TestWorkStepNoUsage(t *testing.T) {
	outputs, notes := workStep(t, `{"status": "finished", "summary": "done", "steps": 2, "tool_calls": 4}`)
	for _, k := range []string{"apprentice.prompt_tokens", "apprentice.completion_tokens", "apprentice.cached_tokens", "apprentice.cost_usd"} {
		if v, ok := outputs[k]; ok {
			t.Errorf("%s is set without usage: %q", k, v)
		}
	}
	for _, n := range notes {
		if strings.Contains(n, "tokens") {
			t.Errorf("note tells tokens without usage: %q", n)
		}
	}
	if !hasNote(notes, "apprentice finished after 2 steps, 4 tool calls: done") {
		t.Errorf("no note without usage: %q", notes)
	}
}

// The short form keeps a count under 1000, gives thousands with one decimal
// under 10k, rounds to thousands under one million, and gives millions with
// one decimal above.
func TestShortCount(t *testing.T) {
	cases := []struct {
		n    int
		want string
	}{
		{0, "0"}, {999, "999"}, {1000, "1.0k"}, {1499, "1.5k"}, {7600, "7.6k"}, {9949, "9.9k"}, {9950, "10k"}, {56741, "57k"},
		{999499, "999k"}, {999500, "1.0M"}, {1000000, "1.0M"}, {10979488, "11.0M"}, {11289783, "11.3M"},
	}
	for _, c := range cases {
		if got := shortCount(c.n); got != c.want {
			t.Errorf("shortCount(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}

// The work step passes the lessons of the run to the apprentice as --lessons,
// and leaves the flag out when the run has none.
func TestWorkStepPassesLessons(t *testing.T) {
	lessons := "- rl-0001 Keep the state of one run: Set the flags at the start."
	_, _, args := workStepVars(t, `{"status": "finished", "summary": "done", "steps": 1, "tool_calls": 1}`,
		map[string]string{"lessons": lessons})
	if !strings.Contains(args, "--lessons\n"+lessons) {
		t.Errorf("arguments = %q, want --lessons with the lessons", args)
	}
	_, _, args = workStepVars(t, `{"status": "finished", "summary": "done", "steps": 1, "tool_calls": 1}`, nil)
	if strings.Contains(args, "--lessons") {
		t.Errorf("arguments = %q: --lessons without a value", args)
	}
}

// The check step sends a failure to the blocked step only when the output
// names an environment error.
func TestEnvironmentLine(t *testing.T) {
	for _, c := range []struct{ output, want string }{
		{"== rust primitives/egress\nerror: failed to get `serde` as a dependency\n  download of config.json failed\n  Connection reset by peer (os error 104)\nFAIL: rust",
			"download of config.json failed"},
		{"== go\n--- FAIL: TestX (0.01s)\n    x_test.go:9: got 2, want 3\nFAIL", ""},
		{"write /work/repo/x: no space left on device", "write /work/repo/x: no space left on device"},
		// Bug case: env pattern in a passed section must not count.
		{"== go\n--- FAIL: TestStatusDetail (0.01s)\n    inference_test.go:42: got \"error\", want \"ok\"\nFAIL: go\n== python\nno limits for model careful: <urlopen error [Errno 111] Connection refused>\nPASS: python", ""},
		// Env pattern in a failed section (--- FAIL: makes it failed).
		{"== go\nlog: connection refused\n--- FAIL: TestX (0.01s)\n    x_test.go:9: got 2, want 3\nFAIL: go", "log: connection refused"},
		// Env pattern in a non-failed section (CHECKS FAILED does not make it failed).
		{"== rust\nwarning: Connection reset by peer\nPASS: rust\nCHECKS FAILED", ""},
		// Real environment error before "--- FAIL:" is in the failed section.
		{"== go\nwrite /tmp/result: no space left on device\n--- FAIL: TestWrite (0.01s)\nFAIL\nFAIL: go\nCHECKS FAILED", "write /tmp/result: no space left on device"},
		// "mock probe FAILED" does not make a section failed.
		{"== go\n--- FAIL: TestStatus (0.01s)\n    status_test.go:9: got 2, want 3\nFAIL\nFAIL: go\n== python\nmock probe FAILED\nno limits for model careful: <urlopen error [Errno 111] Connection refused>\nOK\nCHECKS FAILED", ""},
		// Global env failure before any section header.
		{"go: write /work/x: no space left on device\n== go\n--- FAIL: TestX (0.01s)\nFAIL: go", "go: write /work/x: no space left on device"},
		{"fatal: Could not resolve host: example.local\n== go\nPASS: go", "fatal: Could not resolve host: example.local"},
		{"curl: (56) CONNECT tunnel failed, response 403\n== go\nPASS: go", "curl: (56) CONNECT tunnel failed, response 403"},
		// Env pattern in a failed section.
		{"== go\n--- FAIL: TestFetch (0.01s)\n    fetch_test.go:12: lookup example.local: no such host\nFAIL: go", "fetch_test.go:12: lookup example.local: no such host"},
		// Env pattern in a passed section (no header) must not count.
		{"== python\nurlopen error: Connection refused\nPASS: python", ""},
		// First env line from a failed section.
		{"== rust\nerror: unable to update registry\nFAIL: rust\n== go\ngo: write: read-only file system\nFAIL: go", "error: unable to update registry"},
		// Multiple failed sections: env in one, not the other.
		{"== go\n--- FAIL: TestX (0.01s)\n    x_test.go:9: got 2, want 3\nFAIL: go\n== python\nurlopen error [Errno 111] Connection refused\nPASS: python\n== rust\n  download of config.json failed\n  Connection reset by peer (os error 104)\nFAIL: rust", "download of config.json failed"},
		// A line of a passing test that starts with the letters FAIL does not make its section failed.
		{"== python\nFAILOVER probe: connection refused\nOK\n== go\n--- FAIL: TestStatus (0.01s)\nFAIL: go\nCHECKS FAILED", ""},
		// An indented "== " line in the output of a test is not a header: the disk error stays in the failed section.
		{"== go\n--- FAIL: TestWrite (0.01s)\n    write /tmp/result: no space left on device\n    == diagnostic details\nFAIL: go\nCHECKS FAILED", "write /tmp/result: no space left on device"},
		// The lines of go test for a package that failed.
		{"== go\ndial tcp: lookup proxy.golang.org: no such host\nFAIL\tgithub.com/x/y [setup failed]\nFAIL: go", "dial tcp: lookup proxy.golang.org: no such host"},
		// Long line is truncated to 300 chars.
		{"no space left on device " + strings.Repeat("x", 400), strings.Repeat("x", 300)},
	} {
		if got := environmentLine(c.output); got != c.want {
			t.Errorf("environmentLine(%q) = %q, want %q", c.output, got, c.want)
		}
	}
}

// A runner with a supervisor model passes it to each work round.
func TestWorkStepPassesSupervisorModel(t *testing.T) {
	var cfg Config
	cfg.Apprentice.SupervisorModel = "gemma-4-12b"
	_, _, args := workStepConfig(t, `{"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}`, nil, cfg)
	if !strings.Contains(args, "--supervisor-model\ngemma-4-12b") {
		t.Errorf("arguments = %q", args)
	}
	_, _, args = workStepResult(t, `{"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}`, nil)
	if strings.Contains(args, "--supervisor-model") {
		t.Errorf("arguments without a supervisor = %q", args)
	}
}

// WorkReview gives the review model to each work round; the review model
// alone keeps it for the check step.
func TestWorkStepPassesReviewModel(t *testing.T) {
	var cfg Config
	cfg.Apprentice.ReviewModel = "qwen-review"
	_, _, args := workStepConfig(t, `{"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}`, nil, cfg)
	if strings.Contains(args, "--review-model") {
		t.Errorf("arguments without work_review = %q", args)
	}
	cfg.Apprentice.WorkReview = true
	_, _, args = workStepConfig(t, `{"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}`, nil, cfg)
	if !strings.Contains(args, "--review-model\nqwen-review") {
		t.Errorf("arguments = %q", args)
	}
}

// The tester runs before the review of a work round, so it needs the
// review model in the work round.
func TestWorkStepPassesTester(t *testing.T) {
	const result = `{"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}`
	var cfg Config
	cfg.Apprentice.ReviewModel, cfg.Apprentice.Tester = "qwen-review", true
	if _, _, args := workStepConfig(t, result, nil, cfg); strings.Contains(args, "--tester") {
		t.Errorf("arguments without work_review = %q", args)
	}
	cfg.Apprentice.WorkReview = true
	if _, _, args := workStepConfig(t, result, nil, cfg); !strings.Contains(args, "--tester") {
		t.Errorf("arguments = %q", args)
	}
	cfg.Apprentice.Tester = false
	if _, _, args := workStepConfig(t, result, nil, cfg); strings.Contains(args, "--tester") {
		t.Errorf("arguments with the tester off = %q", args)
	}
}

// The model review gets the task with the earlier review comment and the
// line for a change that edits its own check, the base of the change, and
// the review model; its summary is the hint.
func TestModelReview(t *testing.T) {
	// The fake echoes the task file as the summary.
	python, path := fakeApprentice(t, `{"verdict": "revise", "summary": open([a for a in sys.argv if a.startswith('@')][0][1:]).read()}`)
	r := &Runner{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	r.Cfg.StateDir = t.TempDir()
	r.Cfg.Apprentice.Python, r.Cfg.Apprentice.Path, r.Cfg.Apprentice.ReviewModel = python, path, "qwen-review"
	a := magiapi.RunnerAssignment{Run: "run_r", Step: "check", Vars: map[string]string{"environment": "e", "workdir": "/work/repo",
		"title": "Fix the notice", "instructions": "Say it once.", "base_commit": "abc123", "review.comment": "1. Add a test."}}
	own := "This change edits its own check: tools/check.sh. Check that the check is not weaker."
	verdict, sum, _ := r.modelReview(context.Background(), a, own)
	want := "Fix the notice\n\nSay it once.\n\nThe review comment of the earlier round (each item must be done):\n1. Add a test.\n\n" + own
	if verdict != "revise" || sum != want {
		t.Errorf("modelReview = %q, %q", verdict, sum)
	}
	b, err := os.ReadFile(filepath.Join(path, "magi_apprentice", "args.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"review\n", "--base\nabc123", "--model\nqwen-review", "--environment\ne"} {
		if !strings.Contains(string(b), w) {
			t.Errorf("arguments %q do not have %q", b, w)
		}
	}
}

// A review on a paid model gives its cost: it counts in the cost limit of
// the task.
func TestModelReviewCost(t *testing.T) {
	python, path := fakeApprentice(t, `{"verdict": "approve", "summary": "No blockers.", "cost_usd": 0.4}`)
	r := &Runner{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	r.Cfg.StateDir = t.TempDir()
	r.Cfg.Apprentice.Python, r.Cfg.Apprentice.Path, r.Cfg.Apprentice.ReviewModel = python, path, "neon"
	verdict, sum, cost := r.modelReview(context.Background(), magiapi.RunnerAssignment{Vars: map[string]string{}}, "")
	if verdict != "approve" || sum != "No blockers." || cost != 0.4 {
		t.Errorf("modelReview = %q, %q, %v", verdict, sum, cost)
	}
}

// A review that gives no result is a hint that says so, not an error of the
// check step.
func TestModelReviewFailure(t *testing.T) {
	python, path := fakeApprentice(t, `"not a result"`)
	r := &Runner{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	r.Cfg.StateDir = t.TempDir()
	r.Cfg.Apprentice.Python, r.Cfg.Apprentice.Path, r.Cfg.Apprentice.ReviewModel = python, path, "qwen-review"
	verdict, sum, _ := r.modelReview(context.Background(), magiapi.RunnerAssignment{Vars: map[string]string{}}, "")
	if verdict != "" || !strings.HasPrefix(sum, "The model review failed: ") {
		t.Errorf("modelReview = %q, %q", verdict, sum)
	}
}

// The reviews of a run use the review model of the model var of the run,
// else the review model of the runner.
func TestReviewModelOfTheRun(t *testing.T) {
	var cfg Config
	cfg.Apprentice.ReviewModel, cfg.Apprentice.WorkReview = "usual", true
	const done = `{"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}`
	_, _, args, _ := apprenticeStep(t, "work", done, nil, cfg)
	if !strings.Contains(args, "--review-model\nusual") && !strings.Contains(args, "--review-model usual") {
		t.Errorf("no model var: arguments = %q", args)
	}
	_, _, args, _ = apprenticeStep(t, "work", done, map[string]string{"model": `{"name": "careful", "review_model": "careful"}`}, cfg)
	if strings.Contains(args, "usual") || !strings.Contains(args, "careful") {
		t.Errorf("a model var with a review model: arguments = %q", args)
	}
	r := &Runner{Cfg: cfg}
	for vars, want := range map[string]string{``: "usual", `careful`: "usual", `{"name": "careful"}`: "usual",
		`{"name": "careful", "review_model": "careful"}`: "careful"} {
		if got := r.reviewModel(map[string]string{"model": vars}); got != want {
			t.Errorf("reviewModel(%q) = %q, want %q", vars, got, want)
		}
	}
}

// TestRepoCheckCommandWorkStep checks that a repo with CheckCommand set uses
// it for the apprentice --check-command flag, that an empty CheckCommand
// falls back to the global check_command, that an unknown repo uses the
// global check_command, and that a question gets no check command.
func TestRepoCheckCommandWorkStep(t *testing.T) {
	// A repo with CheckCommand set uses it.
	var cfg Config
	cfg.Repos = map[string]Repo{"r": {CheckCommand: "make test"}, "other": {CheckCommand: "make other"}}
	vars := map[string]string{"repo": "r", "check_command": "./tools/check.sh"}
	_, _, args := workStepConfig(t, `{"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}`, vars, cfg)
	if !strings.Contains(args, "--check-command\nmake test") {
		t.Errorf("arguments = %q, want --check-command\\nmake test", args)
	}
	if strings.Contains(args, "./tools/check.sh") {
		t.Errorf("arguments have the global default: %q", args)
	}
	if strings.Contains(args, "make other") {
		t.Errorf("arguments have the other repo: %q", args)
	}

	// A repo with empty CheckCommand falls back to the global check_command.
	cfg.Repos = map[string]Repo{"r": {}}
	_, _, args = workStepConfig(t, `{"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}`,
		map[string]string{"repo": "r", "check_command": "run-checks"}, cfg)
	if !strings.Contains(args, "--check-command\nrun-checks") {
		t.Errorf("arguments = %q, want --check-command\\nrun-checks", args)
	}

	// An unknown repo uses the global check_command.
	cfg.Repos = map[string]Repo{"r": {}}
	_, _, args = workStepConfig(t, `{"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}`,
		map[string]string{"repo": "unknown", "check_command": "run-checks"}, cfg)
	if !strings.Contains(args, "--check-command\nrun-checks") {
		t.Errorf("arguments = %q, want --check-command\\nrun-checks", args)
	}

	// No repo var and no Repos: no --check-command flag.
	_, _, args = workStepConfig(t, `{"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}`, nil, Config{})
	if strings.Contains(args, "--check-command") {
		t.Errorf("arguments have --check-command without a repo: %q", args)
	}

	// A question gets no check command.
	cfg.Repos = map[string]Repo{"r": {CheckCommand: "make test"}}
	_, _, args, _ = apprenticeStep(t, "investigate", `{"status": "finished", "outcome": "done", "summary": "ok", "steps": 1, "tool_calls": 1}`,
		map[string]string{"repo": "r"}, cfg)
	if strings.Contains(args, "--check-command") {
		t.Errorf("a question got --check-command: %q", args)
	}
}

// TestRepoCheckCommandCheckStep checks that a repo with CheckCommand set uses
// it in the check step, that an empty CheckCommand falls back to the global,
// and that the default works when no check_command var is set.
func TestRepoCheckCommandCheckStep(t *testing.T) {
	up, base, _ := evalUpstream(t)
	r, out, fake, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say hello", "base": base[:7], "check_command": "true"})
	if err != nil {
		t.Fatal(err)
	}

	// A repo with CheckCommand set uses it.
	repo := r.Cfg.Repos["r"]
	repo.CheckCommand = "false"
	r.Cfg.Repos["r"] = repo
	r.Cfg.Repos["other"] = Repo{CheckCommand: "true"}
	vars := map[string]string{"repo": "r", "check_command": "true"}
	for k, v := range out {
		vars[k] = v
	}
	res, err := r.check(context.Background(),
		magiapi.RunnerAssignment{Run: "run_1", Step: "check", Claim: "c", Owner: "user:x@example.local", Vars: vars},
		magiapi.RunnerStep{Run: "run_1", Step: "check", Claim: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "fail-checks" {
		t.Fatalf("outcome = %q, want fail-checks", res.Outcome)
	}
	if !hasNote(fake.notes, "Running false") {
		t.Fatalf("no note with 'Running false': %q", fake.notes)
	}
	if hasNote(fake.notes, "Running true") {
		t.Fatalf("note has 'Running true': %q", fake.notes)
	}

	// Empty CheckCommand and no check_command var uses the default.
	repo = r.Cfg.Repos["r"]
	repo.CheckCommand = ""
	r.Cfg.Repos["r"] = repo
	delete(r.Cfg.Repos, "other")
	vars2 := map[string]string{"repo": "r"}
	for k, v := range out {
		vars2[k] = v
	}
	res, err = r.check(context.Background(),
		magiapi.RunnerAssignment{Run: "run_1", Step: "check", Claim: "c", Owner: "user:x@example.local", Vars: vars2},
		magiapi.RunnerStep{Run: "run_1", Step: "check", Claim: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "fail-checks" {
		t.Fatalf("outcome = %q, want fail-checks", res.Outcome)
	}
	if !hasNote(fake.notes, "Running ./tools/check.sh") {
		t.Fatalf("no note with 'Running ./tools/check.sh': %q", fake.notes)
	}
	// Check the artifact: the command ran and produced output.
	art, ok := fake.artifacts["sha256:check-output"]
	if !ok {
		t.Fatalf("no check-output artifact")
	}
	if len(art) == 0 {
		t.Fatalf("check-output artifact is empty")
	}

	// Empty CheckCommand falls back to the global check_command.
	repo = r.Cfg.Repos["r"]
	repo.CheckCommand = ""
	r.Cfg.Repos["r"] = repo
	vars3 := map[string]string{"repo": "r", "check_command": "true", "check.attempts": "0", "title": "Say hello"}
	for k, v := range out {
		if k == "check_command" || k == "check.attempts" {
			continue
		}
		vars3[k] = v
	}
	if err := r.writeFile(context.Background(), "run_1", out["workdir"]+"/greeting.txt", []byte("hello there\n")); err != nil {
		t.Fatal(err)
	}
	res, err = r.check(context.Background(),
		magiapi.RunnerAssignment{Run: "run_1", Step: "check", Claim: "c", Owner: "user:x@example.local", Vars: vars3},
		magiapi.RunnerStep{Run: "run_1", Step: "check", Claim: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "pass" {
		t.Fatalf("outcome = %q, want pass", res.Outcome)
	}
	if !hasNote(fake.notes, "Running true") {
		t.Fatalf("no note with 'Running true': %q", fake.notes)
	}
}

// TestLoadConfigRepoCheckCommand checks that LoadConfig reads the
// check_command field of a repository.
func TestLoadConfigRepoCheckCommand(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	data := `{"server":"https://magi.example.local","name":"n","token_file":"/tmp/t","state_dir":"/tmp/s","repos":{"r":{"check_command":"make test"}}}`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Repos["r"].CheckCommand != "make test" {
		t.Errorf("CheckCommand = %q, want %q", c.Repos["r"].CheckCommand, "make test")
	}
	if c.Repos["r"].DefaultBranch != "main" {
		t.Errorf("DefaultBranch = %q, want %q", c.Repos["r"].DefaultBranch, "main")
	}
}

// Each home path of a path list in the environment of the sandbox is
// expanded, not only the first one.
func TestLoadConfigExpandsEachHomePathOfTheSandbox(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	data := `{"server":"https://magi.example.local","name":"n","token_file":"/tmp/t","state_dir":"/tmp/s",
		"sandbox":{"env":{"PATH":"~/a/bin:~/b/bin:/usr/bin","GOTOOLCHAIN":"local"}}}`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	if got, want := c.Sandbox.Env["PATH"], home+"/a/bin:"+home+"/b/bin:/usr/bin"; got != want {
		t.Errorf("PATH = %q, want %q", got, want)
	}
	if c.Sandbox.Env["GOTOOLCHAIN"] != "local" {
		t.Errorf("GOTOOLCHAIN = %q", c.Sandbox.Env["GOTOOLCHAIN"])
	}
}

// bashOut runs script with bash in dir, with no MAGI_REQUIRE_BROWSER of
// this process, and gives its output.
func bashOut(t *testing.T, dir, script string) string {
	t.Helper()
	cmd := exec.Command("bash", "-c", script)
	cmd.Dir = dir
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "MAGI_REQUIRE_BROWSER=") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bash %q: %v\n%s", script, err, out)
	}
	return string(out)
}

// The check command of a change of magi/web/ gets MAGI_REQUIRE_BROWSER=1
// when the runner has the browser of its tools. Without the browser, the
// task gets a note that the browser tests can skip. An other change gets
// the command as it is.
func TestCheckScriptRequiresTheBrowserForAChangeOfTheWebClient(t *testing.T) {
	const command = `echo "require=${MAGI_REQUIRE_BROWSER:-unset}"`
	for _, c := range []struct {
		web           bool
		browser, want string
		note          string
	}{
		{true, "/tools/browser/chrome", "require=1", "the browser tests must run (MAGI_REQUIRE_BROWSER=1)"},
		{true, "", "require=unset", "this runner has no browser in its tools: the browser tests can skip"},
		{false, "/tools/browser/chrome", "require=unset", "browser tests: runner browser (/tools/browser/chrome)."},
		{false, "", "require=unset", ""},
	} {
		script, note := checkScript(command, c.web, c.browser, "runner")
		if got := strings.TrimSpace(bashOut(t, t.TempDir(), script+" 2>&1")); got != c.want {
			t.Errorf("web %v, browser %q: output %q, want %q", c.web, c.browser, got, c.want)
		}
		if c.note == "" && note != "" || !strings.Contains(note, c.note) {
			t.Errorf("web %v, browser %q: note %q, want %q", c.web, c.browser, note, c.note)
		}
	}
}

// The check command of a tree with no harness of the runner browser gets
// no MAGI_TEST_BROWSER and no MAGI_REQUIRE_BROWSER, also for a change of
// magi/web/. The note of an older harness tells why. A tree with no
// harness gets no note.
func TestCheckScriptGivesNoBrowserToAnOlderTree(t *testing.T) {
	const command = `echo "browser=${MAGI_TEST_BROWSER:-unset} require=${MAGI_REQUIRE_BROWSER:-unset}"`
	const older = "browser tests: the tree is older than the runner browser; they skip. Its harness (magi/web/browser_test.go) starts the browser with flags that /tools/browser/chrome does not start with in a task VM, so the check gets no MAGI_TEST_BROWSER."
	for _, c := range []struct {
		web        bool
		tree, note string
	}{
		{false, "old", older},
		{true, "old", older + " The change touches magi/web/, but a skip does not fail."},
		{false, "", ""},
		{true, "", ""},
	} {
		script, note := checkScript(command, c.web, "/tools/browser/chrome", c.tree)
		// The sandbox of the task has the browser of the runner.
		got := strings.TrimSpace(bashOut(t, t.TempDir(), "export MAGI_TEST_BROWSER=/tools/browser/chrome MAGI_REQUIRE_BROWSER=1\n"+script+" 2>&1"))
		if got != "browser=unset require=unset" {
			t.Errorf("web %v, tree %q: output %q", c.web, c.tree, got)
		}
		if note != c.note {
			t.Errorf("web %v, tree %q: note %q, want %q", c.web, c.tree, note, c.note)
		}
	}
}

// runnerHarness has the three parts of the harness that the runner browser
// needs; oldHarness is the harness before them (commit 01326d9).
const (
	runnerHarness = "package web\n\nfunc headlessFlag(b string) string { return \"--headless\" }\n\n" +
		"var args = []string{headlessFlag(\"\"), \"--disable-gpu\", \"--disable-dev-shm-usage\", \"--no-sandbox\"}\n"
	oldHarness = "package web\n\nvar args = []string{\"--headless=new\", \"--disable-gpu\"}\n"
)

// browserTreeScript finds the harness of the runner browser only when it
// has all three parts. A tree with no magi/web/browser_test.go prints
// nothing.
func TestBrowserTreeScript(t *testing.T) {
	tree := func(harness string) string {
		t.Helper()
		dir := t.TempDir()
		if harness != "" {
			os.MkdirAll(filepath.Join(dir, "magi", "web"), 0o755)
			if err := os.WriteFile(filepath.Join(dir, "magi", "web", "browser_test.go"), []byte(harness), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return strings.TrimSpace(bashOut(t, dir, browserTreeScript))
	}
	if got := tree(runnerHarness); got != "runner" {
		t.Fatalf("the harness of the runner browser: %q", got)
	}
	if got := tree(oldHarness); got != "old" {
		t.Fatalf("the old harness: %q", got)
	}
	for _, part := range []string{"func headlessFlag(", `"--no-sandbox"`, `"--disable-dev-shm-usage"`} {
		if !strings.Contains(runnerHarness, part) {
			t.Fatalf("the test harness has no %s", part)
		}
		if got := tree(strings.ReplaceAll(runnerHarness, part, "x")); got != "old" {
			t.Errorf("a harness with no %s: %q", part, got)
		}
	}
	if got := tree(""); got != "" {
		t.Fatalf("no harness: %q", got)
	}
}

// The browser tests of this repository use the runner browser. A change of
// the harness that removes one of its parts must change browserTreeScript
// too, or each check of the web client runs with no browser.
func TestThisTreeHasTheHarnessOfTheRunnerBrowser(t *testing.T) {
	if got := strings.TrimSpace(bashOut(t, filepath.Join("..", ".."), browserTreeScript)); got != "runner" {
		t.Fatalf("browserTreeScript in this repository: %q, want runner", got)
	}
}

// touchesScript finds a commit, a changed file, or a new file under the
// directory, against the base. An ignored file, a file of an other
// directory, and a directory with the same prefix are no change.
func TestTouchesScript(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-q", "--initial-branch=main")
	os.MkdirAll(filepath.Join(dir, "magi", "web"), 0o755)
	os.WriteFile(filepath.Join(dir, "magi", "web", "a.ts"), []byte("a\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "greeting.txt"), []byte("hi\n"), 0o644)
	os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("magi/web/dist/\n"), 0o644)
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "base")
	base := git(t, dir, "rev-parse", "HEAD")
	touches := func() string { return strings.TrimSpace(bashOut(t, dir, touchesScript(base, "magi/web/"))) }

	if got := touches(); got != "" {
		t.Fatalf("no change: %q", got)
	}
	os.WriteFile(filepath.Join(dir, "greeting.txt"), []byte("hello\n"), 0o644)
	os.MkdirAll(filepath.Join(dir, "magi", "web", "dist"), 0o755)
	os.WriteFile(filepath.Join(dir, "magi", "web", "dist", "app.js"), []byte("x\n"), 0o644)
	os.MkdirAll(filepath.Join(dir, "magi", "website"), 0o755)
	os.WriteFile(filepath.Join(dir, "magi", "website", "x.ts"), []byte("x\n"), 0o644)
	if got := touches(); got != "" {
		t.Fatalf("a change of other files: %q", got)
	}
	os.WriteFile(filepath.Join(dir, "magi", "web", "new.ts"), []byte("n\n"), 0o644)
	if got := touches(); got != "magi/web/new.ts" {
		t.Fatalf("a new file: %q", got)
	}
	os.Remove(filepath.Join(dir, "magi", "web", "new.ts"))
	os.WriteFile(filepath.Join(dir, "magi", "web", "a.ts"), []byte("b\n"), 0o644)
	if got := touches(); got != "magi/web/a.ts" {
		t.Fatalf("a changed file: %q", got)
	}
	git(t, dir, "commit", "-q", "-am", "change")
	if got := touches(); got != "magi/web/a.ts" {
		t.Fatalf("a commit: %q", got)
	}
}

// The check step sends back the lines that name the failure in a long log,
// not only the end of the log. The artifact keeps the full log.
func TestCheckShowsTheFailingLinesOfALongLog(t *testing.T) {
	up, _, _ := evalUpstream(t)
	r, out, fake, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say hello"})
	if err != nil {
		t.Fatal(err)
	}
	// 5000 lines: the failing test at line 1200, its file:line at 1201,
	// and the FAIL line of the check script at the end.
	command := `seq 1 4999 | awk '$1 == 1200 { print "--- FAIL: TestX (0.01s)"; next }
$1 == 1201 { print "    x_test.go:42: got 1, want 2"; next }
{ print "== go vet + test: module " $1 }'; echo "FAIL: go modules (database tests)"; false`
	vars := map[string]string{"repo": "r", "title": "Say hello", "check.attempts": "0", "check_command": command}
	for k, v := range out {
		if _, ok := vars[k]; !ok {
			vars[k] = v
		}
	}
	res, err := r.check(context.Background(),
		magiapi.RunnerAssignment{Run: "run_1", Step: "check", Claim: "c", Owner: "user:x@example.local", Vars: vars},
		magiapi.RunnerStep{Run: "run_1", Step: "check", Claim: "c"})
	if err != nil || res.Outcome != "fail-checks" {
		t.Fatalf("%+v, %v", res, err)
	}
	shown := res.Outputs["check_output"]
	for _, want := range []string{"[... 1199 lines ...]\n--- FAIL: TestX (0.01s)\n    x_test.go:42: got 1, want 2\n",
		"FAIL: go modules (database tests)\n"} {
		if !strings.Contains(shown, want) {
			t.Fatalf("check_output has no %q:\n%s", want, shown)
		}
	}
	art := string(fake.artifacts["sha256:check-output"])
	if strings.Count(art, "\n") != 5000 || !strings.HasSuffix(shown, art[len(art)-6000:]) {
		t.Fatalf("the artifact has %d lines; the shown output does not end with its end", strings.Count(art, "\n"))
	}
}

// harnessUpstream is an upstream whose main branch has greeting.txt and
// harness as magi/web/browser_test.go.
func harnessUpstream(t *testing.T, harness string) string {
	t.Helper()
	up, work := t.TempDir(), t.TempDir()
	git(t, up, "init", "-q", "--bare", "--initial-branch=main", up)
	git(t, work, "clone", "-q", up, work)
	os.WriteFile(filepath.Join(work, "greeting.txt"), []byte("hi\n"), 0o644)
	os.MkdirAll(filepath.Join(work, "magi", "web"), 0o755)
	os.WriteFile(filepath.Join(work, "magi", "web", "browser_test.go"), []byte(harness), 0o644)
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "start")
	git(t, work, "push", "-q", "origin", "HEAD:main")
	return up
}

// The check step of a tree with an older harness gives the check command
// no MAGI_TEST_BROWSER, though the sandbox of the task has it, and no
// MAGI_REQUIRE_BROWSER for a change of magi/web/. The note tells why. A
// tree with the harness of the runner browser keeps the browser.
func TestCheckGivesTheBrowserOnlyToATreeWithItsHarness(t *testing.T) {
	const browser = "/tools/browser/chrome"
	check := func(harness string, edits ...string) (string, []string) {
		t.Helper()
		r, out, fake, err := prepareWith(t, harnessUpstream(t, harness), map[string]string{"repo": "r", "title": "Say hello"}, func(r *Runner, _ *fakeMagi) {
			r.Cfg.Sandbox.AllowHostNetwork = true
			r.Cfg.Sandbox.Env = map[string]string{"MAGI_TEST_BROWSER": browser}
			r.Boxes.Cfg.Env = r.Cfg.Sandbox.Env
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range edits {
			if res, err := r.exec(context.Background(), "run_1", out["workdir"], e, 60000); err != nil || res.ExitCode != 0 {
				t.Fatalf("%s: %v %s%s", e, err, res.Stdout, res.Stderr)
			}
		}
		vars := map[string]string{"repo": "r", "title": "Say hello", "check.attempts": "0",
			"check_command": `echo "browser=${MAGI_TEST_BROWSER:-unset} require=${MAGI_REQUIRE_BROWSER:-unset}"; false`}
		for k, v := range out {
			if _, ok := vars[k]; !ok {
				vars[k] = v
			}
		}
		fake.notes = nil
		res, err := r.check(context.Background(),
			magiapi.RunnerAssignment{Run: "run_1", Step: "check", Claim: "c", Owner: "user:x@example.local", Vars: vars},
			magiapi.RunnerStep{Run: "run_1", Step: "check", Claim: "c"})
		if err != nil {
			t.Fatal(err)
		}
		return res.Outputs["check_output"], fake.notes
	}
	const older = "browser tests: the tree is older than the runner browser; they skip."
	got, notes := check(oldHarness, "echo hello there > greeting.txt")
	if !strings.Contains(got, "browser=unset require=unset") || !hasNote(notes, older) || hasNote(notes, "magi/web/, but") {
		t.Fatalf("an older tree: output %q, notes %q", got, notes)
	}
	got, notes = check(oldHarness, "echo x > magi/web/app.ts")
	if !strings.Contains(got, "browser=unset require=unset") || !hasNote(notes, older) ||
		!hasNote(notes, "The change touches magi/web/, but a skip does not fail.") {
		t.Fatalf("a change of magi/web/ on an older tree: output %q, notes %q", got, notes)
	}
	got, notes = check(runnerHarness, "echo hello there > greeting.txt")
	if !strings.Contains(got, "browser="+browser+" require=unset") || !hasNote(notes, "browser tests: runner browser ("+browser+").") || hasNote(notes, older) {
		t.Fatalf("a tree with the harness: output %q, notes %q", got, notes)
	}
	got, notes = check(runnerHarness, "echo x > magi/web/app.ts")
	if !strings.Contains(got, "browser="+browser+" require=1") ||
		!hasNote(notes, "browser tests: runner browser ("+browser+"). The change touches magi/web/: the browser tests must run (MAGI_REQUIRE_BROWSER=1). A skip fails.") {
		t.Fatalf("a change of magi/web/ on a tree with the harness: output %q, notes %q", got, notes)
	}
}

// The check step gives MAGI_REQUIRE_BROWSER=1 to the check command of a
// change of magi/web/ when the runner has the browser of its tools.
func TestCheckRequiresTheBrowserForAChangeOfTheWebClient(t *testing.T) {
	up := harnessUpstream(t, runnerHarness)
	r, out, fake, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say hello"})
	if err != nil {
		t.Fatal(err)
	}
	check := func(browser string) string {
		t.Helper()
		r.Cfg.Sandbox.Env = map[string]string{}
		if browser != "" {
			r.Cfg.Sandbox.Env["MAGI_TEST_BROWSER"] = browser
		}
		vars := map[string]string{"repo": "r", "title": "Say hello", "check.attempts": "0",
			"check_command": `echo "require=${MAGI_REQUIRE_BROWSER:-unset}"; false`}
		for k, v := range out {
			if _, ok := vars[k]; !ok {
				vars[k] = v
			}
		}
		res, err := r.check(context.Background(),
			magiapi.RunnerAssignment{Run: "run_1", Step: "check", Claim: "c", Owner: "user:x@example.local", Vars: vars},
			magiapi.RunnerStep{Run: "run_1", Step: "check", Claim: "c"})
		if err != nil {
			t.Fatal(err)
		}
		return res.Outputs["check_output"]
	}
	edit := func(script string) {
		t.Helper()
		if res, err := r.exec(context.Background(), "run_1", out["workdir"], script, 60000); err != nil || res.ExitCode != 0 {
			t.Fatalf("%s: %v %s%s", script, err, res.Stdout, res.Stderr)
		}
	}

	edit("echo hello there > greeting.txt")
	if got := check("/tools/browser/chrome"); !strings.Contains(got, "require=unset") || hasNote(fake.notes, "magi/web/") {
		t.Fatalf("a change of other files: output %q, notes %q", got, fake.notes)
	}
	edit("mkdir -p magi/web && echo x > magi/web/app.ts")
	if got := check("/tools/browser/chrome"); !strings.Contains(got, "require=1") ||
		!hasNote(fake.notes, "The change touches magi/web/: the browser tests must run (MAGI_REQUIRE_BROWSER=1). A skip fails.") {
		t.Fatalf("a change of magi/web/ with the browser: output %q, notes %q", got, fake.notes)
	}
	if got := check(""); !strings.Contains(got, "require=unset") ||
		!hasNote(fake.notes, "The change touches magi/web/, but this runner has no browser in its tools") {
		t.Fatalf("a change of magi/web/ with no browser: output %q, notes %q", got, fake.notes)
	}
}

// apprenticeExec runs script in the environment run_1 through the
// execution API of the apprentice (localExec), with the variables vars.
func apprenticeExec(t *testing.T, r *Runner, workdir, script string, vars map[string]string) string {
	t.Helper()
	tok, err := os.ReadFile(r.execTokenFile)
	if err != nil {
		t.Fatal(err)
	}
	ex := executionapi.NewExecutionClient(rpc.NewClient(r.execURL, rpc.StaticToken(string(tok))))
	res, err := ex.Exec(context.Background(), executionapi.ExecRequest{Environment: "run_1", Argv: []string{"bash", "-c", script},
		Cwd: &workdir, Env: vars})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("%s: %v %s%s", script, err, res.Stdout, res.Stderr)
	}
	return strings.TrimSpace(string(res.Stdout))
}

// The work step gives the commands of the apprentice the runner browser
// only on a tree with its harness. The finish gate of the apprentice runs
// the check command with these commands: on an older tree they get no
// MAGI_TEST_BROWSER and no MAGI_REQUIRE_BROWSER, though the sandbox of
// the task has the browser, and the old browser tests skip.
func TestApprenticeGetsTheBrowserOnlyOnATreeWithItsHarness(t *testing.T) {
	const browser = "/tools/browser/chrome"
	const probe = `echo "browser=${MAGI_TEST_BROWSER:-unset} require=${MAGI_REQUIRE_BROWSER:-unset}"`
	require := map[string]string{"MAGI_REQUIRE_BROWSER": "1"}
	work := func(harness string) (before, after string) {
		t.Helper()
		r, out, _, err := prepareWith(t, harnessUpstream(t, harness), map[string]string{"repo": "r", "title": "Say hello"}, func(r *Runner, _ *fakeMagi) {
			r.Cfg.Sandbox.AllowHostNetwork = true
			r.Cfg.Sandbox.Env = map[string]string{"MAGI_TEST_BROWSER": browser}
			r.Boxes.Cfg.Env = r.Cfg.Sandbox.Env
		})
		if err != nil {
			t.Fatal(err)
		}
		before = apprenticeExec(t, r, out["workdir"], probe, require)
		r.Cfg.Apprentice.Python, r.Cfg.Apprentice.Path = fakeApprentice(t, `{"status": "finished", "summary": "done"}`)
		vars := map[string]string{"repo": "r", "title": "Say hello", "instructions": "Write the greeting.", "check_command": probe}
		for k, v := range out {
			vars[k] = v
		}
		if _, err := r.work(context.Background(), magiapi.RunnerAssignment{Run: "run_1", Step: "work", Claim: "c", Vars: vars},
			magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"}); err != nil {
			t.Fatal(err)
		}
		return before, apprenticeExec(t, r, out["workdir"], probe, require)
	}
	// Before the work step, the runner does not know the tree: the commands
	// get the sandbox as it is.
	if before, after := work(oldHarness); before != "browser="+browser+" require=1" || after != "browser=unset require=unset" {
		t.Fatalf("an older tree: before the work step %q, after it %q", before, after)
	}
	if before, after := work(runnerHarness); before != "browser="+browser+" require=1" || after != "browser="+browser+" require=1" {
		t.Fatalf("a tree with the harness: before the work step %q, after it %q", before, after)
	}
}

// An outside worker on a tree with an older harness gets no runner
// browser (shareBrowser); on a tree with the harness it gets it. A worker
// with a browser of its own keeps that browser also on an older tree.
func TestOutsideWorkerGetsTheBrowserOnlyOnATreeWithItsHarness(t *testing.T) {
	const browser = "/tools/browser/chrome"
	work := func(harness, own string) string {
		t.Helper()
		r, out, _, err := prepareVars(t, harnessUpstream(t, harness), map[string]string{"repo": "r", "title": "Say hello"})
		if err != nil {
			t.Fatal(err)
		}
		needView(t)
		command, seen := fakeWorker(t, `echo "browser=${MAGI_TEST_BROWSER:-unset}" > "$(dirname "$0")/seen.browser"`, 0)
		r.Cfg.Sandbox.Env = map[string]string{"MAGI_TEST_BROWSER": browser}
		r.Cfg.Workers = map[string]Worker{"claude-agent": {AgentCommand: AgentCommand{Command: command, Writable: []string{filepath.Dir(seen)},
			Env: map[string]string{"MAGI_TEST_BROWSER": own}}}}
		r.Cfg.Apprentice.Workers = []string{"claude-agent"}
		vars := map[string]string{"repo": "r", "title": "Say hello", "instructions": "Write the greeting.", "check_command": "true"}
		for k, v := range out {
			vars[k] = v
		}
		if _, err := r.work(context.Background(), magiapi.RunnerAssignment{Run: "run_1", Step: "work", Claim: "c", Vars: vars},
			magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"}); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(seen + ".browser")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	if got := work(oldHarness, browser); got != "browser=unset" {
		t.Fatalf("an older tree: %q", got)
	}
	if got := work(runnerHarness, browser); got != "browser="+browser {
		t.Fatalf("a tree with the harness: %q", got)
	}
	if got := work(oldHarness, "/usr/bin/chromium"); got != "browser=/usr/bin/chromium" {
		t.Fatalf("an older tree, a worker with its own browser: %q", got)
	}
}
