package runner

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/compose"
)

func TestOutsideWorkerChoice(t *testing.T) {
	r := &Runner{}
	r.Cfg.Workers = map[string]Worker{
		"claude-agent": {AgentCommand: AgentCommand{Command: []string{"claude"}}},
		"codex-agent":  {AgentCommand: AgentCommand{Command: []string{"codex"}}, PublicOnly: true},
	}
	r.Cfg.Repos = map[string]Repo{"open": {Public: true}, "closed": {}}
	r.Cfg.Apprentice.Workers = []string{"codex-agent", "claude-agent"}
	pick := func(vars map[string]string) (string, error) {
		t.Helper()
		name, _, err := r.outsideWorker(magiapi.RunnerAssignment{Step: "work", Vars: vars})
		return name, err
	}
	cases := []struct {
		vars map[string]string
		want string
	}{
		// No model: the first worker that may see the repository.
		{map[string]string{"repo": "open"}, "codex-agent"},
		{map[string]string{"repo": "closed"}, "claude-agent"},
		// A model that names a worker gets it; an eval run names a model of
		// the catalog and gets the apprentice.
		{map[string]string{"repo": "closed", "model": "claude-agent"}, "claude-agent"},
		{map[string]string{"repo": "open", "model": `{"name": "codex-agent"}`}, "codex-agent"},
		{map[string]string{"repo": "open", "model": `{"name": "qwen4-35b-a3b-vr1", "context_tokens": 60000}`}, ""},
		// A question is for the apprentice.
		{map[string]string{"repo": "open", "mode": compose.QuestionMode}, ""},
	}
	for _, c := range cases {
		got, err := pick(c.vars)
		if err != nil || got != c.want {
			t.Errorf("vars %v: worker %q, %v; want %q", c.vars, got, err, c.want)
		}
	}
	// A worker that may only see public code never gets a private
	// repository, also when the run names it.
	if name, err := pick(map[string]string{"repo": "closed", "model": "codex-agent"}); err == nil || name != "" {
		t.Errorf("codex on a private repository: %q, %v", name, err)
	}
	r.Cfg.Apprentice.Workers = []string{"codex-agent"}
	if name, err := pick(map[string]string{"repo": "closed"}); err != nil || name != "" {
		t.Errorf("no worker may see the repository: %q, %v; want the apprentice", name, err)
	}
	r.Cfg.Apprentice.Workers = nil
	if name, _ := pick(map[string]string{"repo": "open"}); name != "" {
		t.Errorf("no default worker: %q; want the apprentice", name)
	}
}

func TestParseWorkerResult(t *testing.T) {
	got := parseWorkerResult([]byte(`{"type":"result","is_error":false,"num_turns":12,"total_cost_usd":1.25,"result":"Done: added the flag."}`))
	if got.Summary != "Done: added the flag." || got.Turns != 12 || got.Cost != 1.25 || got.IsError {
		t.Errorf("claude JSON: %+v", got)
	}
	if got := parseWorkerResult([]byte("  I changed two files.\n")); got.Summary != "I changed two files." || got.Turns != 0 {
		t.Errorf("plain text: %+v", got)
	}
	if got := parseWorkerResult([]byte(`{"is_error":true,"result":"no sign-in"}`)); !got.IsError {
		t.Errorf("an error: %+v", got)
	}
}

// fakeWorker is an agent command: it keeps the task and the files that it
// sees, runs body in its directory, and prints Claude Code JSON.
func fakeWorker(t *testing.T, body string, exit int) ([]string, string) {
	t.Helper()
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	script := filepath.Join(dir, "agent.sh")
	text := "#!/bin/sh\ncat > " + seen + ".task\nls -a > " + seen + ".tree\n" + body + "\n" +
		`echo '{"type":"result","is_error":false,"num_turns":7,"total_cost_usd":0.5,"result":"Wrote the greeting."}'` + "\n" +
		"exit " + string(rune('0'+exit)) + "\n"
	if err := os.WriteFile(script, []byte(text), 0o700); err != nil {
		t.Fatal(err)
	}
	return []string{script}, seen
}

