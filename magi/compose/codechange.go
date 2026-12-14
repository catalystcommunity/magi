package compose

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
	sourceapi "github.com/catalystcommunity/magi/primitives/source/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// CodeChange is the workflow for one change to a repository.
//
// The environment never receives Git credentials. Code enters it as a
// bundle from the source service and leaves it as a bundle of the task
// branch, both through the execution file API.
const CodeChange = "code-change"

const maxCheckAttempts = 3

// codeChangeDefinition returns the code-change workflow. With runners,
// the steps that use the environment or the repository run on the runner
// of the run (queues runner.${runner}.<step>), and publish runs on the
// runner that can push (runner.${publisher}.publish). Magi keeps the
// review, the release, and the rollout of new runner releases.
func codeChangeDefinition(runners bool) workflowapi.Definition {
	task := func(id, queue string, next map[string]string, attempts uint64) workflowapi.Step {
		if runners {
			switch id {
			case "release", "pr-release", "rollout", "backup", "merge-turn", "rebuild-turn", "retry-turn":
			case "publish", "pr-check", "deploy", "keep":
				queue = "runner.${publisher}." + id
			default:
				queue = "runner.${runner}." + id
			}
		}
		return workflowapi.Step{Id: id, Kind: "task", Queue: ptr(queue), Next: next, MaxAttempts: ptr(attempts)}
	}
	// The deployment of a repository that Magi does not deploy (deploy) is
	// a step of a runner: without runners the task ends at the rollout.
	afterRollout := "cleanup"
	// After a failed release of a merged change, the keep step of the
	// publishing runner pushes the merged commit to the branch magi/<run>
	// of the forge (retry.go). Without runners there is no forge push.
	failedRelease := "cleanup"
	if runners {
		afterRollout, failedRelease = "deploy", "keep"
	}
	d := workflowapi.Definition{
		Name:        CodeChange,
		Description: ptr("An apprentice changes a repository in an environment. Checks run, the gate of the repository approves the change (a person, or the checks of a pull request), and Magi merges."),
		Start:       "prepare",
		Steps: []workflowapi.Step{
			task("prepare", "magi.prepare", map[string]string{"done": "work"}, 2),
			// "environment": the check of the environment failed before the
			// apprentice started (a runner). No model did work, so a person
			// decides at once.
			task("work", "apprentice", map[string]string{"done": "check", "blocked": "backup", "environment": "blocked"}, 2),
			// The model of the run could not finish the change: a guard ended
			// a run that went wrong, or the checks failed too many times. One
			// time for each run, Magi starts a work round with the backup model
			// of the catalog (backup.go). Else a person decides (blocked), or
			// the task stops (give-up).
			task("backup", "magi.backup", map[string]string{"work": "work", "blocked": "blocked", "give-up": "cleanup"}, 2),
			// The apprentice stopped without a result that the check can judge:
			// the model endpoint or its money is gone, or a guard ended a run
			// that went wrong (a loop, no progress, stalled thinking). The work
			// stays in the environment. A check failure here would start
			// another work round, so a person decides first.
			{Id: "blocked", Kind: "human", Prompt: ptr("The apprentice stopped (apprentice.status, apprentice.summary, apprentice.error), the environment broke the checks (check.blocked), or the merge met a conflict too many times (conflict.rounds, conflict.files). Resume to start another work round (the comment goes to the apprentice), check to run the checks on the work as it is, or reject."),
				Outcomes: []string{"resume", "check", "reject"}, Next: map[string]string{"resume": "work", "check": "check", "reject": "cleanup"}},
			// "guard-stop": the work round ended in a loop or a stall, and the
			// checks failed on the change that it left.
			// "gated": the gate of the change is not the review step of the
			// task (the var "gate": "ci" or "review"). The change goes to a
			// pull request with no decision of a person here, and the checks
			// or a review of that pull request approve it.
			task("check", "magi.check", map[string]string{"pass": "review", "gated": "merge-turn", "fail-checks": "work", "give-up": "backup", "guard-stop": "backup", "blocked": "blocked"}, 2),
			{Id: "review", Kind: "human", Prompt: ptr("Read the change and the check results. Approve to merge, revise to send it back to the apprentice with a comment, or reject."),
				Outcomes: []string{"approve", "revise", "reject"}, Next: map[string]string{"approve": "merge-turn", "revise": "work", "reject": "cleanup"}},
			// One change of a repository at a time from its merge to the
			// default branch (mergeturn.go). "wait": another change holds the
			// repository (merge.after).
			task("merge-turn", "magi.merge-turn", map[string]string{"go": "merge", "wait": "merge-wait"}, 3),
			{Id: "merge-wait", Kind: "human", Prompt: ptr("Another task of this repository (merge.after) is between its merge and the default branch. This change merges after it. Magi looks again in one minute. No decision is necessary. stop: Magi stops this task."),
				Outcomes: []string{"check", "stop"}, WaitMs: ptr(uint64(60 * 1000)), TimeoutOutcome: ptr("check"),
				Next: map[string]string{"check": "merge-turn", "stop": "cleanup"}},
			// "conflict": other tasks merged first and changed the same code.
			// The merge step put the newest default branch in the work
			// directory with the change applied as far as it applies, and a
			// work round rebases the change (conflict.go). The rebased change
			// can differ from the approved one, so it goes through the check
			// and the review again. "blocked": the task had
			// MaxConflictRounds such rounds, and a person decides. A run of
			// an older revision of this definition still ends at a conflict.
			task("merge", "magi.merge", map[string]string{"done": "release", "conflict": "work", "blocked": "blocked", "build-failed": failedRelease}, 2),
			task("release", "magi.release", map[string]string{"done": "publish", "skipped": "publish", "build-failed": failedRelease, "rolled-back": failedRelease, "fail": failedRelease}, 3),
			// Only a change that released and stayed healthy (or that has
			// no release) goes to the upstream.
			// A runner with pull_requests opens a pull request instead
			// ("proposed"). A person approved the change at the review step,
			// or its gate is the checks: Magi merges the pull request when
			// the checks are green. "awaits-review": the gate is a review on
			// GitHub, so the task waits for it (pr-wait).
			task("publish", "magi.publish", map[string]string{"done": "rollout", "skipped": "cleanup", "rejected": "cleanup", "proposed": "pr-merge", "awaits-review": "pr-wait"}, 3),
			// Runners update to a published change that built new packages.
			task("rollout", "magi.rollout", map[string]string{"done": afterRollout, "skipped": afterRollout, "fail": afterRollout}, 3),
			// The CI of a repository can deploy a merged change (Repo.Deploy
			// of the runner). The publishing runner looks for the proof of
			// the deployment each 2 minutes, and the person learns the
			// result. "skipped": the repository has no such deployment.
			task("deploy", "magi.deploy", map[string]string{"done": "cleanup", "skipped": "cleanup", "failed": "cleanup", "timeout": "cleanup", "pending": "deploy-wait"}, 3),
			{Id: "deploy-wait", Kind: "human", Prompt: ptr("The change is merged. Magi waits for its deployment and looks again in 2 minutes. No decision is necessary. stop: Magi stops the wait."),
				Outcomes: []string{"check", "stop"}, WaitMs: ptr(uint64(2 * 60 * 1000)), TimeoutOutcome: ptr("check"),
				Next: map[string]string{"check": "deploy", "stop": "cleanup"}},
			task("cleanup", "magi.cleanup", map[string]string{}, 3),
			// The pull request waits on the forge. Each 2 minutes the
			// publishing runner checks it. The owner can also say that it
			// was merged or closed.
			{Id: "pr-wait", Kind: "human", Prompt: ptr("The pull request (pr.url) waits for a person on the forge of the repository (GitHub or VCSStar). Magi looks at it every 2 minutes. No decision is necessary here: merge or approve the pull request there to accept it, write a review or a comment there to ask for changes, close it to reject it. merge: Magi merges it there."),
				Outcomes: []string{"check", "merged", "closed", "merge"}, WaitMs: ptr(uint64(2 * 60 * 1000)), TimeoutOutcome: ptr("check"),
				Next: map[string]string{"check": "pr-check", "merged": "pr-check", "closed": "cleanup", "merge": "pr-merge"}},
			// With the gate "review", pr-check also reads the reviews of the
			// pull request. "approved": a person approved it, and Magi merges
			// it when the checks are green. "revise": a person asked for
			// changes; the review goes to the apprentice (review.comment).
			task("pr-check", "magi.pr-check", map[string]string{"merged": "rebuild-turn", "closed": "cleanup", "open": "pr-wait",
				"approved": "pr-merge", "revise": "work"}, 3),
			// A change with the gate "ci" or "review" releases a build of the
			// newest default branch (rebuild), with the turn of its
			// repository (mergeturn.go). "skip": the gate "task" released
			// before the pull request.
			task("rebuild-turn", "magi.merge-turn", map[string]string{"go": "rebuild", "wait": "rebuild-wait", "skip": "pr-release"}, 3),
			{Id: "rebuild-wait", Kind: "human", Prompt: ptr("Another task of this repository (merge.after) is between its merge and the default branch. This change releases after it. Magi looks again in one minute. No decision is necessary. stop: Magi stops this task."),
				Outcomes: []string{"check", "stop"}, WaitMs: ptr(uint64(60 * 1000)), TimeoutOutcome: ptr("check"),
				Next: map[string]string{"check": "rebuild-turn", "stop": "cleanup"}},
			task("rebuild", "magi.rebuild", map[string]string{"done": "pr-release", "skipped": "pr-release", "build-failed": "cleanup"}, 2),
			// A change with a gate other than "task" releases after the
			// merge of its pull request: nothing approved it before. For the
			// gate "task" the release step ran already, and this step skips.
			task("pr-release", "magi.release", map[string]string{"done": "rollout", "skipped": "rollout", "build-failed": "cleanup", "rolled-back": "cleanup", "fail": "cleanup"}, 3),
			// pr-merge runs in the sandbox of the task: the request goes
			// through the egress proxy, which puts in the GitHub token only
			// for a task of the engineering persona (GH_TOKEN placeholder),
			// and at the steps before only with the per-task grant
			// (githubSteps).
			// It merges only when the checks of the pull request are green.
			// "pending": a check runs; the task waits one minute (pr-ci) and
			// the step looks again. A failed check, or checks that do not
			// finish, leave the pull request to the person (pr-wait).
			task("pr-merge", "magi.pr-merge", map[string]string{"merged": "pr-check", "fail": "pr-wait", "pending": "pr-ci",
				"checks-failed": "pr-wait", "ci-timeout": "pr-wait"}, 2),
			{Id: "pr-ci", Kind: "human", Prompt: ptr("The pull request (pr.url) waits for its checks (pr.ci). Magi looks again in one minute and merges it when they are green. No decision is necessary. closed: the pull request was closed."),
				Outcomes: []string{"check", "closed"}, WaitMs: ptr(uint64(60 * 1000)), TimeoutOutcome: ptr("check"),
				Next: map[string]string{"check": "pr-merge", "closed": "cleanup"}},
		},
	}
	if !runners {
		return d
	}
	d.Steps = append(d.Steps,
		// keep runs on the publishing runner: it has the credentials of the
		// forge. It tells the person how to start the release again.
		task("keep", "magi.keep", map[string]string{"done": "cleanup", "skipped": "cleanup", "fail": "cleanup"}, 3),
		// retry-release (an operator) reopens an ended run at retry-turn.
		// The retry takes the turn of the repository like a merge, gets an
		// environment with the kept commit (retry), and then releases it
		// again ("release": the commit is a fast-forward of the newest
		// default branch) or rebases it ("merge": the default branch
		// moved). "fail": the task ends as before, and the commit stays.
		task("retry-turn", "magi.merge-turn", map[string]string{"go": "retry", "wait": "retry-wait"}, 3),
		workflowapi.Step{Id: "retry-wait", Kind: "human", Prompt: ptr("Another task of this repository (merge.after) is between its merge and the default branch. The retry of this release starts after it. Magi looks again in one minute. No decision is necessary. stop: Magi stops this task."),
			Outcomes: []string{"check", "stop"}, WaitMs: ptr(uint64(60 * 1000)), TimeoutOutcome: ptr("check"),
			Next: map[string]string{"check": "retry-turn", "stop": "cleanup"}},
		task("retry", "magi.retry", map[string]string{"release": "release", "merge": "merge", "fail": "cleanup"}, 2),
	)
	return d
}

