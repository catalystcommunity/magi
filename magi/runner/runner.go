// Package runner runs Magi code-change steps on this machine. It connects
// to Magi's public API with a runner token and claims steps from its own
// queues (runner.<name>.<step>). It never listens on the network.
//
// The runner keeps a mirror of each repository with an upstream (for
// example GitHub) and uses this machine's Git credentials for it. Each task
// gets a bubblewrap sandbox; the apprentice runs on this machine and uses
// the sandbox through a loopback execution API. Model calls go through
// Magi, so the machine holds no provider key.
package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/catalystcommunity/magi/lib/authn/renew"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/primitives/execution/sandbox"
	identityapi "github.com/catalystcommunity/magi/primitives/identity/api"
	sourceserver "github.com/catalystcommunity/magi/primitives/source/server"
)

// Repo is one repository that the runner works on.
type Repo struct {
	Upstream      string `json:"upstream"`
	DefaultBranch string `json:"default_branch"`
	// Build makes the merge step build magi-server for the release and the
	// runner packages for a runner release.
	Build bool `json:"build"`
	// Publish lets this runner push merged changes to the upstream with
	// this machine's Git credentials. Magi sends publish steps only to a
	// runner that publishes the repository.
	Publish bool `json:"publish"`
	// PullRequests: publish pushes the change to the branch magi/<run> and
	// opens a pull request on GitHub with the gh command of this machine,
	// in place of a push to the default branch. The change lands when a
	// person merges it.
	PullRequests bool `json:"pull_requests"`
	// CheckCommand replaces the global check_command for this repository.
	// The check step and the apprentice work step use it instead of the
	// global value.
	CheckCommand string `json:"check_command"`
	// Description says what the repository is, in a sentence or two. Magi
	// gives it to the persona that chooses the repository of a task.
	Description string `json:"description"`
	// TitlePattern is a regular expression that the title of a task in
	// this repository must match: the title is the subject of the commits
	// of the task. TitleRule says the rule in words, for the persona that
	// writes the title. Magi does not start a task with another title.
	TitlePattern string `json:"title_pattern"`
	TitleRule    string `json:"title_rule"`
	// Checks are the names of the status checks of a pull request that must
	// be green before Magi merges it: the context of a commit status, or
	// the name of a check run. Magi waits while one of them did not report.
	// A check that reports "pending" or a failure counts also when it is
	// not in the list.
	Checks []string `json:"checks"`
	// Gate tells what approves a change of this repository (gate.go):
	// "task" (a person approves it in Magi before it leaves the task), "ci"
	// (the checks of the pull request, and no person), or "review" (a
	// person reviews the pull request on GitHub). "" is "review" with
	// PullRequests, and "task" without. A person can ask for a different
	// gate for one task.
	Gate string `json:"gate"`
	// Deploy tells how a merged change gets to its users. With it, the
	// task waits after the merge and tells the person when the change is
	// deployed (deploy.go). Without it, the task ends at the merge.
	Deploy *Deploy `json:"deploy"`
}

// Deploy is the deployment of a repository that something other than Magi
// does after a merge, for example the CI of the repository.
type Deploy struct {
	// Release: the change is deployed when a GitHub release has the merged
	// commit. Use it when the release job runs after the deployment.
	Release bool `json:"release"`
	// Status is the context of a commit status of the merged commit. A
	// failure of it is a failed deployment. Without Release, its success
	// is the deployment.
	Status string `json:"status"`
	// Where is the place of the deployment, for the notice: a URL or a
	// name.
	Where string `json:"where"`
	// Minutes is how long Magi waits. The default is 60.
	Minutes int `json:"minutes"`
}

