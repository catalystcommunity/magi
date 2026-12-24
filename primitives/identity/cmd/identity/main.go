// Command identity serves IdentityService and the act-as grant callback.
// People sign in to Magi with linkchain, not here.
//
// It issues no tokens: linkchain issues them (lib/authn/README.md).
//
//	identity [serve]                    run the service
//	identity app-keys generate --file keys.json --domain d --user-id u --app-id magi --instance-id i
//	identity app-keys enroll --file keys.json --linkkeys-runtime rt.json   (uses the runtime API key)
//	identity app-keys renew --file keys.json --linkkeys-runtime rt.json
//	identity app-keys pq-migrate --file keys.json --linkkeys-runtime rt.json   (before 2027-01-21)
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	rp "github.com/catalystcommunity/linkkeys/sdks/regular-rp/go"
	lk "github.com/catalystcommunity/linkkeys/sdks/regular-rp/go/generated"
	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	"github.com/catalystcommunity/magi/primitives/identity/server"
	"github.com/catalystcommunity/magi/primitives/identity/store"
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
	case "app-keys":
		err = appKeys(args)
	default:
		err = fmt.Errorf("unknown command %q (serve, app-keys)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "identity:", err)
		os.Exit(1)
	}
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", env("MAGI_LISTEN", ":8080"), "listen address")
	publicURL := fs.String("public-url", env("MAGI_PUBLIC_URL", ""), "public base URL, such as https://magi.example.local")
	runtime := fs.String("linkkeys-runtime", env("MAGI_LINKKEYS_RUNTIME", ""), "private LinkKeys RP runtime JSON file (act-as grants)")
	dbURL := fs.String("database-url", env("MAGI_DATABASE_URL", ""), "PostgreSQL URL")
	appKeysFile := fs.String("app-keys", env("MAGI_APP_KEYS", ""), "optional LinkKeys application key file (act-as grants)")
	fs.Parse(args)

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if *publicURL == "" || *dbURL == "" {
		return errors.New("MAGI_PUBLIC_URL and MAGI_DATABASE_URL are required")
	}
	if *appKeysFile != "" && *runtime == "" {
		return errors.New("MAGI_APP_KEYS needs MAGI_LINKKEYS_RUNTIME")
	}
	pub := strings.TrimRight(*publicURL, "/")
	if !strings.HasPrefix(pub, "https://") && !strings.HasPrefix(pub, "http://localhost") && !strings.HasPrefix(pub, "http://127.0.0.1") {
		return errors.New("MAGI_PUBLIC_URL must use https")
	}
	v, err := authn.LoadVerifier()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := store.Open(ctx, *dbURL)
	if err != nil {
		return err
	}
	defer db.Close()
	go func() {
		for t := time.NewTicker(time.Hour); ; {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := db.Prune(ctx, time.Now().Add(-24*time.Hour).UnixMilli()); err != nil {
					log.Warn("prune", "err", err)
				}
			}
		}
	}()
	svc := &server.Service{DB: db, PublicURL: pub, Log: log}
	if *appKeysFile != "" {
		rt, err := server.LoadRuntime(*runtime)
		if err != nil {
			return err
		}
		g, err := grantee(*appKeysFile, rt)
		if err != nil {
			return err
		}
		svc.Grantee = g
		go func() {
			// Renew the act-as grants before they expire (RenewGrants).
			for t := time.NewTicker(15 * time.Minute); ; {
				if n, err := svc.RenewGrants(ctx); err != nil {
					log.Error("grant renewal failed", "err", err)
				} else if n > 0 {
					log.Info("grants renewed", "grants", n)
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
		go func() {
			for t := time.NewTicker(6 * time.Hour); ; {
				if err := g.RenewKeys(ctx); err != nil {
					log.Error("application key attestation renewal failed", "err", err)
				} else {
					log.Info("application key attestations renewed", "keys", len(g.Keys.Keys))
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
	}
	s := &rpc.Server{Verifier: v, Log: log, MaxBody: 64 << 10}
	server.Register(s, svc)
	mux := rpc.Mux(s, func() error { return db.Ping(ctx) })
	svc.Routes(mux)
	log.Info("identity listening", "addr", *listen, "public_url", pub, "grants", svc.Grantee != nil)
	return rpc.ListenAndServe(ctx, *listen, http.Handler(mux))
}

// grantee makes the act-as grantee from the key file and the RP runtime.
// The application account lives on the RP's domain, so the RP server is
// also the home domain for attestation renewal.
func grantee(path string, rt server.Runtime) (*server.Grantee, error) {
	keys, err := server.LoadAppKeys(path)
	if err != nil {
		return nil, err
	}
	rpT, err := rt.Transport(rt.APIKey)
	if err != nil {
		return nil, err
	}
	// The home domain checks application signatures, not an API key.
	home, err := rt.Transport("")
	if err != nil {
		return nil, err
	}
	return server.NewGrantee(keys, rpT, home)
}

func appKeys(args []string) error {
	if len(args) == 0 {
		return errors.New("app-keys generate|enroll|renew|pq-migrate")
	}
	action, args := args[0], args[1:]
	fs := flag.NewFlagSet("app-keys", flag.ExitOnError)
	file := fs.String("file", "", "application key file")
	domain := fs.String("domain", "", "account domain (generate)")
	userID := fs.String("user-id", "", "account user id (generate)")
	appID := fs.String("app-id", "magi", "application id (generate)")
	instance := fs.String("instance-id", "", "instance id (generate)")
	runtime := fs.String("linkkeys-runtime", env("MAGI_LINKKEYS_RUNTIME", ""), "LinkKeys runtime file; its API key must belong to the application account")
	tcp := fs.String("tcp-addr", "", "override the runtime TCP address (for example the public LinkKeys address)")
	fs.Parse(args)
	if *file == "" {
		return errors.New("--file is required")
	}
	if action == "generate" {
		if err := server.GenerateAppKeys(*file, *domain, *userID, *appID, *instance); err != nil {
			return err
		}
		fmt.Println("application keys written to", *file)
		return nil
	}
	rt, err := server.LoadRuntime(*runtime)
	if err != nil {
		return err
	}
	if *tcp != "" {
		rt.TCPAddress = *tcp
	}
	if action == "pq-migrate" {
		return pqMigrate(*file, rt)
	}
	g, err := grantee(*file, rt)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	switch action {
	case "enroll":
		account, err := rt.Transport(rt.APIKey)
		if err != nil {
			return err
		}
		if err := g.Enroll(ctx, account); err != nil {
			return err
		}
		a := g.Keys.Application
		fmt.Printf("enrolled %s@%s/%s instance %s\n", a.SubjectUserID, a.SubjectDomain, a.ApplicationID, g.Keys.InstanceID)
	case "renew":
		if err := g.RenewKeys(ctx); err != nil {
			return err
		}
		fmt.Println("attestations renewed")
	default:
		return fmt.Errorf("unknown app-keys action %q", action)
	}
	return nil
}

// pqMigrate replaces the Ed25519 application keys with ML-DSA-65 keys. It
// does not make a Grantee: after the classical sunset a file with only
// Ed25519 keys cannot make one, and the migration gives the clear error.
func pqMigrate(path string, rt server.Runtime) error {
	keys, err := server.LoadAppKeys(path)
	if err != nil {
		return err
	}
	home, err := rt.Transport("")
	if err != nil {
		return err
	}
	// Each key needs a challenge and a signed request, two times.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	res, err := server.MigrateKeys(ctx, lk.NewApplicationKeysClient(home), keys, path, nil)
	var ke *rp.ApplicationKeyError
	if errors.As(err, &ke) && ke.Kind == rp.ErrClassicalSunset {
		return errors.New("pq-migrate: LinkKeys refuses Ed25519 keys after 2027-01-21; generate new keys and enroll them")
	}
	if err != nil {
		return fmt.Errorf("pq-migrate: %w (the key file keeps the progress; run the command again)", err)
	}
	if len(res.Added) == 0 && len(res.Revoked) == 0 {
		fmt.Println("the application keys are already post-quantum")
		return nil
	}
	fmt.Printf("added %s; revoked %s\n", strings.Join(res.Added, ", "), strings.Join(res.Revoked, ", "))
	fmt.Println("restart the identity service to use the new keys")
	return nil
}