// InstallDefinitions writes the workflow definitions that Magi uses.
func (s *System) InstallDefinitions(ctx context.Context) error {
	ctx = s.AsService(ctx)
	for _, d := range []workflowapi.Definition{codeChangeDefinition(s.Cfg.Runner != ""), investigationDefinition(s.Cfg.Runner != ""), personaTurnDefinition(), personaEventDefinition(), todoDefinition(), taskQueueDefinition()} {
		if _, err := s.Workflow.PutDefinition(ctx, d); err != nil {
			return fmt.Errorf("put definition %s: %w", d.Name, err)
		}
	}
	// Without conversation:admin the persona must exist already (an
	// operator makes it with put-persona); the workers run either way.
	if err := s.EnsurePersonas(ctx); err != nil {
		s.Log.Warn("personas", "err", err)
	}
	return nil
}

// installRetry is the time between two tries of InstallDefinitions.
var installRetry = 5 * time.Second

// Start starts the watch of Magi's own calls, installs the workflow
// definitions, and then starts the workers. The watch starts first: the
// install writes to the workflow service, and it retries while that
// service fails, and an outage of the workflow service must also be an
// incident. Start returns false when ctx ends before the workers start.
func (s *System) Start(ctx context.Context) bool {
	go s.CallWatch(ctx)
	for {
		err := s.InstallDefinitions(ctx)
		if err == nil {
			break
		}
		s.Log.Warn("install definitions", "err", err)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(installRetry):
		}
	}
	s.RunWorkers(ctx)
	return true
}

