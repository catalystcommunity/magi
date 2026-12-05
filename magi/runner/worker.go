package runner

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// An outside worker is a coding agent of the runner host (Claude Code,
// Codex) that does the work rounds of a code change in place of the
// apprentice and a model of the catalog. It runs as the checker runs
// (checkerview.go): in a view of the host with an empty home directory, on
// a copy of the tree of the task, never in the sandbox of the task. Its
// sign-in stays on the host. The runner takes the diff of the copy and
// applies it in the work directory of the task. The check step, the
// checker, and the review of a person then go on as after a round of the
// apprentice. A failed check gives the next round, as for the apprentice.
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
}

// workerTimeout is the time of one round when the configuration gives none.
const workerTimeout = 90 * time.Minute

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
// the numbers that Claude Code gives in its JSON output.
type workerResult struct {
	Summary string
	Turns   int
	Cost    float64
	IsError bool
}

// parseWorkerResult reads the output of the agent: the JSON object of
// Claude Code ("result", "num_turns", "total_cost_usd", "is_error"), or the
// plain text of the last message (Codex writes it to {out}).
func parseWorkerResult(body []byte) workerResult {
	var j struct {
		Result  *string `json:"result"`
		Turns   int     `json:"num_turns"`
		Cost    float64 `json:"total_cost_usd"`
		IsError bool    `json:"is_error"`
	}
	if json.Unmarshal(bytes.TrimSpace(body), &j) == nil && j.Result != nil {
		return workerResult{Summary: strings.TrimSpace(*j.Result), Turns: j.Turns, Cost: j.Cost, IsError: j.IsError}
	}
	return workerResult{Summary: strings.TrimSpace(string(body))}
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
	if c := roundComment(a.Vars); c != "" {
		b.WriteString("\nTHE REVIEW COMMENT OF THE EARLIER ROUND (do each item):\n" + c + "\n")
	}
	if o := strings.TrimSpace(a.Vars["check_output"]); o != "" {
		b.WriteString("\nTHE CHECK FAILED AFTER THE EARLIER ROUND. The tree has the work of that round. Make the check pass. Its output:\n" +
			tail(o, 20000) + "\n")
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
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir=" + gitDir, "--work-tree=" + tree,
		"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "commit.gpgsign=false",
		"-c", "user.name=Magi", "-c", "user.email=magi@example.local"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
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

// dropPlaceholders removes new empty files at the top of the copy. The
// sandbox of an agent puts empty files there to block writes to them (for
// example .env, package.json, .npmrc), and the list changes with each
// agent version. A real change almost never adds an empty top-level file.
func dropPlaceholders(ctx context.Context, gitDir, tree string) error {
	base, err := gitCopy(ctx, gitDir, tree, "ls-tree", "--name-only", "HEAD")
	if err != nil {
		return err
	}
	known := map[string]bool{}
	for _, n := range strings.Split(string(base), "\n") {
		known[n] = true
	}
	entries, err := os.ReadDir(tree)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if known[e.Name()] || !e.Type().IsRegular() {
			continue
		}
		if info, err := e.Info(); err == nil && info.Size() == 0 {
			if err := os.Remove(filepath.Join(tree, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// outsideWork does one work round with an outside worker.
func (r *Runner) outsideWork(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep, name string, w Worker) (Result, error) {
	r.post(ctx, st, "The outside worker "+name+" started.")
	tree, err := r.treeArchive(ctx, a, "worker-tree.tgz")
	if err != nil {
		return Result{}, err
	}
	dir, err := os.MkdirTemp(r.Cfg.StateDir, "worker-")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(dir)
	gitDir, err := os.MkdirTemp(r.Cfg.StateDir, "worker-git-")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(gitDir)
	work, out := filepath.Join(dir, "tree"), filepath.Join(dir, "result.txt")
	if err := os.Mkdir(work, 0o700); err != nil {
		return Result{}, err
	}
	untar := exec.CommandContext(ctx, "tar", "-xzf", "-", "--no-same-owner", "-C", work)
	untar.Stdin = bytes.NewReader(tree)
	if b, err := untar.CombinedOutput(); err != nil {
		return Result{}, fmt.Errorf("unpack the tree: %v: %s", err, tail(string(b), 300))
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"commit", "-q", "--allow-empty", "-m", "base"}} {
		if _, err := gitCopy(ctx, gitDir, work, args...); err != nil {
			return Result{}, err
		}
	}
	argv := make([]string, len(w.Command))
	for i, arg := range w.Command {
		argv[i] = strings.NewReplacer("{dir}", work, "{out}", out).Replace(arg)
	}
	timeout := time.Duration(w.TimeoutMinutes) * time.Minute
	if timeout <= 0 {
		timeout = workerTimeout
	}
	argv, env, err := agentCommand(w.AgentCommand, dir, argv)
	if err != nil {
		return Result{}, err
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
	cmd.Dir, cmd.Env = work, env
	cmd.Stdin = strings.NewReader(workerTask(a, firstNonEmpty(r.Cfg.Repos[a.Vars["repo"]].CheckCommand, a.Vars["check_command"])))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	start := time.Now()
	runErr := cmd.Run()
	endCmd()
	body, err := os.ReadFile(out)
	if err != nil || len(bytes.TrimSpace(body)) == 0 {
		// A command with no option for a result file prints the result.
		body = stdout.Bytes()
	}
	res := parseWorkerResult(body)
	stopped := ""
	select {
	case stopped = <-stopWhy:
	default:
	}
	if err := dropPlaceholders(ctx, gitDir, work); err != nil {
		return Result{}, err
	}
	if _, err := gitCopy(ctx, gitDir, work, "add", "-A"); err != nil {
		return Result{}, err
	}
	patch, err := gitCopy(ctx, gitDir, work, "diff", "--cached", "--binary", "HEAD")
	if err != nil {
		return Result{}, err
	}
	if len(patch) > workerMaxPatch {
		return Result{}, fmt.Errorf("the diff of the outside worker has %d bytes; the limit is %d", len(patch), workerMaxPatch)
	}
	why := ""
	switch {
	case stopped != "":
		why = "Magi stopped the outside worker: " + stopped
	case runErr != nil:
		why = fmt.Sprintf("the outside worker failed after %s: %v: %s", time.Since(start).Round(time.Second), runErr,
			tail(stderr.String()+stdout.String(), 500))
	case res.IsError:
		why = "the outside worker reported an error: " + tail(res.Summary, 500)
	}
	if why != "" && len(patch) == 0 {
		return Result{}, fmt.Errorf("%s", why)
	}
	if len(patch) > 0 {
		pf := r.Boxes.Work(a.Vars["environment"]) + "/worker.patch"
		if err := r.writeFile(ctx, a.Vars["environment"], pf, patch); err != nil {
			return Result{}, err
		}
		ap, err := r.exec(ctx, a.Vars["environment"], a.Vars["workdir"], "git apply --binary --whitespace=nowarn "+shellQuote(pf), 120000)
		if err != nil {
			return Result{}, err
		}
		if ap.ExitCode != 0 {
			return Result{}, fmt.Errorf("apply the diff of the outside worker: %s", tail(string(ap.Stdout)+string(ap.Stderr), 500))
		}
	}
	summary := res.Summary
	if why != "" {
		// The agent stopped with a change. The change can be complete, so
		// the checks decide.
		summary = why + ". The work goes to the checks."
	}
	outputs := map[string]string{"apprentice.summary": tail(summary, 4000), "apprentice.steps": strconv.Itoa(res.Turns),
		"apprentice.status": "done", "apprentice.tool_calls": "0", "apprentice.worker": name,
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
	files := len(numstatFiles(patch))
	r.note(ctx, st, fmt.Sprintf("The outside worker %s ended after %s, %d turns%s, %d files changed: %s",
		name, time.Since(start).Round(time.Second), res.Turns, cost, files, tail(summary, 600)))
	return Result{Outcome: "done", Outputs: outputs}, nil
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
