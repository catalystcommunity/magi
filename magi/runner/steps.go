package runner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/compose"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
	"github.com/catalystcommunity/magi/primitives/execution/envd"
	"github.com/catalystcommunity/magi/primitives/execution/sandbox"
	sourceapi "github.com/catalystcommunity/magi/primitives/source/api"
)

const maxCheckAttempts = 3

// The runner never opens files in a work directory from the host side: the
// apprentice controls that directory and could put a symbolic link there. All
// file access goes through envd, inside the sandbox.

func (r *Runner) exec(ctx context.Context, env, cwd, script string, timeoutMs uint64) (executionapi.ExecResult, error) {
	c, err := r.envd(env)
	if err != nil {
		return executionapi.ExecResult{}, err
	}
	return c.Exec(ctx, executionapi.ExecRequest{Environment: env, Argv: []string{"bash", "-c", script}, Cwd: ptr(cwd),
		TimeoutMs: ptr(timeoutMs), MaxOutputBytes: ptr(uint64(256 << 10))})
}

// writeFile writes body to path in the environment. envd refuses a write
// over envd.MaxWriteBytes, and the bundle of a repository can be larger: a
// body over envd.WritePartBytes goes in parts, and the size and the sha256
// of the file in the environment must then agree with the body.
func (r *Runner) writeFile(ctx context.Context, env, path string, body []byte) error {
	c, err := r.envd(env)
	if err != nil {
		return err
	}
	if len(body) <= envd.WritePartBytes {
		_, err = c.WriteFile(ctx, executionapi.WriteFileRequest{Environment: env, Path: path, Body: body})
		return err
	}
	var res executionapi.WriteFileResponse
	for off := 0; off < len(body); off += envd.WritePartBytes {
		// The first part replaces the file, and the next parts append.
		part := body[off:min(off+envd.WritePartBytes, len(body))]
		res, err = c.WriteFile(ctx, executionapi.WriteFileRequest{Environment: env, Path: path, Body: part, Append: ptr(off > 0)})
		if err != nil {
			return fmt.Errorf("write part %d of %s: %w", off/envd.WritePartBytes+1, path, err)
		}
	}
	// An envd with no append mode replaces the file with each part.
	if res.Size != uint64(len(body)) {
		return fmt.Errorf("%s has %d bytes in the environment after the write in parts, want %d", path, res.Size, len(body))
	}
	sum := sha256.Sum256(body)
	want := hex.EncodeToString(sum[:])
	// macOS has shasum, and not always sha256sum.
	q := shellQuote(path)
	out, err := r.exec(ctx, env, "", "sha256sum "+q+" 2>/dev/null || shasum -a 256 "+q, 120000)
	if err != nil {
		return err
	}
	if got, _, _ := strings.Cut(string(out.Stdout), " "); out.ExitCode != 0 || got != want {
		return fmt.Errorf("the sha256 of %s in the environment is %q, want %s: %s", path, got, want, tail(string(out.Stderr), 500))
	}
	return nil
}

func (r *Runner) readFile(ctx context.Context, env, path string, max uint64) ([]byte, error) {
	c, err := r.envd(env)
	if err != nil {
		return nil, err
	}
	f, err := c.ReadFile(ctx, executionapi.ReadFileRequest{Environment: env, Path: path, MaxBytes: ptr(max)})
	if err != nil {
		return nil, err
	}
	if f.Truncated {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, max)
	}
	return f.Body, nil
}

func (r *Runner) repo(a magiapi.RunnerAssignment) (string, Repo, error) {
	name := a.Vars["repo"]
	repo, ok := r.Cfg.Repos[name]
	if !ok {
		return name, repo, fmt.Errorf("runner %s has no repository %q", r.Cfg.Name, name)
	}
	return name, repo, nil
}

