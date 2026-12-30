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
	"cmp"
	"context"
	"encoding/json"
	"errors"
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

	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	"github.com/catalystcommunity/magi/lib/selfupdate"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/primitives/execution/sandbox"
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
	// Public says that the code of the repository is public. Only then can
	// an outside worker with public_only work on it.
	Public bool `json:"public"`
	// ReadOnly says that the repository is for investigations and studies
	// only. Magi refuses a code change, a task queue item, and a release
	// for it, and the prepare step of this runner refuses each step that
	// is not a question.
	ReadOnly bool `json:"read_only"`
	// Deploy tells how a merged change gets to its users. With it, the
	// task waits after the merge and tells the person when the change is
	// deployed (deploy.go). Without it, the task ends at the merge.
	Deploy *Deploy `json:"deploy"`
}

// Deploy is the deployment of a repository that something other than Magi
// does after a merge, for example the CI of the repository.
type Deploy struct {
	// Release: the change is deployed when a release has the merged commit
	// (a GitHub release, or a tag on VCSStar). Use it when the release job
	// runs after the deployment.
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
	Name string `json:"name"`
	// LinkchainURL and CredentialFile give the tokens of the runner
	// (lib/authn/tokens): the public URL of linkchain and the linkchain
	// credential file of runner:<name>. The two are required. The runner
	// gets its tokens from linkchain and renews the credential in its
	// file.
	LinkchainURL   string          `json:"linkchain_url"`
	CredentialFile string          `json:"credential_file"`
	StateDir       string          `json:"state_dir"`
	Repos          map[string]Repo `json:"repos"`
	// Forges are the forges of this runner that are not GitHub, by host
	// name (for example "vcsstar.example.local"). A repository whose
	// upstream is on such a host has its pull requests there.
	Forges map[string]Forge `json:"forges"`
	// Loops is the number of claim loops of a step, by step name (default
	// 1): the number of these steps that run at the same time. A work step
	// of an outside worker does not use the GPU of the local models, so it
	// need not wait for a work step of an eval. A check takes 20 to 40
	// minutes of all cores; more check loops help only on a machine with
	// free cores.
	Loops map[string]int `json:"loops"`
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
		// Workers are the names of outside workers (Config.Workers) for a
		// run that names no model, in order of choice: the first one that
		// may see the repository does the work. Empty: the apprentice.
		Workers []string `json:"workers"`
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
	// Workers are the outside workers of this host by name (worker.go): a
	// coding agent that does the work rounds of a code change in place of
	// the apprentice. A run whose model var names a worker gets it;
	// apprentice.workers gives the worker of a run that names no model.
	Workers map[string]Worker `json:"workers"`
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
		// AllowHostNetwork lets a sandbox use the network of the runner
		// machine when Magi has no egress proxy for runners or this
		// sandbox kind cannot use it (Seatbelt). Without it, prepare
		// fails before the sandbox starts (egress.go).
		AllowHostNetwork bool `json:"allow_host_network"`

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
	fix(&c.CredentialFile)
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
	agents := []*AgentCommand{&c.Checker, &c.Planner}
	workers := map[string]*Worker{}
	for name, w := range c.Workers {
		if len(w.Command) == 0 {
			return c, fmt.Errorf("%s: worker %s has no command", path, name)
		}
		workers[name] = &w
		agents = append(agents, &workers[name].AgentCommand)
	}
	for _, name := range c.Apprentice.Workers {
		if _, ok := c.Workers[name]; !ok {
			return c, fmt.Errorf("%s: apprentice.workers names %q, which is not in workers", path, name)
		}
	}
	for step, n := range c.Loops {
		// A misspelt step would start no loop, and the runner would run one
		// such step at a time with no sign of the error.
		if !slices.Contains(Steps, step) {
			return c, fmt.Errorf("%s: loops names %q, which is not a step of the runner", path, step)
		}
		if n < 1 {
			return c, fmt.Errorf("%s: loops.%s is %d; the least is 1", path, step, n)
		}
	}
	for _, ac := range agents {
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
	for name, w := range workers {
		if f := w.ModuleFetch; f != nil {
			// The downloads go to the module cache that the view of the worker
			// has: a fetch to another cache gives the worker nothing.
			if !filepath.IsAbs(expandHome(w.Env["GOMODCACHE"])) {
				return c, fmt.Errorf("%s: worker %s has module_fetch: set env.GOMODCACHE to an absolute path or ~/", path, name)
			}
			if f.GoProxy == "" || f.GoProxy == "off" {
				return c, fmt.Errorf("%s: worker %s: module_fetch.goproxy is required, for example https://proxy.golang.org", path, name)
			}
		}
		c.Workers[name] = *w
	}
	for k, v := range c.Sandbox.Env {
		// A path list can have more than one home path. With only the
		// first one expanded, the database tools and csilgen were not on the
		// PATH of a task, and its check skipped the database tests.
		c.Sandbox.Env[k] = strings.ReplaceAll(":"+v, ":~/", ":"+home+"/")[1:]
	}
	shareRust(&c)
	testBrowser(&c)
	shareBrowser(&c)
	if c.Server == "" || c.Name == "" || c.LinkchainURL == "" || c.CredentialFile == "" || c.StateDir == "" {
		return c, fmt.Errorf("%s: server, name, linkchain_url, credential_file, and state_dir are required", path)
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

// shareRust gives the checker and each outside worker the Rust toolchain
// of the sandbox (the runner tools): the directory of rustup on the
// sandbox PATH first on their PATH, RUSTUP_HOME, and CARGO_HOME, with these
// paths in their view. A check of an agent then builds with the same
// toolchain as the sandbox and the release build, and not with the rustc
// of the host. An agent with its own RUSTUP_HOME keeps its settings.
func shareRust(c *Config) {
	rustup, bin := c.Sandbox.Env["RUSTUP_HOME"], ""
	for _, d := range filepath.SplitList(c.Sandbox.Env["PATH"]) {
		if fi, err := os.Stat(filepath.Join(d, "rustup")); err == nil && !fi.IsDir() {
			bin = d
			break
		}
	}
	if rustup == "" || bin == "" || !dirExists(rustup) {
		return
	}
	cargo := c.Sandbox.Env["CARGO_HOME"]
	add := func(list []string, p string) []string {
		if slices.Contains(list, p) {
			return list
		}
		return append(list, p)
	}
	share := func(a *AgentCommand) {
		if len(a.Command) == 0 {
			return
		}
		if _, ok := a.Env["RUSTUP_HOME"]; ok {
			return
		}
		env := map[string]string{}
		for k, v := range a.Env {
			env[k] = v
		}
		env["RUSTUP_HOME"] = rustup
		env["PATH"] = bin + ":" + cmp.Or(env["PATH"], agentPath)
		a.ReadOnly = add(add(a.ReadOnly, bin), rustup)
		// CARGO_HOME is the cache of the sandbox (sandbox.shared): the
		// runner makes it at the start, so the view can bind it.
		if cargo != "" {
			env["CARGO_HOME"] = cargo
			if slices.Contains(c.Sandbox.Shared, cargo) {
				a.Writable = add(a.Writable, cargo)
			}
		}
		a.Env = env
	}
	share(&c.Checker)
	for name, w := range c.Workers {
		share(&w.AgentCommand)
		c.Workers[name] = w
	}
}

// testBrowser sets MAGI_TEST_BROWSER of the sandbox to the browser of the
// runner tools (TOOLS/browser/chrome, tools/install-runner-tools.sh), so
// that the browser tests of the web client run in a task. The browser must
// be in a read-only directory of the sandbox: the guest root of a task VM
// has only /usr of the host, with no /opt. A configuration that sets
// MAGI_TEST_BROWSER keeps it.
func testBrowser(c *Config) {
	if _, ok := c.Sandbox.Env["MAGI_TEST_BROWSER"]; ok {
		return
	}
	for _, d := range c.Sandbox.ReadOnly {
		candidates := []string{filepath.Join(d, "browser", "chrome")}
		if filepath.Base(d) == "browser" {
			candidates = append(candidates, filepath.Join(d, "chrome"))
		}
		for _, p := range candidates {
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				if c.Sandbox.Env == nil {
					c.Sandbox.Env = map[string]string{}
				}
				c.Sandbox.Env["MAGI_TEST_BROWSER"] = p
				return
			}
		}
	}
}

// shareBrowser gives the checker and each outside worker the browser of
// the sandbox: MAGI_TEST_BROWSER, and its directory in their view. Without
// it, their browser tests find the Chrome of /opt on the PATH. That Chrome
// stops at its start in the sandbox of a coding agent (no Unix socket for
// its process singleton), and each browser test fails with no result. An
// agent with its own MAGI_TEST_BROWSER keeps it. agentBrowser takes the
// browser away again for a tree that cannot use it.
func shareBrowser(c *Config) {
	b := c.Sandbox.Env["MAGI_TEST_BROWSER"]
	if b == "" {
		return
	}
	share := func(a *AgentCommand) {
		if len(a.Command) == 0 {
			return
		}
		if _, ok := a.Env["MAGI_TEST_BROWSER"]; ok {
			return
		}
		env := map[string]string{}
		for k, v := range a.Env {
			env[k] = v
		}
		env["MAGI_TEST_BROWSER"] = b
		a.Env = env
		// The link TOOLS/browser/chrome names a file in its own directory. A
		// name with no directory is a program on the PATH of the view.
		if d := filepath.Dir(b); filepath.IsAbs(d) && !slices.Contains(a.ReadOnly, d) {
			a.ReadOnly = append(a.ReadOnly, d)
		}
	}
	share(&c.Checker)
	for name, w := range c.Workers {
		share(&w.AgentCommand)
		c.Workers[name] = w
	}
}

// Steps are the steps that a runner runs: those of a code change,
// "investigate", the step of the apprentice for a question
// (compose.Investigation), and "study", the step of the apprentice that
// reads a repository for the knowledge graph (compose.Study).
var Steps = []string{"prepare", "work", "investigate", "study", "check", "merge", "rebuild", "publish", "pr-check", "pr-merge", "deploy", "keep", "retry", "cleanup"}

// heartbeatEvery is the time between two heartbeats of a step. Magi gives
// a lease of some minutes for each heartbeat (compose: runnerLease), so a
// step lives through some heartbeats that fail while Magi starts again.
const heartbeatEvery = 30 * time.Second

// gaveBack is the outcome of a step that the runner gives back when it
// stops: the workflow service offers the step again at once, and the step
// does not use one of its attempts.
const gaveBack = "lost"

// Runner runs steps.
type Runner struct {
	Cfg    Config
	Log    *slog.Logger
	Magi   *magiapi.RunnerClient
	Boxes  *sandbox.Sandboxes
	Source *sourceserver.Service
	// Tokens gives the token of the runner for the calls to Magi
	// (TokenSource). Nil: the runner has no token.
	Tokens tokens.Machine
	// exec is the loopback execution API for the apprentice.
	execURL, execTokenFile string
	// cfgPath is the configuration file; a new release gets it too.
	cfgPath string
	version string
	busy    atomic.Int64 // steps that run now
	// claimMu guards open and running. A loop counts itself in open from
	// before its claim to the end of the step. The update starts when open
	// is 0, and from then on no loop opens a claim (openClaim). Thus no step
	// starts after the update saw that no step runs.
	claimMu sync.Mutex
	open    int
	running map[string]int // the runs whose steps run now: the count of their steps
	// held are the steps that a claim gave during an update wait and that
	// are not of a run in flight (hold), by claim: the end of each hold.
	held map[string]context.CancelFunc
	// loops counts the step loops, so that Run can wait for them.
	loops    sync.WaitGroup
	updating atomic.Bool // an update waits or is in work: no new work step starts
	// updateSince is the start of the update wait (UnixNano), for
	// updateGrace.
	updateSince atomic.Int64
	// givable are the running steps that a waiting update can give back
	// (updateGivesBack), by claim: the end of each step. claimMu guards it
	// and updateGave, the line of the status that tells the give-back.
	givable    map[string]context.CancelFunc
	updateGave string
	// working are the work steps that run now, by claim. An update waits
	// for them (updateClosed). claimMu guards it.
	working map[string]*workingStep
	// changedHook replaces the look into the work tree (changed) in a test.
	changedHook func(magiapi.RunnerAssignment) bool
	// heartbeatEvery replaces the time between two heartbeats in a test.
	heartbeatEvery time.Duration
	// proxies are the proxy sockets of the environments (egress.go).
	mu      sync.Mutex
	proxies map[string]net.Listener
	// browserTrees are the outputs of browserTreeScript in the work tree
	// of the environments (browserTree). localExec gives the runner
	// browser only to a tree whose harness can start it.
	browserTrees map[string]string
}

// New returns a runner for the configuration file at cfgPath.
func New(cfgPath string, cfg Config, log *slog.Logger, m *magiapi.RunnerClient, boxes *sandbox.Sandboxes, src *sourceserver.Service) *Runner {
	return &Runner{Cfg: cfg, Log: log, Magi: m, Boxes: boxes, Source: src, cfgPath: cfgPath, version: selfupdate.Version()}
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
		r.version = selfupdate.Version()
	}
	// The forges of the runner give their tokens to Git through a helper.
	if env, err := r.gitAskpass(); err != nil {
		return err
	} else if len(env) > 0 && r.Source != nil {
		r.Source.UpstreamEnv = env
	}
	if err := r.ensureRepos(ctx); err != nil {
		return err
	}
	ctx, stopAll := context.WithCancel(ctx)
	defer stopAll()
	// The credential renews through linkchain (TokenSource).
	if r.Tokens != nil {
		go r.Tokens.Keep(ctx)
	}
	restart := make(chan struct{})
	go r.helloLoop(ctx, func() { close(restart) })
	stopExec, err := r.startExec()
	if err != nil {
		return err
	}
	defer stopExec()
	handlers := map[string]handler{"prepare": r.prepare, "work": r.work, "investigate": r.work, "study": r.study, "check": r.check,
		"merge": r.merge, "rebuild": r.rebuild, "publish": r.publish, "pr-check": r.prCheck, "pr-merge": r.prMerge, "deploy": r.deploy, "keep": r.keep, "retry": r.retry, "cleanup": r.cleanup}
	// The list is made before a loop starts: the steps of this process get
	// their files after it.
	old, _ := filepath.Glob(filepath.Join(r.claimsDir(), "claim-*.json"))
	r.keepOldCopies(ctx, old)
	go r.giveBackOld(ctx, old)
	// Magi refuses the publish queue to a runner without the scope, so
	// that loop would only fail. A new token takes effect at the next start.
	approved := r.approved()
	if !approved {
		r.Log.Warn(notApprovedLine)
	}
	for _, step := range Steps {
		if step == "publish" && !approved {
			continue
		}
		for range r.loopsOf(step) {
			r.loops.Add(1)
			go func() {
				defer r.loops.Done()
				r.loop(ctx, step, handlers[step])
			}()
		}
	}
	go r.collect(ctx)
	go r.terminalLoop(ctx)
	r.Log.Info("runner started", "server", r.Cfg.Server, "name", r.Cfg.Name, "version", r.version)
	var end error
	select {
	case <-ctx.Done():
	case <-restart:
		end = ErrRestart
	}
	// A step that runs now gives itself back to Magi (handle). Wait for
	// that: without it the step waits for the end of its lease.
	stopAll()
	stopped := make(chan struct{})
	go func() { r.loops.Wait(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(stopWait):
		r.Log.Warn("a step did not stop in time; its lease will expire")
	}
	return end
}

// loopsOf is the number of claim loops of a step: loops of the
// configuration, or one.
func (r *Runner) loopsOf(step string) int {
	if n := r.Cfg.Loops[step]; n > 1 {
		return n
	}
	return 1
}

// stopWait is how long a runner that stops waits for its steps to stop and
// to give themselves back.
const stopWait = 20 * time.Second

func (r *Runner) loop(ctx context.Context, step string, h handler) {
	queue := "runner." + r.Cfg.Name + "." + step
	for ctx.Err() == nil {
		if !r.claimAndRun(ctx, queue, h) {
			sleep(ctx, 5*time.Second)
		}
	}
}

// claimAndRun claims one step and runs it. It gives false when the loop
// must wait before the next claim.
func (r *Runner) claimAndRun(ctx context.Context, queue string, h handler) bool {
	if !r.openClaim(queue) {
		return false
	}
	defer func() {
		r.claimMu.Lock()
		r.open--
		r.claimMu.Unlock()
	}()
	res, err := r.Magi.Claim(ctx, magiapi.RunnerClaimRequest{Queue: queue, WaitMs: ptr(uint64(20000))})
	if err != nil {
		if ctx.Err() == nil {
			r.Log.Warn("claim failed", "queue", queue, "err", err)
		}
		return false
	}
	if res.Assignment != nil {
		// A claim that was open when the update started can give a work
		// step, and each claim that was open when the update closed can give
		// a step. The step does not run now: the new release runs it.
		if a := *res.Assignment; r.updating.Load() && (a.Step == "work" || r.updateClosedNow()) {
			r.hold(ctx, a)
			return false
		}
		r.handle(ctx, *res.Assignment, h)
	}
	return true
}

// openClaim counts a claim of queue in open, or refuses it during an
// update. While an update waits, the runner claims each step but a work
// step: a new run (an investigation, a study, the prepare of a code
// change) starts at once, and the runs in flight get their next steps. A
// new work step waits for the update. When the update closes
// (updateClosed), no claim opens: the steps that run end or are given
// back, and the update starts.
func (r *Runner) openClaim(queue string) bool {
	r.claimMu.Lock()
	defer r.claimMu.Unlock()
	if r.updating.Load() && (strings.HasSuffix(queue, ".work") || r.updateClosed()) {
		return false
	}
	r.open++
	return true
}

// updateGrace is the shortest time that the runner claims steps while an
// update waits. On a busy runner the steps of the runs in flight overlap,
// so a moment with no step that runs does not come: the update waited, and
// each new run waited behind it, for hours (dev, 2026-12-13). After this
// time, when no work step runs, the runner opens no claim, the update
// waits only for the steps that run, and then starts. It is short: a new
// run waits for the update from then on, and with updateStepWait the
// limit is 2 minutes (updateStepWait tells why). A variable, so that a
// test can make it short.
var updateGrace = time.Minute

// updateOverdue tells if an update waits for longer than updateGrace.
func (r *Runner) updateOverdue() bool {
	since := r.updateSince.Load()
	return r.updating.Load() && since != 0 && time.Since(time.Unix(0, since)) > updateGrace
}

// updateClosed tells if a waiting update opens no claim: no step runs, or
// no work step runs after updateGrace. While a work step runs, the update
// waits for it and the runner claims the other steps. No new work step
// starts during the update, so the wait ends when the work steps that run
// end. The caller holds claimMu.
func (r *Runner) updateClosed() bool {
	return r.updating.Load() && (len(r.running) == 0 || (len(r.working) == 0 && r.updateOverdue()))
}

// updateClosedNow is updateClosed for a caller that does not hold claimMu.
func (r *Runner) updateClosedNow() bool {
	r.claimMu.Lock()
	defer r.claimMu.Unlock()
	return r.updateClosed()
}

// workingStep is a work step that runs (Runner.working).
type workingStep struct {
	run   string
	start time.Time
	// limit is the round limit of the worker (roundLimit). told is true
	// after the update logged that the step runs for longer.
	limit time.Duration
	told  bool
}

// roundLimit is the time limit of one round of the work step a: the
// timeout of its outside worker, or the limit of the apprentice.
func (r *Runner) roundLimit(a magiapi.RunnerAssignment) time.Duration {
	if name, w, err := r.outsideWorker(a); err == nil && name != "" {
		return w.timeout()
	}
	if question(a) {
		return questionSeconds * time.Second
	}
	return workSeconds * time.Second
}

// hold keeps the claim of a step that a claim gave during an update wait
// and that must not start now (claimAndRun), with heartbeats, and does not
// run it. The step does not count as a step that runs: the update does not
// wait for it. The queue gives its next step to the next claim. The update
// gives the step back once when it starts (giveBackHeld), and the new
// release takes it. A step that the runner gave back at each claim lost
// its worker each time: the workflow service fails a run after some such
// losses.
func (r *Runner) hold(ctx context.Context, a magiapi.RunnerAssignment) {
	log := r.Log.With("run", a.Run, "step", a.Step)
	st := magiapi.RunnerStep{Run: a.Run, Step: a.Step, Claim: a.Claim}
	hctx, stop := context.WithCancel(ctx)
	r.claimMu.Lock()
	if r.held == nil {
		r.held = map[string]context.CancelFunc{}
	}
	r.held[a.Claim] = stop
	r.claimMu.Unlock()
	every := r.heartbeatEvery
	if every <= 0 {
		every = heartbeatEvery
	}
	log.Info("an update waits: holding a step until the update starts")
	r.loops.Add(1) // Run waits for the give-back when the runner stops
	go func() {
		defer r.loops.Done()
		defer stop()
		defer func() {
			r.claimMu.Lock()
			delete(r.held, a.Claim)
			r.claimMu.Unlock()
		}()
		// A process that ends with no word leaves the claim: the next
		// process gives the step back (giveBackOld).
		forget := r.keepClaim(st)
		defer forget()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-hctx.Done():
				bctx, done := context.WithTimeout(context.WithoutCancel(ctx), stopWait/2)
				_, err := r.Magi.Complete(bctx, magiapi.RunnerCompleteRequest{Step: st, Outcome: gaveBack})
				done()
				if err != nil {
					log.Warn("could not give back a held step, so its lease will expire", "err", err)
					return
				}
				log.Info("gave back a held step")
				return
			case <-t.C:
				bctx, done := context.WithTimeout(ctx, max(every, 5*time.Second))
				_, err := r.Magi.Heartbeat(bctx, st)
				done()
				if err != nil && claimGone(err) {
					log.Warn("the claim of a held step was lost", "err", err)
					return
				}
			}
		}
	}()
}