// RunWorkers starts the step workers and the librarian. Start calls it.
func (s *System) RunWorkers(ctx context.Context) {
	go s.Work(ctx, "magi.prepare", s.prepare)
	go s.Work(ctx, "magi.check", s.check)
	go s.Work(ctx, "magi.merge", s.merge)
	go s.Work(ctx, "magi.merge-turn", s.mergeTurn)
	// Without runners, Magi builds at the release step itself.
	go s.Work(ctx, "magi.rebuild", func(context.Context, workflowapi.Assignment, func(string)) (Result, error) {
		return Result{Outcome: "skipped"}, nil
	})
	go s.Work(ctx, "magi.cleanup", s.cleanup)
	go s.Work(ctx, "magi.backup", s.backup)
	go s.Work(ctx, "magi.answer", s.answer)
	go s.Work(ctx, "magi.release", clearsTurn(s.release))
	go s.Work(ctx, "magi.publish", s.publish)
	go s.Work(ctx, "magi.rollout", clearsTurn(s.rollout))
	// Persona turns of different people (or streams) run at the same
	// time; the model engine queues what it cannot run in parallel.
	for range max(1, s.Cfg.PersonaWorkers) {
		go s.Work(ctx, "magi.persona", s.personaTurn)
	}
	go s.Work(ctx, "magi.event.gate", s.eventGate)
	go s.StallCheck(ctx)
	go s.Work(ctx, "magi.todo.gate", s.todoGate)
	go s.Work(ctx, "magi.todo.remind", s.todoRemind)
	go s.Work(ctx, "magi.todo.overdue", s.todoOverdue)
	go s.Work(ctx, "magi.todo.finish", s.todoFinish)
	go s.Work(ctx, "magi.queue.next", s.queueNext)
	go s.Work(ctx, "magi.queue.start", s.queueStart)
	go s.Work(ctx, "magi.queue.look", s.queueLook)
	go s.Work(ctx, "magi.queue.finish", s.queueFinish)
	if s.Identity != nil {
		go s.grantReminders(ctx)
	}
	go s.Librarian(ctx)
	go s.HealthWatch(ctx)
	go s.SiteWatch(ctx)
}

func (s *System) exec(ctx context.Context, envID, cwd, script string, timeoutMs uint64) (executionapi.ExecResult, error) {
	return s.Execution.Exec(ctx, executionapi.ExecRequest{
		Environment: envID, Argv: []string{"bash", "-c", script}, Cwd: ptr(cwd),
		TimeoutMs: ptr(timeoutMs), MaxOutputBytes: ptr(uint64(256 << 10)),
	})
}

func (s *System) prepare(ctx context.Context, a workflowapi.Assignment, note func(string)) (Result, error) {
	repoName := a.Vars["repo"]
	if repoName == "" {
		repoName = s.Cfg.Repo
	}
	repo, err := s.Source.GetRepo(ctx, sourceapi.GetRepoRequest{Name: repoName})
	if err != nil {
		return Result{}, fmt.Errorf("repository %s: %w", repoName, err)
	}
	if st, ok := s.syncUpstream(ctx, repoName); ok {
		note("Upstream sync: " + st)
		if st == "diverged" {
			s.post(ctx, a, "The upstream and Magi's copy of "+repoName+" both have new commits. The task starts from Magi's copy; publish needs a manual merge.")
		}
	}
	note("Creating the environment.")
	envr, err := s.Execution.Create(ctx, executionapi.CreateRequest{
		Owner: ptr(a.Owner), WaitReadyMs: ptr(uint64(300000)),
		Spec: executionapi.EnvironmentSpec{
			Image: s.Cfg.EnvImage, CpuMillis: ptr(uint64(2000)), MemoryMb: ptr(uint64(4096)), DiskMb: ptr(uint64(8192)),
			Network: ptr(s.Cfg.EnvNetwork), TtlSeconds: ptr(uint64(4 * 3600)), Workdir: ptr("/work"),
			Labels: map[string]string{"magi.run": a.Run},
			Env:    s.taskEnv(a.Owner, a.Step, a.Vars, map[string]string{"GOFLAGS": "-mod=mod"}),
		},
	})
	if err != nil {
		return Result{}, fmt.Errorf("create environment: %w", err)
	}
	if envr.Status != "ready" {
		return Result{}, fmt.Errorf("environment %s is %s: %s", envr.Id, envr.Status, deref(envr.Message))
	}
	b, err := s.Source.Bundle(ctx, sourceapi.BundleRequest{Repo: repoName, Refs: []string{repo.DefaultBranch}})
	if err != nil {
		return Result{}, fmt.Errorf("bundle: %w", err)
	}
	if _, err := s.Execution.WriteFile(ctx, executionapi.WriteFileRequest{Environment: envr.Id, Path: "/work/repo.bundle", Body: b.Bundle}); err != nil {
		return Result{}, fmt.Errorf("write bundle: %w", err)
	}
	branch := "task/" + a.Run
	// A base starts the branch at an older commit of the default branch; the
	// bundle of the default branch has its history, so the clone stays the
	// same.
	checkout := ""
	if base := a.Vars["base"]; base != "" {
		if !IsCommit(base) {
			return Result{}, fmt.Errorf("base %q is not a commit (7 to 40 hex characters)", base)
		}
		checkout = " " + base
	}
	script := fmt.Sprintf(`set -e
git clone -q -b %[1]s /work/repo.bundle /work/repo
cd /work/repo
git config user.name Magi
git config user.email magi@example.local
git checkout -q -b %[2]s%[3]s
git rev-parse HEAD`, repo.DefaultBranch, branch, checkout)
	r, err := s.exec(ctx, envr.Id, "/work", script, 120000)
	if err != nil {
		return Result{}, err
	}
	if r.ExitCode != 0 {
		return Result{}, fmt.Errorf("clone failed: %s", tail(string(r.Stderr), 2000))
	}
	base := strings.TrimSpace(string(r.Stdout))
	note(fmt.Sprintf("Environment %s is ready on branch %s.", envr.Id, branch))
	// A question changes nothing: the persona said that it looks into it.
	if a.Vars["mode"] != QuestionMode {
		s.post(ctx, a, fmt.Sprintf("I started work on %q. The apprentice works on branch %s.", a.Vars["title"], branch))
	}
	return Result{Outcome: "done", Outputs: map[string]string{
		"environment": envr.Id, "workdir": "/work/repo", "branch": branch, "base_commit": base,
		"repo": repoName, "default_branch": repo.DefaultBranch,
	}}, nil
}

