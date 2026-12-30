package runner

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	"github.com/catalystcommunity/magi/lib/selfupdate"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/compose"
	"github.com/catalystcommunity/magi/primitives/execution/sandbox"
)

// Self-update (lib/selfupdate). A supervised runner keeps its releases in
// <state>/releases/<version>/ and runs the current one:
//
//  1. Magi answers a hello with the release that the runner must run.
//  2. The runner claims each step but a work step (openClaim), so that a
//     new run starts at once. It waits for the work steps that run, and it
//     holds a work step that a claim gives (hold). After updateGrace and
//     with no work step that runs, it opens no claim. It waits until no
//     step runs, gives the held steps back, downloads the package, checks
//     its digest, unpacks it, and runs its self-test. A check, investigate,
//     or study step that still runs after updateGrace and updateStepWait
//     is given back (giveBackLong). A work step is never given back.
//  3. It starts the trial of the new release and exits with ExitRestart.
//  4. The supervisor starts the new release. The new release marks itself
//     healthy after its first hello. If it exits twice, or is not healthy
//     in TrialTimeout, the supervisor goes back to the old release and
//     records the error; the runner reports it in its hello, and Magi does
//     not offer that release to it again.

// ExitRestart is the exit code that asks the supervisor to start current.
const ExitRestart = selfupdate.ExitRestart

// TrialTimeout is how long a new release has to become healthy.
var TrialTimeout = 3 * time.Minute

// ErrRestart stops Run so that the supervisor starts the new release.
var ErrRestart = selfupdate.ErrRestart

const envSupervised = "MAGI_RUNNER_SUPERVISED"

// releases is the state directory of the releases of the runner.
func releases(state string) selfupdate.Dir {
	return selfupdate.Dir{State: state, Program: "magi-runner"}
}

// Install unpacks a package as release version and makes it current. It
// is for a first install; updates go through the trial.
func Install(state, version string, pkg []byte) error {
	return releases(state).Install(version, pkg)
}

func (r *Runner) updateError() string { return releases(r.Cfg.StateDir).UpdateError() }

func (r *Runner) setUpdateError(version, reason string) {
	r.Log.Error("update failed", "version", version, "reason", reason)
	releases(r.Cfg.StateDir).SetUpdateError(version, reason)
}

// status tells a person why the runner waits: an update that waits for
// the runs whose steps run now. It is empty when the runner does not wait.
// After a give-back of long steps it tells that too, also while the
// update is in work.
func (r *Runner) status() string {
	r.claimMu.Lock()
	n, gave := len(r.running), r.updateGave
	r.claimMu.Unlock()
	if !r.updating.Load() {
		return ""
	}
	if n == 0 {
		return gave
	}
	s := fmt.Sprintf("update waiting: %d runs in flight", n)
	if r.updateClosedNow() {
		s += ", no new steps"
	}
	if gave != "" {
		s += "; " + gave
	}
	return s
}

func (r *Runner) hello(ctx context.Context) (*magiapi.RunnerUpdate, error) {
	var repos, pubs []string
	for name, repo := range r.Cfg.Repos {
		repos = append(repos, name)
		if repo.Publish {
			pubs = append(pubs, name)
		}
	}
	sort.Strings(repos)
	sort.Strings(pubs)
	req := magiapi.RunnerHelloRequest{Version: r.version, Os: runtime.GOOS, Arch: runtime.GOARCH,
		Repos: nonNil(repos), Publishes: nonNil(pubs), Busy: r.busy.Load() > 0, RepoFacts: repoFacts(r.Cfg.Repos)}
	if e := r.updateError(); e != "" {
		req.UpdateError = &e
	}
	if s := r.status(); s != "" {
		req.Status = &s
	}
	res, err := r.Magi.Hello(ctx, req)
	if err != nil {
		return nil, err
	}
	// The first hello of a new release makes it healthy.
	releases(r.Cfg.StateDir).MarkHealthy(r.version)
	return res.Update, nil
}

