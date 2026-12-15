// Command credentials serves CredentialsService.
//
//	credentials [serve]                  run the service
//	credentials keygen --out key.txt     make a credential encryption key
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	"github.com/catalystcommunity/magi/primitives/credentials/server"
	"github.com/catalystcommunity/magi/primitives/credentials/store"
)

func env(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func main() {
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(args)
	case "keygen":
		err = keygen(args)
	default:
		err = fmt.Errorf("unknown command %q (serve, keygen)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "credentials:", err)
		os.Exit(1)
	}
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", env("MAGI_LISTEN", ":8080"), "listen address")
	keys := fs.String("auth-keys", env("MAGI_AUTH_KEYS", ""), "comma-separated issuer key files")
	dbURL := fs.String("database-url", env("MAGI_DATABASE_URL", ""), "PostgreSQL URL")
	keyFile := fs.String("credential-key", env("MAGI_CREDENTIAL_KEY", ""), "credential encryption key file; without it each call returns 503")
	fs.Parse(args)

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *keys == "" || *dbURL == "" {
		return errors.New("MAGI_AUTH_KEYS and MAGI_DATABASE_URL are required")
	}
	v, err := authn.LoadVerifier(strings.Split(*keys, ",")...)
	if err != nil {
		return err
	}
	svc := &server.Service{}
	if *keyFile != "" {
		if svc.Key, err = server.LoadKey(*keyFile); err != nil {
			return err
		}
	}
	db, err := store.Open(ctx, *dbURL)
	if err != nil {
		return err
	}
	defer db.Close()
	svc.DB = db
	s := &rpc.Server{Verifier: v, Log: log, MaxBody: 64 << 10}
	server.Register(s, svc)
	log.Info("credentials listening", "addr", *listen, "key", len(svc.Key) == 32)
	return rpc.ListenAndServe(ctx, *listen, rpc.Mux(s, func() error { return db.Ping(ctx) }))
}

// keygen writes a new random key in a file that only the user can read.
func keygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	out := fs.String("out", "", "key file to create (mode 600)")
	fs.Parse(args)
	if *out == "" {
		return errors.New("--out is required")
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return err
	}
	f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(base64.StdEncoding.EncodeToString(k) + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	fmt.Println("credential key written to", *out)
	return nil
}