func (s *System) check(ctx context.Context, a workflowapi.Assignment, note func(string)) (Result, error) {
	envID, workdir, branch := a.Vars["environment"], a.Vars["workdir"], a.Vars["branch"]
	note("Running " + s.Cfg.CheckCommand)
	r, err := s.exec(ctx, envID, workdir, s.Cfg.CheckCommand+" 2>&1", 20*60000)
	if err != nil {
		return Result{}, err
	}
	output := string(r.Stdout) + string(r.Stderr)
	art, err := s.Artifacts.Put(ctx, artifactsapi.PutRequest{
		MediaType: "text/plain", Body: []byte(output), Owner: ptr(a.Owner),
		Labels: map[string]string{"kind": "check-output", "run": a.Run},
	})
	if err != nil {
		return Result{}, fmt.Errorf("store check output: %w", err)
	}
	attempts, _ := strconv.Atoi(a.Vars["check.attempts"])
	attempts++
	out := map[string]string{"check.output": art.Digest, "check.attempts": strconv.Itoa(attempts)}
	if r.ExitCode != 0 || r.TimedOut {
		out["check_output"] = ShownCheckOutput(output, 6000)
		if attempts >= maxCheckAttempts {
			// The backup step starts a round with the backup model, or it
			// stops the task and tells the person.
			out["task.result"] = "gave-up"
			return Result{Outcome: "give-up", Outputs: out}, nil
		}
		note(fmt.Sprintf("Checks failed (attempt %d). The apprentice will try again.", attempts))
		s.post(ctx, a, fmt.Sprintf("The checks failed (attempt %d of %d). I sent the output back to the apprentice.", attempts, maxCheckAttempts))
		return Result{Outcome: "fail-checks", Outputs: out}, nil
	}
	msg := CommitMessage(a.Vars)
	commit := fmt.Sprintf(`set -e
git add -A
if git diff --cached --quiet; then echo NO_CHANGES; exit 0; fi
git commit -q -F - <<'MAGI_MSG'
%s
MAGI_MSG
git bundle create -q /work/out.bundle %s..%s
git rev-parse HEAD`, msg, a.Vars["base_commit"], branch)
	r, err = s.exec(ctx, envID, workdir, commit, 120000)
	if err != nil {
		return Result{}, err
	}
	if r.ExitCode != 0 {
		return Result{}, fmt.Errorf("commit failed: %s", tail(string(r.Stdout)+string(r.Stderr), 2000))
	}
	if strings.Contains(string(r.Stdout), "NO_CHANGES") && a.Vars["head_commit"] == "" {
		out["check_output"] = "The checks passed, but no files changed. Make the requested change."
		if attempts >= maxCheckAttempts {
			out["task.result"] = "gave-up"
			return Result{Outcome: "give-up", Outputs: out}, nil
		}
		return Result{Outcome: "fail-checks", Outputs: out}, nil
	}
	if !strings.Contains(string(r.Stdout), "NO_CHANGES") {
		f, err := s.Execution.ReadFile(ctx, executionapi.ReadFileRequest{Environment: envID, Path: "/work/out.bundle", MaxBytes: ptr(uint64(16 << 20))})
		if err != nil || f.Truncated {
			return Result{}, fmt.Errorf("read bundle: %v (truncated %v)", err, f.Truncated)
		}
		if _, err := s.Source.PushBundle(ctx, sourceapi.PushBundleRequest{Repo: a.Vars["repo"], Bundle: f.Body, Force: ptr(true)}); err != nil {
			return Result{}, fmt.Errorf("push bundle: %w", err)
		}
		out["head_commit"] = strings.TrimSpace(lastLine(string(r.Stdout)))
	}
	out["check_output"] = ""
	out["check.attempts"] = "0"
	rebase, err := s.rebaseNote(ctx, a, out)
	if err != nil {
		return Result{}, err
	}
	note("Checks passed. Waiting for review.")
	review := fmt.Sprintf("The checks passed. The change on %s is ready for your review. Tell me to approve, revise with a comment, or reject, or decide in the Tasks view.%s", branch, rebase)
	if base := a.Vars["base"]; base != "" {
		// An eval run never merges: the grade of the eval decides, so the
		// reviewer must not approve it.
		review = fmt.Sprintf("The checks passed. This is an eval run (base %s): it ends at review and never merges, and its environment is released. Reject it after the grade. The change on %s is ready for your review.", base, branch)
		note("Eval run (base " + base + "): it ends at review; approve and revise are refused, and its environment is released.")
		// No step uses the environment again: the change is on the branch
		// and the check output is an artifact. The empty var tells cleanup
		// and cancel that nothing is left to remove.
		if _, err := s.Execution.Destroy(ctx, executionapi.DestroyRequest{Id: envID}); err != nil {
			s.Log.Warn("destroy environment", "env", envID, "err", err)
		} else {
			out["environment"] = ""
		}
	}
	s.report(ctx, a, "normal", "Ready for review", review)
	return Result{Outcome: "pass", Outputs: out}, nil
}