// helloLoop says hello once a minute and starts an update when Magi asks.
func (r *Runner) helloLoop(ctx context.Context, restart func()) {
	for ctx.Err() == nil {
		u, err := r.hello(ctx)
		wait := helloEvery
		if err != nil {
			r.Log.Warn("hello failed", "err", err)
			// Magi is away (a release of Magi replaces its pod): say hello
			// again soon, so that the new process knows this runner.
			wait = helloRetry
		} else if u != nil && !r.updating.Load() {
			if os.Getenv(envSupervised) == "" {
				r.Log.Warn("an update is available, but the runner is not supervised", "version", u.Version)
			} else {
				r.updateSince.Store(time.Now().UnixNano())
				r.updating.Store(true)
				go func(u magiapi.RunnerUpdate) {
					if err := r.update(ctx, u); err != nil {
						r.setUpdateError(u.Version, err.Error())
						r.updating.Store(false)
						return
					}
					restart()
				}(*u)
			}
		}
		sleep(ctx, wait)
	}
}

// Magi knows its runners only from their hellos, in memory: a new Magi
// process has no runner until each one says hello. A persona turn in that
// time has no repositories in its context, and a task for a named runner
// is refused. A release of Magi happens with each change of Magi itself.
var (
	helloEvery = 15 * time.Second
	helloRetry = 3 * time.Second
)

// updateStepWait is how long an update waits for the steps that run after
// updateGrace, when no work step runs. Then it gives back each step of
// updateGivesBack that still runs (giveBackLong), and the new release
// claims it again (decision record 0020). With 15 minutes, a check of a
// different run held an investigation for 25 minutes, and Magi stopped the
// investigation after 16 minutes with "no runner took the question"
// (2026-12-30). The limit of updateGrace and updateStepWait is 2 minutes.
//
// The update gives back only steps that are cheap to run again. It waits
// for each work step and does not give it back, also not after this time:
// a round of an outside worker (Claude Code, Codex) takes 20 to 40
// minutes and loses its session when it is given back, and each published
// change of Magi can make a runner release, some in one hour (2026-12-29
// and 2026-12-30). A code change could lose its round at each release and
// not finish. A round of the apprentice is not cheap either: it loses its
// conversation and its paid model calls, and gets only a list of its last
// tool calls (resume.go). While a work step runs, the runner claims the
// other steps (openClaim), so a new run does not wait for the update, and
// no new work step starts, so the wait ends when the work steps end.
//
// The update gives back the steps of updateGivesBack only when no work
// step runs. Before that the update waits for the work steps in any case,
// and the runner claims the steps of updateGivesBack. A step that it gave
// back would come back to it, and each give-back counts against the
// limit of the workflow service of lost workers (MaxLost).
//
// The other design, a new release that starts next to the old process
// while the old one finishes its steps, is not used. The two processes
// would share the state directory, and each part of it belongs to one
// process: only the process that started envd knows that it runs
// (Sandboxes.Alive), a launch kills the envd of the pid file (killStale),
// collect resumes each environment that does not run in its own process,
// and giveBackOld gives back each claim file at the start. A mistake there
// stops the envd or the VM of a step that runs. A variable, so that a test
// can make it short.
var updateStepWait = time.Minute

// updateGivesBack are the steps that an update gives back after
// updateStepWait: they are cheap to run again. A check runs again from its
// start and skips the parts that are done (resume.go). An investigation
// and a study only read. The update waits for the other steps: a work
// step is expensive to repeat (updateStepWait), and a merge, a publish, a
// release, or a deploy is short, and a stop in its middle is a risk.
var updateGivesBack = map[string]bool{"investigate": true, "study": true, "check": true}

// tellLongWork logs each work step that runs for longer than its round
// limit while an update waits for it, one time for each step. The update
// does not stop the step: the worker can still finish, and its own limit
// ends it. A step that stays longer is stuck, and a person must look at it.
// The caller holds claimMu.
func (r *Runner) tellLongWork(version string) {
	for _, w := range r.working {
		if d := time.Since(w.start); !w.told && d > w.limit {
			w.told = true
			r.Log.Warn("update: a work step runs for longer than its round limit; the update waits for it",
				"version", version, "run", w.run, "minutes", int(d.Minutes()), "limit_minutes", int(w.limit.Minutes()))
		}
	}
}