// giveBackHeld gives back the held steps (hold).
func (r *Runner) giveBackHeld() {
	r.claimMu.Lock()
	defer r.claimMu.Unlock()
	for _, stop := range r.held {
		stop()
	}
}

// handle runs one step with heartbeats. A lost claim (for example a
// cancelled run) stops the step.
func (r *Runner) handle(ctx context.Context, a magiapi.RunnerAssignment, h handler) {
	r.busy.Add(1)
	defer r.busy.Add(-1)
	r.claimMu.Lock()
	if r.running == nil {
		r.running = map[string]int{}
	}
	r.running[a.Run]++
	r.claimMu.Unlock()
	defer func() {
		r.claimMu.Lock()
		if r.running[a.Run]--; r.running[a.Run] == 0 {
			delete(r.running, a.Run)
		}
		r.claimMu.Unlock()
	}()
	log := r.Log.With("run", a.Run, "step", a.Step, "attempt", a.Attempt)
	st := magiapi.RunnerStep{Run: a.Run, Step: a.Step, Claim: a.Claim}
	// The claim is on the disk while the step runs: a process that ends
	// with no word (a kill, a power loss) leaves it, and the next process
	// gives the step back at once (giveBackOld).
	forget := r.keepClaim(st)
	defer forget()
	// An update that waits too long ends gctx of a long step
	// (giveBackLong): the step is given back as at a stop of the runner.
	gctx, giveBack := context.WithCancel(ctx)
	defer giveBack()
	if updateGivesBack[a.Step] {
		r.claimMu.Lock()
		if r.givable == nil {
			r.givable = map[string]context.CancelFunc{}
		}
		r.givable[a.Claim] = giveBack
		r.claimMu.Unlock()
		defer func() {
			r.claimMu.Lock()
			delete(r.givable, a.Claim)
			r.claimMu.Unlock()
		}()
	}
	if a.Step == "work" {
		w := &workingStep{run: a.Run, start: time.Now(), limit: r.roundLimit(a)}
		r.claimMu.Lock()
		if r.working == nil {
			r.working = map[string]*workingStep{}
		}
		r.working[a.Claim] = w
		r.claimMu.Unlock()
		defer func() {
			r.claimMu.Lock()
			delete(r.working, a.Claim)
			r.claimMu.Unlock()
		}()
	}
	hctx, stop := context.WithCancel(gctx)
	defer stop()
	hctx, asked := withStopAsk(hctx)
	every := r.heartbeatEvery
	if every <= 0 {
		every = heartbeatEvery
	}
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-hctx.Done():
				return
			case <-t.C:
				// A heartbeat that hangs must not stop the next ones.
				bctx, done := context.WithTimeout(ctx, max(every, 5*time.Second))
				ack, err := r.Magi.Heartbeat(bctx, st)
				done()
				if err != nil {
					log.Warn("heartbeat failed", "err", err)
					if claimGone(err) {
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
	if gctx.Err() != nil {
		// The runner stops, or an update gives the step back. The step is
		// not done and did not fail: give it back, so that the next start
		// of the runner gets it at once. A step that ends at this same
		// moment is given back too: what it gives can be the result of the
		// stop and not of the work.
		why := "stopped before the step finished"
		if ctx.Err() == nil {
			why = "an update ended the step before it finished"
		}
		bctx, done := context.WithTimeout(context.WithoutCancel(ctx), stopWait/2)
		defer done()
		if _, err := r.Magi.Complete(bctx, magiapi.RunnerCompleteRequest{Step: st, Outcome: gaveBack}); err != nil {
			log.Warn(why+"; could not give the step back, so its lease will expire", "err", err)
			return
		}
		log.Warn(why + "; gave the step back")
		return
	}
	if hctx.Err() != nil {
		log.Warn("claim lost; not completing")
		return
	}
	req := magiapi.RunnerCompleteRequest{Step: st, Outcome: res.Outcome, Outputs: res.Outputs}
	switch {
	case err != nil && notReached(err):
		// The step could not get to Magi (the client tried for some
		// minutes). That is not a failure of the step: it runs again.
		log.Error("step stopped: Magi was not reachable", "err", err)
		req.Outcome, req.Outputs, req.Error = gaveBack, nil, ptr(err.Error())
	case err != nil:
		log.Error("step failed", "err", err)
		req.Outcome, req.Error = "fail", ptr(err.Error())
	}
	r.complete(ctx, hctx, log, req)
}

// claimsDir has one file for each step that this runner works on now.
func (r *Runner) claimsDir() string { return filepath.Join(r.Cfg.StateDir, "claims") }

// keepClaim writes the claim of a step to the disk. The function that it
// gives removes the file.
func (r *Runner) keepClaim(st magiapi.RunnerStep) func() {
	if err := os.MkdirAll(r.claimsDir(), 0o700); err != nil {
		r.Log.Warn("keep claim", "err", err)
		return func() {}
	}
	f, err := os.CreateTemp(r.claimsDir(), "claim-*.json")
	if err != nil {
		r.Log.Warn("keep claim", "err", err)
		return func() {}
	}
	b, _ := json.Marshal(st)
	f.Write(b)
	f.Close()
	return func() { os.Remove(f.Name()) }
}

// keepOldCopies keeps the work of the outside workers (keepCopy) in the
// steps that an earlier process of this runner had when it ended with no
// word, before giveBackOld gives the steps back. It runs before the loops
// start: a loop can get the same step again, and the new copy of the step
// has the same directory. A copy that it cannot apply stays for the next
// attempt of the step.
func (r *Runner) keepOldCopies(ctx context.Context, files []string) {
	for _, f := range files {
		var st magiapi.RunnerStep
		b, err := os.ReadFile(f)
		if err != nil || json.Unmarshal(b, &st) != nil || st.Run == "" {
			continue
		}
		kctx, done := context.WithTimeout(ctx, 2*time.Minute)
		if err := r.keepCopy(kctx, st); err != nil {
			r.Log.Warn("could not keep the work of the outside worker of an earlier process", "run", st.Run, "step", st.Step, "err", err)
		}
		done()
	}
}

// giveBackOld gives back the steps that an earlier process of this runner
// had when it ended with no word. Without it each such step waits for the
// end of its lease, and the runner sits there with no work. A claim that
// Magi refuses is not current (the step ended, or its lease is over): the
// file goes. With no answer of Magi the file stays for the next try.
func (r *Runner) giveBackOld(ctx context.Context, files []string) {
	for wait := 2 * time.Second; len(files) > 0 && ctx.Err() == nil; wait = min(2*wait, time.Minute) {
		var left []string
		for _, f := range files {
			var st magiapi.RunnerStep
			b, err := os.ReadFile(f)
			if err != nil || json.Unmarshal(b, &st) != nil || st.Claim == "" {
				os.Remove(f)
				continue
			}
			cctx, done := context.WithTimeout(ctx, 30*time.Second)
			_, err = r.Magi.Complete(cctx, magiapi.RunnerCompleteRequest{Step: st, Outcome: gaveBack})
			done()
			switch {
			case err == nil:
				r.Log.Warn("gave back a step of an earlier process of this runner", "run", st.Run, "step", st.Step)
				os.Remove(f)
			case rpc.Refused(err):
				os.Remove(f)
			default:
				left = append(left, f)
			}
		}
		if files = left; len(files) > 0 {
			sleep(ctx, wait)
		}
	}
}

// completeFor is how long a runner sends the result of a step. A result
// that Magi does not take in this time is given up: the step loses its
// claim and runs again.
var completeFor = 30 * time.Minute

// complete sends the result of a step until Magi has it or refuses it. The
// result can be an hour of work. The heartbeats go on in this time; they
// end hctx when the claim is lost. ctx ends when the runner stops: the
// result is then sent one more time, with its own time.
func (r *Runner) complete(ctx, hctx context.Context, log *slog.Logger, req magiapi.RunnerCompleteRequest) {
	start := time.Now()
	for wait := time.Second; ; wait = min(2*wait, 15*time.Second) {
		cctx, done := context.WithTimeout(hctx, time.Minute)
		_, err := r.Magi.Complete(cctx, req)
		done()
		if err == nil {
			log.Info("step finished", "outcome", req.Outcome)
			return
		}
		switch {
		case rpc.Refused(err):
			// 409 of Magi: the claim is not current, for example because an
			// earlier try of this call got through.
			log.Error("complete refused", "err", err)
			return
		case ctx.Err() != nil:
			// The runner stops with a result in its hands. One try with its
			// own time: without it the next worker does the step again.
			bctx, done := context.WithTimeout(context.WithoutCancel(ctx), stopWait/2)
			_, err := r.Magi.Complete(bctx, req)
			done()
			log.Warn("the runner stops; sent the result one more time", "outcome", req.Outcome, "err", err)
			return
		case hctx.Err() != nil:
			log.Warn("the claim was lost before Magi got the result", "outcome", req.Outcome)
			return
		case time.Since(start) > completeFor:
			log.Error("gave the result up: Magi did not take it", "outcome", req.Outcome, "after", completeFor, "err", err)
			return
		}
		log.Warn("complete failed; trying again", "err", err)
		sleep(hctx, wait)
	}
}

// noAnswer marks the error of a call that got no answer of Magi that
// settles it: no connection, a connection that broke, the answer of a
// gateway, or an error of Magi that is not about the request (5xx).
type noAnswer struct{ err error }

func (e *noAnswer) Error() string { return e.err.Error() }
func (e *noAnswer) Unwrap() error { return e.err }

// notReached tells if err is such a call. A step that ends with it did
// not fail: Magi or a part behind Magi was away.
func notReached(err error) bool {
	var e *noAnswer
	return errors.As(err, &e)
}

// magiWait is how long a call of a step waits for Magi.
var magiWait = 10 * time.Minute

// twice are the operations that a step can send two times with no harm:
// they read, or they write a thing that has its own identity (an artifact
// by its digest). A status line and a message are not in the list: Magi
// can have them from the first try, and a second one is a second line or
// a second message. They are lost while Magi is away. The loops of the
// runner send the other operations again in their own way (claim,
// heartbeat, complete).
var twice = map[string]bool{"put-artifact": true, "get-artifact": true, "run-status": true, "egress-access": true, "get-package": true}

// Transport is the connection of a runner to Magi. Magi starts again at
// each release of itself, and the parts behind it start again too. A call
// of a step waits for that: the step must not fail because of it. An error
// that stays is marked (notReached), so that the step is given back.
type Transport struct{ Client *rpc.Client }

func (t Transport) Call(ctx context.Context, service, op string, req []byte) ([]byte, error) {
	start := time.Now()
	for wait := 500 * time.Millisecond; ; wait = min(2*wait, 10*time.Second) {
		body, err := t.Client.Call(ctx, service, op, req)
		if err == nil || ctx.Err() != nil || rpc.Refused(err) {
			return body, err
		}
		if !twice[op] || time.Since(start)+wait > magiWait {
			return nil, &noAnswer{err}
		}
		select {
		case <-ctx.Done():
			return nil, &noAnswer{err}
		case <-time.After(wait):
		}
	}
}

// claimGone tells if err says that the claim of a step is not current (the
// run ended, or a different worker has the step). Only Magi itself can say
// that: a gateway answers 404 too while Magi starts.
func claimGone(err error) bool {
	c := rpc.CodeOf(err)
	return rpc.FromService(err) && (c == 409 || c == 404)
}

func (r *Runner) note(ctx context.Context, st magiapi.RunnerStep, msg string) {
	r.noteCost(ctx, st, msg, nil)
}

// noteCost sends a note with the dollars that the step spent so far; nil
// for no cost.
func (r *Runner) noteCost(ctx context.Context, st magiapi.RunnerStep, msg string, cost *float64) {
	if _, err := r.Magi.Progress(ctx, magiapi.RunnerProgressRequest{Step: st, Note: msg, CostUsd: cost}); err != nil {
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
// cancel, when no cleanup step runs. It also removes the environment of a
// run that Magi releases (an eval run at review), because a waiting run
// keeps a VM of many GB. The copies of outside workers of such a run are
// set aside, and the copies that were set aside go after asideFor.
func (r *Runner) collect(ctx context.Context) {
	for ctx.Err() == nil {
		for _, id := range r.Boxes.List() {
			st, err := r.Magi.RunStatus(ctx, magiapi.RunnerRunStatusRequest{Run: id})
			switch {
			// Only Magi itself can say that a run is not there: a gateway
			// answers 404 too while Magi starts, and the work must stay.
			case rpc.CodeOf(err) == 404 && rpc.FromService(err), err == nil && (st.Status == "succeeded" || st.Status == "failed" || st.Status == "cancelled" || deref(st.Release)):
				r.Log.Info("removing environment of an ended or released run", "run", id, "status", st.Status)
				if err := r.removeBox(id); err != nil {
					r.Log.Warn("remove environment", "run", id, "err", err)
				} else {
					r.asideRunCopies(id)
				}
			case err == nil && !r.Boxes.Alive(id):
				// The runner restarted while the run waits (for example
				// for review): start envd again on the kept work.
				if err := r.resumeBox(id); err != nil {
					r.Log.Warn("resume environment", "run", id, "err", err)
				}
			}
		}
		r.dropAsideCopies(time.Now())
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

// TokenSource gives the token of the runner from its linkchain credential.
func TokenSource(cfg Config, log *slog.Logger) (tokens.Machine, error) {
	src, err := tokens.Load(tokens.Config{LinkchainURL: cfg.LinkchainURL, CredentialFile: cfg.CredentialFile, Log: log})
	if err != nil {
		return nil, fmt.Errorf("runner token: %w", err)
	}
	return src, nil
}

// token gives the current token of the runner, or "" with a log line.
// Without Tokens the runner has no token.
func (r *Runner) token() string {
	return tokens.Func(r.Tokens, r.Log)()
}