// coAuthor is a line of the git trailer form "Co-authored-by: Name <email>".
var coAuthor = regexp.MustCompile(`(?i)^\s*co-authored-by:\s*([^<>\s][^<>]*?)\s*<([^<>\s]+@[^<>\s]+)>\s*$`)

// CommitMessage gives the message of the commit of the task: the title,
// the finish summary of the apprentice, and a trailer for each
// Co-authored-by line of the instructions. The worker cannot write the
// message, so the instructions are the only way to credit a co-author.
// The check step builds the message again in each round, and the merge
// keeps it, so a revise or a rework keeps the trailers.
func CommitMessage(vars map[string]string) string {
	// trailer gives the trailer of a line, "" for a line of an other form.
	trailer := func(l string) string {
		if m := coAuthor.FindStringSubmatch(l); m != nil {
			return "Co-authored-by: " + m[1] + " <" + m[2] + ">"
		}
		return ""
	}
	var trailers []string
	seen := map[string]bool{}
	for _, l := range strings.Split(vars["instructions"], "\n") {
		if t := trailer(l); t != "" && !seen[strings.ToLower(t)] {
			seen[strings.ToLower(t)] = true
			trailers = append(trailers, t)
		}
	}
	// A summary that copies a trailer line would give it two times.
	var body []string
	for _, l := range strings.Split(vars["apprentice.summary"], "\n") {
		if t := trailer(l); t == "" || !seen[strings.ToLower(t)] {
			body = append(body, l)
		}
	}
	msg := vars["title"]
	// The indent of the first line is Markdown: only blank lines go.
	if sum := strings.Trim(strings.Join(body, "\n"), "\n"); strings.TrimSpace(sum) != "" {
		msg += "\n\n" + sum
	}
	if len(trailers) > 0 {
		msg += "\n\n" + strings.Join(trailers, "\n")
	}
	return msg
}

// WIPSubject is the subject of the commit that holds the uncommitted work
// of the tree during a rebase at the start of a work round. The runner
// makes it uncommitted work again after the rebase.
const WIPSubject = "#magi-work-in-progress#"

// MainMovedNote is the text for a work round whose task commits did not
// rebase onto the newest default branch. The tree stays on its old base
// (base), and the worker learns that the default branch moved to newBase
// and which files conflict. The worker rebases the change and resolves the
// conflicts, as in the round after a merge conflict (conflictBrief): a
// change that stays on the old base meets the same conflict at the merge
// step, and that costs a full extra round.
func MainMovedNote(defaultBranch, base, newBase string, files []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%[1]s MOVED. Commits landed on %[1]s after the base of this task (%.12[2]s). The newest %[1]s is commit %.12[3]s. "+
		"The runner tried to rebase the change of this task onto it, and the rebase met a conflict. The work directory keeps the old base. "+
		"The newest %[1]s is the ref refs/remotes/upstream/%[1]s. Read `git log %.12[2]s..refs/remotes/upstream/%[1]s` and "+
		"`git diff %.12[2]s refs/remotes/upstream/%[1]s -- <file>` for each file below.\n\n"+
		"Rebase the change onto the newest %[1]s before you do the other work of this round. Keep the intent of the change. "+
		"Keep the changes of the commits of %[1]s. Do these steps:\n"+
		"1. If `git status --porcelain` shows changes, commit them: `git add -A && git commit -q --no-verify -m '%[4]s'`. "+
		"The runner makes this commit uncommitted work again after the round.\n"+
		"2. Run `git rebase refs/remotes/upstream/%[1]s`.\n"+
		"3. In each file with a conflict, remove each conflict marker. Then run `git add -A && git -c core.editor=true rebase --continue` in one command. "+
		"Do step 3 again until the rebase is complete.\n"+
		"After the rebase, the change of this task is `git diff refs/remotes/upstream/%[1]s`. "+
		"If the rebase is not complete at the end of the round, the runner aborts it, and the change stays on the old base.\n",
		defaultBranch, base, newBase, WIPSubject)
	if len(files) == 0 {
		b.WriteString("Git named no file with a conflict.\n")
		return b.String()
	}
	b.WriteString("Files with a conflict:\n")
	for _, f := range files {
		b.WriteString("- " + f + "\n")
	}
	return b.String()
}

// CheckerBaseNote is the part of the checker prompt about the history of
// the tree: its base commit, and the commits of the default branch that
// the tree does not have (newer, one "<short hash> <subject>" on each
// line). Without it, the checker read a statement "done in commit X" of a
// task as false, because commit X landed on the default branch after the
// base of the tree (2026-12-14). failure is the reason when the runner
// could not read the newest default branch, else "".
func CheckerBaseNote(defaultBranch, base, newer, failure string) string {
	note := fmt.Sprintf("The tree of the change starts at commit %.12s of %s. The diff shows only the change of the task against that commit.", base, defaultBranch)
	newer = strings.TrimSpace(newer)
	switch {
	case failure != "":
		return note + " The runner could not read the newest " + defaultBranch + " (" + failure + "), so the tree can lack commits that landed after its base."
	case newer == "":
		return note + " The tree has each commit of the newest " + defaultBranch + "."
	}
	return note + " These commits landed on " + defaultBranch + " after that base, and the tree does not have them (short hash and subject):\n" + newer +
		"\nDo not report that code is missing, or that a statement about one of these commits is false, when one of these commits has that code. " +
		"Do not report the content of these commits as a defect of the change."
}