// giveBackLong ends each step that runs of updateGivesBack: handle gives
// it back. It gives the number of these steps.
func (r *Runner) giveBackLong() int {
	r.claimMu.Lock()
	defer r.claimMu.Unlock()
	n := 0
	for claim, giveBack := range r.givable {
		giveBack()
		delete(r.givable, claim)
		n++
	}
	return n
}

// update installs release u as a trial. On success the caller restarts.
func (r *Runner) update(ctx context.Context, u magiapi.RunnerUpdate) error {
	r.Log.Info("update: waiting until no step runs", "version", u.Version)
	r.claimMu.Lock()
	r.updateGave = ""
	r.claimMu.Unlock()
	// The open claims, and not the count of steps: a claim that a loop sent
	// before the update started can give a step after a look at the steps.
	// The steps but the work steps start in this wait (openClaim).
	for said, gave := "", 0; ; sleep(ctx, time.Second) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.claimMu.Lock()
		idle, closed := r.open == 0, r.updateClosed()
		r.tellLongWork(u.Version)
		r.claimMu.Unlock()
		if idle {
			break
		}
		// Each look: a step can start after the update closed, when its
		// claim saw the update open.
		if since := r.updateSince.Load(); closed && since != 0 && time.Since(time.Unix(0, since)) > updateGrace+updateStepWait {
			if n := r.giveBackLong(); n > 0 {
				gave += n
				msg := fmt.Sprintf("update: gave back %d long steps after %d minutes", gave, int(time.Since(time.Unix(0, since)).Minutes()))
				r.claimMu.Lock()
				r.updateGave = msg
				r.claimMu.Unlock()
				r.Log.Info(msg, "version", u.Version)
			}
		}
		if s := r.status(); s != "" && s != said {
			r.Log.Info(s, "version", u.Version)
			said = s
		}
	}
	// No claim opens from here on: the new release takes the held steps.
	r.giveBackHeld()
	pkg, err := r.Magi.GetPackage(ctx, magiapi.RunnerGetPackageRequest{Version: u.Version, Os: runtime.GOOS, Arch: runtime.GOARCH})
	if err != nil {
		return fmt.Errorf("download: %w", err)
	}
	if err := selfupdate.CheckDigest(pkg.Body, u.Digest); err != nil {
		return err
	}
	d := releases(r.Cfg.StateDir)
	if err := d.Unpack(u.Version, pkg.Body); err != nil {
		return fmt.Errorf("unpack: %w", err)
	}
	tctx, cancel := context.WithTimeout(ctx, 6*time.Minute) // a macOS task VM boots in the self-test
	defer cancel()
	cmd := exec.CommandContext(tctx, d.Exe(u.Version), "selftest", "-config", r.cfgPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("self-test: %v: %s", err, tail(string(out), 1500))
	}
	prev, err := d.Begin(u.Version)
	if err != nil {
		return err
	}
	r.Log.Info("update: switching to the new release", "version", u.Version, "previous", prev)
	return nil
}

