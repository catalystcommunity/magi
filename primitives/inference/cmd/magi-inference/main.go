// Command magi-inference runs an inference host. It reads one JSON config
// file; see primitives/inference/README.md.
//
//	magi-inference -config FILE [-log FILE]             run the host
//	magi-inference supervise -config FILE [-log FILE]   run the current release, roll back failed updates
//	magi-inference selftest -config FILE                test this release with the configuration
//	magi-inference install -config FILE -version V PACKAGE   install a first release
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/revconn"
	"github.com/catalystcommunity/magi/lib/rpc"
	"github.com/catalystcommunity/magi/lib/selfupdate"
	api "github.com/catalystcommunity/magi/primitives/inference/api"
	"github.com/catalystcommunity/magi/primitives/inference/host"
	"github.com/catalystcommunity/magi/primitives/inference/update"
)

type config struct {
	// Listen is the address for callers that connect in. Default
	// 127.0.0.1:8095; with connect and no listen, the host does not listen.
	Listen  *string  `json:"listen"`
	Connect *connect `json:"connect"`
	// LinkchainIssuer and LinkchainJWKS verify the calls of Magi: linkchain
	// access tokens of service:magi with the scope inference:use, as the
	// services of Magi verify tokens (lib/authn).
	LinkchainIssuer string      `json:"linkchain_issuer"`
	LinkchainJWKS   string      `json:"linkchain_jwks"`
	Engine          host.Engine `json:"engine"`
	// Engines are more engines; a load starts one next to the engines that
	// run (README, "More than one engine").
	Engines []host.Engine `json:"engines"`
	// GPUMarginMiB is the GPU memory that stays free when the host starts
	// an engine; MinFreeDiskMiB is the free disk that a download of a model
	// file must leave (README, "More than one engine", "Model downloads").
	GPUMarginMiB   *int `json:"gpu_margin_mib"`
	MinFreeDiskMiB *int `json:"min_free_disk_mib"`
	// Agents are model names that a command-line coding agent answers
	// (README, "Agents").
	Agents []host.Agent `json:"agents"`
	Rules  *host.Rules  `json:"rules"`
	// IgnoreUnits are the systemd units of Magi's own work on the machine
	// (README, "Busy rules"). Default: the units of a Magi runner.
	IgnoreUnits []string      `json:"ignore_units"`
	IdleStop    host.Duration `json:"idle_stop"`
	StartWait   host.Duration `json:"start_wait"`
	LogFile     string        `json:"engine_log"`
	// ModelDirs are more directories with model files (README, "Model
	// files").
	ModelDirs []string `json:"model_dirs"`
	// StateDir is a directory that the host can write: the cache of the
	// model file hashes and the releases of the host (README, "Updates")
	// are there. Default: the directory of connect.credential_file.
	StateDir string `json:"state_dir"`
}

// connect: the host connects out to Magi and serves the same API on those
// connections (lib/revconn). Then it needs no open port.
type connect struct {
	URL string `json:"url"` // https://<magi>/inference/connect
	// LinkchainURL (the public URL of linkchain) and CredentialFile (the
	// linkchain credential of inference:<name>, scope inference:host) give
	// the token of the host (lib/authn/tokens). The two are required. The
	// host renews the credential in its file, so the service account
	// needs write access to its directory.
	LinkchainURL   string `json:"linkchain_url"`
	CredentialFile string `json:"credential_file"`
	Idle           int    `json:"idle"` // idle connections; default 2
}

// source gives the token of the host for the calls to Magi: the linkchain
// credential.
func (c *connect) source(log *slog.Logger) (tokens.Machine, error) {
	src, err := tokens.Load(tokens.Config{LinkchainURL: c.LinkchainURL, CredentialFile: c.CredentialFile, Log: log})
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	return src, nil
}

func main() {
	args := os.Args[1:]
	mode := "run"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		mode, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("magi-inference", flag.ExitOnError)
	path := fs.String("config", os.Getenv("MAGI_INFERENCE_CONFIG"), "config file")
	logFile := fs.String("log", "", "log file (default: standard output)")
	version := fs.String("version", "", "release version (install)")
	fs.Parse(args)
	out := io.Writer(os.Stdout)
	if *logFile != "" {
		f, err := os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer f.Close()
		out = f
	}
	log := slog.New(slog.NewJSONHandler(out, nil))
	var err error
	switch mode {
	case "run":
		// runService runs as a Windows service when Windows starts the
		// program as one (service_windows.go); else until SIGINT or SIGTERM.
		err = runService(func(ctx context.Context) error { return run(ctx, *path, log) })
	case "supervise":
		err = runService(func(ctx context.Context) error { return supervise(ctx, *path, *logFile, out, log) })
	case "selftest":
		if err = selfTestConfig(*path); err == nil {
			fmt.Println("self-test passed", selfupdate.Version())
		}
	case "install":
		err = install(*path, *version, fs.Args())
	default:
		err = fmt.Errorf("unknown command %q (run, supervise, selftest, install)", mode)
	}
	if errors.Is(err, selfupdate.ErrRestart) {
		log.Info("restarting into the new release")
		os.Exit(selfupdate.ExitRestart)
	}
	if err != nil {
		log.Error("inference", "err", err)
		os.Exit(1)
	}
}

