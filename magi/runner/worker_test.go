package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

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
		{map[string]string{"repo": "open", "model": `{"name": "qwen4-35b-a3b", "context_tokens": 60000}`}, ""},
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

// claudeEvents is a stream of Claude Code (stream-json --verbose): two
// turns with three tool calls, the blocks of a message in events of their
// own, and the result.
const claudeEvents = `{"type":"system","subtype":"init","session_id":"s1","tools":["Bash","Read"]}
{"type":"assistant","message":{"id":"msg_1","content":[{"type":"text","text":"I look first."}]}}
{"type":"assistant","message":{"id":"msg_1","content":[{"type":"tool_use","id":"tu_1","name":"Read","input":{"file_path":"a.go"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu_1","content":"package a"}]}}
{"type":"assistant","message":{"id":"msg_2","content":[{"type":"tool_use","id":"tu_2","name":"Edit","input":{}},{"type":"tool_use","id":"tu_3","name":"Bash","input":{"command":"go test ./..."}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"tu_3","content":"ok"}]}}
{"type":"result","subtype":"success","is_error":false,"num_turns":2,"total_cost_usd":0.75,"result":"Added the flag.\nThe tests pass."}
`

// The result of Claude Code is the last result event of its stream. A
// stopped agent has no result event: its events are not a summary. The
// plain text of Codex in {out} stays, also with a JSON line in it.
func TestParseWorkerResultStream(t *testing.T) {
	if got := parseWorkerResult([]byte(claudeEvents)); got != (workerResult{Summary: "Added the flag.\nThe tests pass.", Turns: 2, Cost: 0.75}) {
		t.Errorf("claude stream: %+v", got)
	}
	failed := claudeEvents + `{"type":"result","subtype":"error_max_turns","is_error":true,"num_turns":3,"result":"too many turns"}` + "\n"
	if got := parseWorkerResult([]byte(failed)); got != (workerResult{Summary: "too many turns", Turns: 3, IsError: true}) {
		t.Errorf("the last result event: %+v", got)
	}
	stopped := claudeEvents[:strings.Index(claudeEvents, `{"type":"result"`)]
	if got := parseWorkerResult([]byte(stopped)); got != (workerResult{}) {
		t.Errorf("a stream with no result: %+v", got)
	}
	text := "I added the event.\n{\"type\":\"result\"}\nThe tests pass.\n"
	if got := parseWorkerResult([]byte(text)); got.Summary != strings.TrimSpace(text) || got.Turns != 0 {
		t.Errorf("plain text with a JSON line: %+v", got)
	}
}

// The stream counts the tool calls and turns of Claude Code and Codex
// from writes that end anywhere in a line. It keeps only the last result
// and the end of the output, and it skips a line that is too long.
func TestWorkerStreamCounts(t *testing.T) {
	s := &workerStream{}
	for b := []byte(claudeEvents); len(b) > 0; {
		n := min(len(b), 37)
		if _, err := s.Write(b[:n]); err != nil {
			t.Fatal(err)
		}
		b = b[n:]
	}
	if tools, last, turns := s.counts(); tools != 3 || last != "Bash" || turns != 2 {
		t.Errorf("claude: %d tool calls, last %q, %d turns; want 3, Bash, 2", tools, last, turns)
	}
	if got := parseWorkerResult(s.output()); got.Summary != "Added the flag.\nThe tests pass." || got.Turns != 2 {
		t.Errorf("the result of the stream: %+v", got)
	}

	codex := `{"type":"thread.started","thread_id":"t1"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"item_0","type":"reasoning","text":"look"}}
{"type":"item.started","item":{"id":"item_1","type":"command_execution","command":"bash -lc ls","status":"in_progress"}}
{"type":"item.completed","item":{"id":"item_1","type":"command_execution","command":"bash -lc ls","exit_code":0,"status":"completed"}}
{"type":"item.completed","item":{"id":"item_2","type":"file_change","changes":[{"path":"a.go","kind":"update"}],"status":"completed"}}
{"type":"item.started","item":{"id":"item_3","type":"mcp_tool_call","server":"s","tool":"search","status":"in_progress"}}
{"type":"item.completed","item":{"id":"item_4","type":"agent_message","text":"Done."}}
{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":5}}`
	c := &workerStream{}
	c.Write([]byte(codex))
	// An item counts at its start, and its completion does not count again.
	c.Write([]byte("\n" + `{"type":"item.completed","item":{"id":"item_3","type":"mcp_tool_call","tool":"search","status":"completed"}}` + "\n"))
	if tools, last, turns := c.counts(); tools != 3 || last != "search" || turns != 1 {
		t.Errorf("codex: %d tool calls, last %q, %d turns; want 3, search, 1", tools, last, turns)
	}
	// The last line has no newline: end reads it.
	c.Write([]byte(`{"type":"item.completed","item":{"id":"item_5","type":"file_change","status":"completed"}}`))
	if tools, _, _ := c.counts(); tools != 3 {
		t.Errorf("codex before the end: %d tool calls; want 3", tools)
	}
	c.end()
	if tools, last, _ := c.counts(); tools != 4 || last != "file_change" {
		t.Errorf("codex after the end: %d tool calls, last %q; want 4, file_change", tools, last)
	}
	if got := parseWorkerResult(c.output()); got != (workerResult{}) {
		t.Errorf("a codex stream is no summary: %+v", got)
	}

	// A tool call with a large file in it is longer than the limit: the
	// stream skips it, keeps a bounded tail, and reads the next line.
	b := &workerStream{}
	big := `{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","name":"Write","input":{"content":"` +
		strings.Repeat("x", streamMaxLine) + `"}}]}}` + "\n"
	for i := 0; i < len(big); i += 1 << 16 {
		b.Write([]byte(big[i:min(len(big), i+1<<16)]))
	}
	b.Write([]byte(`{"type":"assistant","message":{"id":"m2","content":[{"type":"tool_use","name":"Bash","input":{}}]}}` + "\n"))
	if tools, last, turns := b.counts(); tools != 1 || last != "Bash" || turns != 1 {
		t.Errorf("after a long line: %d tool calls, last %q, %d turns; want 1, Bash, 1", tools, last, turns)
	}
	if n := len(b.output()); n > streamTail || cap(b.line) > streamMaxLine+1<<16 {
		t.Errorf("the stream keeps %d bytes of output and a line buffer of %d", n, cap(b.line))
	}
}