// Config is the runner configuration file.
type Config struct {
	// Server is the Magi base URL, for example https://magi.example.com.
	Server string `json:"server"`
	// Name is the runner name; the token subject is runner:<name>.
	Name      string `json:"name"`
	TokenFile string `json:"token_file"`
	// NoRenew: do not renew the token. By default the runner replaces
	// token_file with a renewed token before it expires
	// (lib/authn/renew).
	NoRenew  bool            `json:"no_renew"`
	StateDir string          `json:"state_dir"`
	Repos    map[string]Repo `json:"repos"`
	// Author is the Git author of the commits that the runner makes.
	Author struct {
		Name  string `json:"name"`
		Email string `json:"email"`
	} `json:"author"`
	Apprentice struct {
		Python string `json:"python"`
		// Path is the PYTHONPATH with magi_apprentice and the Python
		// clients. Default: apprentice/ next to the magi-runner binary.
		Path     string `json:"path"`
		MaxSteps int    `json:"max_steps"`
		// SupervisorModel is the catalog model of the supervisor of each
		// work round (primitives/apprentice supervisor.py). Empty: none.
		SupervisorModel string `json:"supervisor_model"`
		// ReviewModel is the catalog model of the review that runs after the
		// checks pass (primitives/apprentice prereview.py). Its result is a
		// hint in the review request; a person still decides. Empty: none.
		ReviewModel string `json:"review_model"`
		// WorkReview also gives the review model to each work round: the
		// apprentice reviews its first finish with it and fixes or rebuts
		// the blockers before the checks of the runner.
		WorkReview bool `json:"work_review"`
		// Tester adds a run of the worker model before the review of a
		// work round: it writes tests from the task text and runs them on
		// the change (primitives/apprentice tester.py). It needs WorkReview.
		Tester bool `json:"tester"`
	} `json:"apprentice"`
	// Checker is a command of this host that checks a change after its
	// checks pass (checker.go), for example the coding agent of the person
	// who owns the runner. Command is the argument list; "{dir}" is the copy
	// of the tree, "{diff}" the diff file, "{schema}" the JSON Schema of the
	// result, and "{out}" the file where the command writes the result. The
	// task comes on standard input. Empty: no checker.
	//
	// The command runs in a view of the host with an empty home directory
	// (checkerview.go). Writable are paths that the command can change (the
	// directory with its sign-in). ReadOnly are paths that it can read
	// (toolchains, a module cache). Env are its variables; the variables of
	// the runner do not go to it.
	Checker AgentCommand `json:"checker"`
	// Planner is a command of this host that reads the repository before
	// the first work round and writes acceptance checks and a plan for the
	// apprentice (planner.go). "{dir}" is the copy of the tree and "{out}"
	// the file where the command writes the text. The task comes on
	// standard input. The command runs in the same view as the checker.
	// Empty: no planner.
	Planner AgentCommand `json:"planner"`
	// App lets the merge step build the Android app (appbuild.go).
	App     AppBuild `json:"app"`
	Sandbox struct {
		// Preflight is a shell command that runs in the sandbox before each
		// work round, for example an HTTPS request through the egress proxy.
		// When it fails, the round does not start: the task waits in step
		// "blocked", and no model call is spent on a broken environment.
		Preflight string `json:"preflight"`

		ReadOnly []string          `json:"read_only"`
		Shared   []string          `json:"shared"`
		Env      map[string]string `json:"env"`
		// VM makes each environment a task VM (Cloud Hypervisor, Linux)
		// when Kernel is set. Hypervisor defaults to cloud-hypervisor in
		// the runner tools (tools/install-runner-tools.sh), Virtiofsd to
		// the virtiofsd of the distribution.
		VM struct {
			// Template is a macOS template directory (tools/vm/macos);
			// on a Mac it makes each environment a macOS VM (magi-vz).
			Template   string `json:"template"`
			Kernel     string `json:"kernel"`
			Hypervisor string `json:"hypervisor"`
			Virtiofsd  string `json:"virtiofsd"`
			CPUs       int    `json:"cpus"`
			MemoryMB   int    `json:"memory_mb"`
		} `json:"vm"`
	} `json:"sandbox"`
}