// load reads and checks the configuration.
func load(path string) (config, error) {
	if path == "" {
		return config{}, errors.New("-config or MAGI_INFERENCE_CONFIG is required")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return config{}, err
	}
	cfg := config{IdleStop: host.Duration(15 * time.Minute), IgnoreUnits: []string{"magi-runner@*.service"}}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return config{}, err
	}
	for _, u := range cfg.IgnoreUnits {
		// A bad pattern matches no unit, and the host would count that work.
		if _, err := filepath.Match(u, ""); err != nil {
			return config{}, fmt.Errorf("ignore_units: %q: %w", u, err)
		}
	}
	if cfg.LinkchainIssuer == "" || cfg.LinkchainJWKS == "" || len(cfg.Engine.Command) == 0 || cfg.Engine.Port == 0 {
		return config{}, errors.New("linkchain_issuer, linkchain_jwks, engine.command, and engine.port are required")
	}
	if err := host.CheckEngines(cfg.Engine, cfg.Engines); err != nil {
		return config{}, err
	}
	if err := host.CheckAgents(append([]host.Engine{cfg.Engine}, cfg.Engines...), cfg.Agents); err != nil {
		return config{}, err
	}
	if c := cfg.Connect; c != nil {
		if c.URL == "" || c.LinkchainURL == "" || c.CredentialFile == "" {
			return config{}, errors.New("connect needs url, linkchain_url, and credential_file")
		}
	}
	return cfg, nil
}

func run(ctx context.Context, path string, log *slog.Logger) error {
	cfg, err := load(path)
	if err != nil {
		return err
	}
	listen := ""
	if cfg.Listen != nil {
		listen = *cfg.Listen
	} else if cfg.Connect == nil {
		listen = "127.0.0.1:8095"
	}
	rules := host.DefaultRules()
	if cfg.Rules != nil {
		rules = *cfg.Rules
	}
	ver, err := cfg.verifier()
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	supervised := os.Getenv(update.EnvSupervised) != ""
	if supervised {
		// The supervisor closes the input to stop the host: Windows has no
		// stop signal for a program with no console.
		selfupdate.StopOnEOF(os.Stdin, stop)
	}
	version := selfupdate.Version()
	releases := cfg.releases()
	hcfg := host.Config{
		Engine: cfg.Engine, Engines: cfg.Engines, Agents: cfg.Agents, Rules: rules, IdleStop: time.Duration(cfg.IdleStop),
		StartWait: time.Duration(cfg.StartWait), LogFile: cfg.LogFile, ModelDirs: cfg.ModelDirs, HashCache: cfg.hashCache(), Version: version,
		GPUMarginMiB: cfg.gpuMargin(), MinFreeDiskMiB: cfg.minFreeDisk(),
	}
	if releases.State != "" {
		hcfg.UpdateError = releases.UpdateError
	}
	// Magi gives the releases of the host and the model files of its loads,
	// at the origin of connect.url, for the linkchain token of the host.
	var magi *api.InferenceReleaseClient
	var token func() string
	var src tokens.Machine
	if cfg.Connect != nil {
		u, err := url.Parse(cfg.Connect.URL)
		if err != nil {
			return err
		}
		origin := u.Scheme + "://" + u.Host
		// Each call asks the source, so a renewed token is used at once.
		if src, err = cfg.Connect.source(log); err != nil {
			return err
		}
		token = tokens.Func(src, log)
		magi = api.NewInferenceReleaseClient(rpc.NewClient(origin, token))
		hcfg.Artifacts = magi
	}
	h := host.New(hcfg, &host.System{IgnoreUnits: cfg.IgnoreUnits}, ver, log)
	done := make(chan struct{})
	go func() { h.Run(ctx); close(done) }()

	s := &rpc.Server{Verifier: ver, Log: log}
	s.Register("InferenceService", api.InferenceServiceOps(h))
	mux := rpc.Mux(s, nil)
	mux.Handle("/v1/", h.OpenAI())
	var restart atomic.Bool
	if cfg.Connect != nil {
		up := &update.Updater{Dir: releases, Version: version, Supervised: supervised && releases.State != "", Log: log,
			Magi:     magi,
			SelfTest: func(ctx context.Context, exe string) error { return selfTest(ctx, exe, path) },
			Drain:    h.Drain, Reopen: h.Reopen,
			Restart: func() { restart.Store(true); stop() }}
		a := &revconn.Agent{URL: cfg.Connect.URL, Idle: cfg.Connect.Idle, Log: log, Token: token, OnConnect: up.Kick}
		log.Info("inference connecting out", "url", cfg.Connect.URL, "model", cfg.Engine.Model, "version", version)
		go func() { a.Serve(ctx, mux) }()
		go up.Run(ctx)
		// linkchain renews the credential.
		go src.Keep(ctx)
	}
	end := func(err error) error {
		if restart.Load() {
			return selfupdate.ErrRestart
		}
		return err
	}
	if listen == "" {
		<-ctx.Done()
		<-done
		return end(nil)
	}
	log.Info("inference listening", "addr", listen, "model", cfg.Engine.Model)
	err = rpc.ListenAndServe(ctx, listen, mux)
	stop()
	<-done
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return end(err)
}