func workWithWorker(t *testing.T, body string, exit int, more map[string]string) (Result, error, *Runner, map[string]string, string, *fakeMagi) {
	t.Helper()
	up, base, _ := evalUpstream(t)
	r, out, fake, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say hello", "base": base[:7]})
	if err != nil {
		t.Fatal(err)
	}
	needView(t)
	command, seen := fakeWorker(t, body, exit)
	r.Cfg.Workers = map[string]Worker{"claude-agent": {AgentCommand: AgentCommand{Command: command, Writable: []string{filepath.Dir(seen)}}}}
	r.Cfg.Apprentice.Workers = []string{"claude-agent"}
	vars := map[string]string{"repo": "r", "title": "Say hello", "instructions": "Write the greeting.", "check_command": "true"}
	for k, v := range out {
		vars[k] = v
	}
	for k, v := range more {
		vars[k] = v
	}
	res, err := r.work(context.Background(), magiapi.RunnerAssignment{Run: "run_1", Step: "work", Claim: "c", Vars: vars},
		magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"})
	return res, err, r, vars, seen, fake
}

// The worker changes a copy of the tree. The runner puts its diff in the
// work directory of the task: changed, new, and removed files.
func TestOutsideWorkerRound(t *testing.T) {
	res, err, r, vars, seen, fake := workWithWorker(t,
		"printf 'hello there\\n' > greeting.txt\nmkdir -p sub && printf 'new\\n' > sub/new.txt", 0,
		map[string]string{"check_output": "FAIL: TestGreeting", "review.comment": "Say it louder."})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != "done" || res.Outputs["apprentice.worker"] != "claude-agent" || res.Outputs["apprentice.summary"] != "Wrote the greeting." ||
		res.Outputs["apprentice.steps"] != "7" || res.Outputs["apprentice.cost_usd"] != "0.500" || res.Outputs["apprentice.status"] != "done" {
		t.Fatalf("result = %+v", res)
	}
	for path, want := range map[string]string{"greeting.txt": "hello there\n", "sub/new.txt": "new\n"} {
		b, err := r.readFile(context.Background(), vars["environment"], vars["workdir"]+"/"+path, 1<<20)
		if err != nil || string(b) != want {
			t.Errorf("%s in the task: %q, %v", path, b, err)
		}
	}
	task, _ := os.ReadFile(seen + ".task")
	for _, s := range []string{"You make one code change", "TASK:\n\nSay hello\n\nWrite the greeting.", "THE CHECK FAILED", "FAIL: TestGreeting", "The check of the repository is `true`"} {
		if !strings.Contains(string(task), s) {
			t.Errorf("the task of the worker has no %q:\n%s", s, task)
		}
	}
	// The worker sees the files and no git directory.
	if tree, _ := os.ReadFile(seen + ".tree"); !strings.Contains(string(tree), "greeting.txt") || strings.Contains(string(tree), ".git\n") {
		t.Errorf("the tree of the worker: %q", tree)
	}
	if !hasNote(fake.notes, "The outside worker claude-agent ended after") {
		t.Errorf("notes = %q", fake.notes)
	}
	// The local review model does not review the work of an outside worker.
	r.Cfg.Apprentice.ReviewModel = "qwen"
	if m := r.reviewModel(map[string]string{"apprentice.worker": "claude-agent"}); m != "" {
		t.Errorf("review model after an outside worker: %q", m)
	}
	if m := r.reviewModel(map[string]string{}); m != "qwen" {
		t.Errorf("review model after the apprentice: %q", m)
	}
}

// The empty files that the sandbox of an agent leaves at the top of the
// tree are not part of the change. Ignored build outputs of an earlier
// check do not go to the worker. Empty files in a directory stay.
func TestOutsideWorkerPlaceholdersAndIgnored(t *testing.T) {
	res, err, r, vars, _, _ := workWithWorker(t,
		": > package.json\n: > .env\nmkdir -p sub && : > sub/__init__.py\nprintf 'hi\\n' > greeting.txt", 0,
		map[string]string{"check_output": "FAIL"})
	if err != nil || res.Outcome != "done" {
		t.Fatalf("%+v, %v", res, err)
	}
	ctx := context.Background()
	for _, p := range []string{"package.json", ".env"} {
		if _, err := r.readFile(ctx, vars["environment"], vars["workdir"]+"/"+p, 1<<20); err == nil {
			t.Errorf("the placeholder %s is in the task", p)
		}
	}
	if _, err := r.readFile(ctx, vars["environment"], vars["workdir"]+"/sub/__init__.py", 1<<20); err != nil {
		t.Errorf("sub/__init__.py is not in the task: %v", err)
	}
	// A second round: the work directory now has an ignored build output.
	env, wd := vars["environment"], vars["workdir"]
	if err := r.writeFile(ctx, env, wd+"/.gitignore", []byte("target/\n")); err != nil {
		t.Fatal(err)
	}
	if err := r.writeFile(ctx, env, wd+"/target/big.bin", []byte("build output")); err != nil {
		t.Fatal(err)
	}
	tgz, err := r.treeArchive(ctx, magiapi.RunnerAssignment{Vars: vars}, "t.tgz")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("tar", "-tzf", "-")
	cmd.Stdin = bytes.NewReader(tgz)
	names, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(names), "target/") || !strings.Contains(string(names), "greeting.txt") || strings.Contains(string(names), ".git/") {
		t.Errorf("the archive has:\n%s", names)
	}
}

