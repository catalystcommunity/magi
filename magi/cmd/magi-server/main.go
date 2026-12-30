// Command magi-server serves the Magi API and runs Magi's background workers.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // MAGI_TIME_ZONE in an image with no zone files

	"github.com/catalystcommunity/magi/lib/authn"
	"net/http"

	"github.com/catalystcommunity/magi/lib/revconn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/compose"
	"github.com/catalystcommunity/magi/magi/model"
	"github.com/catalystcommunity/magi/magi/web"
	inferenceapi "github.com/catalystcommunity/magi/primitives/inference/api"
)

func main() {
	// "magi-server preflight": the release controller runs this build once
	// before it changes the Deployment (primitives/release, "Preflight").
	if len(os.Args) > 1 && os.Args[1] == "preflight" {
		log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
		if err := preflight(log); err != nil {
			log.Error("preflight failed", "err", err)
			os.Exit(1)
		}
		log.Info("preflight passed")
		return
	}
	listen := flag.String("listen", envOr("MAGI_LISTEN", ":8080"), "listen address")
	workers := flag.Bool("workers", envOr("MAGI_WORKERS", "true") == "true", "run background workers")
	flag.Parse()
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(*listen, *workers, log); err != nil {
		log.Error("exit", "err", err)
		os.Exit(1)
	}
}