// rebaseNote gives the part of the review request after a merge conflict
// (RebaseNote), and keeps the range diff as an artifact (rebase.range_diff).
// The rebase is done when its checks pass: a later work round gets no brief.
func (s *System) rebaseNote(ctx context.Context, a workflowapi.Assignment, out map[string]string) (string, error) {
	if a.Vars["conflict.brief"] != "" {
		out["conflict.brief"], out["task.result"] = "", ""
	}
	if a.Vars["conflict.approved_head"] == "" {
		return "", nil
	}
	r, err := s.exec(ctx, a.Vars["environment"], a.Vars["workdir"], RangeDiffScript(a.Vars), 120000)
	if err == nil && r.ExitCode != 0 {
		err = fmt.Errorf("%s", tail(string(r.Stderr), 500))
	}
	if err == nil {
		art, perr := s.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "text/x-diff", Body: r.Stdout, Owner: ptr(a.Owner),
			Labels: map[string]string{"kind": "range-diff", "run": a.Run}})
		if perr != nil {
			return "", fmt.Errorf("store range diff: %w", perr)
		}
		out["rebase.range_diff"] = art.Digest
	}
	return RebaseNote(a.Vars, string(r.Stdout), err), nil
}

func (s *System) merge(ctx context.Context, a workflowapi.Assignment, note func(string)) (Result, error) {
	// Merge onto the newest upstream commit, so publish is a fast-forward.
	if st, ok := s.syncUpstream(ctx, a.Vars["repo"]); ok {
		note("Upstream sync: " + st)
	}
	m, err := s.Source.Merge(ctx, sourceapi.MergeRequest{
		Repo: a.Vars["repo"], Source: a.Vars["branch"], Target: a.Vars["default_branch"],
		Message: ptr(fmt.Sprintf("Merge %s: %s", a.Vars["branch"], a.Vars["title"])),
	})
	if err != nil {
		return Result{}, err
	}
	if !m.Merged {
		note("Conflict: " + deref(m.Message))
		return s.mergeConflict(ctx, a)
	}
	note("Merged as " + m.Commit)
	s.report(ctx, a, "low", "Merged", fmt.Sprintf("I merged the change into %s as commit %.12s.", a.Vars["default_branch"], m.Commit))
	return Result{Outcome: "done", Outputs: map[string]string{"task.result": "merged", "merge.commit": m.Commit,
		"conflict.approved_base": "", "conflict.approved_head": ""}}, nil
}

// mergeConflict prepares the work round after a merge conflict in the
// environment of the task: the newest default branch with the change of
// the task applied as far as it applies (ConflictScript).
func (s *System) mergeConflict(ctx context.Context, a workflowapi.Assignment) (Result, error) {
	def := a.Vars["default_branch"]
	b, err := s.Source.Bundle(ctx, sourceapi.BundleRequest{Repo: a.Vars["repo"], Refs: []string{def}})
	if err != nil {
		return Result{}, fmt.Errorf("bundle: %w", err)
	}
	if _, err := s.Execution.WriteFile(ctx, executionapi.WriteFileRequest{Environment: a.Vars["environment"], Path: "/work/upstream.bundle", Body: b.Bundle}); err != nil {
		return Result{}, fmt.Errorf("write bundle: %w", err)
	}
	up := "refs/remotes/upstream/" + def
	script := fmt.Sprintf("set -e\ngit fetch -q /work/upstream.bundle %s\n", shellQuote("+refs/heads/"+def+":"+up)) +
		ConflictScript(a.Vars["base_commit"], firstNonEmpty(a.Vars["head_commit"], a.Vars["branch"]), a.Vars["branch"], up, "/work/approved.patch")
	r, err := s.exec(ctx, a.Vars["environment"], a.Vars["workdir"], script, 120000)
	if err != nil {
		return Result{}, err
	}
	if r.ExitCode != 0 {
		return Result{}, fmt.Errorf("prepare the rebase after the conflict: %s", tail(string(r.Stdout)+string(r.Stderr), 2000))
	}
	c := MergeConflict(a.Vars, def, string(r.Stdout))
	s.report(ctx, a, "normal", c.Title, c.Text)
	return Result{Outcome: c.Outcome, Outputs: c.Outputs}, nil
}

func (s *System) cleanup(ctx context.Context, a workflowapi.Assignment, note func(string)) (Result, error) {
	if id := a.Vars["environment"]; id != "" {
		if _, err := s.Execution.Destroy(ctx, executionapi.DestroyRequest{Id: id}); err != nil {
			s.Log.Warn("destroy environment", "env", id, "err", err)
		}
	}
	result := a.Vars["task.result"]
	if result == "" {
		result = "rejected"
		s.report(ctx, a, "low", "Rejected", "The change was rejected. I removed the environment. The branch stays for reference.")
	}
	return Result{Outcome: "done", Outputs: map[string]string{"task.result": result}}, nil
}

// syncUpstream updates the repository from its upstream. ok is false when
// the repository has no upstream or the sync failed (the failure is logged).
func (s *System) syncUpstream(ctx context.Context, repo string) (string, bool) {
	r, err := s.Source.Sync(ctx, sourceapi.SyncRequest{Repo: repo})
	if err != nil {
		if rpc.CodeOf(err) != 412 {
			s.Log.Warn("upstream sync", "repo", repo, "err", err)
		}
		return "", false
	}
	return r.Status, true
}

// publish pushes the merged default branch to the upstream with the source
// service's own credentials.
func (s *System) publish(ctx context.Context, a workflowapi.Assignment, note func(string)) (Result, error) {
	p, err := s.Source.Publish(ctx, sourceapi.PublishRequest{Repo: a.Vars["repo"]})
	if rpc.CodeOf(err) == 412 {
		return Result{Outcome: "skipped"}, nil
	}
	if err != nil {
		return Result{}, err
	}
	if !p.Pushed {
		note("Not published: " + deref(p.Message))
		if deref(p.Message) == "already published" {
			return Result{Outcome: "done"}, nil
		}
		s.report(ctx, a, "normal", "Push failed", "I could not push the change to the upstream: "+deref(p.Message)+". It is merged in Magi's copy.")
		return Result{Outcome: "rejected", Outputs: map[string]string{"publish.error": deref(p.Message)}}, nil
	}
	note("Published " + p.Commit)
	s.report(ctx, a, "low", "Done", fmt.Sprintf("The release stayed healthy, so I pushed commit %.12s to the upstream repository.", p.Commit))
	return Result{Outcome: "done", Outputs: map[string]string{"publish.commit": p.Commit}}, nil
}