// selfTestConfig is the self-test of a release: it reads and checks the
// configuration and the linkchain verifier, as a start does.
func selfTestConfig(path string) error {
	cfg, err := load(path)
	if err != nil {
		return err
	}
	_, err = cfg.verifier()
	return err
}

// verifier checks the tokens of the calls: linkchain access tokens of the
// audience magi from linkchain_issuer, signed with a key of linkchain_jwks.
// The host (host.Caller) accepts only those of Magi.
func (c config) verifier() (*authn.Verifier, error) {
	lc, err := authn.NewLinkchain(c.LinkchainIssuer, c.LinkchainJWKS)
	if err != nil {
		return nil, fmt.Errorf("linkchain_issuer, linkchain_jwks: %w", err)
	}
	return &authn.Verifier{Linkchain: lc}, nil
}

// selfTest runs the self-test of the program file of a new release with
// the configuration of this host.
func selfTest(ctx context.Context, exe, cfgPath string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "selftest", "-config", cfgPath)
	hideWindow(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// superviseStopWait is how long the supervisor waits for the host to stop
// before it kills it. It is less than TimeoutStopSec of
// deploy/inference/magi-inference.service.
const superviseStopWait = 30 * time.Second

// supervise runs the current release of the host and keeps it running
// (lib/selfupdate).
func supervise(ctx context.Context, path, logFile string, out io.Writer, log *slog.Logger) error {
	cfg, err := load(path)
	if err != nil {
		return err
	}
	releases := cfg.releases()
	if releases.State == "" {
		return errors.New("supervise needs state_dir or connect.credential_file: the releases are there")
	}
	args := []string{"-config", path}
	if logFile != "" {
		args = append(args, "-log", logFile)
	}
	s := &selfupdate.Supervisor{Dir: releases, Args: args, Env: []string{update.EnvSupervised + "=1"}, Log: log, Stdout: out, Stderr: out,
		StopWait: superviseStopWait, Kill: killTree, Hint: "install a first release: tools/install-inference.sh, or magi-inference install (README.md, \"Updates\")"}
	return s.Run(ctx)
}

// install installs a package as the first release of the host.
func install(path, version string, args []string) error {
	if version == "" || len(args) != 1 {
		return errors.New("install -config FILE -version V PACKAGE")
	}
	cfg, err := load(path)
	if err != nil {
		return err
	}
	releases := cfg.releases()
	if releases.State == "" {
		return errors.New("install needs state_dir or connect.credential_file: the releases are there")
	}
	b, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	if err := os.MkdirAll(releases.State, 0o700); err != nil {
		return err
	}
	if err := releases.Install(version, b); err != nil {
		return err
	}
	fmt.Println("installed release", version, "in", releases.State)
	return nil
}

// stateDir is the directory that the host writes: state_dir, else the
// directory of connect.credential_file (the host writes the renewed
// credential there, so it can write there), else "".
func (c config) stateDir() string {
	switch {
	case c.StateDir != "":
		return c.StateDir
	case c.Connect != nil:
		return filepath.Dir(c.Connect.CredentialFile)
	}
	return ""
}

// releases is the directory of the releases of the host.
func (c config) releases() selfupdate.Dir {
	dir := c.stateDir()
	if dir != "" {
		dir = filepath.Join(dir, "host")
	}
	return selfupdate.Dir{State: dir, Program: update.Program}
}

// Defaults of the configuration.
const (
	defaultGPUMarginMiB   = 1024
	defaultMinFreeDiskMiB = 10240
)

func (c config) gpuMargin() int {
	if c.GPUMarginMiB != nil {
		return *c.GPUMarginMiB
	}
	return defaultGPUMarginMiB
}

func (c config) minFreeDisk() int {
	if c.MinFreeDiskMiB != nil {
		return *c.MinFreeDiskMiB
	}
	return defaultMinFreeDiskMiB
}

// hashCache is the cache file of the model file hashes, in the state
// directory, or "" when the host has no state directory.
func (c config) hashCache() string {
	dir := c.stateDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "model-files.json")
}