func (r *Runner) prepare(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (Result, error) {
	name, repo, err := r.repo(a)
	if err != nil {
		return Result{}, err
	}
	// Magi refuses such a task before it starts. This check holds also
	// when the configuration of Magi and of the runner do not agree.
	if repo.ReadOnly && !question(a) {
		return Result{}, fmt.Errorf("the repository %s is read-only on runner %s: it is for investigations and studies only, not for a code change", name, r.Cfg.Name)
	}
	sync, err := r.Source.Sync(sourceCtx(ctx), sourceapi.SyncRequest{Repo: name})
	if err != nil {
		return Result{}, fmt.Errorf("sync %s: %w", name, err)
	}
	r.note(ctx, st, "Upstream sync: "+sync.Status)
	if sync.Status == "diverged" || sync.Status == "ahead" {
		return Result{}, fmt.Errorf("the mirror of %s is %s from its upstream; fix it by hand", name, sync.Status)
	}
	env := a.Run
	if r.Boxes.Exists(env) { // an earlier attempt
		r.removeBox(env)
	}
	if err := r.startEnv(ctx, st, env); err != nil {
		return Result{}, err
	}
	bundle, err := r.Source.Bundle(sourceCtx(ctx), sourceapi.BundleRequest{Repo: name, Refs: []string{repo.DefaultBranch}})
	if err != nil {
		return Result{}, err
	}
	w := r.Boxes.Work(env)
	if err := r.writeFile(ctx, env, w+"/repo.bundle", bundle.Bundle); err != nil {
		return Result{}, err
	}
	branch := "task/" + a.Run
	// A base starts the branch at an older commit of the default branch; the
	// bundle of the default branch has its history, so the clone stays the
	// same.
	checkout := ""
	if base := a.Vars["base"]; base != "" {
		if !compose.IsCommit(base) {
			return Result{}, fmt.Errorf("base %q is not a commit (7 to 40 hex characters)", base)
		}
		checkout = " " + base
	}
	res, err := r.exec(ctx, env, w, fmt.Sprintf(`set -e
git clone -q -b %[1]s %[5]s/repo.bundle %[5]s/repo
cd %[5]s/repo
git config user.name %[3]s
git config user.email %[4]s
git checkout -q -b %[2]s%[6]s
git rev-parse HEAD`, repo.DefaultBranch, branch, shellQuote(r.Cfg.Author.Name), shellQuote(r.Cfg.Author.Email), shellQuote(w), checkout), 120000)
	if err != nil {
		return Result{}, err
	}
	if res.ExitCode != 0 {
		// A base that the bundle does not have fails here: git names it.
		return Result{}, fmt.Errorf("clone failed: %s", tail(string(res.Stderr), 2000))
	}
	r.note(ctx, st, fmt.Sprintf("Environment %s is ready on runner %s, branch %s.", env, r.Cfg.Name, branch))
	// A question changes nothing: the persona said that it looks into it,
	// and the branch is not kept.
	if !question(a) {
		r.post(ctx, st, fmt.Sprintf("I started work on %q on runner %s. The apprentice works on branch %s.", a.Vars["title"], r.Cfg.Name, branch))
	}
	out := map[string]string{
		"environment": env, "workdir": w + "/repo", "branch": branch, "base_commit": strings.TrimSpace(string(res.Stdout)),
		"default_branch": repo.DefaultBranch,
	}
	// The learn step of a study refers to the repository by its upstream.
	// Only Magi has the run vars, but a user name or a password of the
	// address stays on this machine.
	if question(a) && repo.Upstream != "" {
		out["upstream"] = compose.PublicUpstream(repo.Upstream)
	}
	return Result{Outcome: "done", Outputs: out}, nil
}

// startEnv starts the environment env of a task, waits until it is
// ready, and tells how it reaches the network.
func (r *Runner) startEnv(ctx context.Context, st magiapi.RunnerStep, env string) error {
	proxy, err := r.egressProxy(ctx, st)
	if err != nil {
		return err
	}
	b := make([]byte, 24)
	rand.Read(b)
	if err := r.startBox(env, hex.EncodeToString(b), proxy); err != nil {
		return err
	}
	if _, err := r.Boxes.Wait(env, r.Boxes.StartTimeout()); err != nil {
		return err
	}
	r.note(ctx, st, envNetworkNote(r.Boxes.Cfg.VM, proxy != nil))
	return nil
}

// envNetworkNote tells how an environment reaches the network. A worker
// that read "no network card" once decided that downloads could not work
// and did not try them, so an environment with the egress proxy does not
// read as "no network".
func envNetworkNote(vm *sandbox.VM, proxy bool) string {
	switch {
	case vm != nil && vm.Template != "" && proxy:
		return "The environment is a macOS VM. Its network goes through the egress proxy at " + sandbox.ProxyAddr + ": the hosts that the egress policy allows are reachable."
	case vm != nil && vm.Template != "":
		return "The environment is a macOS VM with no network (no egress proxy)."
	case vm != nil && proxy:
		return "The environment is a VM. Its network goes through the egress proxy: the hosts that the egress policy allows are reachable."
	case vm != nil:
		return "The environment is a VM with no network (no egress proxy)."
	case proxy:
		return "The environment has its network through the egress proxy: the hosts that the egress policy allows are reachable."
	default:
		return "The environment uses the network of the runner machine (no egress proxy)."
	}
}

// question is true for a step of an investigation or a study: the
// apprentice answers a question about the repository and keeps no change.
func question(a magiapi.RunnerAssignment) bool {
	return a.Step == "investigate" || a.Step == "study" || a.Vars["mode"] == compose.QuestionMode
}

// studyBriefBytes is the most of the brief file that goes to the learn
// step. The output of a step goes into the run vars of Magi.
const studyBriefBytes = 100 << 10

// study is the work step of a study. The worker writes the brief to a file
// in the repository clone (compose.BriefFile), because a final message is
// short and the runner keeps only the end of a long one (summaryTail). The
// step reads the file before the cleanup removes the environment and gives
// it in study.brief. With no file, study.brief is the summary.
func (r *Runner) study(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (Result, error) {
	res, err := r.work(ctx, a, st)
	if err != nil {
		return res, err
	}
	if res.Outputs == nil {
		res.Outputs = map[string]string{}
	}
	res.Outputs["study.brief"] = res.Outputs["apprentice.summary"]
	file := a.Vars["workdir"] + "/" + compose.BriefFile
	c, err := r.envd(a.Vars["environment"])
	var f executionapi.FileContent
	if err == nil {
		f, err = c.ReadFile(ctx, executionapi.ReadFileRequest{Environment: a.Vars["environment"], Path: file, MaxBytes: ptr(uint64(studyBriefBytes))})
	}
	var missing *envd.Error
	switch {
	case errors.As(err, &missing) && missing.Code == http.StatusNotFound, err == nil && strings.TrimSpace(string(f.Body)) == "":
		r.note(ctx, st, "The worker wrote no "+compose.BriefFile+". The learn step reads its final message as the brief.")
		return res, nil
	case err != nil:
		r.note(ctx, st, fmt.Sprintf("The runner could not read %s (%s). The learn step reads the final message of the worker as the brief.", compose.BriefFile, tail(err.Error(), 300)))
		return res, nil
	}
	body := f.Body
	if f.Truncated {
		// The cut is at the start of a line: a heading stays whole or goes.
		if i := bytes.LastIndexByte(body, '\n'); i >= 0 {
			body = body[:i+1]
		}
		r.note(ctx, st, fmt.Sprintf("%s has %d bytes, more than the limit of %d. The learn step gets only its first %d bytes.",
			compose.BriefFile, f.Size, studyBriefBytes, len(body)))
	}
	res.Outputs["study.brief"] = string(body)
	return res, nil
}

// Limits of the apprentice for a question. A question needs reading, not
// a change with tests, so the limits are below those of a code change: a
// person waits for the answer.
const (
	questionSeconds = 900
	questionSteps   = 60
)

// workSeconds is the time limit of a work round of the apprentice for a
// code change. A waiting update uses it too (roundLimit).
const workSeconds = 3600

// work runs the apprentice on this machine. Its tools use the sandbox
// through the loopback execution API; its model calls go through Magi.
// For an investigation (question), the apprentice runs in question mode:
// no plan, no check, no review, and each end of the run goes on to the
// answer step, which tells the person.
func (r *Runner) work(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (res Result, err error) {
	// The check step names the round in which the worker answered the
	// findings of the checker. An attempt after a lost worker gets the same
	// vars, so it gets the same number.
	round, _ := strconv.Atoi(a.Vars["work.round"])
	defer func() {
		if err != nil {
			return
		}
		if res.Outputs == nil {
			res.Outputs = map[string]string{}
		}
		res.Outputs["work.round"] = strconv.Itoa(round + 1)
	}()
	ask := question(a)
	why, err := r.preflight(ctx, a.Vars["environment"], a.Vars["workdir"])
	if err != nil {
		return Result{}, err
	}
	if why != "" && ask {
		return Result{Outcome: "blocked", Outputs: map[string]string{"apprentice.status": "preflight",
			"apprentice.error": "The environment check failed before the apprentice started: " + why}}, nil
	}
	if why != "" {
		r.report(ctx, st, "normal", "Task blocked", "The work did not start: the environment check failed. "+why+". The work is kept. Decide on the task: resume tries again.")
		// "environment", not "blocked": no model did work, so a round with
		// the backup model (the backup step of Magi) cannot help.
		return Result{Outcome: "environment", Outputs: map[string]string{"apprentice.status": "preflight", "apprentice.blocked": "true",
			"apprentice.error": why, "apprentice.summary": "The environment check failed before the work started."}}, nil
	}
	// The post tells of a round after a merge conflict. The brief of a
	// conflict of the rebase below is not such a round.
	started := "The apprentice started." + rebaseRound(a.Vars)
	if !ask {
		if err := r.onTaskBranch(ctx, a); err != nil {
			return Result{}, err
		}
		moved, rebaseErr := r.ontoNewestDefault(ctx, a, st)
		if rebaseErr != nil {
			return Result{}, rebaseErr
		}
		if len(moved) > 0 {
			a.Vars = maps.Clone(a.Vars)
			maps.Copy(a.Vars, moved)
			// The new base goes to the check step; the brief of a conflict
			// is for this round only.
			defer func() {
				if err != nil {
					return
				}
				if res.Outputs == nil {
					res.Outputs = map[string]string{}
				}
				res.Outputs["base_commit"] = moved["base_commit"]
			}()
		}
	}
	name, worker, err := r.outsideWorker(a)
	if err != nil {
		return Result{}, err
	}
	if name != "" {
		return r.outsideWork(ctx, a, st, name, worker)
	}
	if r.Cfg.Sandbox.Env["MAGI_TEST_BROWSER"] != "" {
		// The tree of this round, after the rebase above: its commands get
		// the runner browser only when the tree can use it (taskBrowser).
		r.browserTree(ctx, a.Vars["environment"], a.Vars["workdir"])
	}
	dir, err := os.MkdirTemp(r.Cfg.StateDir, "apprentice-")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(dir)
	instr := filepath.Join(dir, "instructions")
	plan, planTried := "", false
	if !ask {
		// The plan of the attempt before this one is good for this one: the
		// task is the same. The planner is slow and can cost money.
		var kept planRecord
		if again(a) && r.loadResume(a.Vars["environment"], "plan", &kept) {
			plan, planTried = kept.Plan, true
			r.note(ctx, st, "The step runs again after its worker was lost. It uses the plan that is there.")
		} else {
			if plan, planTried = r.plan(ctx, a, st); planTried {
				r.saveResume(a.Vars["environment"], "plan", planRecord{Plan: plan})
			}
		}
	}
	instructions := a.Vars["instructions"] + reviewChanges(a.Vars)
	if again(a) {
		instructions = resumeNote + instructions
	}
	if plan != "" {
		instructions += "\n\n" + planNote + plan
	}
	if c := a.Vars["conflict.brief"]; c != "" && !ask {
		instructions += "\n\n" + c
	}
	if err := os.WriteFile(instr, []byte(instructions), 0o600); err != nil {
		return Result{}, err
	}
	// The transcript is in the directory of the environment, not in the
	// directory of this attempt: when the runner stops with no word, the
	// next attempt reads what the lost one did (earlierSteps).
	transcript := filepath.Join(dir, "transcript.jsonl")
	if !ask && r.Boxes != nil {
		transcript = r.resumeFile(a.Vars["environment"], "transcript")
		if again(a) {
			if steps := earlierSteps(transcript, 40); steps != "" {
				instructions = strings.Replace(instructions, resumeNote, resumeNote+"The earlier attempt did these tool calls, the last ones at the end:\n"+steps+"\n\n", 1)
				if err := os.WriteFile(instr, []byte(instructions), 0o600); err != nil {
					return Result{}, err
				}
			}
		}
		os.Remove(transcript)
	}
	args := []string{"-m", "magi_apprentice", "run", "--environment", a.Vars["environment"], "--workdir", a.Vars["workdir"],
		"--instructions", "@" + instr, "--transcript", transcript, "--no-upload"}
	flags := map[string]string{"--check-command": firstNonEmpty(r.Cfg.Repos[a.Vars["repo"]].CheckCommand, a.Vars["check_command"]), "--check-output": a.Vars["check_output"],
		"--title": a.Vars["title"], "--review-comment": roundComment(a.Vars), "--lessons": a.Vars["lessons"], "--model": a.Vars["model"],
		"--base-commit": a.Vars["base_commit"]}
	if ask {
		// No check, no review round, no lessons of code reviews.
		flags = map[string]string{"--title": a.Vars["title"], "--model": a.Vars["model"]}
		args = append(args, "--question")
	}
	for flag, v := range flags {
		if v != "" {
			args = append(args, flag, v)
		}
	}
	steps, seconds := 150, workSeconds
	if ask {
		steps, seconds = questionSteps, questionSeconds
	} else {
		if r.Cfg.Apprentice.MaxSteps > 0 {
			args = append(args, "--max-steps", strconv.Itoa(r.Cfg.Apprentice.MaxSteps))
		}
		if r.Cfg.Apprentice.SupervisorModel != "" {
			args = append(args, "--supervisor-model", r.Cfg.Apprentice.SupervisorModel)
		}
		if rm := r.reviewModel(a.Vars); r.Cfg.Apprentice.WorkReview && rm != "" {
			args = append(args, "--review-model", rm)
			if r.Cfg.Apprentice.Tester {
				args = append(args, "--tester")
			}
		}
	}
	// A stop request of Magi (the stall check) ends the apprentice, not the
	// step: the step goes on and keeps the work.
	cmdCtx, endCmd := context.WithCancel(ctx)
	defer endCmd()
	cmd := exec.CommandContext(cmdCtx, r.Cfg.Apprentice.Python, args...)
	cmd.Env = append(r.apprenticeEnv(dir),
		// The coding model behind /runner/v1 is a large provider model
		// (glm-5.3). The apprentice defaults fit a small local model: at
		// 24000 tokens it removed what it had read and read the same files
		// again until the step limit (world eval, 2026-11-09). A reasoning
		// model also needs room to think before it writes.
		"MAGI_APPRENTICE_CONTEXT_TOKENS=100000", "MAGI_MODEL_MAX_TOKENS=16384",
		"MAGI_APPRENTICE_TOOL_OUTPUT_CHARS=16000", "MAGI_APPRENTICE_MAX_SECONDS="+strconv.Itoa(seconds),
		// GLM makes about one tool call for each model call: a change of
		// five files with tests used all of 60 steps (2026-11-14).
		"MAGI_APPRENTICE_MAX_STEPS="+strconv.Itoa(steps),
	)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return Result{}, err
	}
	var stdout strings.Builder
	cmd.Stdout = &stdout
	if !ask {
		r.post(ctx, st, started)
	}
	if err := cmd.Start(); err != nil {
		return Result{}, err
	}
	stopWhy := make(chan string, 1)
	go func() {
		select {
		case why := <-stopAsked(ctx):
			// The reason is there before the process ends.
			stopWhy <- why
			endCmd()
		case <-cmdCtx.Done():
		}
	}()
	// The apprentice logs "progress: ..." lines; they become step notes.
	// It also logs the dollars of the round after each paid model call.
	// Each note carries the newest value: when the runner loses the round,
	// its spend stays in the task, and the next round gets the rest of the
	// cost limit of the task (compose.roundCost).
	var last []string
	lastSteps, lastCalls := 0, 0
	var spent *float64
	sc := bufio.NewScanner(stderr)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if m := spentLine.FindStringSubmatch(line); m != nil {
			if v, err := strconv.ParseFloat(m[1], 64); err == nil {
				spent = &v
			}
		} else if i := strings.Index(line, "progress: "); i >= 0 {
			note := strings.TrimRight(strings.TrimSpace(line[i+10:]), `"'}`)
			if m := statusLine.FindStringSubmatch(note); m != nil {
				lastSteps, _ = strconv.Atoi(m[1])
				lastCalls, _ = strconv.Atoi(m[2])
			}
			r.noteCost(ctx, st, note, spent)
		}
		last = append(last, line)
		if len(last) > 40 {
			last = last[1:]
		}
	}
	waitErr := cmd.Wait()
	endCmd()
	stopped := ""
	select {
	case stopped = <-stopWhy:
	default:
	}
	var out struct {
		Status string `json:"status"`
		// Outcome is the workflow outcome of the status (guards.outcome_of in
		// the apprentice): done, blocked, fail, or retry.
		Outcome     string `json:"outcome"`
		Summary     string `json:"summary"`
		Steps       int    `json:"steps"`
		ToolCalls   int    `json:"tool_calls"`
		CheckPassed *bool  `json:"check_passed"`
		Error       string `json:"error"`
		// Usage has the totals of the round and one total for each model
		// (add_usage in the apprentice), the model of the run first.
		Usage struct {
			modelUsage
			Models []modelUsage `json:"models"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &out); err != nil {
		if stopped == "" {
			return Result{}, fmt.Errorf("apprentice failed (%v): %s", waitErr, tail(strings.Join(last, "\n"), 3000))
		}
		// The runner stopped the apprentice, so there is no result of it.
		// The status is the status of a stop of a guard: the work stays,
		// the checks decide about a change, and the backup step of Magi
		// can start a round with the backup model.
		out.Status, out.Outcome, out.Steps, out.ToolCalls = "stalled", "blocked", lastSteps, lastCalls
		out.Summary = "Magi stopped the apprentice: " + stopped + "."
	}
	outputs := map[string]string{"apprentice.summary": out.Summary, "apprentice.steps": strconv.Itoa(out.Steps),
		"apprentice.status": out.Status, "apprentice.tool_calls": strconv.Itoa(out.ToolCalls)}
	if planTried {
		// The later rounds get the same plan and start no planner.
		outputs["plan"], outputs["plan.tried"] = plan, "true"
	}
	if out.CheckPassed != nil {
		outputs["apprentice.check_passed"] = strconv.FormatBool(*out.CheckPassed)
	}
	// The outputs keep the totals of the round. The note tells each model
	// alone: a reader checks the cost of a model against its tokens.
	if out.Usage.PromptTokens > 0 {
		outputs["apprentice.prompt_tokens"] = strconv.Itoa(out.Usage.PromptTokens)
	}
	if out.Usage.CachedTokens > 0 {
		outputs["apprentice.cached_tokens"] = strconv.Itoa(out.Usage.CachedTokens)
	}
	if out.Usage.CompletionTokens > 0 {
		outputs["apprentice.completion_tokens"] = strconv.Itoa(out.Usage.CompletionTokens)
	}
	usage := ""
	// A provider that reports no cost leaves the cost out.
	if out.Usage.Cost > 0 {
		usage += fmt.Sprintf(" (cost $%.3f)", out.Usage.Cost)
		outputs["apprentice.cost_usd"] = fmt.Sprintf("%.3f", out.Usage.Cost)
		spent = &out.Usage.Cost
	}
	for _, m := range out.Usage.Models {
		usage += "; " + m.note()
	}
	if b, err := os.ReadFile(transcript); err == nil {
		if d, err := r.Magi.PutArtifact(ctx, magiapi.RunnerPutArtifactRequest{Step: st, MediaType: "application/x-ndjson", Body: b,
			Labels: map[string]string{"kind": "apprentice-transcript"}}); err == nil {
			outputs["apprentice.transcript"] = d.Digest
		} else {
			outputs["apprentice.transcript_error"] = tail(err.Error(), 500)
		}
	}
	r.noteCost(ctx, st, fmt.Sprintf("apprentice %s after %d steps, %d tool calls%s: %s",
		out.Status, out.Steps, out.ToolCalls, usage, out.Summary), spent)
	if ask {
		// The summary is the answer, or what the apprentice found until a
		// limit or a guard stopped it. The answer step tells the person in
		// each case, also after an error.
		if out.Error != "" {
			outputs["apprentice.error"] = tail(out.Error, 2000)
		}
		switch {
		case out.Outcome == "retry":
			return Result{Outcome: "retry", Outputs: outputs}, nil
		case out.Status == "error" || out.Outcome == "fail":
			return Result{Outcome: "fail", Outputs: outputs}, nil
		case out.Outcome == "blocked":
			return Result{Outcome: "blocked", Outputs: outputs}, nil
		}
		return Result{Outcome: "done", Outputs: outputs}, nil
	}
	// Each round sets it, so that a later round does not see an old value.
	outputs["apprentice.blocked"], outputs["apprentice.guard_stop"], outputs["apprentice.worker"] = "", "", ""
	if (out.Status == "loop" || out.Status == "stalled") && r.changed(ctx, a) {
		// The model made a change and then sent the same call again and
		// again, or gave replies with no call. The change can be complete,
		// so the check decides. A change that fails the check goes to a
		// person (check), not to a new round.
		outputs["apprentice.guard_stop"] = "true"
		how := "in a loop"
		if out.Status == "stalled" {
			how = "with no progress"
		}
		r.note(ctx, st, "The apprentice stopped "+how+", and the environment has a change. The checks decide about the change.")
		return Result{Outcome: "done", Outputs: outputs}, nil
	}
	switch out.Outcome {
	case "fail", "":
		if out.Status == "error" || out.Outcome == "fail" {
			return Result{}, fmt.Errorf("apprentice error: %s", firstNonEmpty(out.Error, out.Summary))
		}
	case "blocked":
		// The endpoint or the money is gone, or a guard stopped a run that
		// went wrong. The work stays in the environment. The backup step
		// of Magi starts a round with the backup model, or it tells a
		// person, who decides: resume, check what is there, or reject.
		outputs["apprentice.blocked"] = "true"
		if out.Error != "" {
			outputs["apprentice.error"] = tail(out.Error, 2000)
		}
		r.keepWork(ctx, a, st, outputs)
		return Result{Outcome: "blocked", Outputs: outputs}, nil
	case "retry":
		return Result{Outcome: "retry", Outputs: outputs}, nil
	}
	return Result{Outcome: "done", Outputs: outputs}, nil
}

// rebaseRound tells the person that a work round rebases the change after
// a merge conflict, or it is "".
func rebaseRound(vars map[string]string) string {
	if vars["conflict.brief"] == "" {
		return ""
	}
	return fmt.Sprintf(" It rebases the change onto the newest %s after a merge conflict (conflict round %s of %d). Then the change goes through the checks and the review again.",
		vars["default_branch"], vars["conflict.rounds"], compose.MaxConflictRounds)
}

// modelUsage is the usage of the apprentice: the totals of the round, or
// of one model. Role is run for the model of the run, else review or
// supervisor.
type modelUsage struct {
	Role             string  `json:"role"`
	Model            string  `json:"model"`
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	CachedTokens     int     `json:"cached_tokens"`
	Cost             float64 `json:"cost"`
}

// note gives the usage of one model for the end note of a round:
// "gemini-4-neon: 432k prompt (375k cached), 7.6k completion, $0.389" or
// "review qwen3.6-35b-a3b: 118k prompt, 54k completion, $0".
func (m modelUsage) note() string {
	s := m.Model
	if m.Role != "run" {
		s = m.Role + " " + s
	}
	s += ": " + shortCount(m.PromptTokens) + " prompt"
	if m.CachedTokens > 0 {
		s += " (" + shortCount(m.CachedTokens) + " cached)"
	}
	s += ", " + shortCount(m.CompletionTokens) + " completion, "
	if m.Cost > 0 {
		return s + fmt.Sprintf("$%.3f", m.Cost)
	}
	return s + "$0"
}

// shortCount gives a token count in a short form for a note: 999, 7.6k,
// 57k, 11.3M. A count that rounds to 10.0k is 10k, and a count that rounds
// to 1000k is 1.0M.
func shortCount(n int) string {
	switch {
	case n < 1000:
		return strconv.Itoa(n)
	case n < 9_950:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	case n < 999_500:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	}
	return fmt.Sprintf("%.1fM", float64(n)/1e6)
}

// statusLine matches a status line of the apprentice: "step 12, 30 tool
// calls: ...".
var statusLine = regexp.MustCompile(`^step (\d+), (\d+) tool calls: `)

// spentLine matches the log line of the apprentice with the dollars of
// the round so far (on_cost in __main__.py): the message of the line is
// "spent_usd: 0.512000". The message must start with it: a progress note
// can have the same words in a command.
var spentLine = regexp.MustCompile(`"msg":['"]spent_usd: ([0-9]+(?:\.[0-9]+)?)['"]\}$`)

// environmentPatterns are errors that the environment causes. The apprentice
// has the same list (guards.ENVIRONMENT_PATTERNS) for its tool results.
var environmentPatterns = regexp.MustCompile(`(?i)connection reset by peer|connection refused|could not resolve host|` +
	`temporary failure in name resolution|no such host|CONNECT tunnel failed|unable to update registry|download of \S+ failed|` +
	`no space left on device|virtiofsd did not start|read-only file system`)

// onTaskBranch checks the branch of the task out when the merge step ran
// before. A review of the pull request can send the change back after the
// merge step, which left the candidate of the merge checked out. The work
// goes on on the branch of the task: the check step commits there.
func (r *Runner) onTaskBranch(ctx context.Context, a magiapi.RunnerAssignment) error {
	b := a.Vars["branch"]
	if a.Vars["merge.commit"] == "" || b == "" {
		return nil
	}
	res, err := r.exec(ctx, a.Vars["environment"], a.Vars["workdir"], "git checkout -q "+shellQuote(b)+" 2>&1", 60000)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("checkout of %s for the new work round: %s", b, tail(string(res.Stdout), 500))
	}
	return nil
}

// ontoNewestDefault brings the commits of the task onto the newest default
// branch at the start of a work round after the first (a revise, a round
// after failed checks, a rebase after a merge conflict). A tree that is
// hours behind the default branch made the checker call true statements
// about newer commits false, and made approved changes meet a merge
// conflict. The uncommitted work of the tree goes along in a temporary
// commit. When the rebase applies, the vars have the new base_commit.
// When it conflicts, the rebase is aborted, and the tree becomes the tree
// after a merge conflict (compose.ConflictScript): the newest default
// branch with the change of the task applied as far as it applies, and
// conflict markers. The vars then have the new base_commit and the brief
// of the round (conflict.brief). The worker removes the markers with no
// git command: an outside worker has no git directory (2026-12-14, a note
// that told the worker to rebase left the change on the old base). An
// eval run stays on its base, and the first round starts on the newest
// default branch.
func (r *Runner) ontoNewestDefault(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (vars map[string]string, err error) {
	if a.Vars["apprentice.status"] == "" || a.Vars["base"] != "" {
		return nil, nil
	}
	def, up, err := r.fetchDefault(ctx, a, st)
	if err != nil {
		return nil, err
	}
	w := r.Boxes.Work(a.Vars["environment"])
	// The first lines undo what an attempt that stopped during this script
	// left: a rebase in progress, or the temporary commit.
	res, err := r.exec(ctx, a.Vars["environment"], a.Vars["workdir"], fmt.Sprintf(`set -e
up=%[1]s
if [ -d "$(git rev-parse --git-path rebase-merge)" ] || [ -d "$(git rev-parse --git-path rebase-apply)" ]; then git rebase --abort; fi
if [ "$(git log -1 --format=%%s)" = %[2]s ]; then git reset -q HEAD~1; fi
if git merge-base --is-ancestor "$up" HEAD; then echo UP_TO_DATE; exit 0; fi
git add -A
wip=
if ! git diff --cached --quiet; then git -c commit.gpgsign=false commit -q --no-verify -m %[2]s; wip=1; fi
if git -c commit.gpgsign=false rebase -q "$up" >/dev/null 2>&1; then
  if [ -n "$wip" ] && [ "$(git log -1 --format=%%s)" = %[2]s ]; then git reset -q HEAD~1; fi
  echo REBASED
  exit 0
fi
git rebase --abort 2>/dev/null || true
echo CONFLICT
# HEAD has the commits of the task and the temporary commit of its
# uncommitted work: the change that goes onto the newest default branch.
%[3]s`, shellQuote(up), shellQuote(compose.WIPSubject),
		compose.ConflictScript(a.Vars["base_commit"], "HEAD", a.Vars["branch"], up, w+"/round-start.patch", compose.RoundStartRef)), 120000)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("rebase onto the newest %s: %s", def, tail(string(res.Stdout)+string(res.Stderr), 2000))
	}
	status, out, _ := strings.Cut(string(res.Stdout), "\n")
	switch strings.TrimSpace(status) {
	case "UP_TO_DATE":
		// The tree has the newest default branch. An attempt before this one
		// can have rebased the tree and lost its outputs, so the base is set.
		return map[string]string{"base_commit": up}, nil
	case "REBASED":
		r.note(ctx, st, fmt.Sprintf("%s moved after the earlier round. The commits of the task are now on the newest %s (%.12s).", def, def, up))
		return map[string]string{"base_commit": up}, nil
	}
	vars, files := compose.RoundConflict(def, a.Vars["base_commit"], out)
	r.note(ctx, st, fmt.Sprintf("%s moved after the earlier round, and the rebase of the task onto it (%.12s) met a conflict in %s. "+
		"The round works on the newest %s with the change applied as far as it applies, and conflict markers.",
		def, up, firstNonEmpty(strings.Join(files, ", "), "no file that git names"), def))
	return vars, nil
}

// fetchDefault syncs the mirror of the repository with its upstream, puts
// the newest default branch into the work directory of the task as
// refs/remotes/upstream/<branch>, and gives the branch and its commit.
func (r *Runner) fetchDefault(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (branch, commit string, err error) {
	name, repo, err := r.repo(a)
	if err != nil {
		return "", "", err
	}
	// A failed sync leaves the copy of the mirror: it is not older than
	// the base of the task.
	if sync, err := r.Source.Sync(sourceCtx(ctx), sourceapi.SyncRequest{Repo: name}); err != nil {
		r.note(ctx, st, "Upstream sync failed: "+tail(err.Error(), 300))
	} else if sync.Status == "diverged" || sync.Status == "ahead" {
		r.note(ctx, st, "Upstream sync: "+sync.Status)
	}
	bundle, err := r.Source.Bundle(sourceCtx(ctx), sourceapi.BundleRequest{Repo: name, Refs: []string{repo.DefaultBranch}})
	if err != nil {
		return "", "", err
	}
	env := a.Vars["environment"]
	w := r.Boxes.Work(env)
	if err := r.writeFile(ctx, env, w+"/upstream.bundle", bundle.Bundle); err != nil {
		return "", "", err
	}
	ref := "refs/remotes/upstream/" + repo.DefaultBranch
	res, err := r.exec(ctx, env, a.Vars["workdir"], fmt.Sprintf("set -e\ngit fetch -q %s %s\ngit rev-parse --verify %s",
		shellQuote(w+"/upstream.bundle"), shellQuote("+refs/heads/"+repo.DefaultBranch+":"+ref), shellQuote(ref+"^{commit}")), 120000)
	if err != nil {
		return "", "", err
	}
	if res.ExitCode != 0 {
		return "", "", fmt.Errorf("fetch the newest %s: %s", repo.DefaultBranch, tail(string(res.Stdout)+string(res.Stderr), 1000))
	}
	return repo.DefaultBranch, lastLine(string(res.Stdout)), nil
}

// environmentLine is the first line of output with an environment error, or "".
// apprenticeEnv is the environment of a magi_apprentice command: the
// execution service and the model route of this runner, nothing else of
// the runner's own environment.
func (r *Runner) apprenticeEnv(home string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + home, "PYTHONPATH=" + r.Cfg.Apprentice.Path,
		"MAGI_EXECUTION_URL=" + r.execURL, "MAGI_TOKEN_FILE=" + r.execTokenFile,
		"MAGI_MODEL_BASE_URL=" + strings.TrimRight(r.Cfg.Server, "/") + "/runner/v1",
		"MAGI_MODEL_API_KEY_FILE=" + r.modelKeyFile(), "MAGI_MODEL_NAME=coder",
	}
}

// modelKeyFile is the key file of the model route for the apprentice. The
// runner writes its current linkchain token to a file in the state
// directory before each apprentice starts. The apprentice reads its key
// once at its start (primitives/apprentice/README.md, "Known follow-up").
func (r *Runner) modelKeyFile() string {
	p := filepath.Join(r.Cfg.StateDir, "magi-token")
	if err := writeSecret(p, r.token()+"\n"); err != nil {
		r.Log.Error("model key file of the apprentice", "err", err)
	}
	return p
}

// writeSecret writes data to a new file of mode 600 and renames it to
// path, so that an apprentice that starts at the same time reads the old
// file or the new one, never a part.
func writeSecret(path, data string) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	_, err = f.WriteString(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// modelReviewTimeout: one sample of each lens takes about 3 minutes on a
// local model on one GPU (evals/review, 2026-11-17). A dense model of the
// same size is 3 to 4 times slower: its review took 13 to 17 minutes
// (evals/coding, 2026-11-26).
const modelReviewTimeout = 40 * time.Minute

// reviewModel gives the catalog model of the reviews of a run: the
// review_model of the model var of the run, else the review model of the
// runner. A run on a model that its host must load names the same model for
// its reviews. With a different model on the same host, each review would
// make the host change its engine.
func (r *Runner) reviewModel(vars map[string]string) string {
	if vars["apprentice.worker"] != "" {
		// An outside worker did the work: the checker of the host reviews
		// it, and the local review model stays free for other work.
		return ""
	}
	var m struct {
		ReviewModel string `json:"review_model"`
	}
	if json.Unmarshal([]byte(vars["model"]), &m) == nil && m.ReviewModel != "" {
		return m.ReviewModel
	}
	return r.Cfg.Apprentice.ReviewModel
}

// modelReview runs the review of a model on a change whose checks passed
// (primitives/apprentice prereview.py). The result is a hint in the review
// request of a person, so a failed review gives a text that says so and
// the review of the person goes on.
// own is the line of ownCheck, "" for none. cost is the dollars of the
// model calls of the review, 0 for a model with no cost: they count in the
// cost limit of the task.
func (r *Runner) modelReview(ctx context.Context, a magiapi.RunnerAssignment, own string) (verdict, summary string, cost float64) {
	fail := func(why string) (string, string, float64) { return "", "The model review failed: " + why, 0 }
	dir, err := os.MkdirTemp(r.Cfg.StateDir, "review-")
	if err != nil {
		return fail(err.Error())
	}
	defer os.RemoveAll(dir)
	// The reviewer checks each item of an earlier review comment too.
	task := strings.TrimSpace(a.Vars["title"]+"\n\n"+a.Vars["instructions"]) + reviewChanges(a.Vars)
	if c := roundComment(a.Vars); c != "" {
		task += "\n\nThe review comment of the earlier round (each item must be done):\n" + c
	}
	if own != "" {
		task += "\n\n" + own
	}
	instr := filepath.Join(dir, "instructions")
	if err := os.WriteFile(instr, []byte(task), 0o600); err != nil {
		return fail(err.Error())
	}
	args := []string{"-m", "magi_apprentice", "review", "--environment", a.Vars["environment"], "--workdir", a.Vars["workdir"],
		"--base", a.Vars["base_commit"], "--instructions", "@" + instr, "--model", r.reviewModel(a.Vars)}
	if l := a.Vars["lessons"]; l != "" {
		args = append(args, "--lessons", l)
	}
	ctx, cancel := context.WithTimeout(ctx, modelReviewTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.Cfg.Apprentice.Python, args...)
	cmd.Env = r.apprenticeEnv(dir)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, runErr := cmd.Output()
	var res struct {
		Verdict string  `json:"verdict"`
		Summary string  `json:"summary"`
		Cost    float64 `json:"cost_usd"`
	}
	if err := json.Unmarshal(stdout, &res); err != nil || res.Summary == "" {
		why := tail(stderr.String(), 300)
		if runErr != nil {
			why = runErr.Error() + ": " + why
		}
		return fail(why)
	}
	return res.Verdict, res.Summary, res.Cost
}

// outputSection holds one section of check output. A section starts only at
// a line that starts with "== ". The global section (before the first "== ")
// has failed: true so that global environment errors are still detected.
type outputSection struct {
	lines  []string
	failed bool
}

// outputSections splits check output into sections. A section starts only at
// a line that starts with "== ". A section failed when one of its lines
// (after TrimSpace) starts with "FAIL" or "--- FAIL:". This covers "FAIL:
// <name>" of tools/check.sh, the "FAIL" lines of go test, and "FAILED
// (errors=1)" of Python unittest. A line that only ends in "FAILED" does not
// make a section failed. The global section (before the first "== ") is
// failed so that global environment errors are still detected.
func outputSections(output string) []outputSection {
	sections := []outputSection{{failed: true}}
	for _, line := range strings.Split(output, "\n") {
		// The header of a section starts at the first column. A line of a
		// test with "== " after spaces is output, not a header.
		if strings.HasPrefix(line, "== ") {
			sections = append(sections, outputSection{failed: false})
		}
		sections[len(sections)-1].lines = append(sections[len(sections)-1].lines, line)
	}
	// Mark a section as failed when one of its lines starts with "FAIL" or
	// "--- FAIL:".
	for i := range sections {
		for _, line := range sections[i].lines {
			if failLine(strings.TrimSpace(line)) {
				sections[i].failed = true
				break
			}
		}
	}
	return sections
}

// failLine tells if a line says that a test or a section failed: "FAIL",
// "FAIL: <name>", the "FAIL <package>" of go test, "FAILED (errors=1)" of
// Python unittest, and "--- FAIL:". A word that only starts with these
// letters ("FAILOVER") does not say it.
func failLine(t string) bool {
	if strings.HasPrefix(t, "--- FAIL:") || strings.HasPrefix(t, "FAILED") {
		return true
	}
	rest, ok := strings.CutPrefix(t, "FAIL")
	return ok && (rest == "" || rest[0] == ':' || rest[0] == ' ' || rest[0] == '\t')
}

func environmentLine(output string) string {
	for _, sec := range outputSections(output) {
		if !sec.failed {
			continue
		}
		for _, line := range sec.lines {
			if environmentPatterns.MatchString(line) {
				return tail(strings.TrimSpace(line), 300)
			}
		}
	}
	return ""
}

// preflight runs the preflight command of the runner configuration in the
// sandbox. It returns "" when the command passes (or there is none), and the
// reason when it fails.
func (r *Runner) preflight(ctx context.Context, env, workdir string) (string, error) {
	cmd := r.Cfg.Sandbox.Preflight
	if cmd == "" {
		return "", nil
	}
	res, err := r.exec(ctx, env, workdir, cmd+" 2>&1", 120000)
	if err != nil {
		return "", err
	}
	if res.ExitCode == 0 && !res.TimedOut {
		return "", nil
	}
	return fmt.Sprintf("%s: %s: %s", cmd, exitText(res), tail(strings.TrimSpace(string(res.Stdout)+string(res.Stderr)), 500)), nil
}

// changed reports whether the work tree of the task has a change against
// the base commit: a file that git does not ignore, or a commit. An error
// is "no change": the stop then goes to a person, as before.
func (r *Runner) changed(ctx context.Context, a magiapi.RunnerAssignment) bool {
	if r.changedHook != nil {
		return r.changedHook(a)
	}
	res, err := r.exec(ctx, a.Vars["environment"], a.Vars["workdir"],
		"git status --porcelain | head -n 1; git rev-list --max-count=1 "+shellQuote(a.Vars["base_commit"])+"..HEAD", 60000)
	return err == nil && res.ExitCode == 0 && strings.TrimSpace(string(res.Stdout)) != ""
}

// checkScript is the script of the check step for command, and a note
// for the task. The browser tests of the web client skip without a
// browser, and a skip looks like a pass: on 2026-12-08 a broken browser
// test passed its check in this way. So a change of the web client (web)
// on a runner with the browser of its tools (browser) gets
// MAGI_REQUIRE_BROWSER=1, which makes a skip fail (magi/web/browser_test.go).
// tree is the output of browserTreeScript in the work tree. Only a tree
// with the harness of the runner browser ("runner") gets the browser: the
// check of an other tree runs with no MAGI_TEST_BROWSER.
func checkScript(command string, web bool, browser, tree string) (script, note string) {
	switch {
	case browser == "" && web:
		return command, "The change touches magi/web/, but this runner has no browser in its tools: the browser tests can skip. Run tools/install-runner-tools.sh on the runner."
	case browser == "":
		return command, ""
	case tree != "runner":
		// A tree with no harness has no browser tests: there is nothing to tell.
		if tree == "old" {
			note = "browser tests: the tree is older than the runner browser; they skip. Its harness (magi/web/browser_test.go) starts the browser with flags that " +
				browser + " does not start with in a task VM, so the check gets no MAGI_TEST_BROWSER."
			if web {
				note += " The change touches magi/web/, but a skip does not fail."
			}
		}
		return "unset MAGI_TEST_BROWSER MAGI_REQUIRE_BROWSER\n" + command, note
	case !web:
		return command, "browser tests: runner browser (" + browser + ")."
	}
	return "export MAGI_REQUIRE_BROWSER=1\n" + command, "browser tests: runner browser (" + browser + "). The change touches magi/web/: the browser tests must run (MAGI_REQUIRE_BROWSER=1). A skip fails."
}

// browserTreeScript prints "runner" when the browser tests of the work tree
// can use the runner browser (chrome-headless-shell of the runner tools),
// "old" when the tree has an older harness, and nothing when the tree has no
// harness. Commit 01326d9 made the harness start that browser in a task VM:
// headlessFlag gives it its plain --headless, and the harness adds
// --no-sandbox and --disable-dev-shm-usage. An older harness starts it with
// --headless=new and none of these flags: the browser does not start, and
// each browser test fails with no result in 30 s. It does not skip. The
// cases of the coding eval start at such old base commits.
const browserTreeScript = `f=magi/web/browser_test.go
if [ ! -f "$f" ]; then exit 0; fi
if grep -q '^func headlessFlag(' "$f" && grep -qF -- '"--no-sandbox"' "$f" && grep -qF -- '"--disable-dev-shm-usage"' "$f"; then
  echo runner
else
  echo old
fi`

// browserTree runs browserTreeScript in the work tree, and keeps its output
// for the commands of the apprentice in env (taskBrowser). An error is "no
// harness": the check then gets no browser.
func (r *Runner) browserTree(ctx context.Context, env, workdir string) string {
	tree := ""
	if res, err := r.exec(ctx, env, workdir, browserTreeScript, 60000); err == nil && res.ExitCode == 0 {
		tree = strings.TrimSpace(string(res.Stdout))
	}
	r.mu.Lock()
	if r.browserTrees == nil {
		r.browserTrees = map[string]string{}
	}
	r.browserTrees[env] = tree
	r.mu.Unlock()
	return tree
}

// taskBrowser gives the variables of a command of the apprentice in env.
// MAGI_TEST_BROWSER is in the environment of each command of the sandbox,
// and the apprentice runs the check command in its finish gate. On a tree
// that cannot use the runner browser, the old browser tests would fail
// there with no result in 30 s, and the gate would refuse the finish for
// failures that the change did not cause. So such a tree gets no browser,
// as in the check step. envd cannot unset a variable: an empty
// MAGI_TEST_BROWSER is no browser for the harness (os.Getenv).
func (r *Runner) taskBrowser(env string, vars map[string]string) map[string]string {
	r.mu.Lock()
	tree, ok := r.browserTrees[env]
	r.mu.Unlock()
	if !ok || tree == "runner" {
		return vars
	}
	out := maps.Clone(vars)
	if out == nil {
		out = map[string]string{}
	}
	out["MAGI_TEST_BROWSER"], out["MAGI_REQUIRE_BROWSER"] = "", ""
	return out
}

// agentBrowser takes the runner browser (shareBrowser) out of env, the
// environment of an outside agent (the checker or a worker) on a copy of
// the tree of the task a, when that tree cannot use it. Its old browser
// tests then skip, as in the check step. The test of the tree runs in the
// sandbox of the task: the runner does not read a work tree from the host
// side. An agent with its own browser keeps it.
func (r *Runner) agentBrowser(ctx context.Context, a magiapi.RunnerAssignment, env []string) []string {
	b := "MAGI_TEST_BROWSER=" + r.Cfg.Sandbox.Env["MAGI_TEST_BROWSER"]
	if b == "MAGI_TEST_BROWSER=" || !slices.Contains(env, b) || r.browserTree(ctx, a.Vars["environment"], a.Vars["workdir"]) == "runner" {
		return env
	}
	return slices.DeleteFunc(slices.Clone(env), func(e string) bool { return e == b })
}

// touches reports whether the work tree of the task has a change under dir
// against the base commit: a commit, a changed file, or a new file that git
// does not ignore. An error is "no change".
func (r *Runner) touches(ctx context.Context, env, workdir, base, dir string) bool {
	res, err := r.exec(ctx, env, workdir, touchesScript(base, dir), 60000)
	return err == nil && res.ExitCode == 0 && strings.TrimSpace(string(res.Stdout)) != ""
}

// touchesScript prints a path under dir that differs from base, or nothing.
func touchesScript(base, dir string) string {
	return fmt.Sprintf("git diff --name-only %[1]s -- %[2]s | head -n 1; git ls-files --others --exclude-standard -- %[2]s | head -n 1",
		shellQuote(firstNonEmpty(base, "HEAD")), shellQuote(dir))
}

// ownCheck gives the line for the reviewers when the change edits a file of
// its own check, else "". A change can make its check weaker and then pass
// it (decision record 0026, decision 11). Code writes the line, not a
// model, so that each reviewer gets it for each such change.
func (r *Runner) ownCheck(ctx context.Context, env, workdir, base, command string, changed []sourceapi.FileChange) string {
	named := commandFiles(command)
	text := ""
	if len(named) > 0 {
		// The files before and after the change: the change can add a call
		// to a script, or remove one. A file that is not there prints nothing.
		var b strings.Builder
		for _, f := range named {
			fmt.Fprintf(&b, "cat -- %s; git show %s; ", shellQuote(f), shellQuote(base+":"+f))
		}
		if res, err := r.exec(ctx, env, workdir, "{ "+b.String()+"} 2>/dev/null; true", 60000); err == nil {
			text = string(res.Stdout)
		}
	}
	paths := make([]string, 0, len(changed))
	for _, f := range changed {
		paths = append(paths, f.Path)
	}
	files := checkFiles(named, text, paths)
	if len(files) == 0 {
		return ""
	}
	return "This change edits its own check: " + strings.Join(files, ", ") + ". Check that the check is not weaker."
}

// commandFiles gives the files of the repository that a check command
// names: a script ("./tools/check.sh", "bash tools/check.sh"), and the
// Makefile for a make target ("make check").
func commandFiles(command string) []string {
	var files []string
	for _, f := range strings.Fields(command) {
		p := strings.TrimPrefix(strings.Trim(f, `"'`), "./")
		switch {
		case p == "make":
			files = append(files, "Makefile")
		case p == "" || strings.HasPrefix(p, "-") || strings.HasPrefix(p, "/") || strings.Contains(p, "$"):
		case strings.Contains(p, "/") || strings.HasSuffix(p, ".sh") || strings.HasSuffix(p, ".py"):
			files = append(files, path.Clean(p))
		}
	}
	return files
}

// scriptPath finds a path of a script with a directory in the text of a
// check script: "tools/gen-check.sh", "./tools/arch-check.py",
// "$root/tools/test-db.sh" (the path after the variable). A path with a
// variable in its name ("evals/coding/$t.py") is not found.
var scriptPath = regexp.MustCompile(`(?:^|[^\w.$-])(?:\./)?((?:[\w-][\w.-]*/)+[\w.-]+\.(?:sh|py))`)

// checkFiles gives the files of changed that belong to the check: a file
// that the check command names (named), a script that the text of these
// files names (scripts; one level deep), and the configuration of CI.
func checkFiles(named []string, scripts string, changed []string) []string {
	check := map[string]bool{}
	for _, f := range named {
		check[f] = true
	}
	for _, m := range scriptPath.FindAllStringSubmatch(scripts, -1) {
		check[path.Clean(m[1])] = true
	}
	var own []string
	for _, f := range changed {
		if check[f] || strings.HasPrefix(f, ".github/workflows/") || strings.HasPrefix(f, ".reactorcide/") {
			own = append(own, f)
		}
	}
	return own
}

// keepWork stores the change of the work directory as a patch when the task
// stops before its checks pass. The branch of the task gets only a checked
// change, so without this patch a person who decides on the task cannot see
// what the work did, and an eval run that stopped has nothing to grade. It is
// a help: a failure here does not change the outcome of the step.
func (r *Runner) keepWork(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep, out map[string]string) {
	env, base := a.Vars["environment"], a.Vars["base_commit"]
	if env == "" || base == "" {
		return
	}
	file := r.Boxes.Work(env) + "/work.patch"
	// The index is as before after the script. The file list is the output.
	res, err := r.exec(ctx, env, a.Vars["workdir"], fmt.Sprintf(`git add -A 2>/dev/null
git diff --cached --no-color %[1]s | head -c %[3]d > %[2]s
git diff --cached --numstat %[1]s | head -n 2000
git reset -q`, shellQuote(base), shellQuote(file), workPatchBytes), 120000)
	if err != nil || res.ExitCode != 0 {
		r.Log.Warn("keep work", "run", a.Run, "err", err, "output", tail(string(res.Stdout)+string(res.Stderr), 500))
		return
	}
	body, err := r.readFile(ctx, env, file, workPatchBytes)
	if err != nil {
		r.Log.Warn("keep work", "run", a.Run, "err", err)
		return
	}
	out["work.patch"], out["work.patch.files"] = "", ""
	if len(body) == 0 {
		return
	}
	art, err := r.Magi.PutArtifact(ctx, magiapi.RunnerPutArtifactRequest{Step: st, MediaType: "text/x-diff", Body: body,
		Labels: map[string]string{"kind": "work-patch"}})
	if err != nil {
		r.Log.Warn("keep work", "run", a.Run, "err", err)
		return
	}
	files, _ := json.Marshal(numstat(string(res.Stdout)))
	out["work.patch"], out["work.patch.files"] = art.Digest, string(files)
}

// workPatchBytes is the most of a patch that keepWork stores.
const workPatchBytes = 4 << 20

// numstat reads the output of git diff --numstat: the added lines, the
// removed lines, and the path of each file. A binary file has "-" for the
// counts; it counts as 0.
func numstat(output string) []magiapi.FileChange {
	files := []magiapi.FileChange{}
	for _, line := range strings.Split(output, "\n") {
		f := strings.SplitN(line, "\t", 3)
		if len(f) != 3 || f[2] == "" {
			continue
		}
		adds, _ := strconv.ParseUint(f[0], 10, 64)
		dels, _ := strconv.ParseUint(f[1], 10, 64)
		files = append(files, magiapi.FileChange{Path: f[2], Additions: adds, Deletions: dels})
	}
	return files
}

// roundComment is the comment of a person for the next work round: after a
// blocked round, the comment of the "blocked" decision (resume); otherwise
// the review comment (revise). The apprentice worker has the same rule
// (guards.round_comment).
func roundComment(vars map[string]string) string {
	if vars["apprentice.blocked"] == "true" {
		return vars["blocked.comment"]
	}
	return vars["review.comment"]
}

// commentMark names the review comment of a person for which the checker
// sent its findings back to the apprentice: a short digest of the comment,
// and "none" for the first pass of a task.
func commentMark(vars map[string]string) string {
	c := vars["review.comment"]
	if c == "" {
		return "none"
	}
	h := sha256.Sum256([]byte(c))
	return hex.EncodeToString(h[:6])
}

func (r *Runner) check(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (Result, error) {
	env, workdir, branch, name := a.Vars["environment"], a.Vars["workdir"], a.Vars["branch"], a.Vars["repo"]
	command := firstNonEmpty(r.Cfg.Repos[name].CheckCommand, a.Vars["check_command"], "./tools/check.sh")
	// An attempt after the first one goes on where the lost attempt was:
	// what is done for the same files is not done again.
	var done checkRecord
	if tree := r.treeOf(ctx, env, workdir); !again(a) || tree == "" || !r.loadResume(env, "check", &done) || done.Tree != tree {
		done = checkRecord{}
	}
	var res executionapi.ExecResult
	var output string
	if done.Tree != "" {
		r.note(ctx, st, "The step runs again after its worker was lost. "+command+" passed for these files before; it does not run again.")
		output = done.Output
	} else {
		r.note(ctx, st, "Running "+command)
		browser, tree := r.Cfg.Sandbox.Env["MAGI_TEST_BROWSER"], ""
		if browser != "" {
			tree = r.browserTree(ctx, env, workdir)
		}
		script, note := checkScript(command, r.touches(ctx, env, workdir, a.Vars["base_commit"], "magi/web/"), browser, tree)
		if note != "" {
			r.note(ctx, st, note)
		}
		var err error
		if res, err = r.exec(ctx, env, workdir, script+" 2>&1", 30*60000); err != nil {
			return Result{}, err
		}
		output = string(res.Stdout) + string(res.Stderr)
		if res.ExitCode == 0 && !res.TimedOut {
			// The name of the files after the command: a command can write files.
			if tree := r.treeOf(ctx, env, workdir); tree != "" {
				done = checkRecord{Tree: tree, Output: output}
				r.saveResume(env, "check", done)
			}
		}
	}
	art, err := r.Magi.PutArtifact(ctx, magiapi.RunnerPutArtifactRequest{Step: st, MediaType: "text/plain", Body: []byte(output),
		Labels: map[string]string{"kind": "check-output"}})
	if err != nil {
		return Result{}, fmt.Errorf("store check output: %w", err)
	}
	if (res.ExitCode != 0 || res.TimedOut) && environmentLine(output) != "" {
		// The environment broke the check, not the change: another work round
		// cannot fix it, and it must not count toward give-up. A person
		// decides: run the check again, resume, or reject.
		line := environmentLine(output)
		r.report(ctx, st, "normal", "Task blocked", "The checks failed because of the environment, not the change: "+line+
			". The work is kept. Decide on the task: check runs the checks again.")
		return Result{Outcome: "blocked", Outputs: map[string]string{"check.output": art.Digest, "check.blocked": line,
			"check_output": compose.ShownCheckOutput(output, 6000), "apprentice.blocked": "true"}}, nil
	}
	attempts, _ := strconv.Atoi(a.Vars["check.attempts"])
	attempts++
	// A check that ran on its own terms ends a blocked state: the next round
	// gets the review comment, not an old comment of a blocked decision.
	out := map[string]string{"check.output": art.Digest, "check.attempts": strconv.Itoa(attempts), "apprentice.blocked": ""}
	failed := func(why string) (Result, error) {
		out["check_output"] = why
		if a.Vars["apprentice.guard_stop"] == "true" {
			// The work round ended in a loop or a stall, not with a finish. One more
			// round of the same model has a small chance: the backup step of
			// Magi starts a round with the backup model, or a person decides.
			out["apprentice.blocked"] = "true"
			r.keepWork(ctx, a, st, out)
			return Result{Outcome: "guard-stop", Outputs: out}, nil
		}
		if attempts >= maxCheckAttempts {
			// The backup step of Magi starts a round with the backup model,
			// or it stops the task and tells the person.
			out["task.result"] = "gave-up"
			r.keepWork(ctx, a, st, out)
			return Result{Outcome: "give-up", Outputs: out}, nil
		}
		r.post(ctx, st, fmt.Sprintf("The checks failed (attempt %d of %d, %s). I sent the output back to the apprentice.", attempts, maxCheckAttempts, exitText(res)))
		return Result{Outcome: "fail-checks", Outputs: out}, nil
	}
	if res.ExitCode != 0 || res.TimedOut {
		return failed(compose.ShownCheckOutput(output, 6000))
	}
	w := r.Boxes.Work(env)
	if err := r.writeFile(ctx, env, w+"/commit-message", []byte(compose.CommitMessage(a.Vars))); err != nil {
		return Result{}, err
	}
	res, err = r.exec(ctx, env, workdir, fmt.Sprintf(`set -e
git add -A
if git diff --cached --quiet; then echo NO_CHANGES; else git commit -q -F %[3]s/commit-message; fi
git bundle create -q %[3]s/out.bundle %[1]s..%[2]s 2>/dev/null || echo EMPTY_BUNDLE
git rev-parse HEAD`, a.Vars["base_commit"], branch, shellQuote(w)), 120000)
	if err != nil {
		return Result{}, err
	}
	if res.ExitCode != 0 {
		return Result{}, fmt.Errorf("commit failed: %s", tail(string(res.Stdout)+string(res.Stderr), 2000))
	}
	if strings.Contains(string(res.Stdout), "EMPTY_BUNDLE") {
		return failed("The checks passed, but no files changed. Make the requested change.")
	}
	bundle, err := r.readFile(ctx, env, w+"/out.bundle", 64<<20)
	if err != nil {
		return Result{}, err
	}
	if _, err := r.Source.PushBundle(sourceCtx(ctx), sourceapi.PushBundleRequest{Repo: name, Bundle: bundle, Force: ptr(true)}); err != nil {
		return Result{}, fmt.Errorf("store branch: %w", err)
	}
	diff, err := r.Source.Diff(sourceCtx(ctx), sourceapi.DiffRequest{Repo: name, Base: a.Vars["base_commit"], Head: branch, MaxBytes: ptr(uint64(4 << 20))})
	if err != nil {
		return Result{}, err
	}
	patch, err := r.Magi.PutArtifact(ctx, magiapi.RunnerPutArtifactRequest{Step: st, MediaType: "text/x-diff", Body: []byte(diff.Patch),
		Labels: map[string]string{"kind": "patch"}})
	if err != nil {
		return Result{}, err
	}
	files, _ := json.Marshal(diff.Files)
	out["head_commit"] = lastLine(string(res.Stdout))
	out["patch"], out["patch.files"] = patch.Digest, string(files)
	// The checked change replaces the patch of a round that stopped.
	out["work.patch"], out["work.patch.files"] = "", ""
	out["check_output"], out["check.attempts"] = "", "0"
	// The pull request gets the line from this var; "" removes the line of
	// an earlier round.
	own := r.ownCheck(ctx, env, workdir, a.Vars["base_commit"], command, diff.Files)
	out["check.own"] = own
	ownNote := ""
	if own != "" {
		ownNote = "\n\n" + own
	}
	rebase, err := r.rebaseNote(ctx, a, st, out)
	if err != nil {
		return Result{}, err
	}
	hint := ""
	if len(r.Cfg.Checker.Command) > 0 {
		var must, edge string
		var err error
		if c := done.Checker; c != nil {
			r.note(ctx, st, "Checks passed. The checker read these files before; it does not read them again.")
			if must, edge = c.Must, c.Edge; c.Err != "" {
				err = errors.New(c.Err)
			}
		} else {
			r.note(ctx, st, "Checks passed. The checker started.")
			must, edge, err = r.checkerFindings(ctx, a, st, env, workdir, w, diff.Patch)
			// A checker that stopped with the step (the runner stops) did
			// not read the change: its error is not a result to keep.
			if done.Tree != "" && ctx.Err() == nil {
				done.Checker = &checkerRecord{Must: must, Edge: edge}
				if err != nil {
					done.Checker.Err = err.Error()
				}
				r.saveResume(env, "check", done)
			}
		}
		if edge != "" {
			edge = "\n\nThe checker also names these smaller defects (unusual inputs, weak tests):\n" + edge
		}
		switch {
		case err != nil:
			// The checker is a help, not a gate: its failure does not stop the task.
			r.Log.Warn("checker", "run", a.Run, "err", err)
			hint = "\n\nThe checker failed: " + err.Error()
		case must == "":
			out["checker.verdict"] = "approve"
			hint = "\n\nThe checker found no defect in the requirements of the task." + edge
		case a.Vars["checker.rounds"] == "" || a.Vars["checker.for"] != commentMark(a.Vars):
			// The apprentice gets the findings one time for each comment of
			// a person. The mark is kept, so the next pass goes to the review
			// of a person. A new review comment starts a new round: without
			// it, the person who sent the change back must also find that
			// the apprentice did not do the items of the comment.
			out["checker.verdict"], out["checker.rounds"], out["checker.for"] = "revise", "1", commentMark(a.Vars)
			out["check_output"] = "The check command passed. A checker then read the change and ran tests of its own on it. " +
				"It found these defects. Correct each one and add a test for it. If a finding is wrong, " +
				"tell why in the finish summary.\n\n" + must
			r.post(ctx, st, "The checks passed. The checker found defects; I sent them back to the apprentice.")
			return Result{Outcome: "fail-checks", Outputs: out}, nil
		default:
			out["checker.verdict"] = "revise"
			hint = "\n\nThe checker still finds these defects after one round of corrections:\n" + must + edge
		}
	}
	if out["checker.verdict"] == "" && a.Vars["checker.rounds"] != "" && a.Vars["checker.for"] == commentMark(a.Vars) {
		// The checker sent its findings back, the worker answered them, and
		// the checker did not read the change again. The findings are not
		// open, and the answer is not a clean pass of the checker.
		out["checker.verdict"], out["checker.answered"] = "answered", a.Vars["work.round"]
	}
	// reviewed: a reader other than the apprentice found no defect, or the
	// runner has no such reader.
	reviewed := len(r.Cfg.Checker.Command) == 0 || out["checker.verdict"] == "approve"
	if r.reviewModel(a.Vars) != "" {
		var verdict, sum string
		if rv := done.Review; rv != nil {
			r.note(ctx, st, "Checks passed. The model review read these files before; it does not read them again.")
			verdict, sum = rv.Verdict, rv.Summary
		} else {
			r.note(ctx, st, "Checks passed. The model review started.")
			var cost float64
			verdict, sum, cost = r.modelReview(ctx, a, own)
			if cost > 0 {
				r.noteCost(ctx, st, fmt.Sprintf("The model review ended (cost $%.3f).", cost), &cost)
			}
			if done.Tree != "" && ctx.Err() == nil {
				done.Review = &reviewRecord{Verdict: verdict, Summary: sum}
				r.saveResume(env, "check", done)
			}
		}
		// The findings of the checker stay in the review request, and its
		// verdict stays in force: the model review adds to them.
		out["review.model_verdict"] = verdict
		hint += "\n\n" + sum
		reviewed = reviewed && verdict == "approve"
	}
	hint += rebase
	gate, why := gateOf(a.Vars), ""
	if gate == GateCI && !reviewed {
		// The checks of the pull request do not read the change. When the
		// checker did not approve it, a person reads it.
		gate, why = GateReview, "The checker did not approve the change, so the checks are not the only gate: a person reviews the pull request."
	}
	out["gate"] = gate
	if gate != GateTask {
		// The findings go into the pull request, for the person who reads it.
		out["gate.findings"] = cut(strings.TrimSpace(hint), 6000)
		if why != "" {
			why = " " + why
		}
		r.note(ctx, st, "Checks passed. The change goes to a pull request (gate: "+gate+").")
		r.report(ctx, st, "low", "Checks passed", fmt.Sprintf("The checks passed for %q. I open a pull request for the change.%s%s%s", a.Vars["title"], why, ownNote, hint))
		return Result{Outcome: "gated", Outputs: out}, nil
	}
	review := fmt.Sprintf("The checks passed. The change on %s is ready for your review: approve, revise with a comment, or reject.", branch)
	if base := a.Vars["base"]; base != "" {
		// An eval run never merges: the grade of the eval decides, so the
		// reviewer must not approve it.
		review = fmt.Sprintf("The checks passed. This is an eval run (base %s): it ends at review and never merges, and its environment is released. Reject it after the grade. The change on %s is ready for your review.", base, branch)
		r.note(ctx, st, "Eval run (base "+base+"): it ends at review; approve and revise are refused, and the runner releases its environment.")
	}
	// The check can pass when a reader found defects (after its one round of
	// corrections), or when the worker answered the findings of the checker
	// and the checker did not read the change again. The last note tells it,
	// so that a person who reads the task and the coding eval
	// (evals/coding/run.py) do not see a clean pass or an open defect.
	readers := ""
	if v := compose.ReaderVerdicts(out); v != "" {
		readers = " Readers of the change: " + v + "."
	}
	r.note(ctx, st, "Checks passed."+readers+" Waiting for review.")
	r.report(ctx, st, "normal", "Ready for review", review+ownNote+hint)
	return Result{Outcome: "pass", Outputs: out}, nil
}

// rebaseNote gives the part of the review request after a merge conflict
// (compose.RebaseNote), and keeps the range diff as an artifact
// (rebase.range_diff). The rebase is done when its checks pass: a later
// work round gets no brief.
func (r *Runner) rebaseNote(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep, out map[string]string) (string, error) {
	if a.Vars["conflict.brief"] != "" {
		out["conflict.brief"], out["task.result"] = "", ""
	}
	if a.Vars["conflict.approved_head"] == "" {
		return "", nil
	}
	res, err := r.exec(ctx, a.Vars["environment"], a.Vars["workdir"], compose.RangeDiffScript(a.Vars), 120000)
	if err == nil && res.ExitCode != 0 {
		err = errors.New(tail(string(res.Stdout)+string(res.Stderr), 500))
	}
	if err == nil {
		d, err := r.Magi.PutArtifact(ctx, magiapi.RunnerPutArtifactRequest{Step: st, MediaType: "text/x-diff", Body: res.Stdout,
			Labels: map[string]string{"kind": "range-diff"}})
		if err != nil {
			return "", fmt.Errorf("store range diff: %w", err)
		}
		out["rebase.range_diff"] = d.Digest
	}
	return compose.RebaseNote(a.Vars, string(res.Stdout), err), nil
}

// checkerFindings runs the checker on the tree of the branch. It gives the
// findings about the requirements of the task and the other findings, each
// as a list, "" for none.
func (r *Runner) checkerFindings(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep, env, workdir, w, patch string) (must, edge string, err error) {
	history := r.treeHistory(ctx, a, st)
	res, err := r.exec(ctx, env, workdir, "git archive --format=tar.gz -o "+shellQuote(w+"/tree.tgz")+" HEAD", 120000)
	if err != nil {
		return "", "", err
	}
	if res.ExitCode != 0 {
		return "", "", fmt.Errorf("archive of the tree: %s", tail(string(res.Stdout)+string(res.Stderr), 300))
	}
	tree, err := r.readFile(ctx, env, w+"/tree.tgz", 64<<20)
	if err != nil {
		return "", "", err
	}
	c, err := r.runChecker(ctx, a, tree, patch, history)
	if err != nil {
		return "", "", err
	}
	return c.text("requirement"), c.text("edge"), nil
}

// checkerNewerMax is the most commits of the default branch that the
// checker prompt lists.
const checkerNewerMax = 50

// treeHistory is the part of the checker prompt about the base of the tree
// and the commits of the newest default branch that the tree does not
// have (compose.CheckerBaseNote). A failure to read the default branch
// does not stop the checker: the note then says so.
func (r *Runner) treeHistory(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) string {
	def, up, err := r.fetchDefault(ctx, a, st)
	if err != nil {
		return compose.CheckerBaseNote(a.Vars["default_branch"], a.Vars["base_commit"], "", tail(err.Error(), 300))
	}
	res, err := r.exec(ctx, a.Vars["environment"], a.Vars["workdir"], fmt.Sprintf(`set -e
n=$(git rev-list --count HEAD..%[1]s)
git log --no-color --format='%%h %%s' --max-count=%[2]d HEAD..%[1]s
if [ "$n" -gt %[2]d ]; then echo "(and $((n - %[2]d)) older commits)"; fi`, shellQuote(up), checkerNewerMax), 60000)
	if err == nil && res.ExitCode != 0 {
		err = errors.New(tail(string(res.Stdout)+string(res.Stderr), 300))
	}
	if err != nil {
		return compose.CheckerBaseNote(def, a.Vars["base_commit"], "", err.Error())
	}
	return compose.CheckerBaseNote(def, a.Vars["base_commit"], string(res.Stdout), "")
}

// merge puts the reviewed branch onto the newest upstream commit in the
// sandbox (a rebase: the history stays a line, which a forge that permits
// only rebase merges can take, and a push is a fast-forward) and builds
// the release there. The mirror's default branch does
// not change until publish, so an unreleased merge is never pushed.
func (r *Runner) merge(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (Result, error) {
	env, workdir, branch, name := a.Vars["environment"], a.Vars["workdir"], a.Vars["branch"], a.Vars["repo"]
	_, repo, err := r.repo(a)
	if err != nil {
		return Result{}, err
	}
	sync, err := r.Source.Sync(sourceCtx(ctx), sourceapi.SyncRequest{Repo: name})
	if err != nil {
		return Result{}, err
	}
	bundle, err := r.Source.Bundle(sourceCtx(ctx), sourceapi.BundleRequest{Repo: name, Refs: []string{repo.DefaultBranch}})
	if err != nil {
		return Result{}, err
	}
	w := r.Boxes.Work(env)
	if err := r.writeFile(ctx, env, w+"/upstream.bundle", bundle.Bundle); err != nil {
		return Result{}, err
	}
	// The checked commit, not the branch: after a conflict, the branch has
	// the newest default branch, and a second attempt of this step must
	// merge the change again. -f drops what such an attempt left.
	head := firstNonEmpty(a.Vars["head_commit"], branch)
	res, err := r.exec(ctx, env, workdir, fmt.Sprintf(`set -e
git fetch -q %[4]s/upstream.bundle +refs/heads/%[1]s:refs/remotes/upstream/%[1]s
git checkout -q -f -B %[3]s %[2]s
if ! git rebase -q refs/remotes/upstream/%[1]s; then git rebase --abort; echo MERGE_CONFLICT; exit 0; fi
git rev-parse HEAD`, repo.DefaultBranch, shellQuote(head), candidate(a.Run), shellQuote(w)), 120000)
	if err != nil {
		return Result{}, err
	}
	if res.ExitCode != 0 {
		return Result{}, fmt.Errorf("merge onto the newest %s (upstream %.12s): %s", repo.DefaultBranch, sync.UpstreamCommit, tail(string(res.Stdout)+string(res.Stderr), 2000))
	}
	if strings.Contains(string(res.Stdout), "MERGE_CONFLICT") {
		// The work round after the conflict works on the newest default
		// branch with the change applied as far as it applies.
		res, err := r.exec(ctx, env, workdir, compose.ConflictScript(a.Vars["base_commit"], head, branch, "refs/remotes/upstream/"+repo.DefaultBranch, w+"/approved.patch", compose.ApprovedRef), 120000)
		if err != nil {
			return Result{}, err
		}
		if res.ExitCode != 0 {
			return Result{}, fmt.Errorf("prepare the rebase after the conflict: %s", tail(string(res.Stdout)+string(res.Stderr), 2000))
		}
		c := compose.MergeConflict(a.Vars, repo.DefaultBranch, string(res.Stdout))
		r.report(ctx, st, "normal", c.Title, c.Text)
		return Result{Outcome: c.Outcome, Outputs: c.Outputs}, nil
	}
	commit := lastLine(string(res.Stdout))
	// The approved change is on the default branch now: a later review
	// is not a review of a rebase.
	out := map[string]string{"merge.commit": commit, "conflict.approved_base": "", "conflict.approved_head": ""}
	r.note(ctx, st, "Merged as "+commit)
	// The merge leaves as a bundle, so that any runner that can push
	// publishes it.
	res, err = r.exec(ctx, env, workdir, fmt.Sprintf("set -e\ngit bundle create -q %s/merged.bundle refs/remotes/upstream/%s..%s",
		shellQuote(w), repo.DefaultBranch, candidate(a.Run)), 120000)
	if err != nil || res.ExitCode != 0 {
		return Result{}, fmt.Errorf("bundle merge: %v %s", err, tail(string(res.Stderr), 1000))
	}
	mb, err := r.readFile(ctx, env, w+"/merged.bundle", 64<<20)
	if err != nil {
		return Result{}, err
	}
	md, err := r.Magi.PutArtifact(ctx, magiapi.RunnerPutArtifactRequest{Step: st, MediaType: "application/x-git-bundle", Body: mb,
		Labels: map[string]string{"kind": "merge-bundle", "commit": commit}})
	if err != nil {
		return Result{}, fmt.Errorf("upload merge: %w", err)
	}
	out["merge.bundle"] = md.Digest
	if repo.Build {
		// The rebuild at pr-release starts from the newest default branch:
		// only this step has the merged change against its base. Each merge
		// sets the variable, so a rebase of a retry replaces it.
		res, err = r.exec(ctx, env, workdir, compose.DockerfileDiffScript("refs/remotes/upstream/"+repo.DefaultBranch, commit), 60000)
		if err != nil || res.ExitCode != 0 || res.Truncated {
			return Result{}, fmt.Errorf("diff of the Dockerfiles: %v %s", err, tail(string(res.Stderr), 1000))
		}
		hand := compose.HandBuilds(string(res.Stdout))
		out[compose.HandBuildVar] = strings.Join(hand, ",")
		if len(hand) > 0 {
			r.note(ctx, st, "The change changes the Dockerfile of "+strings.Join(hand, ", ")+" in more than its COPY lines. The release leaves it to a person.")
		}
	}
	if repo.Build && !r.approved() {
		r.note(ctx, st, "No release build of the merged change: "+notApprovedLine+".")
	} else if repo.Build {
		if failed, err := r.buildRelease(ctx, a, env, workdir, commit, "the merged change", "Nothing was released or published.", st, out); failed != nil || err != nil {
			return deref(failed), err
		}
	}
	r.buildApp(ctx, env, workdir, "refs/remotes/upstream/"+repo.DefaultBranch, commit, st, out)
	r.report(ctx, st, "low", "Merged", fmt.Sprintf("I merged %s onto the newest %s as %.12s.", branch, repo.DefaultBranch, commit))
	out["task.result"] = "merged"
	return Result{Outcome: "done", Outputs: out}, nil
}

// buildRelease builds magi-server, the services that the change touches,
// the render of the deploy manifests, the runner packages, and the
// inference host packages when the change touches the inference host
// (compose.InferenceChanged), from the checkout at commit, and uploads them
// (build.binary, build.service.<name>, build.services, build.render, the
// packages).
// A failed build gives the result "build-failed"; nothing tells what was
// not done.
func (r *Runner) buildRelease(ctx context.Context, a magiapi.RunnerAssignment, env, workdir, commit, from, nothing string, st magiapi.RunnerStep, out map[string]string) (*Result, error) {
	w := r.Boxes.Work(env)
	failed := func(what, why string) *Result {
		r.report(ctx, st, "normal", "Release failed", what+" "+nothing)
		out["release.output"] = tail(why, 4000)
		out["release.cause"] = strings.ToLower(what[:1]) + what[1:]
		out["task.result"] = "build-failed"
		return &Result{Outcome: "build-failed", Outputs: out}
	}
	r.note(ctx, st, "Building magi-server from "+from+".")
	res, err := r.exec(ctx, env, workdir, compose.BuildScript(w), 20*60000)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return failed("The release build failed.", string(res.Stdout)+string(res.Stderr)), nil
	}
	bin, err := r.readFile(ctx, env, w+"/out/app", 64<<20)
	if err != nil {
		return nil, err
	}
	d, err := r.Magi.PutArtifact(ctx, magiapi.RunnerPutArtifactRequest{Step: st, MediaType: "application/octet-stream", Body: bin,
		Labels: map[string]string{"kind": "build", "commit": commit}})
	if err != nil {
		return nil, fmt.Errorf("upload build: %w", err)
	}
	out["build.binary"] = d.Digest
	if err := r.buildServices(ctx, a, env, workdir, commit, st, out); err != nil {
		return failed("The build of a service that the change touches failed.", err.Error()), nil
	}
	if err := r.buildRender(ctx, a, env, workdir, commit, st, out); err != nil {
		return failed("The render of the deploy manifests failed.", err.Error()), nil
	}
	if err := r.buildPackages(ctx, RunnerProgram, env, workdir, commit, st, out); err != nil {
		return failed("The runner package build failed.", err.Error()), nil
	}
	if compose.InferenceChanged(a.Vars) {
		if err := r.buildPackages(ctx, InferenceProgram, env, workdir, commit, st, out); err != nil {
			return failed("The inference host package build failed.", err.Error()), nil
		}
	}
	return nil, nil
}

// checkoutDefault checks out the newest default branch of the upstream in
// a new worktree of the repository (<work>/rebuild), with no branch, and
// gives its commit and the directory. The work directory of the task can
// have files of the merge build that a later commit adds too: a checkout
// there would fail on them.
func (r *Runner) checkoutDefault(ctx context.Context, env, workdir, name, branch string) (string, string, error) {
	if _, err := r.Source.Sync(sourceCtx(ctx), sourceapi.SyncRequest{Repo: name}); err != nil {
		return "", "", err
	}
	bundle, err := r.Source.Bundle(sourceCtx(ctx), sourceapi.BundleRequest{Repo: name, Refs: []string{branch}})
	if err != nil {
		return "", "", err
	}
	w := r.Boxes.Work(env)
	if err := r.writeFile(ctx, env, w+"/upstream.bundle", bundle.Bundle); err != nil {
		return "", "", err
	}
	dir := w + "/rebuild"
	res, err := r.exec(ctx, env, workdir, fmt.Sprintf(`set -e
git fetch -q %[2]s/upstream.bundle %[1]s
git worktree remove --force %[3]s 2>/dev/null || rm -rf %[3]s
git worktree prune
git worktree add -q --detach %[3]s %[4]s
git -C %[3]s rev-parse HEAD`, shellQuote("+refs/heads/"+branch+":refs/remotes/upstream/"+branch), shellQuote(w), shellQuote(dir), shellQuote("refs/remotes/upstream/"+branch)), 120000)
	if err != nil {
		return "", "", err
	}
	if res.ExitCode != 0 {
		return "", "", fmt.Errorf("check out %s: %s", branch, tail(string(res.Stdout)+string(res.Stderr), 1000))
	}
	return lastLine(string(res.Stdout)), dir, nil
}

// rebuild builds the release of a change from the newest default branch,
// after the pull request of the change merged there (the gates "ci" and
// "review", which release at pr-release). The build of the merge step is
// older: changes that reached the default branch after it are not in it,
// and its release would take them out of the running Magi. The task holds
// the turn of its repository (rebuild-turn), so no other change releases
// before pr-release.
func (r *Runner) rebuild(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (Result, error) {
	env, workdir, name := a.Vars["environment"], a.Vars["workdir"], a.Vars["repo"]
	_, repo, err := r.repo(a)
	if err != nil {
		return Result{}, err
	}
	if !repo.Build {
		return Result{Outcome: "skipped"}, nil
	}
	if !r.approved() {
		r.note(ctx, st, "No release build of the newest "+repo.DefaultBranch+": "+notApprovedLine+".")
		return Result{Outcome: "skipped"}, nil
	}
	commit, dir, err := r.checkoutDefault(ctx, env, workdir, name, repo.DefaultBranch)
	if err != nil {
		return Result{}, err
	}
	out := map[string]string{"rebuild.commit": commit}
	if failed, err := r.buildRelease(ctx, a, env, dir, commit, "the newest "+repo.DefaultBranch+" ("+commit[:min(12, len(commit))]+")", "Nothing was released.", st, out); failed != nil || err != nil {
		return deref(failed), err
	}
	return Result{Outcome: "done", Outputs: out}, nil
}

// buildServices builds the Go services that the change touches
// (compose.ChangedServices) from the merged change, and uploads each one.
// The release step of Magi releases them with magi-server. It sets
// build.services (the names, comma separated) and build.service.<name>
// (the artifact).
func (r *Runner) buildServices(ctx context.Context, a magiapi.RunnerAssignment, env, workdir, commit string, st magiapi.RunnerStep, out map[string]string) error {
	names := compose.ChangedServices(a.Vars)
	if len(names) == 0 {
		return nil
	}
	w := r.Boxes.Work(env)
	r.note(ctx, st, "Building the services that the change touches: "+strings.Join(names, ", ")+".")
	res, err := r.exec(ctx, env, workdir, compose.ServiceBuildScript(w, names), 20*60000)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("service build: %s", tail(string(res.Stdout)+string(res.Stderr), 3000))
	}
	var built []string
	for _, l := range strings.Split(string(res.Stdout), "\n") {
		n, ok := strings.CutPrefix(strings.TrimSpace(l), "BUILT ")
		if !ok {
			continue
		}
		bin, err := r.readFile(ctx, env, w+"/out/svc-"+n, 64<<20)
		if err != nil {
			return err
		}
		d, err := r.Magi.PutArtifact(ctx, magiapi.RunnerPutArtifactRequest{Step: st, MediaType: "application/octet-stream", Body: bin,
			Labels: map[string]string{"kind": "build", "service": n, "commit": commit}})
		if err != nil {
			return fmt.Errorf("upload build of %s: %w", n, err)
		}
		out["build.service."+n] = d.Digest
		built = append(built, n)
	}
	out["build.services"] = strings.Join(built, ",")
	return nil
}

// buildRender renders the deploy manifests of the checkout at commit with
// the values of the installation (compose.RenderValuesVar), and uploads the
// render (build.render). The release controller applies the rendered
// objects before the image rollout, so a change that adds a primitive
// needs no manual render. With no values (an installation with no
// MAGI_RENDER_VALUES), the release rolls out images only.
func (r *Runner) buildRender(ctx context.Context, a magiapi.RunnerAssignment, env, workdir, commit string, st magiapi.RunnerStep, out map[string]string) error {
	values := a.Vars[compose.RenderValuesVar]
	if values == "" {
		r.note(ctx, st, "No render of the deploy manifests: Magi sent no values (MAGI_RENDER_VALUES). The release rolls out images only.")
		return nil
	}
	w := r.Boxes.Work(env)
	if err := r.writeFile(ctx, env, w+"/render-values.env", []byte(values)); err != nil {
		return err
	}
	res, err := r.exec(ctx, env, workdir, compose.RenderScript(w), 120000)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("render: %s", tail(string(res.Stdout)+string(res.Stderr), 3000))
	}
	if !strings.Contains(string(res.Stdout), "RENDERED") {
		r.note(ctx, st, "No render of the deploy manifests: this tree has no deploy/render.py --release. The release rolls out images only.")
		return nil
	}
	body, err := r.readFile(ctx, env, w+"/out/render.json", 16<<20)
	if err != nil {
		return err
	}
	d, err := r.Magi.PutArtifact(ctx, magiapi.RunnerPutArtifactRequest{Step: st, MediaType: "application/json", Body: body,
		Labels: map[string]string{"kind": "build", "part": "render", "commit": commit}})
	if err != nil {
		return fmt.Errorf("upload the render: %w", err)
	}
	out["build.render"] = d.Digest
	return nil
}

// publish pushes the merged commit to the upstream with this machine's Git
// credentials. It runs only after the release stayed healthy (or when
// there is no release). It needs no environment: the merge comes as a
// bundle, so this runner need not be the one that did the work.
func (r *Runner) publish(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (Result, error) {
	name, commit := a.Vars["repo"], a.Vars["merge.commit"]
	_, repo, err := r.repo(a)
	if err != nil {
		return Result{}, err
	}
	if !repo.Publish {
		return Result{}, fmt.Errorf("runner %s does not publish %s", r.Cfg.Name, name)
	}
	if repo.PullRequests {
		return r.proposePR(ctx, a, st, repo)
	}
	if _, err := r.Source.Sync(sourceCtx(ctx), sourceapi.SyncRequest{Repo: name}); err != nil {
		return Result{}, err
	}
	mb, err := r.Magi.GetArtifact(ctx, magiapi.RunnerGetArtifactRequest{Step: st, Digest: a.Vars["merge.bundle"]})
	if err != nil {
		return Result{}, fmt.Errorf("get merge bundle: %w", err)
	}
	// Store the merge as candidate/<run>, then fast-forward the default
	// branch to it. If the upstream moved since the merge, the released
	// commit is not the one to publish: stop and say so.
	if _, err := r.Source.PushBundle(sourceCtx(ctx), sourceapi.PushBundleRequest{Repo: name, Bundle: mb.Body, Force: ptr(true)}); err != nil {
		return Result{}, fmt.Errorf("store merge: %w", err)
	}
	m, err := r.Source.Merge(sourceCtx(ctx), sourceapi.MergeRequest{Repo: name, Source: commit, Target: repo.DefaultBranch, FastForwardOnly: ptr(true)})
	if err != nil {
		return Result{}, err
	}
	if !m.Merged {
		r.report(ctx, st, "normal", "Not pushed", fmt.Sprintf("The upstream %s moved after the release, so I did not push. The released commit is %.12s.", repo.DefaultBranch, commit))
		return Result{Outcome: "rejected", Outputs: map[string]string{"publish.error": "upstream moved"}}, nil
	}
	p, err := r.Source.Publish(sourceCtx(ctx), sourceapi.PublishRequest{Repo: name})
	if err != nil {
		return Result{}, err
	}
	if !p.Pushed {
		r.report(ctx, st, "normal", "Push failed", "I could not push to the upstream: "+deref(p.Message))
		return Result{Outcome: "rejected", Outputs: map[string]string{"publish.error": deref(p.Message)}}, nil
	}
	r.report(ctx, st, "low", "Done", fmt.Sprintf("The release stayed healthy, so runner %s pushed %.12s to the upstream %s.", r.Cfg.Name, p.Commit, repo.DefaultBranch))
	return Result{Outcome: "done", Outputs: map[string]string{"publish.commit": p.Commit, "task.result": "published"}}, nil
}

// buildPackages builds the packages of a program of the fleet (runner,
// inference host) from the merged change in the sandbox and uploads them.
// The rollout step makes them the release of the program after the change
// is published. It sets <program>.version and <program>.packages (JSON,
// "<os>/<arch>" -> artifact).
func (r *Runner) buildPackages(ctx context.Context, p Program, env, workdir, commit string, st magiapi.RunnerStep, out map[string]string) error {
	w := r.Boxes.Work(env)
	r.note(ctx, st, "Building the "+p.Name+" packages.")
	res, err := r.exec(ctx, env, workdir, fmt.Sprintf("set -e\ncd magi && GOWORK=off go run ./cmd/runner-package -program %[1]s -src .. -out %[2]s/out/%[1]s",
		shellQuote(p.Name), shellQuote(w)), 30*60000)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("%s%s", res.Stdout, res.Stderr)
	}
	version := commit
	if len(version) > 12 {
		version = version[:12]
	}
	pk := map[string]string{}
	for _, pl := range p.Platforms {
		goos, arch, _ := strings.Cut(pl, "/")
		b, err := r.readFile(ctx, env, fmt.Sprintf("%s/out/%s/%s", w, p.Name, p.File(goos, arch)), 128<<20)
		if err != nil {
			return err
		}
		d, err := r.Magi.PutArtifact(ctx, magiapi.RunnerPutArtifactRequest{Step: st, MediaType: "application/gzip", Body: b,
			Labels: map[string]string{"kind": p.Name + "-package-build", "version": version, "os": goos, "arch": arch}})
		if err != nil {
			return fmt.Errorf("upload %s package %s: %w", p.Name, pl, err)
		}
		pk[pl] = d.Digest
	}
	b, _ := json.Marshal(pk)
	out[p.Name+".version"], out[p.Name+".packages"] = version, string(b)
	return nil
}

func (r *Runner) cleanup(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (Result, error) {
	if env := a.Vars["environment"]; env != "" && r.Boxes.Exists(env) {
		if err := r.removeBox(env); err != nil {
			r.Log.Warn("remove environment", "env", env, "err", err)
		}
	}
	result := a.Vars["task.result"]
	if result == "" {
		result = "rejected"
		r.report(ctx, st, "low", "Rejected", "The change was rejected. I removed the environment. The branch stays for reference.")
	}
	return Result{Outcome: "done", Outputs: map[string]string{"task.result": result}}, nil
}

// candidate is the branch that holds the merged, released change of a run.
// shellQuote quotes s for sh.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func candidate(run string) string { return "candidate/" + run }

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// exitText describes how a command ended.
func exitText(r executionapi.ExecResult) string {
	if r.TimedOut {
		return "timed out"
	}
	return fmt.Sprintf("exit status %d", r.ExitCode)
}