// toolEvent is a shell line that prints an event of Claude Code with one
// tool call in the message id.
func toolEvent(id, tool string) string {
	return `echo '{"type":"assistant","message":{"id":"` + id + `","content":[{"type":"tool_use","id":"tu_` + id + `","name":"` + tool + `","input":{}}]}}'`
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
	r, vars, seen, fake := workerSetup(t, body, exit, more)
	res, err := r.work(context.Background(), magiapi.RunnerAssignment{Run: "run_1", Step: "work", Claim: "c", Vars: vars},
		magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"})
	return res, err, r, vars, seen, fake
}

// workerSetup prepares a task and a runner with a fake outside worker.
func workerSetup(t *testing.T, body string, exit int, more map[string]string) (*Runner, map[string]string, string, *fakeMagi) {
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
	return r, vars, seen, fake
}

// networkParagraph is the paragraph of the worker prompt about the network.
const networkParagraph = "You have no network. Go modules come only from the module cache of the runner. " +
	"When the change needs a Go module or a module version that is not in the cache, put it in go.mod as usual. " +
	"Then write the rest of the change. " +
	"In the summary, write one line \"NEED MODULE: <module path>@<version>\" for each such module. " +
	"The runner downloads these modules and starts the next round. " +
	"Do not stop the change for a missing module.\n"

// An outside worker runs in a view with no network and GOPROXY=off. The
// prompt once told of an egress proxy, and workers tried downloads that
// could not work. The prompt tells the truth, between the paragraph of the
// copy and the steps, and it tells how to get a missing Go module.
func TestWorkerPromptNetwork(t *testing.T) {
	got := workerTask(magiapi.RunnerAssignment{Vars: map[string]string{"title": "Update a module"}}, "")
	if !strings.Contains(got, "do not run git commands, and do not commit.\n\n"+networkParagraph+"\nSteps:\n") {
		t.Fatalf("the worker prompt has no network paragraph before the steps:\n%s", got)
	}
	for _, old := range []string{"egress proxy", "network access"} {
		if strings.Contains(got, old) {
			t.Errorf("the worker prompt still has %q:\n%s", old, got)
		}
	}
	// The first round has no line about downloaded modules.
	if strings.Contains(got, "The runner downloaded these modules") {
		t.Errorf("the first round tells of downloaded modules:\n%s", got)
	}
}

// placeholderParagraph is the paragraph of the worker prompt about the
// empty placeholder files of the sandbox.
const placeholderParagraph = "New empty files at the top of the directory that you did not make (for example package.json, .npmrc, .env) are placeholders of your sandbox. " +
	"Do not change or remove them, and do not report them. " +
	"The runner removes them from the change. " +
	"A check that fails only because of them is not a failure of your change: run the check on the parts that you changed.\n"

// Workers spent time on the placeholders of their sandbox, warned about
// them in each summary, and reported a failed check because of them. The
// prompt tells them that the runner removes the placeholders, after the
// steps and before the summary.
func TestWorkerPromptPlaceholders(t *testing.T) {
	got := workerTask(magiapi.RunnerAssignment{Vars: map[string]string{"title": "Update a module"}}, "")
	if !strings.Contains(got, "caches that you made in this directory.\n\n"+placeholderParagraph+"\nAt the end, write a short summary") {
		t.Fatalf("the worker prompt has no placeholder paragraph after the steps:\n%s", got)
	}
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
	for _, s := range []string{"You make one code change", networkParagraph, "TASK:\n\nSay hello\n\nWrite the greeting.", "THE CHECK FAILED", "FAIL: TestGreeting", "The check of the repository is `true`"} {
		if !strings.Contains(string(task), s) {
			t.Errorf("the task of the worker has no %q:\n%s", s, task)
		}
	}
	// A task with no list of review comments has no such heading.
	if strings.Contains(string(task), reviewHeading) {
		t.Errorf("the first pass has the heading of review comments:\n%s", task)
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

// The worker of the round after an approve and a merge conflict gets the
// revise comment that added a requirement as a part of the task, and not
// the approve message that is only the title.
func TestOutsideWorkerConflictRoundGetsTheReviewComments(t *testing.T) {
	res, err, _, _, seen, _ := workWithWorker(t, "printf 'hello there\\n' > greeting.txt", 0, conflictAfterApprove())
	if err != nil || res.Outcome != "done" {
		t.Fatalf("result = %+v, %v", res, err)
	}
	b, _ := os.ReadFile(seen + ".task")
	task := string(b)
	if !strings.Contains(task, "TASK:\n\nSay hello\n\nWrite the greeting.\n\n"+reviewHeading+"\n\nComment 1 (revise):\nBuild the confirm button O7 in this change.\n") ||
		!strings.Contains(task, "Other tasks merged first.") || strings.Contains(task, "(approve)") {
		t.Fatalf("the task of the worker:\n%s", task)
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

// keptNotes counts the status lines that tell of work that a stop kept.
func keptNotes(f *fakeMagi) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, note := range f.notes {
		if strings.HasPrefix(note, "The runner stopped; the work of the outside worker until then is kept") {
			n++
		}
	}
	return n
}

// The copy of a round that ends is in the state directory while the worker
// works, and it goes at the end.
func TestOutsideWorkerCopyGoesAtTheEnd(t *testing.T) {
	res, err, r, _, seen, _ := workWithWorker(t, "pwd > \"$(dirname \"$0\")/seen.pwd\"\nprintf 'hi\\n' > greeting.txt", 0, nil)
	if err != nil || res.Outcome != "done" {
		t.Fatalf("%+v, %v", res, err)
	}
	base := r.workerCopy("run_1", "work")
	if pwd, _ := os.ReadFile(seen + ".pwd"); strings.TrimSpace(string(pwd)) != filepath.Join(base, "view", "tree") {
		t.Fatalf("the worker worked in %q, want the copy in %s", pwd, base)
	}
	if _, err := os.Stat(base); !os.IsNotExist(err) {
		t.Fatalf("the copy stays after the round: %v", err)
	}
}

// stepNotes gives the status lines of the looks at the copy (watchCopy).
func stepNotes(f *fakeMagi) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var lines []string
	for _, note := range f.notes {
		if strings.HasPrefix(note, "step ") {
			lines = append(lines, note)
		}
	}
	return lines
}

// fastLooks makes the runner look at the copy of an outside worker often.
func fastLooks(t *testing.T) {
	t.Helper()
	old := workerLookEvery
	workerLookEvery = 20 * time.Millisecond
	t.Cleanup(func() { workerLookEvery = old })
}

// An outside worker that changes the copy in two steps gives two status
// lines with the numstat against the base. The placeholders of the sandbox
// do not count. Looks that find no change give no line, and the looks do
// not change the diff that goes to the task.
func TestOutsideWorkerChangesGiveStatusLines(t *testing.T) {
	fastLooks(t)
	r, vars, seen, fake := workerSetup(t, "here=$(dirname \"$0\")\n: > package.json\n"+
		"while [ ! -f \"$here/first\" ]; do sleep 0.02; done\n"+
		"printf 'one\\n' > greeting.txt\n: > \"$here/first.done\"\n"+
		"while [ ! -f \"$here/second\" ]; do sleep 0.02; done\n"+
		"printf 'two\\nthree\\n' >> greeting.txt\nprintf 'new\\n' > new.txt\n: > \"$here/second.done\"\n"+
		"while [ ! -f \"$here/end\" ]; do sleep 0.02; done", 0, nil)
	// The worker makes each change while a look waits between its list and
	// its add. A look with only a part of a change gives one more line, and
	// with looks each 20 ms a loaded host makes such a look.
	dir := filepath.Dir(seen)
	changes := make(chan string, 1)
	lookListed = func() {
		select {
		case c := <-changes:
			if err := os.WriteFile(filepath.Join(dir, c), nil, 0o600); err != nil {
				t.Error(err)
				return
			}
			for start := time.Now(); time.Since(start) < time.Minute; time.Sleep(20 * time.Millisecond) {
				if _, err := os.Stat(filepath.Join(dir, c+".done")); err == nil {
					return
				}
			}
			t.Errorf("the worker did not make the change %q in a minute", c)
		default:
		}
	}
	t.Cleanup(func() { lookListed = func() {} })
	a := magiapi.RunnerAssignment{Run: "run_1", Step: "work", Claim: "c", Vars: vars}
	type result struct {
		res Result
		err error
	}
	ended := make(chan result, 1)
	go func() {
		res, err := r.work(context.Background(), a, magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"})
		ended <- result{res, err}
	}()
	waitLines := func(n int) []string {
		t.Helper()
		for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
			if lines := stepNotes(fake); len(lines) >= n || time.Since(start) > time.Minute {
				return lines
			}
		}
	}
	changes <- "first"
	if lines := waitLines(1); len(lines) != 1 || lines[0] != "step 1 (outside worker claude-agent): 1 files changed, +1 -1" {
		t.Fatalf("status lines after the first change: %q", lines)
	}
	changes <- "second"
	waitLines(2)
	// More looks with no change.
	time.Sleep(10 * workerLookEvery)
	if err := os.WriteFile(filepath.Join(filepath.Dir(seen), "end"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := <-ended
	if got.err != nil || got.res.Outcome != "done" {
		t.Fatalf("%+v, %v", got.res, got.err)
	}
	want := []string{"step 1 (outside worker claude-agent): 1 files changed, +1 -1", "step 2 (outside worker claude-agent): 2 files changed, +4 -1"}
	if lines := stepNotes(fake); !slices.Equal(lines, want) {
		t.Errorf("status lines = %q; want %q", lines, want)
	}
	ctx := context.Background()
	for path, want := range map[string]string{"greeting.txt": "one\ntwo\nthree\n", "new.txt": "new\n"} {
		if b, err := r.readFile(ctx, vars["environment"], vars["workdir"]+"/"+path, 1<<20); err != nil || string(b) != want {
			t.Errorf("%s in the task: %q, %v", path, b, err)
		}
	}
	if _, err := r.readFile(ctx, vars["environment"], vars["workdir"]+"/package.json", 1<<20); err == nil {
		t.Error("the placeholder package.json is in the task")
	}
}

// The sandbox can make a placeholder between the list of the placeholders
// and the add of a look: the agent writes greeting.txt, and package.json
// comes while the look runs. The status line does not count it. A new
// empty file in a directory is no placeholder.
func TestWatchCopyLeavesOutAPlaceholderThatComesDuringTheLook(t *testing.T) {
	fastLooks(t)
	r, fake := reportRunner(t, nil)
	ctx := context.Background()
	work, gitDir := baseCopy(t)
	late, made := "package.json", false
	lookListed = func() {
		if !made {
			made = true
			if err := os.WriteFile(filepath.Join(work, late), nil, 0o644); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { lookListed = func() {} })
	if err := os.WriteFile(filepath.Join(work, "greeting.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wctx, stop := context.WithCancel(ctx)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		r.watchCopy(wctx, magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"}, "claude-agent", gitDir, work, nil)
	}()
	waitStepLines(t, fake, 1)
	// More looks, with package.json in the list now.
	time.Sleep(10 * workerLookEvery)
	stop()
	<-watched
	if lines := stepNotes(fake); !slices.Equal(lines, []string{"step 1 (outside worker claude-agent): 1 files changed, +1 -1"}) {
		t.Errorf("status lines = %q", lines)
	}
	patch, err := copyDiff(ctx, gitDir, work)
	if err != nil {
		t.Fatal(err)
	}
	if files := numstatFiles(patch); !slices.Equal(files, []string{"greeting.txt"}) {
		t.Errorf("files of the diff: %q", files)
	}

	late, made = ".env", false
	if err := os.MkdirAll(filepath.Join(work, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "sub", "__init__.py"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	tree, err := lookCopy(ctx, gitDir, work, filepath.Join(gitDir, "test-index"))
	if err != nil || !made {
		t.Fatalf("look: %q, %v; the hook ran: %v", tree, err, made)
	}
	if b, _ := gitCopy(ctx, gitDir, work, "ls-tree", "-r", "--name-only", tree); string(b) != "greeting.txt\nsub/__init__.py\n" {
		t.Errorf("files of the tree of the look: %q", b)
	}
}

// An outside worker that only reads gives no status line after the start
// message, also when its sandbox adds placeholders: the stall check still
// stops it.
func TestOutsideWorkerWithNoChangeGivesNoStatusLine(t *testing.T) {
	fastLooks(t)
	res, err, _, _, _, fake := workWithWorker(t, "cat greeting.txt > /dev/null\n: > .env\nsleep 1", 0, nil)
	if err != nil || res.Outcome != "done" {
		t.Fatalf("%+v, %v", res, err)
	}
	if lines := stepNotes(fake); len(lines) != 0 {
		t.Errorf("status lines of a worker with no change: %q", lines)
	}
	if !hasNote(fake.notes, "The outside worker claude-agent ended after") || !slices.Contains(fake.posts, "The outside worker claude-agent started.") {
		t.Errorf("notes %q, posts %q", fake.notes, fake.posts)
	}
}

// waitStepLines waits until the fake Magi has n status lines of looks.
func waitStepLines(t *testing.T, fake *fakeMagi, n int) []string {
	t.Helper()
	for start := time.Now(); ; time.Sleep(10 * time.Millisecond) {
		lines := stepNotes(fake)
		if len(lines) >= n {
			return lines
		}
		if time.Since(start) > time.Minute {
			t.Fatalf("status lines: %q; want %d", lines, n)
		}
	}
}

// New tool calls in the event stream give a status line also with no
// change of the copy. Looks with no new tool call and no change give no
// line, so each line differs from the line before. A change of the copy
// with no new tool call gives a line.
func TestWatchCopyToolCallsGiveStatusLines(t *testing.T) {
	fastLooks(t)
	r, fake := reportRunner(t, nil)
	work, gitDir := baseCopy(t)
	s := &workerStream{}
	wctx, stop := context.WithCancel(context.Background())
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		r.watchCopy(wctx, magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"}, "claude-agent", gitDir, work, s)
	}()
	// Events with no tool call are no progress.
	s.Write([]byte(`{"type":"system","subtype":"init"}` + "\n" + `{"type":"assistant","message":{"id":"m0","content":[{"type":"text","text":"I look."}]}}` + "\n"))
	time.Sleep(10 * workerLookEvery)
	if lines := stepNotes(fake); len(lines) != 0 {
		t.Fatalf("status lines with no tool call: %q", lines)
	}
	s.Write([]byte(`{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","name":"Read","input":{}}]}}` + "\n"))
	waitStepLines(t, fake, 1)
	s.Write([]byte(`{"type":"assistant","message":{"id":"m2","content":[{"type":"tool_use","name":"Read","input":{}},{"type":"tool_use","name":"Bash","input":{}}]}}` + "\n"))
	waitStepLines(t, fake, 2)
	time.Sleep(10 * workerLookEvery)
	if err := os.WriteFile(filepath.Join(work, "greeting.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitStepLines(t, fake, 3)
	time.Sleep(10 * workerLookEvery)
	stop()
	<-watched
	want := []string{
		"step 1 (outside worker claude-agent): 0 files changed, +0 -0; 1 tool calls, last Read",
		"step 2 (outside worker claude-agent): 0 files changed, +0 -0; 3 tool calls, last Bash",
		"step 3 (outside worker claude-agent): 1 files changed, +1 -1; 3 tool calls, last Bash",
	}
	if lines := stepNotes(fake); !slices.Equal(lines, want) {
		t.Errorf("status lines = %q; want %q", lines, want)
	}
}

// A look that fails does not hide new tool calls: the line has the
// numstat of the line before.
func TestWatchCopyToolCallsGiveLinesWhenTheLookFails(t *testing.T) {
	fastLooks(t)
	r, fake := reportRunner(t, nil)
	work, gitDir := baseCopy(t)
	if err := os.WriteFile(filepath.Join(work, "greeting.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &workerStream{}
	wctx, stop := context.WithCancel(context.Background())
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		r.watchCopy(wctx, magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"}, "claude-agent", gitDir, work, s)
	}()
	waitStepLines(t, fake, 1)
	// A file with content is no placeholder: the add reads it and fails.
	unreadable(t, filepath.Join(work, "locked.txt"), []byte("secret\n"))
	time.Sleep(10 * workerLookEvery)
	s.Write([]byte(`{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","name":"Bash","input":{}}]}}` + "\n"))
	waitStepLines(t, fake, 2)
	time.Sleep(10 * workerLookEvery)
	stop()
	<-watched
	want := []string{
		"step 1 (outside worker claude-agent): 1 files changed, +1 -1",
		"step 2 (outside worker claude-agent): 1 files changed, +1 -1; 1 tool calls, last Bash",
	}
	if lines := stepNotes(fake); !slices.Equal(lines, want) {
		t.Errorf("status lines = %q; want %q", lines, want)
	}
}

// An outside worker that runs tools for longer than the look interval and
// changes no file gets status lines with rising counts, so the stall check
// does not stop it. The end note and the outputs have the counts of the
// stream.
func TestOutsideWorkerToolCallsGiveStatusLines(t *testing.T) {
	fastLooks(t)
	r, vars, seen, fake := workerSetup(t, "here=$(dirname \"$0\")\n"+
		toolEvent("m1", "Read")+"\n"+
		"while [ ! -f \"$here/second\" ]; do sleep 0.02; done\n"+
		toolEvent("m2", "Bash")+"\n"+
		"while [ ! -f \"$here/end\" ]; do sleep 0.02; done", 0, nil)
	a := magiapi.RunnerAssignment{Run: "run_1", Step: "work", Claim: "c", Vars: vars}
	type result struct {
		res Result
		err error
	}
	ended := make(chan result, 1)
	go func() {
		res, err := r.work(context.Background(), a, magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"})
		ended <- result{res, err}
	}()
	want := []string{
		"step 1 (outside worker claude-agent): 0 files changed, +0 -0; 1 tool calls, last Read",
		"step 2 (outside worker claude-agent): 0 files changed, +0 -0; 2 tool calls, last Bash",
	}
	if lines := waitStepLines(t, fake, 1); !slices.Equal(lines, want[:1]) {
		t.Fatalf("status lines after the first tool call: %q", lines)
	}
	// Looks with no new tool call give no line.
	time.Sleep(10 * workerLookEvery)
	if lines := stepNotes(fake); len(lines) != 1 {
		t.Fatalf("status lines with no new tool call: %q", lines)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(seen), "second"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitStepLines(t, fake, 2)
	time.Sleep(10 * workerLookEvery)
	if err := os.WriteFile(filepath.Join(filepath.Dir(seen), "end"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := <-ended
	if got.err != nil || got.res.Outcome != "done" {
		t.Fatalf("%+v, %v", got.res, got.err)
	}
	if lines := stepNotes(fake); !slices.Equal(lines, want) {
		t.Errorf("status lines = %q; want %q", lines, want)
	}
	// The result event of the stream gives the summary and the turns.
	if got.res.Outputs["apprentice.tool_calls"] != "2" || got.res.Outputs["apprentice.steps"] != "7" ||
		got.res.Outputs["apprentice.summary"] != "Wrote the greeting." {
		t.Errorf("outputs = %v", got.res.Outputs)
	}
	if !hasNote(fake.notes, ", 7 turns, 2 tool calls (cost $0.500), 0 files changed: Wrote the greeting.") {
		t.Errorf("notes = %q", fake.notes)
	}
}

// A worker with events but no tool call and no change gives no status
// line: a worker that hangs still meets the stall limit.
func TestOutsideWorkerWithNoToolCallGivesNoStatusLine(t *testing.T) {
	fastLooks(t)
	res, err, _, _, _, fake := workWithWorker(t, `echo '{"type":"system","subtype":"init"}'`+"\nsleep 1", 0, nil)
	if err != nil || res.Outcome != "done" {
		t.Fatalf("%+v, %v", res, err)
	}
	if lines := stepNotes(fake); len(lines) != 0 {
		t.Errorf("status lines of a worker with no tool call: %q", lines)
	}
}

// Magi stops an outside worker (the stall check). The stopped agent
// writes no result, so the note and the outputs have the counts of its
// stream, not "0 turns". With no change the error has the counts.
func TestStoppedOutsideWorkerHasTheCountsOfTheStream(t *testing.T) {
	for _, c := range []struct {
		name, change string
	}{
		{"with a change", "printf 'hello there\\n' > greeting.txt\n"},
		{"with no change", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, vars, seen, fake := workerSetup(t, c.change+
				toolEvent("m1", "Read")+"\n"+toolEvent("m2", "Edit")+"\n"+toolEvent("m2", "Bash")+"\n"+
				": > \"$(dirname \"$0\")/ready\"\nsleep 600", 0, nil)
			ctx, asked := withStopAsk(context.Background())
			type result struct {
				res Result
				err error
			}
			ended := make(chan result, 1)
			go func() {
				res, err := r.work(ctx, magiapi.RunnerAssignment{Run: "run_1", Step: "work", Claim: "c", Vars: vars},
					magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"})
				ended <- result{res, err}
			}()
			waitForFile(t, filepath.Join(filepath.Dir(seen), "ready"))
			// The shell can print the events after it made the file.
			time.Sleep(200 * time.Millisecond)
			asked.ask("the apprentice wrote no status line for 30m15s (the limit is 30m0s)")
			var got result
			select {
			case got = <-ended:
			case <-time.After(30 * time.Second):
				t.Fatal("the worker did not stop")
			}
			stopped := "Magi stopped the outside worker after 2 turns, 3 tool calls: the apprentice wrote no status line for 30m15s"
			if c.change == "" {
				if got.err == nil || !strings.Contains(got.err.Error(), stopped) {
					t.Fatalf("a stop with no change: %+v, %v", got.res, got.err)
				}
				return
			}
			out := got.res.Outputs
			if got.err != nil || out["apprentice.status"] != "stopped" || out["apprentice.steps"] != "2" || out["apprentice.tool_calls"] != "3" ||
				!strings.Contains(out["apprentice.summary"], stopped) {
				t.Fatalf("%+v, %v", got.res, got.err)
			}
			if !hasNote(fake.notes, ", 2 turns, 3 tool calls, 1 files changed: "+stopped) {
				t.Errorf("notes = %q", fake.notes)
			}
		})
	}
}

// The looks at a copy (with no sandbox, as the agent works in it) write
// only their own index: the index of the copy stays, and copyDiff gives
// the change with no placeholders.
func TestWatchCopyKeepsTheIndexOfTheCopy(t *testing.T) {
	fastLooks(t)
	r, fake := reportRunner(t, nil)
	ctx := context.Background()
	work, gitDir := baseCopy(t)
	index, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil {
		t.Fatal(err)
	}
	wctx, stop := context.WithCancel(ctx)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		r.watchCopy(wctx, magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"}, "claude-agent", gitDir, work, nil)
	}()
	waitLines := func(n int) {
		t.Helper()
		for start := time.Now(); len(stepNotes(fake)) < n; time.Sleep(10 * time.Millisecond) {
			if time.Since(start) > time.Minute {
				t.Fatalf("status lines: %q; want %d", stepNotes(fake), n)
			}
		}
	}
	// Looks with no change, and with only a placeholder.
	if err := os.WriteFile(filepath.Join(work, ".env"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * workerLookEvery)
	if lines := stepNotes(fake); len(lines) != 0 {
		t.Fatalf("status lines with no change: %q", lines)
	}
	if err := os.WriteFile(filepath.Join(work, "greeting.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitLines(1)
	if err := os.WriteFile(filepath.Join(work, "greeting.txt"), []byte("one\ntwo\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitLines(2)
	time.Sleep(10 * workerLookEvery)
	stop()
	<-watched
	want := []string{"step 1 (outside worker claude-agent): 1 files changed, +1 -1", "step 2 (outside worker claude-agent): 2 files changed, +4 -1"}
	if lines := stepNotes(fake); !slices.Equal(lines, want) {
		t.Errorf("status lines = %q; want %q", lines, want)
	}
	if after, err := os.ReadFile(filepath.Join(gitDir, "index")); err != nil || !bytes.Equal(after, index) {
		t.Errorf("the looks changed the index of the copy: %v", err)
	}
	patch, err := copyDiff(ctx, gitDir, work)
	if err != nil {
		t.Fatal(err)
	}
	if files := numstatFiles(patch); !slices.Equal(files, []string{"greeting.txt", "new.txt"}) {
		t.Errorf("files of the diff: %q", files)
	}
}

// baseCopy makes a copy of an outside worker with greeting.txt in its base,
// with no sandbox.
func baseCopy(t *testing.T) (work, gitDir string) {
	t.Helper()
	base := t.TempDir()
	work, gitDir = filepath.Join(base, "tree"), filepath.Join(base, "git")
	if err := os.MkdirAll(work, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "greeting.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "-m", "base"}} {
		if _, err := gitCopy(context.Background(), gitDir, work, args...); err != nil {
			t.Fatal(err)
		}
	}
	return work, gitDir
}

// unreadable writes a file with mode 000. The test skips when the file
// stays readable (as root): then git can read it, and the test tests
// nothing.
func unreadable(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o000); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(path); err == nil {
		t.Skip("a file with mode 000 is readable here")
	}
}

// lockedLog is a log output that the test reads while the runner writes it.
type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The sandbox can make a placeholder unreadable. The looks leave it out of
// the add: a real change still gives a status line. The tree of a look is
// the tree of copyDiff, also after a look added a file that is a
// placeholder now.
func TestWatchCopyLeavesUnreadablePlaceholdersOut(t *testing.T) {
	fastLooks(t)
	r, fake := reportRunner(t, nil)
	logs := &lockedLog{}
	r.Log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx := context.Background()
	work, gitDir := baseCopy(t)
	unreadable(t, filepath.Join(work, "package.json"), nil)
	head, err := gitCopy(ctx, gitDir, work, "rev-parse", "HEAD^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	if tree, err := lookCopy(ctx, gitDir, work, filepath.Join(gitDir, "test-index")); err != nil || tree != strings.TrimSpace(string(head)) {
		t.Fatalf("a look with only an unreadable placeholder: %q, %v; want the base tree %s", tree, err, head)
	}

	wctx, stop := context.WithCancel(ctx)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		r.watchCopy(wctx, magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"}, "claude-agent", gitDir, work, nil)
	}()
	if err := os.WriteFile(filepath.Join(work, "greeting.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for start := time.Now(); len(stepNotes(fake)) < 1; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > time.Minute {
			t.Fatalf("no status line; log:\n%s", logs.String())
		}
	}
	stop()
	<-watched
	if lines := stepNotes(fake); !slices.Equal(lines, []string{"step 1 (outside worker claude-agent): 1 files changed, +1 -1"}) {
		t.Errorf("status lines = %q", lines)
	}
	if strings.Contains(logs.String(), "look at the copy") {
		t.Errorf("the looks failed:\n%s", logs.String())
	}

	// A look adds notes.txt. The agent empties it: it is a placeholder now,
	// and the next look removes it from the look index.
	index := filepath.Join(gitDir, "test-index")
	if err := os.WriteFile(filepath.Join(work, "notes.txt"), []byte("note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tree, err := lookCopy(ctx, gitDir, work, index)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := gitCopy(ctx, gitDir, work, "ls-tree", "--name-only", tree); !strings.Contains(string(b), "notes.txt") {
		t.Fatalf("the look did not add notes.txt: %q", b)
	}
	if err := os.WriteFile(filepath.Join(work, "notes.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if tree, err = lookCopy(ctx, gitDir, work, index); err != nil {
		t.Fatal(err)
	}
	if _, err := copyDiff(ctx, gitDir, work); err != nil {
		t.Fatal(err)
	}
	want, err := gitCopy(ctx, gitDir, work, "write-tree")
	if err != nil {
		t.Fatal(err)
	}
	if tree != strings.TrimSpace(string(want)) {
		t.Errorf("the tree of the look is %s; copyDiff gives %s", tree, want)
	}
	if b, _ := gitCopy(ctx, gitDir, work, "ls-tree", "--name-only", tree); string(b) != "greeting.txt\n" {
		t.Errorf("files of the tree of the look: %q", b)
	}
}

// A look that fails each time gives a warning with the error once, and
// debug lines after it.
func TestWatchCopyWarnsAtTheFirstLookError(t *testing.T) {
	fastLooks(t)
	r, fake := reportRunner(t, nil)
	logs := &lockedLog{}
	r.Log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	work, gitDir := baseCopy(t)
	// A file with content is no placeholder: the add reads it and fails.
	unreadable(t, filepath.Join(work, "locked.txt"), []byte("secret\n"))
	wctx, stop := context.WithCancel(context.Background())
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		r.watchCopy(wctx, magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"}, "claude-agent", gitDir, work, nil)
	}()
	for start := time.Now(); strings.Count(logs.String(), "level=DEBUG") < 3; time.Sleep(10 * time.Millisecond) {
		if time.Since(start) > time.Minute {
			stop()
			t.Fatalf("no 3 debug lines; log:\n%s", logs.String())
		}
	}
	stop()
	<-watched
	var looks []string
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, `msg="look at the copy of the outside worker"`) {
			looks = append(looks, l)
		}
	}
	if len(looks) < 4 {
		t.Fatalf("%d lines of failed looks; want 4 or more; log:\n%s", len(looks), logs.String())
	}
	if !strings.Contains(looks[0], "level=WARN") || !strings.Contains(looks[0], "unable to index file 'locked.txt'") ||
		!strings.Contains(looks[0], "run=run_1 step=work") {
		t.Errorf("the first failed look: %s", looks[0])
	}
	for _, l := range looks[1:] {
		if !strings.Contains(l, "level=DEBUG") || !strings.Contains(l, "unable to index file 'locked.txt'") {
			t.Errorf("a later failed look: %s", l)
		}
	}
	if lines := stepNotes(fake); len(lines) != 0 {
		t.Errorf("status lines of failed looks: %q", lines)
	}
}

// The runner stops while the outside worker works. The work of the copy
// goes to the environment of the task before the step is given back, and
// the next attempt goes on from it.
func TestRunnerStopKeepsTheWorkOfTheOutsideWorker(t *testing.T) {
	r, vars, seen, fake := workerSetup(t, "printf 'kept\\n' > kept.txt\nprintf 'hello from the worker\\n' > greeting.txt\n"+
		": > \"$(dirname \"$0\")/ready\"\nsleep 600", 0, nil)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	a := magiapi.RunnerAssignment{Run: "run_1", Step: "work", Claim: "c1", Attempt: 1, Vars: vars}
	ended := make(chan struct{})
	go func() {
		r.handle(ctx, a, r.work)
		close(ended)
	}()
	waitForFile(t, filepath.Join(filepath.Dir(seen), "ready"))
	base := r.workerCopy("run_1", "work")
	if _, err := os.Stat(filepath.Join(base, "step.json")); err != nil {
		t.Fatalf("the copy of the step is not in the state directory: %v", err)
	}
	stop()
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("the step did not stop")
	}
	fake.mu.Lock()
	completes := append([]magiapi.RunnerCompleteRequest{}, fake.completes...)
	fake.mu.Unlock()
	if len(completes) != 1 || completes[0].Outcome != gaveBack || completes[0].Step.Claim != "c1" {
		t.Fatalf("results of the step: %+v; want it given back", completes)
	}
	env, wd := vars["environment"], vars["workdir"]
	for path, want := range map[string]string{"kept.txt": "kept\n", "greeting.txt": "hello from the worker\n"} {
		if b, err := r.readFile(context.Background(), env, wd+"/"+path, 1<<20); err != nil || string(b) != want {
			t.Errorf("%s in the task: %q, %v", path, b, err)
		}
	}
	if n := keptNotes(fake); n != 1 {
		t.Errorf("%d status lines of the kept work; notes %q", n, fake.notes)
	}
	if !hasNote(fake.notes, "is kept (2 files changed).") {
		t.Errorf("notes = %q", fake.notes)
	}
	if _, err := os.Stat(base); !os.IsNotExist(err) {
		t.Fatalf("the copy stays after its work was kept: %v", err)
	}

	// The next attempt starts from the kept work, and the worker gets the
	// resume note. The kept diff is not applied again.
	command, seen2 := fakeWorker(t, "printf 'more\\n' >> kept.txt", 0)
	r.Cfg.Workers = map[string]Worker{"claude-agent": {AgentCommand: AgentCommand{Command: command, Writable: []string{filepath.Dir(seen2)}}}}
	a.Claim, a.Attempt = "c2", 2
	res, err := r.work(context.Background(), a, magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c2"})
	if err != nil || res.Outcome != "done" {
		t.Fatalf("the next attempt: %+v, %v", res, err)
	}
	if tree, _ := os.ReadFile(seen2 + ".tree"); !strings.Contains(string(tree), "kept.txt") {
		t.Errorf("the tree of the next attempt: %q", tree)
	}
	if task, _ := os.ReadFile(seen2 + ".task"); !strings.Contains(string(task), "THIS WORK STARTED BEFORE") {
		t.Errorf("the task of the next attempt has no resume note:\n%s", task)
	}
	if b, err := r.readFile(context.Background(), env, wd+"/kept.txt", 1<<20); err != nil || string(b) != "kept\nmore\n" {
		t.Errorf("kept.txt after the next attempt: %q, %v", b, err)
	}
	if n := keptNotes(fake); n != 1 {
		t.Errorf("%d status lines of the kept work after the next attempt", n)
	}
}

// A waiting update gives back the work step of an outside worker that runs
// too long (giveBackLong). The work of the copy goes to the work tree of
// the task, and the next round of the worker gets the continue note of the
// update before the resume note.
func TestUpdateGivesBackTheOutsideWorkerWithItsWork(t *testing.T) {
	r, vars, seen, fake := workerSetup(t, "printf 'kept\\n' > kept.txt\n: > \"$(dirname \"$0\")/ready\"\nsleep 600", 0, nil)
	a := magiapi.RunnerAssignment{Run: "run_1", Step: "work", Claim: "c1", Attempt: 1, Vars: vars}
	ended := make(chan struct{})
	go func() {
		r.handle(context.Background(), a, r.work)
		close(ended)
	}()
	waitForFile(t, filepath.Join(filepath.Dir(seen), "ready"))
	if n := r.giveBackLong(); n != 1 {
		t.Fatalf("the update gave back %d steps, want 1", n)
	}
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("the step did not stop")
	}
	fake.mu.Lock()
	completes := append([]magiapi.RunnerCompleteRequest{}, fake.completes...)
	fake.mu.Unlock()
	if len(completes) != 1 || completes[0].Outcome != gaveBack || completes[0].Step.Claim != "c1" {
		t.Fatalf("results of the step: %+v; want it given back", completes)
	}
	env, wd := vars["environment"], vars["workdir"]
	if b, err := r.readFile(context.Background(), env, wd+"/kept.txt", 1<<20); err != nil || string(b) != "kept\n" {
		t.Fatalf("kept.txt in the task: %q, %v", b, err)
	}

	command, seen2 := fakeWorker(t, "printf 'more\\n' >> kept.txt", 0)
	r.Cfg.Workers = map[string]Worker{"claude-agent": {AgentCommand: AgentCommand{Command: command, Writable: []string{filepath.Dir(seen2)}}}}
	a.Claim, a.Attempt = "c2", 2
	if res, err := r.work(context.Background(), a, magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c2"}); err != nil || res.Outcome != "done" {
		t.Fatalf("the next round: %+v, %v", res, err)
	}
	note := "Your earlier round stopped for an update of the runner after 0 minutes. The work tree has your changes so far; continue from them.\n\n"
	if task, _ := os.ReadFile(seen2 + ".task"); !strings.Contains(string(task), note+resumeNote) {
		t.Errorf("the task of the next round has no continue note:\n%s", task)
	}
	if b, err := r.readFile(context.Background(), env, wd+"/kept.txt", 1<<20); err != nil || string(b) != "kept\nmore\n" {
		t.Errorf("kept.txt after the next round: %q, %v", b, err)
	}
}

// waitForFile waits until the file p is there.
func waitForFile(t *testing.T, p string) {
	t.Helper()
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(p); err == nil {
			return
		}
		if time.Since(start) > time.Minute {
			t.Fatalf("%s is not there", p)
		}
	}
}

// loseEnvironment stops the envd of an environment, as at a stop of the
// service, when the VM ends at the same moment as the runner. Until the
// function that it gives is called, the runner does not know it yet: a
// call connects to the old socket and fails. After the call, the next call
// starts envd again, as the next runner process does.
func loseEnvironment(t *testing.T, r *Runner, env string) func() {
	t.Helper()
	pid, err := os.ReadFile(filepath.Join(r.Boxes.Dir(env), "pid"))
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(pid)))
	syscall.Kill(-n, syscall.SIGKILL)
	for r.Boxes.Alive(env) {
		time.Sleep(10 * time.Millisecond)
	}
	exited := filepath.Join(r.Boxes.Dir(env), "exited")
	if err := os.Remove(exited); err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := os.WriteFile(exited, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// The runner stops while the outside worker works, and the environment of
// the task ends at the same moment: the diff of the copy cannot go there.
// The copy stays, and the next attempt applies it one time.
func TestRunnerStopKeepsTheCopyWhenTheEnvironmentIsGone(t *testing.T) {
	r, vars, seen, fake := workerSetup(t, "printf 'kept\\n' > kept.txt\nprintf 'hello from the worker\\n' > greeting.txt\n"+
		": > \"$(dirname \"$0\")/ready\"\nsleep 600", 0, nil)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	a := magiapi.RunnerAssignment{Run: "run_1", Step: "work", Claim: "c1", Attempt: 1, Vars: vars}
	ended := make(chan struct{})
	go func() {
		r.handle(ctx, a, r.work)
		close(ended)
	}()
	waitForFile(t, filepath.Join(filepath.Dir(seen), "ready"))
	env, wd := vars["environment"], vars["workdir"]
	restore := loseEnvironment(t, r, env)
	stop()
	select {
	case <-ended:
	case <-time.After(30 * time.Second):
		t.Fatal("the step did not stop")
	}
	fake.mu.Lock()
	completes := append([]magiapi.RunnerCompleteRequest{}, fake.completes...)
	fake.mu.Unlock()
	if len(completes) != 1 || completes[0].Outcome != gaveBack {
		t.Fatalf("results of the step: %+v; want it given back", completes)
	}
	base := r.workerCopy("run_1", "work")
	if b, err := os.ReadFile(filepath.Join(base, "view", "tree", "kept.txt")); err != nil || string(b) != "kept\n" {
		t.Fatalf("the copy did not stay after the failed apply: %q, %v", b, err)
	}
	if n := keptNotes(fake); n != 0 {
		t.Errorf("%d status lines of the kept work; the apply failed", n)
	}
	restore()
	if _, err := r.readFile(context.Background(), env, wd+"/kept.txt", 1<<20); err == nil {
		t.Fatal("kept.txt is in the task: the stop applied the diff, so this test does not test a failed apply")
	}

	// The next attempt starts the environment again, applies the diff of
	// the copy one time, and goes on from it.
	command, seen2 := fakeWorker(t, "printf 'more\\n' >> kept.txt", 0)
	r.Cfg.Workers = map[string]Worker{"claude-agent": {AgentCommand: AgentCommand{Command: command, Writable: []string{filepath.Dir(seen2)}}}}
	a.Claim, a.Attempt = "c2", 2
	res, err := r.work(context.Background(), a, magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c2"})
	if err != nil || res.Outcome != "done" {
		t.Fatalf("the next attempt: %+v, %v", res, err)
	}
	if tree, _ := os.ReadFile(seen2 + ".tree"); !strings.Contains(string(tree), "kept.txt") {
		t.Errorf("the tree of the next attempt: %q", tree)
	}
	for path, want := range map[string]string{"kept.txt": "kept\nmore\n", "greeting.txt": "hello from the worker\n"} {
		if b, err := r.readFile(context.Background(), env, wd+"/"+path, 1<<20); err != nil || string(b) != want {
			t.Errorf("%s after the next attempt: %q, %v", path, b, err)
		}
	}
	if n := keptNotes(fake); n != 1 {
		t.Errorf("%d status lines of the kept work after the next attempt; notes %q", n, fake.notes)
	}
	if _, err := os.Stat(base); !os.IsNotExist(err) {
		t.Errorf("the copy stays after the next attempt: %v", err)
	}
}

// At the start of an attempt, git apply refuses the diff of the copy of an
// earlier attempt: the task has a different change of the same lines. The
// copy goes aside for a person, the step gets a status line, and the
// attempt works from the tree of the task.
func TestOutsideWorkerSetsAsideACopyThatDoesNotApply(t *testing.T) {
	r, vars, _, fake := workerSetup(t, "printf 'second\\n' > second.txt", 0, nil)
	ctx := context.Background()
	a := magiapi.RunnerAssignment{Run: "run_1", Step: "work", Claim: "c1", Attempt: 1, Vars: vars}
	base, err := r.makeCopy(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "view", "tree", "greeting.txt"), []byte("from the copy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env, wd := vars["environment"], vars["workdir"]
	if err := r.writeFile(ctx, env, wd+"/greeting.txt", []byte("changed in the task\n")); err != nil {
		t.Fatal(err)
	}
	a.Claim, a.Attempt = "c2", 2
	res, err := r.work(ctx, a, magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c2"})
	if err != nil || res.Outcome != "done" {
		t.Fatalf("the attempt after the copy that does not apply: %+v, %v", res, err)
	}
	aside, _ := filepath.Glob(base + asideMark + "*")
	if len(aside) != 1 {
		t.Fatalf("copies set aside: %q", aside)
	}
	if b, err := os.ReadFile(filepath.Join(aside[0], "view", "tree", "greeting.txt")); err != nil || string(b) != "from the copy\n" {
		t.Errorf("greeting.txt in the copy that was set aside: %q, %v", b, err)
	}
	if !hasNote(fake.notes, "The work of an earlier outside worker could not be applied: apply the diff of the outside worker:") ||
		!hasNote(fake.notes, "patch does not apply") || !hasNote(fake.notes, "workers/"+filepath.Base(aside[0])) {
		t.Errorf("notes = %q", fake.notes)
	}
	for path, want := range map[string]string{"greeting.txt": "changed in the task\n", "second.txt": "second\n"} {
		if b, err := r.readFile(ctx, env, wd+"/"+path, 1<<20); err != nil || string(b) != want {
			t.Errorf("%s in the task: %q, %v", path, b, err)
		}
	}
	if _, err := os.Stat(base); !os.IsNotExist(err) {
		t.Errorf("the copy of the attempt stays after its round: %v", err)
	}
	if n := keptNotes(fake); n != 0 {
		t.Errorf("%d status lines of kept work", n)
	}
}

// A runner process that ends with no word leaves the copy of its outside
// work step. The next process applies the diff of the copy before it gives
// the step back, and removes the copy. The diff is applied one time, also
// when the process ended after the apply and before it removed the copy.
func TestNewProcessKeepsTheWorkOfAKilledOutsideWorker(t *testing.T) {
	r, vars, _, fake := workerSetup(t, "true", 0, nil)
	ctx := context.Background()
	a := magiapi.RunnerAssignment{Run: "run_1", Step: "work", Claim: "c-old", Attempt: 1, Vars: vars}
	st := magiapi.RunnerStep{Run: a.Run, Step: a.Step, Claim: a.Claim}
	// The old process: the worker changed its copy, and then the process
	// was killed.
	base, err := r.makeCopy(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(base, "view", "tree")
	if err := os.WriteFile(filepath.Join(work, "kept.txt"), []byte("kept\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "greeting.txt"), []byte("hello from the worker\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.keepClaim(st)
	saved := filepath.Join(t.TempDir(), "copy")
	if err := os.CopyFS(saved, os.DirFS(base)); err != nil {
		t.Fatal(err)
	}

	// The start of the new process (Run).
	old, _ := filepath.Glob(filepath.Join(r.claimsDir(), "claim-*.json"))
	if len(old) != 1 {
		t.Fatalf("%d claim files of the old process", len(old))
	}
	r.keepOldCopies(ctx, old)
	r.giveBackOld(ctx, old)
	env, wd := vars["environment"], vars["workdir"]
	check := func(when string) {
		t.Helper()
		for path, want := range map[string]string{"kept.txt": "kept\n", "greeting.txt": "hello from the worker\n"} {
			if b, err := r.readFile(ctx, env, wd+"/"+path, 1<<20); err != nil || string(b) != want {
				t.Errorf("%s: %s in the task: %q, %v", when, path, b, err)
			}
		}
		if _, err := os.Stat(base); !os.IsNotExist(err) {
			t.Errorf("%s: the copy stays: %v", when, err)
		}
		if n := keptNotes(fake); n != 1 {
			t.Errorf("%s: %d status lines of the kept work", when, n)
		}
	}
	check("after the start")
	fake.mu.Lock()
	completes := append([]magiapi.RunnerCompleteRequest{}, fake.completes...)
	fake.mu.Unlock()
	if len(completes) != 1 || completes[0].Outcome != gaveBack || completes[0].Step.Claim != "c-old" {
		t.Fatalf("results: %+v; want the old step given back", completes)
	}

	// A process that was killed after the apply and before it removed the
	// copy: the diff is in the tree already.
	if err := os.CopyFS(base, os.DirFS(saved)); err != nil {
		t.Fatal(err)
	}
	if err := r.keepCopy(ctx, st); err != nil {
		t.Fatalf("the kept work again: %v", err)
	}
	check("after a second try")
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
	base := `"server": "https://magi.example.local", "name": "r", "linkchain_url": "https://linkchain.example.local", "credential_file": "/t", "state_dir": "/s"`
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

// loops.work gives more claim loops to the work step only: a work step of
// an outside worker does not wait for a long work step of an eval.
func TestWorkLoops(t *testing.T) {
	p := filepath.Join(t.TempDir(), "runner.json")
	body := `{"server": "https://magi.example.local", "name": "r", "linkchain_url": "https://linkchain.example.local", "credential_file": "/t", "state_dir": "/s", "loops": {"work": 2}}`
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
	r.Cfg.Loops = nil
	if r.loopsOf("work") != 1 {
		t.Errorf("default work loops: %d", r.loopsOf("work"))
	}
}

// loops.check gives the check step more claim loops, and the other steps
// keep one. A step that the runner does not have, or a count below one, is
// an error of the configuration.
func TestCheckLoops(t *testing.T) {
	write := func(loops string) string {
		p := filepath.Join(t.TempDir(), "runner.json")
		body := `{"server": "https://magi.example.local", "name": "r", "linkchain_url": "https://linkchain.example.local", "credential_file": "/t", "state_dir": "/s", "loops": ` + loops + `}`
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	c, err := LoadConfig(write(`{"check": 2}`))
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{Cfg: c}
	if r.loopsOf("check") != 2 || r.loopsOf("work") != 1 || r.loopsOf("merge") != 1 {
		t.Errorf("loops: check %d, work %d, merge %d", r.loopsOf("check"), r.loopsOf("work"), r.loopsOf("merge"))
	}
	c, err = LoadConfig(write(`{"check": 1}`))
	if err != nil || (&Runner{Cfg: c}).loopsOf("check") != 1 {
		t.Errorf("one check loop: %v", err)
	}
	for loops, want := range map[string]string{
		`{"checks": 2}`: `loops names "checks", which is not a step of the runner`,
		`{"check": 0}`:  "loops.check is 0; the least is 1",
		`{"work": -1}`:  "loops.work is -1; the least is 1",
	} {
		if _, err := LoadConfig(write(loops)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("loops %s: error %v, want %q", loops, err, want)
		}
	}
}

// summaryHeading is the start of a finish summary of an outside worker.
const summaryHeading = "**What I changed**\n\n"

// longSummary gives a summary of n bytes that starts with summaryHeading.
func longSummary(n int) string {
	need := n - len(summaryHeading)
	return summaryHeading + strings.Repeat("Notes. ", need/7+1)[:need-1] + "."
}

// The summary of an outside worker keeps its end in 4000 bytes. The cut
// is at the start of a line, or of a word when the end is one line: the
// commit body never starts in a word, in a Markdown mark, or in a UTF-8
// character.
func TestSummaryTail(t *testing.T) {
	at := longSummary(4000)
	if got := summaryTail(at, 4000); got != at {
		t.Fatalf("a summary of 4000 bytes changed: %q", got[:40])
	}
	past := longSummary(4007)
	if got := summaryTail(past, 4000); got != past[len(summaryHeading):] || len(got) != 4007-len(summaryHeading) {
		t.Fatalf("the cut in the heading gives %d bytes: %q", len(got), got[:min(40, len(got))])
	}
	// A cut just after a newline keeps the whole line after it.
	line := "First line.\n" + strings.Repeat("a", 4000)
	if got := summaryTail(line, 4000); got != strings.Repeat("a", 4000) {
		t.Fatalf("a cut at the start of a line gives %d bytes: %q", len(got), got[:min(40, len(got))])
	}
	words := "**What I changed** " + strings.Repeat("word ", 800) + "end"
	got := summaryTail(words, 4000)
	if len(got) > 4000 || !strings.HasPrefix(got, "word ") || words[len(words)-len(got)-1] != ' ' {
		t.Fatalf("one long line gives %d bytes: %q", len(got), got[:min(40, len(got))])
	}
	runes := strings.Repeat("é", 2000) + "x"
	if got := summaryTail(runes, 4000); got != strings.Repeat("é", 1999)+"x" {
		t.Fatalf("a cut in a UTF-8 character gives %d bytes", len(got))
	}
}

// The merged commit has the summary of the worker as its body, with no cut
// heading, and the Co-authored-by lines of the instructions as trailers.
// A revise round with a new summary keeps the trailers.
func TestOutsideWorkerSummaryAndTrailersInTheMerge(t *testing.T) {
	const rob = "Co-authored-by: Rob Weaver <3752123+roboweaver@users.noreply.github.com>"
	const ann = "Co-authored-by: Ann Example <ann@example.local>"
	summary := longSummary(4007)
	result, _ := json.Marshal(map[string]any{"type": "result", "is_error": false, "num_turns": 3, "result": summary})
	worker := func(text string) string {
		return "printf '" + text + "\\n' > notes.txt\ncat <<'MAGI_EOF'\n" + string(result) + "\nMAGI_EOF\nexit 0"
	}
	r, vars, _, _ := workerSetup(t, worker("one"), 0, map[string]string{"base": "",
		"instructions": "Carry the work forward. It is co-authored by someone.\n" + rob + "\nco-authored-by: Ann Example <ann@example.local>"})
	ctx := context.Background()
	step := func(name string, h handler) Result {
		t.Helper()
		res, err := h(ctx, magiapi.RunnerAssignment{Run: "run_1", Step: name, Claim: "c", Owner: "user:x@example.local", Vars: vars},
			magiapi.RunnerStep{Run: "run_1", Step: name, Claim: "c"})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for k, v := range res.Outputs {
			vars[k] = v
		}
		return res
	}
	message := func(rev string) string {
		t.Helper()
		res, err := r.exec(ctx, vars["environment"], vars["workdir"], "git log -1 --format=%B "+rev, 60000)
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("git log %s: %+v, %v", rev, res, err)
		}
		return strings.TrimRight(string(res.Stdout), "\n")
	}
	if res := step("work", r.work); res.Outcome != "done" || vars["apprentice.summary"] != summary[len(summaryHeading):] {
		t.Fatalf("work = %+v", res)
	}
	if res := step("check", r.check); res.Outcome != "pass" {
		t.Fatalf("check = %+v", res)
	}
	if got, want := message("HEAD"), "Say hello\n\n"+summary[len(summaryHeading):]+"\n\n"+rob+"\n"+ann; got != want {
		t.Fatalf("message of the first round:\n%q\nwant\n%q", got[:min(80, len(got))], want[:80])
	}

	// The revise round: a new summary, and the trailers stay.
	summary = summaryHeading + "I wrote two."
	result, _ = json.Marshal(map[string]any{"type": "result", "is_error": false, "num_turns": 3, "result": summary})
	command, seen := fakeWorker(t, worker("two"), 0)
	r.Cfg.Workers = map[string]Worker{"claude-agent": {AgentCommand: AgentCommand{Command: command, Writable: []string{filepath.Dir(seen)}}}}
	vars["review.comment"] = "Write two."
	if res := step("work", r.work); res.Outcome != "done" || vars["apprentice.summary"] != summary {
		t.Fatalf("revise work = %+v", res)
	}
	if res := step("check", r.check); res.Outcome != "pass" {
		t.Fatalf("revise check = %+v", res)
	}
	if res := step("merge", r.merge); res.Outcome != "done" {
		t.Fatalf("merge = %+v", res)
	}
	commit := vars["merge.commit"]
	if got, want := message(commit), "Say hello\n\n"+summary+"\n\n"+rob+"\n"+ann; got != want {
		t.Fatalf("message of the merge:\n%q\nwant\n%q", got, want)
	}
	// Git reads both lines as trailers, in the order of the instructions.
	res, err := r.exec(ctx, vars["environment"], vars["workdir"], "git log -1 --format='%(trailers:key=Co-authored-by,valueonly)' "+commit, 60000)
	if err != nil || strings.TrimSpace(string(res.Stdout)) != "Rob Weaver <3752123+roboweaver@users.noreply.github.com>\nAnn Example <ann@example.local>" {
		t.Fatalf("trailers of the merge: %q, %v", res.Stdout, err)
	}
}
