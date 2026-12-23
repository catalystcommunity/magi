// Command workflow serves WorkflowService.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	corndogs "github.com/CatalystCommunity/corndogs/clients/corndogs"
	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/workflow/api"
	"github.com/catalystcommunity/magi/primitives/workflow/server"
	"github.com/catalystcommunity/magi/primitives/workflow/store"
)

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func main() {
	// "workflow probe-queue": a container in the pod of Corndogs. Its
	// readiness is a write to the queue (server.WriteProbe).
	if len(os.Args) > 1 && os.Args[1] == "probe-queue" {
		probeQueue(os.Args[2:])
		return
	}
	listen := flag.String("listen", env("MAGI_LISTEN", ":8080"), "listen address")
	keys := flag.String("auth-keys", env("MAGI_AUTH_KEYS", ""), "comma-separated issuer key files")
	dbURL := flag.String("database-url", env("MAGI_DATABASE_URL", ""), "PostgreSQL URL")
	cdURL := flag.String("corndogs-url", env("MAGI_CORNDOGS_URL", ""), "comma-separated Corndogs addresses (host:port)")
	prefix := flag.String("corndogs-queue-prefix", env("MAGI_CORNDOGS_QUEUE_PREFIX", "magi.workflow."), "prefix of Corndogs queue names")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	fatal := func(msg string, err error) {
		log.Error(msg, "err", err)
		os.Exit(1)
	}
	if *keys == "" || *dbURL == "" || *cdURL == "" {
		fatal("config", errors.New("MAGI_AUTH_KEYS, MAGI_DATABASE_URL, and MAGI_CORNDOGS_URL are required"))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	verifier, err := authn.LoadVerifier(strings.Split(*keys, ",")...)
	if err != nil {
		fatal("auth keys", err)
	}
	st, err := store.Open(ctx, *dbURL)
	if err != nil {
		fatal("database", err)
	}
	defer st.Close()
	q := &server.Corndogs{Client: corndogs.NewCluster(strings.Split(*cdURL, ",")...), Prefix: *prefix}
	svc := &server.Service{Store: st, Queue: q, Log: log, QueueCheck: q.CheckFeatures}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		fatal("serve", err)
	}
	log.Info("listening", "addr", *listen)
	if err := serve(ctx, l, verifier, svc); err != nil {
		fatal("serve", err)
	}
}

// serve serves svc on l until ctx ends. The server listens while
// svc.WaitQueue waits for the queue, and /healthz is not ready in that
// time: Kubernetes and the release controller see a pod that is not
// ready, not a crash. The sweep starts after the check. serve returns the
// error of a check that found a missing feature at once.
func serve(ctx context.Context, l net.Listener, verifier *authn.Verifier, svc *server.Service) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	rs := &rpc.Server{Verifier: verifier, Log: svc.Log}
	rs.Register("WorkflowService", api.WorkflowServiceOps(svc))
	ready := func() error {
		if err := svc.QueueReady(); err != nil {
			return err
		}
		return svc.Store.DB.Ping(ctx)
	}
	errc := make(chan error, 1)
	go func() {
		errc <- rpc.Serve(ctx, l, rpc.Mux(rs, ready))
		// A server that stops ends the wait for the queue too.
		cancel()
	}()
	switch err := svc.WaitQueue(ctx); {
	case err == nil:
		go svc.Sweep(ctx)
	case ctx.Err() == nil:
		return err
	}
	return <-errc
}

func probeQueue(args []string) {
	fs := flag.NewFlagSet("probe-queue", flag.ExitOnError)
	listen := fs.String("listen", env("MAGI_LISTEN", ":8081"), "listen address")
	cdURL := fs.String("corndogs-url", env("MAGI_CORNDOGS_URL", "127.0.0.1:5080"), "comma-separated Corndogs addresses (host:port)")
	fs.Parse(args)
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// No feature check at start: Corndogs can start after this container,
	// and a probe that fails makes the pod not ready, not this process stop.
	q := &server.Corndogs{Client: corndogs.NewCluster(strings.Split(*cdURL, ",")...), Prefix: "magi.probe."}
	p := &server.WriteProbe{Queue: q, Timeout: 5 * time.Second, Log: log}
	log.Info("listening", "addr", *listen, "path", server.ProbePath)
	if err := rpc.ListenAndServe(ctx, *listen, p); err != nil {
		log.Error("serve", "err", err)
		os.Exit(1)
	}
}