// SelfTest checks that this release works on this machine: the
// configuration loads, a sandbox starts and runs a command, the Rust
// toolchain of the sandbox has the targets of the magi repository
// (rustTargets), the apprentice imports, and Magi accepts the runner
// token. The sandbox has a proxy when this sandbox kind can have one, as
// tasks do (the proxy is not used: the command needs no network).
func SelfTest(ctx context.Context, r *Runner) error {
	root, err := os.MkdirTemp(r.Cfg.StateDir, "selftest-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	cfg := r.Boxes.Cfg
	cfg.Root = root
	boxes := &sandbox.Sandboxes{Cfg: cfg}
	env, proxy := r.sandboxEnv(), (*sandbox.Proxy)(nil)
	if boxes.CanProxy() {
		proxy = &sandbox.Proxy{CA: []byte("self-test")}
		env = r.proxyEnv("selftest", "self-test", nil)
	}
	if err := boxes.Start("selftest", strings.Repeat("s", 32), env, proxy); err != nil {
		return fmt.Errorf("sandbox: %w", err)
	}
	defer boxes.Remove("selftest")
	r.Boxes = boxes
	res, err := r.exec(ctx, "selftest", boxes.Work("selftest"), "git --version && echo ok", 30000)
	if err != nil || res.ExitCode != 0 || !strings.Contains(string(res.Stdout), "ok") {
		return fmt.Errorf("sandbox command: %v %s %s", err, res.Stdout, res.Stderr)
	}
	// A missing target showed only when a merged change did not build
	// at its release. Here it stops the update, and the runner reports it.
	if ts := rustTargets(r.Cfg.Repos); len(ts) > 0 {
		res, err := r.exec(ctx, "selftest", boxes.Work("selftest"), compose.RustTargetCheck(ts...), 60000)
		if err != nil {
			return fmt.Errorf("rust targets: %w", err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("rust targets: %s", strings.TrimSpace(string(res.Stdout)+string(res.Stderr)))
		}
	}
	py := exec.CommandContext(ctx, r.Cfg.Apprentice.Python, "-c", "import magi_apprentice.__main__")
	py.Env = []string{"PATH=" + os.Getenv("PATH"), "PYTHONPATH=" + r.Cfg.Apprentice.Path}
	if out, err := py.CombinedOutput(); err != nil {
		return fmt.Errorf("apprentice import: %v %s", err, out)
	}
	_, err = r.Magi.RunStatus(ctx, magiapi.RunnerRunStatusRequest{Run: "run_selftest"})
	if c := rpc.CodeOf(err); err != nil && c != 404 {
		return fmt.Errorf("magi: %w", err)
	}
	return nil
}

// rustTargets are the Rust targets (compose.RustTargets) that the sandbox
// of this runner must build for. Each runner that checks the magi
// repository needs the targets of its check. Only a runner that builds its
// releases (build and publish) needs the targets of a release. The magi
// repository is the one named "magi", or one with build: the merge step
// builds magi-server only from the magi repository.
func rustTargets(repos map[string]Repo) []compose.RustTarget {
	checks, releases := false, false
	for name, repo := range repos {
		if name == "magi" || repo.Build {
			checks = true
			releases = releases || (repo.Build && repo.Publish)
		}
	}
	var out []compose.RustTarget
	for _, t := range compose.RustTargets {
		if checks && (!t.Release || releases) {
			out = append(out, t)
		}
	}
	return out
}

// superviseStopWait is how long the supervisor waits for the runner to
// stop before it kills it. It is more than stopWait, the stop work of the
// runner, and less than TimeoutStopSec of deploy/runner/magi-runner@.service.
const superviseStopWait = 60 * time.Second

// Supervise runs the current release with -config cfgPath and keeps it
// running. It rolls a trial release back when the release fails. When ctx
// ends, it stops the runner with SIGTERM and returns.
func Supervise(ctx context.Context, cfgPath string, cfg Config, log *slog.Logger) error {
	s := &selfupdate.Supervisor{Dir: releases(cfg.StateDir), Args: []string{"-config", cfgPath}, Env: []string{envSupervised + "=1"},
		Log: log, TrialTimeout: TrialTimeout, StopWait: superviseStopWait, Hint: "run tools/install-runner.sh"}
	return s.Run(ctx)
}

// repoFacts gives what the configuration tells about the repositories,
// for the hello.
func repoFacts(repos map[string]Repo) []magiapi.RepoFacts {
	var out []magiapi.RepoFacts
	for name, r := range repos {
		opt := func(v string) *string {
			if v == "" {
				return nil
			}
			return &v
		}
		f := magiapi.RepoFacts{Name: name, Description: opt(r.Description), TitlePattern: opt(r.TitlePattern), TitleRule: opt(r.TitleRule),
			Gate: opt(r.gate()), Gates: r.gates()}
		if r.ReadOnly {
			f.ReadOnly = &r.ReadOnly
		}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