// cancelRisk tells why stopping a run at step is risky, or "" when it is
// safe. The work and check steps stop at once and keep the branch.
func cancelRisk(step string) string {
	switch step {
	case "merge":
		return "the change is being merged. If you stop now, the merge can be done but not released."
	case "publish":
		return "the change is being pushed to the upstream repository. If you stop now, it can be pushed or not."
	case "release":
		return "a release is rolling out. Stopping the task does not stop the rollout: the release controller still finishes it or rolls it back, but the task does not report the result."
	}
	return ""
}

// cancelTask stops run for by, removes its environment, and tells the
// person. A risky step needs confirm.
func (s *System) cancelTask(ctx context.Context, run workflowapi.Run, by, reason string, confirm bool) (workflowapi.Run, error) {
	switch run.Status {
	case "succeeded", "failed", "cancelled":
		return run, rpc.Conflict("the task already ended (status %s)", run.Status)
	}
	if risk := cancelRisk(run.CurrentStep); risk != "" && !confirm {
		return run, rpc.Conflict("confirm: %s", risk)
	}
	step, why := run.CurrentStep, "for "+by
	if reason != "" {
		why += ": " + reason
	}
	run, err := s.Workflow.Cancel(ctx, workflowapi.CancelRequest{Id: run.Id, Reason: &why})
	if err != nil {
		return run, err
	}
	// A runner removes its own environments when it sees the run ended.
	if id := run.Vars["environment"]; id != "" && run.Vars["runner"] == "" {
		if _, err := s.Execution.Destroy(ctx, executionapi.DestroyRequest{Id: id}); err != nil {
			s.Log.Warn("destroy environment", "env", id, "err", err)
		}
	}
	msg := "The task was stopped"
	if reason != "" {
		msg += ": " + reason
	}
	kept := ". I removed its environment. The branch stays for reference."
	switch run.Definition {
	case Investigation:
		kept = ". I removed its environment. There is no answer."
	case TaskQueue:
		kept = ". A code change that it started goes on. The other tasks stay open in Longhouse."
	}
	s.report(ctx, workflowapi.Assignment{Run: run.Id, Owner: run.Owner, Vars: run.Vars}, "low", "Task stopped", msg+kept)
	s.Log.Info("task cancelled", "run", run.Id, "by", by, "step", step)
	return run, nil
}

// post writes a persona message into the stream of the person who
// started the run, with a link to the run.
func (s *System) post(ctx context.Context, a workflowapi.Assignment, text string) {
	stream := a.Vars["stream"]
	if stream == "" {
		return
	}
	run := conversationapi.Ref{Kind: "workflow-run", Ref: a.Run, Title: optional(a.Vars["title"])}
	req := conversationapi.PostRequest{
		Stream: stream, Text: text, Author: ptr(a.Vars["persona"]), AuthorKind: ptr("persona"),
		Attachments: []conversationapi.Ref{run}, Links: []conversationapi.NewLink{{Target: run, Kind: "reports-on"}},
	}
	if deref(req.Author) == "" {
		req.Author = ptr(Persona)
	}
	if _, err := s.Conversation.Post(ctx, req); err != nil {
		s.Log.Warn("post to stream", "stream", stream, "err", err)
	}
}

// report tells the person about the run as a notice: it goes to the
// devices of the person, and it is also in the stream. When the notice
// fails, it is a plain message.
func (s *System) report(ctx context.Context, a workflowapi.Assignment, urgency, title, text string) {
	run := conversationapi.Ref{Kind: "workflow-run", Ref: a.Run, Title: optional(a.Vars["title"])}
	if urgency != "low" {
		// After the notice is sent, the persona that started the work
		// looks at the result (events.go).
		defer s.wake(ctx, a, title)
	}
	if t := a.Vars["title"]; t != "" {
		title += ": " + t
	}
	if len([]rune(title)) > 120 {
		title = string([]rune(title)[:117]) + "..."
	}
	_, err := s.sendNotice(ctx, noticeReq{owner: a.Owner, persona: firstNonEmpty(a.Vars["persona"], Persona), stream: a.Vars["stream"],
		title: title, text: text, urgency: urgency, refs: []conversationapi.Ref{run}})
	if err != nil {
		s.Log.Warn("task notice", "run", a.Run, "err", err)
		s.post(ctx, a, text)
	}
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "...\n" + s[len(s)-n:]
}

// failureLine matches a line of check output that names a failure: a Go
// test, a panic, the file:line of a Go test error, a script error, rustc,
// and Python unittest.
var failureLine = regexp.MustCompile(`^--- FAIL|^FAIL\b|^panic:|^\s+\S+\.go:\d+:|^ERROR|error\[E\d+\]|FAILED|Traceback`)

// ShownCheckOutput gives the part of a check output that a task shows and
// sends back to the apprentice: first the lines before the last n bytes
// that match failureLine, each with up to 3 lines after it, at most n bytes
// of them; then the last n bytes. "[... N lines ...]" marks each part that
// it leaves out. The end alone did not name the failing test of a long
// log: a check script prints its summary lines after the test output. The
// check.output artifact keeps the full output.
func ShownCheckOutput(output string, n int) string {
	if len(output) <= n {
		return output
	}
	end := output[len(output)-n:]
	lines := strings.Split(output[:len(output)-n], "\n")
	// The last item is the start of the first line of end: end shows the
	// rest of that line, as before.
	lines = lines[:len(lines)-1]
	keep := make([]bool, len(lines))
	size := 0
scan:
	for i, l := range lines {
		if !failureLine.MatchString(l) {
			continue
		}
		for j := i; j < min(i+4, len(lines)); j++ {
			if keep[j] {
				continue
			}
			if size+len(lines[j])+1 > n {
				break scan
			}
			keep[j], size = true, size+len(lines[j])+1
		}
	}
	if size == 0 {
		return end
	}
	var b strings.Builder
	left := 0
	mark := func() {
		if left > 0 {
			fmt.Fprintf(&b, "[... %d lines ...]\n", left)
			left = 0
		}
	}
	for i, l := range lines {
		if !keep[i] {
			left++
			continue
		}
		mark()
		b.WriteString(l + "\n")
	}
	mark()
	return b.String() + end
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}