// LoadConfig reads a configuration file. "~/" in paths means the home
// directory.
func LoadConfig(path string) (Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	home, _ := os.UserHomeDir()
	fix := func(p *string) {
		if rest, ok := strings.CutPrefix(*p, "~/"); ok {
			*p = filepath.Join(home, rest)
		}
	}
	fix(&c.TokenFile)
	fix(&c.StateDir)
	fix(&c.Apprentice.Path)
	for i := range c.Sandbox.ReadOnly {
		fix(&c.Sandbox.ReadOnly[i])
	}
	for i := range c.Sandbox.Shared {
		fix(&c.Sandbox.Shared[i])
	}
	fix(&c.Sandbox.VM.Kernel)
	fix(&c.Sandbox.VM.Template)
	fix(&c.Sandbox.VM.Hypervisor)
	fix(&c.Sandbox.VM.Virtiofsd)
	for _, p := range []*string{&c.App.Sdk, &c.App.Gradle, &c.App.JavaHome, &c.App.DepCache, &c.App.Voice, &c.App.Keystore, &c.App.KeystorePassFile} {
		fix(p)
	}
	for _, ac := range []*AgentCommand{&c.Checker, &c.Planner} {
		for i := range ac.Writable {
			fix(&ac.Writable[i])
		}
		for i := range ac.ReadOnly {
			fix(&ac.ReadOnly[i])
		}
		for k, v := range ac.EnvFiles {
			fix(&v)
			ac.EnvFiles[k] = v
		}
		for k, v := range ac.Env {
			// A path list can have more than one home path.
			ac.Env[k] = strings.ReplaceAll(":"+v, ":~/", ":"+home+"/")[1:]
		}
	}
	for k, v := range c.Sandbox.Env {
		// A path list can have more than one home path. With only the
		// first one expanded, the database tools and csilgen were not on the
		// PATH of a task, and its check skipped the database tests.
		c.Sandbox.Env[k] = strings.ReplaceAll(":"+v, ":~/", ":"+home+"/")[1:]
	}
	if c.Server == "" || c.Name == "" || c.TokenFile == "" || c.StateDir == "" {
		return c, fmt.Errorf("%s: server, name, token_file, and state_dir are required", path)
	}
	if c.Author.Name == "" {
		c.Author.Name = "Magi"
	}
	if c.Author.Email == "" {
		c.Author.Email = "magi@example.local"
	}
	if c.Apprentice.Python == "" {
		c.Apprentice.Python = "python3"
	}
	fix(&c.Apprentice.Python)
	if c.Apprentice.Path == "" {
		// The apprentice of this release, or of the current release when
		// the launcher runs without the supervisor.
		c.Apprentice.Path = filepath.Join(c.StateDir, "current", "apprentice")
		if exe, err := os.Executable(); err == nil {
			if r, err := filepath.EvalSymlinks(exe); err == nil {
				exe = r
			}
			if p := filepath.Join(filepath.Dir(exe), "apprentice"); dirExists(p) {
				c.Apprentice.Path = p
			}
		}
	}
	for name, r := range c.Repos {
		if r.DefaultBranch == "" {
			r.DefaultBranch = "main"
			c.Repos[name] = r
		}
		if _, err := regexp.Compile(r.TitlePattern); err != nil {
			return Config{}, fmt.Errorf("repository %s: title_pattern: %w", name, err)
		}
		if r.Gate != "" && !slices.Contains(r.gates(), r.Gate) {
			return Config{}, fmt.Errorf("repository %s: gate %q is not possible: %s", name, r.Gate, gateNeeds(r.Gate))
		}
	}
	return c, nil
}

// Steps are the steps that a runner runs: those of a code change, and
// "investigate", the step of the apprentice for a question
// (compose.Investigation).
var Steps = []string{"prepare", "work", "investigate", "check", "merge", "publish", "pr-check", "pr-merge", "deploy", "cleanup"}

const lease = 2 * time.Minute

// Runner runs steps.
type Runner struct {
	Cfg    Config
	Log    *slog.Logger
	Magi   *magiapi.RunnerClient
	Boxes  *sandbox.Sandboxes
	Source *sourceserver.Service
	// exec is the loopback execution API for the apprentice.
	execURL, execTokenFile string
	// cfgPath is the configuration file; a new release gets it too.
	cfgPath  string
	version  string
	busy     atomic.Int64 // steps that run now
	updating atomic.Bool  // no new claims during an update
	// changedHook replaces the look into the work tree (changed) in a test.
	changedHook func(magiapi.RunnerAssignment) bool
	// heartbeatEvery replaces the time between two heartbeats in a test.
	heartbeatEvery time.Duration
	// proxies are the proxy sockets of the environments (egress.go).
	mu      sync.Mutex
	proxies map[string]net.Listener
}

// New returns a runner for the configuration file at cfgPath.
func New(cfgPath string, cfg Config, log *slog.Logger, m *magiapi.RunnerClient, boxes *sandbox.Sandboxes, src *sourceserver.Service) *Runner {
	return &Runner{Cfg: cfg, Log: log, Magi: m, Boxes: boxes, Source: src, cfgPath: cfgPath, version: Version()}
}