func run(listen string, workers bool, log *slog.Logger) error {
	ver, err := authn.LoadVerifier()
	if err != nil {
		return err
	}
	cfg, err := compose.ConfigFromEnv()
	if err != nil {
		return err
	}
	// The page tells the web client, the CLI, and the Android app where
	// people sign in: linkchain.
	signIn, err := web.ParseSignIn(os.Getenv("MAGI_LINKCHAIN_PUBLIC_URL"))
	if err != nil {
		return err
	}
	m, err := model.FromEnv()
	if err != nil {
		return err
	}
	// MAGI_PERSONA_MODELS lists the persona endpoints in order of
	// preference, for example a local inference host and then a provider.
	persona, err := model.ChainFromEnv("MAGI_PERSONA_MODELS", m, cfg.ServiceToken.Token)
	if err != nil {
		return err
	}
	sys := compose.New(cfg, persona, log)
	sys.Coder = m
	// MAGI_LIBRARIAN_MODELS lists the librarian endpoints, usually only a
	// local inference host; without it the librarian uses the persona chain.
	if os.Getenv("MAGI_LIBRARIAN_MODELS") != "" {
		if sys.LibrarianModel, err = model.ChainFromEnv("MAGI_LIBRARIAN_MODELS", m, cfg.ServiceToken.Token); err != nil {
			return err
		}
	} else {
		sys.LibrarianModel = persona
	}
	// The egress review is background work too: the local model first.
	sys.ReviewModel = sys.LibrarianModel
	// MAGI_DETECTOR_URL: the prompt injection detector (compose/detect.go).
	if sys.Detector, err = compose.DetectorFromEnv(); err != nil {
		return err
	}
	// MAGI_MODEL_EGRESS=true: all model calls of Magi go through the egress
	// proxy, as the proxy user svc_magi. Then the provider key can be a
	// proxy secret, and Magi holds only its placeholder.
	var modelTransport http.RoundTripper
	if os.Getenv("MAGI_MODEL_EGRESS") == "true" {
		if cfg.EgressProxy == nil {
			return errors.New("MAGI_MODEL_EGRESS needs MAGI_EGRESS_PROXY")
		}
		t, err := cfg.EgressProxy.Transport(compose.ServiceUser("magi"))
		if err != nil {
			return err
		}
		modelTransport = t
		log.Info("model calls go through the egress proxy", "proxy", cfg.EgressProxy.Addr)
	}
	// MAGI_SEARCH_URL: the SearXNG service of web_search. Pages that the
	// personas read go through the egress proxy as svc_search when it is
	// set; the proxy policy must permit that user.
	if u := os.Getenv("MAGI_SEARCH_URL"); u != "" {
		web := &http.Client{Timeout: 25 * time.Second}
		if cfg.EgressProxy != nil {
			t, err := cfg.EgressProxy.Transport(compose.ServiceUser("search"))
			if err != nil {
				return err
			}
			web.Transport = t
		}
		sys.Search = &compose.Searcher{URL: u, HTTP: &http.Client{Timeout: 20 * time.Second}, Web: web}
		log.Info("web search on", "url", u, "pages_through_proxy", cfg.EgressProxy != nil)
	}
	// The calendar and Longhouse calls go through the egress proxy as
	// svc_magi when it is set: the proxy policy must permit those hosts.
	if sys.Calendar != nil || sys.Longhouse != nil {
		apps := &http.Client{Timeout: 30 * time.Second}
		if cfg.EgressProxy != nil {
			t, err := cfg.EgressProxy.Transport(compose.ServiceUser("magi"))
			if err != nil {
				return err
			}
			apps.Transport = t
		}
		if sys.Calendar != nil {
			sys.Calendar.HTTP = apps
			log.Info("calendar on", "url", sys.Calendar.URL)
		}
		if sys.Longhouse != nil {
			sys.Longhouse.HTTP = apps
			log.Info("longhouse on", "url", sys.Longhouse.URL)
		}
	}
	// Inference hosts connect out to Magi (/inference/connect) and keep
	// idle connections; a request to a host (http://<host>.revconn) uses
	// them. Other endpoints use modelTransport.
	hosts := &revconn.Pool{Log: log}
	for _, c := range []model.Chatter{model.Chain{m}, persona, sys.LibrarianModel} {
		if ch, ok := c.(model.Chain); ok {
			ch.SetTransport(hosts.Transport(modelTransport))
		}
	}
	// The reports of the hosts place the models of the catalog that have
	// no host (Watch below), and the admin view shows them
	// (admin-inference-hosts). Magi sends its own linkchain token to the
	// hosts: service:magi with the scope inference:use.
	sys.InferenceHosts = &compose.InferenceHosts{Pool: hosts, Token: cfg.ServiceToken}
	// The model catalog (MAGI_MODELS_URL) selects the model of each task;
	// the chains above are the fallback (compose/models.go).
	if sys.Models != nil {
		// MAGI_MODEL_KEY_<REF> adds the key of key_ref <ref>, for example
		// "gemini". With the egress proxy, it is a placeholder.
		keys, err := modelKeys(os.Environ())
		if err != nil {
			return err
		}
		keys["provider"] = m.APIKey
		names := make([]string, 0, len(keys))
		for k := range keys {
			names = append(names, k)
		}
		sort.Strings(names)
		log.Info("model keys", "key_refs", strings.Join(names, ","))
		router := &compose.ModelRouter{Catalog: sys.Models, Token: cfg.ServiceToken, Keys: keys,
			Transport: hosts.Transport(modelTransport), Hosts: sys.InferenceHosts, Log: log, Started: time.Now()}
		sys.Model = router.For("persona-turn", sys.Model)
		sys.LibrarianModel = router.For("librarian", sys.LibrarianModel)
		sys.ReviewModel = router.For("egress-review", sys.ReviewModel)
		sys.Router = router
		log.Info("model catalog on", "url", cfg.Models)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go sys.InferenceHosts.Watch(ctx)
	// The placement controller places the models of the roles on the
	// hosts (decision record 0016); it needs the catalog.
	go sys.PlaceWatch(ctx)
	// The lessons of code reviews are base knowledge: the repository is the
	// source of truth, and each installation gets a copy in its knowledge
	// graph. The knowledge service can start later than magi, so this retries.
	go retry(ctx, log, "base knowledge", sys.ImportBaseKnowledge)
	// The person who asked owns the learned answer of an investigation. The
	// answers of the magi service from before 2026-12-30 move to that
	// person one time: the next start finds none.
	go retry(ctx, log, "answer owners", sys.FixAnswerOwners)
	if workers && !sys.Start(ctx) {
		return nil
	}
	srv := &rpc.Server{Verifier: ver, Log: log, MaxBody: 80 << 20} // a runner uploads a build (artifacts.MaxBody)
	srv.Register("MagiService", magiapi.MagiServiceOps(&compose.Service{S: sys}))
	srv.Register("RunnerService", magiapi.RunnerServiceOps(&compose.Runners{S: sys}))
	srv.Register("EgressAskService", magiapi.EgressAskServiceOps(&compose.Egress{S: sys}))
	// Inference hosts learn their release here, with their host token.
	srv.Register("InferenceReleaseService", inferenceapi.InferenceReleaseServiceOps(&compose.InferenceReleases{S: sys}))
	mux := rpc.Mux(srv, nil)
	// The release controller checks the services that Magi needs here. The
	// readiness probe stays /healthz.
	mux.Handle("/healthz/deps", sys.DepsHandler())
	// Runners use the coding model through Magi, so they hold no provider key.
	// sys.Router is nil without a catalog: then the proxy uses the fixed model.
	mux.Handle("/runner/v1/chat/completions", compose.ModelProxy(ver, m, sys.Router, log))
	mux.Handle("/runner/v1/models/", compose.RunnerModelLimits(ver, m, sys.Router))
	// Runner sandboxes reach the egress proxy through Magi.
	mux.Handle("/runner/egress", compose.EgressTunnel(ver, sys.EgressProxy))
	// Terminals in task sandboxes: people open /api/terminal (WebSocket);
	// a runner brings the sandbox side to /runner/terminal.
	mux.Handle("/api/terminal", compose.Terminal(ver, sys))
	mux.Handle("/runner/terminal", compose.RunnerTerminal(ver, sys.Terminals))
	mux.Handle("/inference/connect", hosts.Handler(compose.InferenceHostName(ver)))
	context.AfterFunc(ctx, hosts.Close)
	mux.Handle("/", web.Handler(signIn))
	log.Info("listening", "addr", listen)
	err = rpc.ListenAndServe(ctx, listen, mux)
	// The steps of this process stopped with ctx. Each one gives itself
	// back; do not end before that is out.
	sys.WaitSteps(15 * time.Second)
	return err
}

// preflight reads the configuration as the server does, and calls one read
// operation of each service with the clients of this build. It starts no
// workers and changes nothing.
// retry calls f until it succeeds or ctx ends, with 30 s between two
// calls: a service that f needs can start later than magi.
func retry(ctx context.Context, log *slog.Logger, what string, f func(context.Context) error) {
	for {
		err := f(ctx)
		if err == nil {
			return
		}
		log.Warn(what, "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(30 * time.Second):
		}
	}
}

func preflight(log *slog.Logger) error {
	cfg, err := compose.ConfigFromEnv()
	if err != nil {
		return err
	}
	if _, err := web.ParseSignIn(os.Getenv("MAGI_LINKCHAIN_PUBLIC_URL")); err != nil {
		return err
	}
	m, err := model.FromEnv()
	if err != nil {
		return err
	}
	if _, err := modelKeys(os.Environ()); err != nil {
		return err
	}
	for _, v := range []string{"MAGI_PERSONA_MODELS", "MAGI_LIBRARIAN_MODELS"} {
		if os.Getenv(v) != "" {
			if _, err := model.ChainFromEnv(v, m, cfg.ServiceToken.Token); err != nil {
				return fmt.Errorf("%s: %w", v, err)
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	checks := compose.New(cfg, m, log).CheckDeps(ctx)
	for _, c := range checks {
		if c.Err != nil {
			log.Error("dependency", "service", c.Name, "ms", c.Ms, "err", c.Err.Error())
		} else {
			log.Info("dependency", "service", c.Name, "ms", c.Ms)
		}
	}
	if bad := compose.DepsFailed(checks); bad != nil {
		return fmt.Errorf("%d of %d dependency checks failed: %s", len(bad), len(checks), strings.Join(bad, "; "))
	}
	return nil
}

// modelKeys reads the named keys of the catalog models from environ:
// MAGI_MODEL_KEY_<REF> has the key, or MAGI_MODEL_KEY_<REF>_FILE names a
// file with the key. The key_ref is REF in lower case, for example
// MAGI_MODEL_KEY_GEMINI for "gemini". "provider" has its own variable,
// and the key of "inference" is the own token of Magi, so a named key
// cannot replace them.
func modelKeys(environ []string) (map[string]string, error) {
	const prefix = "MAGI_MODEL_KEY_"
	keys := map[string]string{}
	from := map[string]string{}
	for _, kv := range environ {
		name, val, _ := strings.Cut(kv, "=")
		ref, ok := strings.CutPrefix(name, prefix)
		if !ok {
			continue
		}
		file := false
		if r, ok := strings.CutSuffix(ref, "_FILE"); ok {
			ref, file = r, true
		}
		ref = strings.ToLower(ref)
		if ref == "" {
			return nil, fmt.Errorf("%s: the variable names no key_ref", name)
		}
		if ref == "provider" || ref == compose.InferenceKeyRef {
			return nil, fmt.Errorf("%s: the key_ref %q has its own key", name, ref)
		}
		if other, ok := from[ref]; ok {
			return nil, fmt.Errorf("%s and %s give the same key_ref %q: set one", other, name, ref)
		}
		if file {
			b, err := os.ReadFile(val)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			val = string(b)
		}
		val = strings.TrimSpace(val)
		if val == "" {
			return nil, fmt.Errorf("%s: the key is empty", name)
		}
		keys[ref], from[ref] = val, name
	}
	return keys, nil
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