// A worker that fails with no change fails the step. A worker that fails
// after a change gives the change to the checks.
func TestOutsideWorkerFailure(t *testing.T) {
	if _, err, _, _, _, _ := workWithWorker(t, "true", 1, nil); err == nil || !strings.Contains(err.Error(), "the outside worker failed") {
		t.Fatalf("a failure with no change: %v", err)
	}
	res, err, r, vars, _, _ := workWithWorker(t, "printf 'hello there\\n' > greeting.txt", 1, nil)
	if err != nil || res.Outcome != "done" || res.Outputs["apprentice.status"] != "stopped" ||
		!strings.Contains(res.Outputs["apprentice.summary"], "The work goes to the checks.") || res.Outputs["apprentice.guard_stop"] != "" {
		t.Fatalf("a failure after a change: %+v, %v", res, err)
	}
	if b, _ := r.readFile(context.Background(), vars["environment"], vars["workdir"]+"/greeting.txt", 1<<20); string(b) != "hello there\n" {
		t.Errorf("greeting.txt in the task: %q", b)
	}
}

func TestLoadConfigWorkers(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		p := filepath.Join(dir, "runner.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	base := `"server": "https://magi.example.local", "name": "r", "token_file": "/t", "state_dir": "/s"`
	c, err := LoadConfig(write(`{` + base + `, "apprentice": {"workers": ["a"]},
		"workers": {"a": {"command": ["claude"], "public_only": true, "env_files": {"T": "~/tok"}, "read_only": ["~/bin"]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	if w := c.Workers["a"]; !w.PublicOnly || w.EnvFiles["T"] != filepath.Join(home, "tok") || w.ReadOnly[0] != filepath.Join(home, "bin") {
		t.Errorf("worker = %+v", w)
	}
	if _, err := LoadConfig(write(`{` + base + `, "apprentice": {"workers": ["b"]}, "workers": {"a": {"command": ["claude"]}}}`)); err == nil {
		t.Error("apprentice.workers names a worker that is not there: no error")
	}
	if _, err := LoadConfig(write(`{` + base + `, "workers": {"a": {}}}`)); err == nil {
		t.Error("a worker with no command: no error")
	}
}

// work_loops gives more claim loops to the work step only: a work step of
// an outside worker does not wait for a long work step of an eval.
func TestWorkLoops(t *testing.T) {
	p := filepath.Join(t.TempDir(), "runner.json")
	body := `{"server": "https://magi.example.local", "name": "r", "token_file": "/t", "state_dir": "/s", "work_loops": 2}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{Cfg: c}
	if r.loopsOf("work") != 2 || r.loopsOf("check") != 1 || r.loopsOf("investigate") != 1 {
		t.Errorf("loops: work %d, check %d", r.loopsOf("work"), r.loopsOf("check"))
	}
	r.Cfg.WorkLoops = 0
	if r.loopsOf("work") != 1 {
		t.Errorf("default work loops: %d", r.loopsOf("work"))
	}
}