// AgentCommand is a command of the runner host that starts a coding agent
// of the person who owns the runner, and the view of the host that it
// gets (checkerview.go).
type AgentCommand struct {
	Command        []string          `json:"command"`
	TimeoutMinutes int               `json:"timeout_minutes"`
	Writable       []string          `json:"writable"`
	ReadOnly       []string          `json:"read_only"`
	Env            map[string]string `json:"env"`
	// EnvFiles are variables whose value is the text of a file of this
	// host (a token of the coding agent). The runner reads the file when
	// the command starts and gives the value only to the command.
	EnvFiles map[string]string `json:"env_files"`
}

// Result is the outcome of one step.
type Result struct {
	Outcome string
	Outputs map[string]string
}

type handler func(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (Result, error)

// stopAsk carries a request of Magi to end a step with its work kept (the
// answer to a heartbeat has it). A lost claim is different: it ends the
// context of the step, and the step is not completed.
type stopAsk struct {
	once sync.Once
	ch   chan string
}

type stopAskKey struct{}

func withStopAsk(ctx context.Context) (context.Context, *stopAsk) {
	s := &stopAsk{ch: make(chan string, 1)}
	return context.WithValue(ctx, stopAskKey{}, s), s
}

// ask gives the reason to the step. Only the first request counts.
func (s *stopAsk) ask(why string) {
	s.once.Do(func() { s.ch <- why })
}

// stopAsked gives the channel with the reason of a stop request for the
// step of ctx. With no such step it is nil: a receive waits for all time.
func stopAsked(ctx context.Context) <-chan string {
	if s, ok := ctx.Value(stopAskKey{}).(*stopAsk); ok {
		return s.ch
	}
	return nil
}

// Run claims and runs steps until ctx ends. It returns ErrRestart when an
// update is installed and the supervisor must start the new release.
func (r *Runner) Run(ctx context.Context) error {
	if r.version == "" {
		r.version = Version()
	}
	if err := r.ensureRepos(ctx); err != nil {
		return err
	}
	ctx, stopAll := context.WithCancel(ctx)
	defer stopAll()
	if !r.Cfg.NoRenew {
		go (&renew.Renewer{File: r.Cfg.TokenFile, Refresh: refreshAt(r.Cfg.Server), Log: r.Log}).Run(ctx)
	}
	restart := make(chan struct{})
	go r.helloLoop(ctx, func() { close(restart) })
	stopExec, err := r.startExec()
	if err != nil {
		return err
	}
	defer stopExec()
	handlers := map[string]handler{"prepare": r.prepare, "work": r.work, "investigate": r.work, "check": r.check,
		"merge": r.merge, "publish": r.publish, "pr-check": r.prCheck, "pr-merge": r.prMerge, "deploy": r.deploy, "cleanup": r.cleanup}
	for _, step := range Steps {
		go r.loop(ctx, step, handlers[step])
	}
	go r.collect(ctx)
	go r.terminalLoop(ctx)
	r.Log.Info("runner started", "server", r.Cfg.Server, "name", r.Cfg.Name, "version", r.version)
	select {
	case <-ctx.Done():
		return nil
	case <-restart:
		return ErrRestart
	}
}

func (r *Runner) loop(ctx context.Context, step string, h handler) {
	queue := "runner." + r.Cfg.Name + "." + step
	for ctx.Err() == nil {
		if r.updating.Load() {
			sleep(ctx, 5*time.Second)
			continue
		}
		res, err := r.Magi.Claim(ctx, magiapi.RunnerClaimRequest{Queue: queue, WaitMs: ptr(uint64(20000))})
		if err != nil {
			if ctx.Err() == nil {
				r.Log.Warn("claim failed", "queue", queue, "err", err)
				sleep(ctx, 5*time.Second)
			}
			continue
		}
		if res.Assignment != nil {
			r.handle(ctx, *res.Assignment, h)
		}
	}
}

// handle runs one step with heartbeats. A lost claim (for example a
// cancelled run) stops the step.
func (r *Runner) handle(ctx context.Context, a magiapi.RunnerAssignment, h handler) {
	r.busy.Add(1)
	defer r.busy.Add(-1)
	log := r.Log.With("run", a.Run, "step", a.Step, "attempt", a.Attempt)
	st := magiapi.RunnerStep{Run: a.Run, Step: a.Step, Claim: a.Claim}
	hctx, stop := context.WithCancel(ctx)
	defer stop()
	hctx, asked := withStopAsk(hctx)
	every := r.heartbeatEvery
	if every <= 0 {
		every = lease / 3
	}
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-hctx.Done():
				return
			case <-t.C:
				ack, err := r.Magi.Heartbeat(ctx, st)
				if err != nil {
					log.Warn("heartbeat failed", "err", err)
					if c := rpc.CodeOf(err); c == 409 || c == 404 {
						stop()
						return
					}
					continue
				}
				if why := deref(ack.Stop); why != "" {
					log.Warn("Magi asked to end the step", "why", why)
					asked.ask(why)
				}
			}
		}
	}()
	log.Info("step started")
	res, err := h(hctx, a, st)
	if ctx.Err() != nil {
		log.Warn("stopped before the step finished; the lease will expire")
		return
	}
	if hctx.Err() != nil {
		log.Warn("claim lost; not completing")
		return
	}
	req := magiapi.RunnerCompleteRequest{Step: st, Outcome: res.Outcome, Outputs: res.Outputs}
	if err != nil {
		log.Error("step failed", "err", err)
		req.Outcome, req.Error = "fail", ptr(err.Error())
	}
	if _, err := r.Magi.Complete(ctx, req); err != nil {
		log.Error("complete failed", "err", err)
		return
	}
	log.Info("step finished", "outcome", req.Outcome)
}

