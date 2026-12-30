package runner

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// An outside worker is a coding agent of the runner host (Claude Code,
// Codex) that does the work rounds of a code change in place of the
// apprentice and a model of the catalog. It runs as the checker runs
// (checkerview.go): in a view of the host with an empty home directory, on
// a copy of the tree of the task, never in the sandbox of the task. Its
// sign-in stays on the host. The runner takes the diff of the copy and
// applies it in the work directory of the task, also when the runner
// stops before the worker ends (keepCopy). The check step, the
// checker, and the review of a person then go on as after a round of the
// apprentice. A failed check gives the next round, as for the apprentice.
// The worker has no network: with module_fetch, the runner downloads the
// Go modules that it names and gives it another round (modfetch.go).
//
// Decision record 0023 tells why.

//go:embed worker-prompt.md
var workerPrompt string

// Worker is an outside worker of the runner configuration.
type Worker struct {
	AgentCommand
	// PublicOnly: the agent may only see public code (its company keeps
	// what it reads). It works only on a repository with "public": true.
	PublicOnly bool `json:"public_only"`
	// ModuleFetch lets the runner download the Go modules that the summary
	// of a round names, after the round (modfetch.go). Absent: no download.
	ModuleFetch *ModuleFetch `json:"module_fetch"`
}

// workerTimeout is the time of one round when the configuration gives none.
const workerTimeout = 90 * time.Minute

// timeout is the time limit of one round of the worker.
func (w Worker) timeout() time.Duration {
	if w.TimeoutMinutes > 0 {
		return time.Duration(w.TimeoutMinutes) * time.Minute
	}
	return workerTimeout
}

// workerMaxPatch is the largest diff that a round can give.
const workerMaxPatch = 16 << 20

// modelName is the catalog name in the model var of a run: a name, or a
// JSON object with the field "name".
func modelName(v string) string {
	v = strings.TrimSpace(v)
	if !strings.HasPrefix(v, "{") {
		return v
	}
	var m struct {
		Name string `json:"name"`
	}
	if json.Unmarshal([]byte(v), &m) != nil {
		return ""
	}
	return m.Name
}

// outsideWorker gives the outside worker of a work round, or "" for the
// apprentice. A run that names a model gets the worker of that name, or
// the apprentice when no worker has the name (an eval run names its model).
// A run with no model gets the first worker of apprentice.workers that may
// see the repository. A question is always for the apprentice.
func (r *Runner) outsideWorker(a magiapi.RunnerAssignment) (string, Worker, error) {
	if question(a) {
		return "", Worker{}, nil
	}
	public := r.Cfg.Repos[a.Vars["repo"]].Public
	if name := modelName(a.Vars["model"]); name != "" {
		w, ok := r.Cfg.Workers[name]
		if !ok {
			return "", Worker{}, nil
		}
		if w.PublicOnly && !public {
			return "", Worker{}, fmt.Errorf("the worker %s may only see public code, and the repository %q is not public", name, a.Vars["repo"])
		}
		return name, w, nil
	}
	for _, name := range r.Cfg.Apprentice.Workers {
		if w, ok := r.Cfg.Workers[name]; ok && (!w.PublicOnly || public) {
			return name, w, nil
		}
	}
	return "", Worker{}, nil
}

// workerResult is what the agent reports at the end: its last message, and
// the numbers that Claude Code gives in its result event.
type workerResult struct {
	Summary string
	Turns   int
	Cost    float64
	IsError bool
}

// parseWorkerResult reads the output of the agent: the event stream of
// Claude Code (stream-json, one JSON object on each line; the last event of
// type "result" has "result", "num_turns", "total_cost_usd", "is_error"),
// one such JSON object, or the plain text of the last message (Codex
// writes it to {out}). A stream with no result event (the agent was
// stopped) gives no summary: its events are not a message.
func parseWorkerResult(body []byte) workerResult {
	type event struct {
		Type    string  `json:"type"`
		Result  *string `json:"result"`
		Turns   int     `json:"num_turns"`
		Cost    float64 `json:"total_cost_usd"`
		IsError bool    `json:"is_error"`
	}
	parse := func(l []byte) (event, bool) {
		var e event
		l = bytes.TrimSpace(l)
		return e, len(l) > 0 && l[0] == '{' && json.Unmarshal(l, &e) == nil
	}
	if e, ok := parse(body); ok && e.Result != nil {
		return workerResult{Summary: strings.TrimSpace(*e.Result), Turns: e.Turns, Cost: e.Cost, IsError: e.IsError}
	}
	lines := bytes.Split(bytes.TrimSpace(body), []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		if e, ok := parse(lines[i]); ok && e.Type == "result" && e.Result != nil {
			return workerResult{Summary: strings.TrimSpace(*e.Result), Turns: e.Turns, Cost: e.Cost, IsError: e.IsError}
		}
	}
	// The plain text of a message can have a JSON line in it, but it
	// seldom ends with an event.
	if e, ok := parse(lines[len(lines)-1]); ok && e.Type != "" {
		return workerResult{}
	}
	return workerResult{Summary: strings.TrimSpace(string(body))}
}