// rollout makes the runner packages that the merge built the runner
// release, when they differ from the current release. Each runner tests
// the new release and goes back to its old one if the test fails. It does
// the same with the inference host packages, which the merge builds when
// the change touches the inference host (InferenceChanged).
//
// It also makes the app package that the merge built the app release
// (appRollout).
func (s *System) rollout(ctx context.Context, a workflowapi.Assignment, note func(string)) (Result, error) {
	app, err := s.appRollout(ctx, a, note)
	if err != nil {
		return Result{}, err
	}
	res, err := s.fleetRollout(ctx, runnerProgram, a, note)
	if err != nil {
		return Result{}, err
	}
	inf, err := s.fleetRollout(ctx, inferenceProgram, a, note)
	if err != nil {
		return Result{}, err
	}
	for k, v := range inf.Outputs {
		if res.Outputs == nil {
			res.Outputs = map[string]string{}
		}
		res.Outputs[k] = v
	}
	if inf.Outcome == "done" {
		res.Outcome = "done"
	}
	if app != "" {
		if res.Outputs == nil {
			res.Outputs = map[string]string{}
		}
		res.Outcome, res.Outputs["rollout.app"] = "done", app
	}
	return res, nil
}

// appRollout makes the Android app package of the merged change the app
// release, with the task as its source: Magi then tells the persona of the
// task when a phone of the owner runs the build (appUpdated). It returns
// the version code, or "" when the merge built no app.
func (s *System) appRollout(ctx context.Context, a workflowapi.Assignment, note func(string)) (string, error) {
	digest := a.Vars["app.package"]
	code, _ := strconv.ParseUint(a.Vars["app.version_code"], 10, 64)
	if digest == "" || code == 0 {
		return "", nil
	}
	if cur, ok, err := s.appRelease(ctx); err != nil {
		return "", err
	} else if ok && cur.VersionCode >= code {
		// A second attempt of this step, or a newer build of a different task.
		note(fmt.Sprintf("App build %d is not newer than the app release %d.", code, cur.VersionCode))
		return "", nil
	}
	g, err := s.Artifacts.Get(ctx, artifactsapi.GetRequest{Digest: digest})
	if err != nil {
		return "", fmt.Errorf("app package: %w", err)
	}
	rel, err := s.putAppRelease(ctx, magiapi.PutAppReleaseRequest{VersionCode: code, VersionName: a.Vars["app.version_name"], Body: g.Body, Task: ptr(a.Run)})
	if err != nil {
		return "", err
	}
	note(fmt.Sprintf("App release %d (%s).", rel.VersionCode, rel.VersionName))
	s.post(ctx, a, fmt.Sprintf("The Android app changed, so I published app build %s. A phone with an older build downloads it and asks its owner to install it.", rel.VersionName))
	return strconv.FormatUint(rel.VersionCode, 10), nil
}

// fleetRollout makes the packages of p that the merge step built
// (<p.vars>.version, <p.vars>.packages) the release of p.
func (s *System) fleetRollout(ctx context.Context, p fleetProgram, a workflowapi.Assignment, note func(string)) (Result, error) {
	version := a.Vars[p.vars+".version"]
	var built map[string]string
	if version == "" || json.Unmarshal([]byte(a.Vars[p.vars+".packages"]), &built) != nil || len(built) == 0 {
		return Result{Outcome: "skipped"}, nil
	}
	// The runner stored the packages as evidence of the run. Magi keeps
	// its own copies as fleet records. Each package must be there before
	// the release is set: a release without a package of a platform leaves
	// the machines of that platform on the old release.
	bodies, builtMs := map[string][]byte{}, uint64(0)
	for pl, d := range built {
		g, err := s.Artifacts.Get(ctx, artifactsapi.GetRequest{Digest: d})
		if err != nil {
			return Result{}, fmt.Errorf("%s package %s: %w", p.name, pl, err)
		}
		bodies[pl] = g.Body
		if builtMs == 0 || g.Artifact.CreatedMs < builtMs {
			builtMs = g.Artifact.CreatedMs
		}
	}
	cur, ok, err := s.fleetRelease(ctx, p)
	if err != nil {
		return Result{}, err
	}
	if ok && cur.Version != version && cur.setMs > builtMs {
		// The merge step built these packages, and a different release was
		// set after that (a different task, or the operator). That release
		// is from newer code: the build of this task must not go over it,
		// or the machines lose what the newer release has.
		note(fmt.Sprintf("The %s release %s was set after this task built its packages (%s). The release stays.", p.name, cur.Version, version))
		s.post(ctx, a, fmt.Sprintf("The %[1]s code changed, but a newer %[1]s release (%[2]s) runs now, so I did not publish the build of this task. The change is in the default branch: the %[1]ss get it with the next %[1]s release.", p.name, cur.Version))
		return Result{Outcome: "skipped", Outputs: map[string]string{p.keptOut: cur.Version}}, nil
	}
	pk := map[string]string{}
	for pl, body := range bodies {
		goos, arch, _ := strings.Cut(pl, "/")
		if pk[pl], err = s.putFleetPackage(ctx, p, version, goos, arch, body); err != nil {
			return Result{}, err
		}
	}
	if ok && maps.Equal(cur.Packages, pk) {
		note(fmt.Sprintf("The %s packages did not change.", p.name))
		return Result{Outcome: "skipped"}, nil
	}
	rel, err := s.setFleetRelease(ctx, p, version)
	if err != nil {
		return Result{}, err
	}
	note(fmt.Sprintf("%s release %s: %d packages.", strings.ToUpper(p.name[:1])+p.name[1:], rel.Version, len(rel.Packages)))
	s.post(ctx, a, fmt.Sprintf(p.rolledOut, rel.Version))
	return Result{Outcome: "done", Outputs: map[string]string{p.versionOut: rel.Version}}, nil
}

// taskEnv adds the placeholder variables of the egress secret rules that
// the dispatch of the task of owner has at step. Work with no dispatch
// gets none. The sandbox keeps the variables of the step that starts it:
// GH_TOKEN is in it only with the per-task grant of GitHub (grantsNow).
func (s *System) taskEnv(owner, step string, vars, env map[string]string) map[string]string {
	au, err := s.restore(owner, vars)
	if err != nil || s.EgressRules == nil {
		return env
	}
	now := s.grantsNow(au.Principal, au.Persona, step, au.GitHub)
	for _, r := range s.EgressRules.Secrets {
		if r.Env != "" && au.has(r.Placeholder) && slices.Contains(now, r.Placeholder) {
			env[r.Env] = r.Placeholder
		}
	}
	return env
}