func (r *Runner) note(ctx context.Context, st magiapi.RunnerStep, msg string) {
	if _, err := r.Magi.Progress(ctx, magiapi.RunnerProgressRequest{Step: st, Note: msg}); err != nil {
		r.Log.Warn("progress failed", "err", err)
	}
}

func (r *Runner) post(ctx context.Context, st magiapi.RunnerStep, text string) {
	if _, err := r.Magi.Post(ctx, magiapi.RunnerPostRequest{Step: st, Text: text}); err != nil {
		r.Log.Warn("post failed", "err", err)
	}
}

// report posts text as a notice with title to the devices of the person
// (urgency "low" shows it, "normal" says it at the next pause).
func (r *Runner) report(ctx context.Context, st magiapi.RunnerStep, urgency, title, text string) {
	if _, err := r.Magi.Post(ctx, magiapi.RunnerPostRequest{Step: st, Text: text, Notice: &title, Urgency: &urgency}); err != nil {
		r.Log.Warn("post failed", "err", err)
	}
}

// collect removes the environments of runs that ended, also after a
// cancel, when no cleanup step runs.
func (r *Runner) collect(ctx context.Context) {
	for ctx.Err() == nil {
		for _, id := range r.Boxes.List() {
			st, err := r.Magi.RunStatus(ctx, magiapi.RunnerRunStatusRequest{Run: id})
			switch {
			case rpc.CodeOf(err) == 404, err == nil && (st.Status == "succeeded" || st.Status == "failed" || st.Status == "cancelled"):
				r.Log.Info("removing environment of an ended run", "run", id)
				if err := r.removeBox(id); err != nil {
					r.Log.Warn("remove environment", "run", id, "err", err)
				}
			case err == nil && !r.Boxes.Alive(id):
				// The runner restarted while the run waits (for example
				// for review): start envd again on the kept work.
				if err := r.resumeBox(id); err != nil {
					r.Log.Warn("resume environment", "run", id, "err", err)
				}
			}
		}
		sleep(ctx, 2*time.Minute)
	}
}

func ptr[T any](v T) *T { return &v }

func deref[T any](p *T) T {
	var z T
	if p == nil {
		return z
	}
	return *p
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// refreshAt returns the refresh call of the Magi at origin for the token
// renewer.
func refreshAt(origin string) func(context.Context, string) (renew.Token, error) {
	return func(ctx context.Context, current string) (renew.Token, error) {
		res, err := identityapi.NewIdentityClient(rpc.NewClient(origin, rpc.StaticToken(current))).Refresh(ctx, identityapi.RefreshRequest{})
		if err != nil {
			return renew.Token{}, err
		}
		return renew.Token{Token: res.Token, Subject: res.Subject, Expires: time.UnixMilli(int64(res.ExpiresMs))}, nil
	}
}