// Bounds of the memory of a workerStream. An event line longer than
// streamMaxLine is not read (a tool call with a large file in it); the
// rest of the stream is.
const (
	streamMaxLine = 4 << 20
	streamTail    = 64 << 10
)

// workerStream reads the standard output of an outside worker while it
// runs, one event on each line: Claude Code with "--output-format
// stream-json --verbose", Codex with "exec --json". It counts the tool
// calls and the turns, and it keeps only the last result event and the
// end of the output, not all events: an agent can work for hours.
// watchCopy reads the counts during the run; a nil stream has no counts.
type workerStream struct {
	mu      sync.Mutex
	line    []byte
	skip    bool // the current line is longer than streamMaxLine
	events  int
	tools   int
	turns   int
	last    string // the name of the last tool
	message string // the id of the last assistant message of Claude Code
	open    map[string]bool
	result  []byte
	tail    []byte
}

func (s *workerStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tail = append(s.tail, p...)
	if len(s.tail) > streamTail {
		s.tail = append(s.tail[:0], s.tail[len(s.tail)-streamTail:]...)
	}
	for rest := p; len(rest) > 0; {
		i := bytes.IndexByte(rest, '\n')
		part := rest
		if i >= 0 {
			part, rest = rest[:i], rest[i+1:]
		} else {
			rest = nil
		}
		if !s.skip {
			if len(s.line)+len(part) > streamMaxLine {
				s.line, s.skip = s.line[:0], true
			} else {
				s.line = append(s.line, part...)
			}
		}
		if i >= 0 {
			if !s.skip {
				s.event(s.line)
			}
			s.line, s.skip = s.line[:0], false
		}
	}
	return len(p), nil
}

// end reads the last line when it has no newline.
func (s *workerStream) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.skip && len(s.line) > 0 {
		s.event(s.line)
	}
	s.line, s.skip = nil, false
}

// event reads one line of the stream. A line that is not a JSON event
// counts nothing.
func (s *workerStream) event(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 || line[0] != '{' {
		return
	}
	var e struct {
		Type    string `json:"type"`
		Message struct {
			ID      string `json:"id"`
			Content []struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"content"`
		} `json:"message"`
		Item struct {
			ID   string `json:"id"`
			Type string `json:"type"`
			Tool string `json:"tool"`
		} `json:"item"`
	}
	if json.Unmarshal(line, &e) != nil || e.Type == "" {
		return
	}
	s.events++
	switch e.Type {
	case "result":
		// Claude Code: the result of the agent.
		s.result = append(s.result[:0], line...)
	case "assistant":
		// Claude Code gives the blocks of one message in events with the
		// same id: the id counts the turns.
		if e.Message.ID == "" || e.Message.ID != s.message {
			s.turns++
			s.message = e.Message.ID
		}
		for _, c := range e.Message.Content {
			if c.Type == "tool_use" {
				s.tools++
				s.last = c.Name
			}
		}
	case "turn.started":
		// Codex.
		s.turns++
	case "item.started", "item.completed":
		// Codex: an item that started counts once, at its start. Some items
		// (a file change) only complete.
		switch e.Item.Type {
		case "command_execution", "file_change", "mcp_tool_call", "web_search":
		default:
			return
		}
		if s.open == nil {
			s.open = map[string]bool{}
		}
		if e.Type == "item.completed" && s.open[e.Item.ID] {
			delete(s.open, e.Item.ID)
			return
		}
		if e.Type == "item.started" && e.Item.ID != "" {
			s.open[e.Item.ID] = true
		}
		s.tools++
		s.last = firstNonEmpty(e.Item.Tool, e.Item.Type)
	}
}

// counts gives the tool calls, the name of the last tool, and the turns.
func (s *workerStream) counts() (tools int, last string, turns int) {
	if s == nil {
		return 0, "", 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tools, s.last, s.turns
}

// isStream tells if the output had JSON events.
func (s *workerStream) isStream() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.events > 0
}

// output gives what parseWorkerResult needs of the output: the last result
// event, or else the end of the output.
func (s *workerStream) output() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.result != nil {
		return append([]byte(nil), s.result...)
	}
	return append([]byte(nil), s.tail...)
}

// text gives the end of the output, for an error message.
func (s *workerStream) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.tail)
}

// workerTask is the text that the agent gets on standard input: the rules,
// the task, the review comment and the failed check of the round before,
// and the lessons of earlier reviews.
func workerTask(a magiapi.RunnerAssignment, checkCommand string) string {
	var b strings.Builder
	b.WriteString(workerPrompt)
	if checkCommand != "" {
		b.WriteString("\nThe check of the repository is `" + checkCommand + "`. The runner runs it after your round. " +
			"Some of its tools can be missing here: run the tests of the parts that you change.\n")
	}
	if again(a) {
		b.WriteString("\n" + resumeNote)
	}
	b.WriteString("\nTASK:\n\n" + taskText(a.Vars) + "\n")
	if c := a.Vars["conflict.brief"]; c != "" {
		b.WriteString("\n" + c)
	}
	if c := roundComment(a.Vars); c != "" {
		b.WriteString("\nTHE REVIEW COMMENT OF THE EARLIER ROUND (do each item):\n" + c + "\n")
	}
	if o := strings.TrimSpace(a.Vars["check_output"]); o != "" {
		b.WriteString("\nTHE CHECK FAILED AFTER THE EARLIER ROUND. The tree has the work of that round. Make the check pass. Its output:\n" +
			tail(o, 20000) + "\n")
	}
	if m := a.Vars[modulesVar]; m != "" {
		b.WriteString("\nThe runner downloaded these modules: " + m + ". They are in the module cache now. Go on with the change.\n")
	}
	if l := strings.TrimSpace(a.Vars["lessons"]); l != "" {
		b.WriteString("\nLESSONS OF EARLIER CODE REVIEWS OF THIS REPOSITORY (a change that breaks one has a defect):\n" + l + "\n")
	}
	return b.String()
}

// git runs git on the copy with the git directory outside the view of the
// agent: the agent cannot write a git configuration that runs a command on
// the host.
func gitCopy(ctx context.Context, gitDir, tree string, args ...string) ([]byte, error) {
	return gitCopyEnv(ctx, nil, gitDir, tree, args...)
}

// gitCopyEnv is gitCopy with more environment variables (env), for
// example an index file of its own.
func gitCopyEnv(ctx context.Context, env []string, gitDir, tree string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir=" + gitDir, "--work-tree=" + tree,
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "commit.gpgsign=false",
		"-c", "user.name=Magi", "-c", "user.email=magi@example.local"}, args...)...)
	cmd.Env = append(append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"), env...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %s: %v: %s", args[0], err, tail(errb.String(), 300))
	}
	return out.Bytes(), nil
}

// treeArchive gives a gzip tar of the files of the work directory (with no
// .git directory), as it is: prepare and earlier rounds can leave files
// that are not in a commit. Files that git ignores stay out: after a check
// the build outputs (Rust target directories, caches) are gigabytes, and
// the archive of them did not end in time.
func (r *Runner) treeArchive(ctx context.Context, a magiapi.RunnerAssignment, name string) ([]byte, error) {
	env, w := a.Vars["environment"], r.Boxes.Work(a.Vars["environment"])
	// A file that a round removed is still in the index: tar skips it.
	res, err := r.exec(ctx, env, a.Vars["workdir"], "git ls-files -z --cached --others --exclude-standard | "+
		"tar -czf "+shellQuote(w+"/"+name)+" --null --ignore-failed-read --no-recursion -T -", 120000)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("archive of the tree: %s", tail(string(res.Stdout)+string(res.Stderr), 300))
	}
	return r.readFile(ctx, env, w+"/"+name, 64<<20)
}

// placeholders gives the new empty files at the top of the copy. The
// sandbox of an agent puts empty files there to block writes to them (for
// example .env, package.json, .npmrc), and the list changes with each
// agent version. A real change almost never adds an empty top-level file.
func placeholders(ctx context.Context, gitDir, tree string) ([]string, error) {
	base, err := gitCopy(ctx, gitDir, tree, "ls-tree", "--name-only", "HEAD")
	if err != nil {
		return nil, err
	}
	known := map[string]bool{}
	for _, n := range strings.Split(string(base), "\n") {
		known[n] = true
	}
	entries, err := os.ReadDir(tree)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if known[e.Name()] || !e.Type().IsRegular() {
			continue
		}
		if info, err := e.Info(); err == nil && info.Size() == 0 {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

// dropPlaceholders removes the placeholders of the copy.
func dropPlaceholders(ctx context.Context, gitDir, tree string) error {
	names, err := placeholders(ctx, gitDir, tree)
	if err != nil {
		return err
	}
	for _, n := range names {
		if err := os.Remove(filepath.Join(tree, n)); err != nil {
			return err
		}
	}
	return nil
}

// workerCopy is the directory of the copy of an outside work step: "view"
// (the tree and the result file, which the agent sees), "git" (the git
// directory of the copy, outside the view), and "step.json" (copyStep). It
// has a fixed name for the run and the step, so that a runner process that
// ends with no word leaves it where the next process finds it (keepCopy).
func (r *Runner) workerCopy(run, step string) string {
	return filepath.Join(r.Cfg.StateDir, "workers", url.PathEscape(run+"."+step))
}

// copyStep tells where the diff of a copy goes. The runner writes it when
// the copy is complete: a copy with no such file has no work in it.
type copyStep struct {
	Environment string `json:"environment"`
	Workdir     string `json:"workdir"`
}

// makeCopy makes the copy of the tree of the task for an outside work
// step. A copy that was there is replaced.
func (r *Runner) makeCopy(ctx context.Context, a magiapi.RunnerAssignment) (base string, err error) {
	tree, err := r.treeArchive(ctx, a, "worker-tree.tgz")
	if err != nil {
		return "", err
	}
	base = r.workerCopy(a.Run, a.Step)
	if err := os.RemoveAll(base); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			os.RemoveAll(base)
		}
	}()
	work, gitDir := filepath.Join(base, "view", "tree"), filepath.Join(base, "git")
	for _, d := range []string{work, gitDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", err
		}
	}
	untar := exec.CommandContext(ctx, "tar", "-xzf", "-", "--no-same-owner", "-C", work)
	untar.Stdin = bytes.NewReader(tree)
	if b, err := untar.CombinedOutput(); err != nil {
		return "", fmt.Errorf("unpack the tree: %v: %s", err, tail(string(b), 300))
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "--allow-empty", "-m", "base"}} {
		if _, err := gitCopy(ctx, gitDir, work, args...); err != nil {
			return "", err
		}
	}
	b, _ := json.Marshal(copyStep{Environment: a.Vars["environment"], Workdir: a.Vars["workdir"]})
	if err := os.WriteFile(filepath.Join(base, "step.json"), b, 0o600); err != nil {
		return "", err
	}
	return base, nil
}

// copyDiff gives the diff of the copy against its base, with no
// placeholders of the sandbox of the agent.
func copyDiff(ctx context.Context, gitDir, work string) ([]byte, error) {
	if err := dropPlaceholders(ctx, gitDir, work); err != nil {
		return nil, err
	}
	if _, err := gitCopy(ctx, gitDir, work, "add", "-A"); err != nil {
		return nil, err
	}
	patch, err := gitCopy(ctx, gitDir, work, "diff", "--cached", "--binary", "HEAD")
	if err != nil {
		return nil, err
	}
	if len(patch) > workerMaxPatch {
		return nil, fmt.Errorf("the diff of the outside worker has %d bytes; the limit is %d", len(patch), workerMaxPatch)
	}
	return patch, nil
}

// workerLookEvery is the time between two looks at the copy of an outside
// worker (watchCopy). Tests make it shorter.
var workerLookEvery = 2 * time.Minute

// lookListed runs in lookCopy between the list of the placeholders and the
// add. A test uses it to make a placeholder at that time.
var lookListed = func() {}

// lookCopy gives the tree of the copy now, as copyDiff sees it: with no
// placeholders. It uses the index file index, not the index of the copy,
// and it changes no file of the copy. So the agent can work during the
// look, and copyDiff gives the same diff after it. The index file stays
// from look to look: git then hashes only the files that changed.
func lookCopy(ctx context.Context, gitDir, work, index string) (string, error) {
	env := []string{"GIT_INDEX_FILE=" + index}
	names, err := placeholders(ctx, gitDir, work)
	if err != nil {
		return "", err
	}
	lookListed()
	// The add must not read a placeholder: the sandbox can make it
	// unreadable, and then the add fails. GIT_LITERAL_PATHSPECS would stop
	// the exclude magic, so each name has its own literal magic.
	add := []string{"add", "-A", "--"}
	for _, n := range names {
		add = append(add, ":(exclude,literal)"+n)
	}
	if _, err := gitCopyEnv(ctx, env, gitDir, work, add...); err != nil {
		return "", err
	}
	// The sandbox makes a placeholder while a command of the agent runs. A
	// placeholder that came after the list is in the add, also when it went
	// away after the add, and a status line must not count it. So a new
	// empty file at the top of the index is a placeholder too: the diff of
	// copyDiff has none.
	added, err := gitCopyEnv(ctx, env, gitDir, work, "diff-index", "-z", "--cached", "--diff-filter=A", "HEAD")
	if err != nil {
		return "", err
	}
	empty := ""
	// With -z each entry is ":<modes> <old> <new> A", NUL, the name, NUL.
	f := strings.Split(string(added), "\x00")
	for i := 0; i+1 < len(f); i += 2 {
		meta, name := strings.Fields(f[i]), f[i+1]
		if len(meta) != 5 || strings.Contains(name, "/") {
			continue
		}
		if empty == "" {
			b, err := gitCopy(ctx, gitDir, work, "hash-object", "-t", "blob", "/dev/null")
			if err != nil {
				return "", err
			}
			empty = strings.TrimSpace(string(b))
		}
		if meta[3] == empty {
			names = append(names, name)
		}
	}
	// An earlier look can have added a file that is a placeholder now.
	if len(names) > 0 {
		rm := append([]string{"rm", "-q", "--cached", "--ignore-unmatch", "--"}, names...)
		if _, err := gitCopyEnv(ctx, append(env, "GIT_LITERAL_PATHSPECS=1"), gitDir, work, rm...); err != nil {
			return "", err
		}
	}
	tree, err := gitCopyEnv(ctx, env, gitDir, work, "write-tree")
	return strings.TrimSpace(string(tree)), err
}

// watchCopy looks at the copy of an outside worker each workerLookEvery
// until ctx ends. The agent writes no status line, and the stall check
// (record 0012) stops a step with no status line for 30 minutes. When the
// copy changed since the last line, or the count of tool calls of the
// event stream rose, the step gets a status line with the numstat of the
// copy against its base and the counts of the stream: "step 2 (outside
// worker claude-agent): 3 files changed, +120 -15; 57 tool calls, last
// Bash". A worker that runs the tests for a long time changes no file, but
// it calls tools. The number counts the lines. With no change and no new
// tool call there is no line: a worker that hangs still meets the stall
// limit. Only real progress makes a line, and the counts make it
// different from the line before, so the repeat rule of the stall check
// does not stop a worker that works. s is nil for a worker with no event
// stream: then only a change of the copy makes a line.
func (r *Runner) watchCopy(ctx context.Context, st magiapi.RunnerStep, name, gitDir, work string, s *workerStream) {
	index := filepath.Join(gitDir, "look-index")
	// The index of the base has the times of the files: the first look
	// does not hash the files that did not change.
	if b, err := os.ReadFile(filepath.Join(gitDir, "index")); err == nil {
		os.WriteFile(index, b, 0o600)
	}
	b, err := gitCopy(ctx, gitDir, work, "rev-parse", "HEAD^{tree}")
	if err != nil {
		r.Log.Warn("the runner cannot look at the copy of the outside worker", "run", st.Run, "step", st.Step, "err", err)
		return
	}
	seen := strings.TrimSpace(string(b))
	t := time.NewTicker(workerLookEvery)
	defer t.Stop()
	failed := false
	// The numstat and the tool calls of the last line.
	files, added, removed, shown := 0, 0, 0, 0
	for n := 1; ; {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		tools, last, _ := s.counts()
		tree, err := lookCopy(ctx, gitDir, work, index)
		var stat []byte
		if err == nil && tree != seen {
			stat, err = gitCopy(ctx, gitDir, work, "diff", "--numstat", "HEAD", tree)
		}
		if err != nil {
			if ctx.Err() == nil {
				// The agent can change a file during the look: the next look
				// tries again. A look that always fails gives no line for a
				// change of the copy, and with no tool calls the stall check
				// stops the worker: the first failure is a warning, so that
				// the log shows its cause.
				level := slog.LevelDebug
				if !failed {
					level, failed = slog.LevelWarn, true
				}
				r.Log.Log(ctx, level, "look at the copy of the outside worker", "run", st.Run, "step", st.Step, "err", err)
			}
			if ctx.Err() != nil || tools <= shown {
				continue
			}
			// The tool calls are progress also when the look failed: the
			// line has the numstat of the last line.
			tree = seen
		}
		if tree == seen && tools <= shown {
			continue
		}
		if tree != seen {
			files, added, removed = 0, 0, 0
			for _, l := range strings.Split(string(stat), "\n") {
				f := strings.SplitN(l, "\t", 3)
				if len(f) < 3 {
					continue
				}
				// A binary file has "-" for the counts.
				a, _ := strconv.Atoi(f[0])
				d, _ := strconv.Atoi(f[1])
				files, added, removed = files+1, added+a, removed+d
			}
		}
		line := fmt.Sprintf("step %d (outside worker %s): %d files changed, +%d -%d", n, name, files, added, removed)
		if tools > 0 {
			line += fmt.Sprintf("; %d tool calls", tools)
			if last != "" {
				line += ", last " + last
			}
		}
		r.note(ctx, st, line)
		seen, shown = tree, tools
		n++
	}
}

// applyDiff applies the diff of a copy in the work directory of the task,
// and tells if it did. With once, a diff that the work directory has
// already (its reverse applies) is not applied again: a process can end
// after the apply and before it removed the copy.
func (r *Runner) applyDiff(ctx context.Context, env, workdir string, patch []byte, once bool) (bool, error) {
	pf := r.Boxes.Work(env) + "/worker.patch"
	if err := r.writeFile(ctx, env, pf, patch); err != nil {
		return false, err
	}
	if once {
		rev, err := r.exec(ctx, env, workdir, "git apply --binary --reverse --check "+shellQuote(pf)+" 2>/dev/null", 120000)
		if err != nil {
			return false, err
		}
		if rev.ExitCode == 0 {
			return false, nil
		}
	}
	ap, err := r.exec(ctx, env, workdir, "git apply --binary --whitespace=nowarn "+shellQuote(pf), 120000)
	if err != nil {
		return false, err
	}
	if ap.ExitCode != 0 {
		return false, &copyUnusable{fmt.Errorf("apply the diff of the outside worker: %s", tail(string(ap.Stdout)+string(ap.Stderr), 500))}
	}
	return true, nil
}

// copyUnusable marks an error of a copy that a second try does not fix:
// git apply refuses the diff in a live environment, or the copy itself is
// broken. An environment that does not answer is not such an error: at a
// stop it can go before the runner, and it answers again later.
type copyUnusable struct{ err error }

func (e *copyUnusable) Error() string { return e.err.Error() }
func (e *copyUnusable) Unwrap() error { return e.err }

// keepCopy applies the diff of a copy of an outside work step that did
// not end (the runner stopped, or a process before this one ended with no
// word) in the work directory of the task, and removes the copy. The step
// runs again from the tree of the task: with this, it goes on from the
// work of the copy. The copy goes only when the work directory has its
// diff now, or when it has no diff. After each other result it stays: the
// next attempt of the step (outsideWork) or the next process
// (keepOldCopies) tries again, and a diff that the work directory has
// already is not applied again.
func (r *Runner) keepCopy(ctx context.Context, st magiapi.RunnerStep) error {
	base := r.workerCopy(st.Run, st.Step)
	b, err := os.ReadFile(filepath.Join(base, "step.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return os.RemoveAll(base)
	}
	if err != nil {
		return err
	}
	var c copyStep
	if err := json.Unmarshal(b, &c); err != nil {
		return &copyUnusable{fmt.Errorf("the step file of the copy: %w", err)}
	}
	patch, err := copyDiff(ctx, filepath.Join(base, "git"), filepath.Join(base, "view", "tree"))
	if err != nil {
		return &copyUnusable{err}
	}
	if len(patch) > 0 {
		applied, err := r.applyDiff(ctx, c.Environment, c.Workdir, patch, true)
		if err != nil {
			return err
		}
		if applied {
			r.note(ctx, st, fmt.Sprintf("The runner stopped; the work of the outside worker until then is kept (%d files changed).", len(numstatFiles(patch))))
		}
	}
	return os.RemoveAll(base)
}

// A copy that cannot be applied stays for a person for asideFor, with
// asideMark and the time in its name, out of the way of the step.
const (
	asideFor  = 7 * 24 * time.Hour
	asideMark = ".failed-"
	asideTime = "20060102T150405Z"
)

// setAside moves the copy in base out of the way and gives its new name.
func setAside(base string, now time.Time) (string, error) {
	aside := base + asideMark + now.UTC().Format(asideTime)
	return aside, os.Rename(base, aside)
}

// setCopyAside sets aside the copy of a step whose diff cannot be applied
// (why), and tells it on the step. Without it the copy blocks the step for
// all time: each attempt would fail on it again.
func (r *Runner) setCopyAside(ctx context.Context, st magiapi.RunnerStep, why error) error {
	aside, err := setAside(r.workerCopy(st.Run, st.Step), time.Now())
	if err != nil {
		return err
	}
	r.Log.Warn("set aside the copy of an outside worker that cannot be applied", "run", st.Run, "step", st.Step, "copy", aside, "err", why)
	r.note(ctx, st, fmt.Sprintf("The work of an earlier outside worker could not be applied: %s. The runner keeps its copy for %d days in workers/%s of its state directory. The worker starts from the tree of the task.",
		strings.TrimSpace(tail(why.Error(), 500)), int(asideFor.Hours()/24), filepath.Base(aside)))
	return nil
}

// asideRunCopies sets aside the copies of the steps of a run whose
// environment is gone: their diffs have no place now.
func (r *Runner) asideRunCopies(run string) {
	dir := filepath.Join(r.Cfg.StateDir, "workers")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), url.PathEscape(run+".")) || strings.Contains(e.Name(), asideMark) {
			continue
		}
		if aside, err := setAside(filepath.Join(dir, e.Name()), time.Now()); err != nil {
			r.Log.Warn("set aside the copy of an outside worker", "run", run, "err", err)
		} else {
			r.Log.Warn("set aside the copy of an outside worker of an ended run", "run", run, "copy", aside)
		}
	}
}

// dropAsideCopies removes the copies that were set aside before now
// minus asideFor.
func (r *Runner) dropAsideCopies(now time.Time) {
	dir := filepath.Join(r.Cfg.StateDir, "workers")
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		i := strings.LastIndex(e.Name(), asideMark)
		if i < 0 {
			continue
		}
		at, err := time.Parse(asideTime, e.Name()[i+len(asideMark):])
		if err != nil || now.Sub(at) < asideFor {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			r.Log.Warn("remove a copy that was set aside", "copy", e.Name(), "err", err)
		}
	}
}

// modulesVar has the modules that the runner downloaded after the round
// before, for the prompt of the next round of the same step.
const modulesVar = "worker.modules"

// outsideWork does the work rounds of an outside worker (workerRound).
// After a round, a worker with module_fetch gets the Go modules that its
// summary names (fetchModules). When one or more downloaded, the worker
// gets another round in this step, and the next prompt names the modules.
// That round counts as a failed check does (check.attempts): a worker that
// names new modules again and again does not work for all time. When no
// module downloaded, the check step tells the failure.
func (r *Runner) outsideWork(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep, name string, w Worker) (Result, error) {
	return r.workerRounds(ctx, a, st, name, w, r.workerRound)
}

// workerRounds is outsideWork with the function of one round: a test
// gives a round that needs no environment.
func (r *Runner) workerRounds(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep, name string, w Worker,
	round func(context.Context, magiapi.RunnerAssignment, magiapi.RunnerStep, string, Worker) (Result, string, error)) (Result, error) {
	// counted is check.attempts after the rounds for modules: each later
	// round of the step gives it to the check step.
	counted := ""
	for {
		res, summary, err := round(ctx, a, st, name, w)
		if err != nil {
			return res, err
		}
		if res.Outputs == nil {
			res.Outputs = map[string]string{}
		}
		if counted != "" {
			res.Outputs["check.attempts"] = counted
		}
		if w.ModuleFetch == nil {
			return res, nil
		}
		got := r.fetchModules(ctx, st, w, summary)
		if len(got) == 0 {
			return res, nil
		}
		attempts, _ := strconv.Atoi(a.Vars["check.attempts"])
		attempts++
		counted = strconv.Itoa(attempts)
		res.Outputs["check.attempts"] = counted
		if attempts >= maxCheckAttempts {
			r.note(ctx, st, fmt.Sprintf("The task had %d rounds; the limit is %d. The outside worker gets no other round for the modules, and the work goes to the checks.",
				attempts, maxCheckAttempts))
			return res, nil
		}
		r.note(ctx, st, fmt.Sprintf("The outside worker %s gets another round with the downloaded modules (round %d of %d).", name, attempts+1, maxCheckAttempts))
		a.Vars = maps.Clone(a.Vars)
		a.Vars["check.attempts"] = counted
		a.Vars[modulesVar] = strings.Join(got, ", ")
	}
}

// workerRound does one work round with an outside worker. It posts one
// message when the worker starts. While the agent runs, the runner reads
// its event stream (workerStream), and watchCopy gives the step a status
// line each time that the copy changed or the agent called tools (each 2
// minutes at most), so that the stall check does not stop a worker that
// works.
// At the end the step gets a note with the result of the agent. It also
// gives the summary of the agent as it is, for fetchModules.
func (r *Runner) workerRound(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep, name string, w Worker) (Result, string, error) {
	// A copy that an earlier attempt of this step left has work that the
	// tree of the task does not have yet. The copy of this attempt
	// replaces it, so it can go only when its work is kept or cannot be.
	if err := r.keepCopy(ctx, st); err != nil {
		var bad *copyUnusable
		if !errors.As(err, &bad) || ctx.Err() != nil {
			// envd starts the environment again for each call: an error
			// that stays fails this attempt, and the copy waits for the next.
			return Result{}, "", fmt.Errorf("keep the work of an earlier outside worker: %w", err)
		}
		if err := r.setCopyAside(ctx, st, err); err != nil {
			return Result{}, "", err
		}
	}
	r.post(ctx, st, "The outside worker "+name+" started.")
	base, err := r.makeCopy(ctx, a)
	if err != nil {
		return Result{}, "", err
	}
	defer func() {
		if ctx.Err() == nil {
			os.RemoveAll(base)
			return
		}
		// The runner stops, or the step lost its claim: the step is given
		// back and runs again. Its next attempt starts from the tree of the
		// task, so the work of the copy goes there first. When the
		// environment is gone already, the copy stays for the next attempt.
		kctx, done := context.WithTimeout(context.WithoutCancel(ctx), stopWait/2)
		defer done()
		if err := r.keepCopy(kctx, st); err != nil {
			r.Log.Warn("could not keep the work of the outside worker; its copy stays for the next attempt", "run", a.Run, "step", a.Step, "err", err)
		}
	}()
	dir, gitDir := filepath.Join(base, "view"), filepath.Join(base, "git")
	work, out := filepath.Join(dir, "tree"), filepath.Join(dir, "result.txt")
	argv := make([]string, len(w.Command))
	for i, arg := range w.Command {
		argv[i] = strings.NewReplacer("{dir}", work, "{out}", out).Replace(arg)
	}
	timeout := w.timeout()
	argv, env, err := agentCommand(w.AgentCommand, dir, argv)
	if err != nil {
		return Result{}, "", err
	}
	// A stop request of Magi (the stall check) ends the agent, not the
	// step: the work of the agent goes to the checks.
	cmdCtx, endCmd := context.WithTimeout(ctx, timeout)
	defer endCmd()
	stopWhy := make(chan string, 1)
	go func() {
		select {
		case why := <-stopAsked(ctx):
			stopWhy <- why
			endCmd()
		case <-cmdCtx.Done():
		}
	}()
	cmd := exec.CommandContext(cmdCtx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = work, r.agentBrowser(ctx, a, env)
	task := workerTask(a, firstNonEmpty(r.Cfg.Repos[a.Vars["repo"]].CheckCommand, a.Vars["check_command"]))
	cmd.Stdin = strings.NewReader(task)
	stdout := &workerStream{}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = stdout, &stderr
	start := time.Now()
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		r.watchCopy(cmdCtx, st, name, gitDir, work, stdout)
	}()
	runErr := cmd.Run()
	endCmd()
	stdout.end()
	// copyDiff and keepCopy work on the copy after the last look.
	<-watched
	if ctx.Err() != nil {
		return Result{}, "", ctx.Err()
	}
	body, err := os.ReadFile(out)
	if err != nil || len(bytes.TrimSpace(body)) == 0 {
		// Claude Code prints its result event in the stream. A command
		// with no option for a result file prints the result.
		body = stdout.output()
	}
	res := parseWorkerResult(body)
	// A stopped agent writes no result: the stream has the counts.
	tools, _, turns := stdout.counts()
	if res.Turns == 0 {
		res.Turns = turns
	}
	stopped := ""
	select {
	case stopped = <-stopWhy:
	default:
	}
	patch, err := copyDiff(ctx, gitDir, work)
	if err != nil {
		return Result{}, "", err
	}
	why := ""
	switch {
	case stopped != "":
		why = fmt.Sprintf("Magi stopped the outside worker after %d turns, %d tool calls: %s", res.Turns, tools, stopped)
	case runErr != nil:
		why = fmt.Sprintf("the outside worker failed after %s: %v: %s", time.Since(start).Round(time.Second), runErr,
			tail(stderr.String()+stdout.text(), 500))
	case res.IsError:
		why = "the outside worker reported an error: " + tail(res.Summary, 500)
	}
	if why != "" && len(patch) == 0 {
		return Result{}, "", fmt.Errorf("%s", why)
	}
	if len(patch) > 0 {
		if _, err := r.applyDiff(ctx, a.Vars["environment"], a.Vars["workdir"], patch, false); err != nil {
			return Result{}, "", err
		}
	}
	summary := res.Summary
	if why != "" {
		// The agent stopped with a change. The change can be complete, so
		// the checks decide.
		summary = why + ". The work goes to the checks."
	}
	outputs := map[string]string{"apprentice.summary": summaryTail(summary, 4000), "apprentice.steps": strconv.Itoa(res.Turns),
		"apprentice.status": "done", "apprentice.tool_calls": strconv.Itoa(tools), "apprentice.worker": name,
		"apprentice.blocked": "", "apprentice.guard_stop": ""}
	if why != "" {
		// Not a guard stop: a failed check gives the worker a new round,
		// not a round of the backup model.
		outputs["apprentice.status"] = "stopped"
	}
	cost := ""
	if res.Cost > 0 {
		cost = fmt.Sprintf(" (cost $%.3f)", res.Cost)
		outputs["apprentice.cost_usd"] = fmt.Sprintf("%.3f", res.Cost)
	}
	calls := ""
	if stdout.isStream() {
		calls = fmt.Sprintf(", %d tool calls", tools)
	}
	files := len(numstatFiles(patch))
	r.note(ctx, st, fmt.Sprintf("The outside worker %s ended after %s, %d turns%s%s, %d files changed: %s",
		name, time.Since(start).Round(time.Second), res.Turns, calls, cost, files, tail(summary, 600)))
	return Result{Outcome: "done", Outputs: outputs}, res.Summary, nil
}

// summaryTail gives the end of the summary s in at most n bytes: the end
// has the requirements that the worker did not do. The summary is the
// body of the commit, so the cut is at the start of a line: a heading
// such as "**What I changed**" stays whole or goes whole. When the end is
// one long line, the cut is at the start of a word, and never in a UTF-8
// character.
func summaryTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// From the byte before the cut: a cut just after a newline or a
	// space is already at a start.
	at := len(s) - n - 1
	if i := strings.IndexByte(s[at:], '\n'); i >= 0 {
		return strings.TrimLeft(s[at+i:], "\n")
	}
	if i := strings.IndexAny(s[at:], " \t"); i >= 0 {
		return strings.TrimLeft(s[at+i:], " \t")
	}
	t := s[at+1:]
	for len(t) > 0 && !utf8.RuneStart(t[0]) {
		t = t[1:]
	}
	return t
}

// numstatFiles gives the paths of a git diff.
func numstatFiles(patch []byte) []string {
	var files []string
	for _, l := range strings.Split(string(patch), "\n") {
		if p, ok := strings.CutPrefix(l, "diff --git a/"); ok {
			if i := strings.Index(p, " b/"); i >= 0 {
				files = append(files, p[:i])
			}
		}
	}
	return files
}
