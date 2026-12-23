// Command identity serves IdentityService and the act-as grant callback.
// People sign in to Magi with linkchain, not here.
//
//	identity [serve]                    run the service
//	identity keygen --issuer magi --out key.json [--public key.pub.json]
//	identity mint --key key.json --subject service:x --scopes a,b --ttl 720h --out token.txt [--allow-wildcard]
//	identity stop-machine --subject inference:x  refuse renewal to its current tokens
//	identity app-keys generate --file keys.json --domain d --user-id u --app-id magi --instance-id i
//	identity app-keys enroll --file keys.json --linkkeys-runtime rt.json   (uses the runtime API key)
//	identity app-keys renew --file keys.json --linkkeys-runtime rt.json
//	identity app-keys pq-migrate --file keys.json --linkkeys-runtime rt.json   (before 2027-01-21)
package main

import (
	"context"
	"encoding/json"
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
	case "keygen":
		err = keygen(args)
	case "mint":
		err = mint(args)
	case "stop-machine":
		err = stopMachine(args)
	case "app-keys":
		err = appKeys(args)
	default:
		err = fmt.Errorf("unknown command %q (serve, keygen, mint, stop-machine, app-keys)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "identity:", err)
		os.Exit(1)
	}
}

func writePrivate(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func keygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	issuer := fs.String("issuer", "magi", "issuer name")
	out := fs.String("out", "", "private key file to create (mode 600)")
	pub := fs.String("public", "", "optional public key file to create")
	fs.Parse(args)
	if *out == "" {
		return errors.New("--out is required")
	}
	kf, err := authn.GenerateKeyFile(*issuer)
	if err != nil {
		return err
	}
	b, _ := json.MarshalIndent(kf, "", "  ")
	if err := writePrivate(*out, append(b, '\n')); err != nil {
		return err
	}
	if *pub != "" {
		kf.PrivateKey = ""
		b, _ = json.MarshalIndent(kf, "", "  ")
		if err := os.WriteFile(*pub, append(b, '\n'), 0o644); err != nil {
			return err
		}
	}
	fmt.Printf("issuer %s key %s written to %s\n", kf.Issuer, kf.KeyID, *out)
	return nil
}

func mint(args []string) error {
	fs := flag.NewFlagSet("mint", flag.ExitOnError)
	key := fs.String("key", env("MAGI_ISSUER_KEY", ""), "issuer key file")
	subject := fs.String("subject", "", "service:<name>, runner:<name>, inference:<name>, or user:<name>@<domain>")
	scopes := fs.String("scopes", "", "comma-separated scopes")
	ttl := fs.Duration("ttl", 720*time.Hour, "token lifetime")
	out := fs.String("out", "", "token file to create (mode 600)")
	name := fs.String("name", "", "display name of a user (not an identifier)")
	wildcard := fs.Bool("allow-wildcard", false, "allow the scope * and scopes x:* (each is all the scopes of x)")
	fs.Parse(args)
	if *key == "" || *subject == "" || *out == "" {
		return errors.New("--key, --subject, and --out are required")
	}
	kind := authn.KindService
	if strings.HasPrefix(*subject, "user:") {
		kind = authn.KindUser
	} else if !strings.HasPrefix(*subject, "service:") && !strings.HasPrefix(*subject, "runner:") && !strings.HasPrefix(*subject, "inference:") {
		// A runner or inference host token is a service token for one
		// machine (see the RunnerService in contracts/magi.csil and
		// primitives/inference, "Connect out").
		return errors.New("subject must start with service:, runner:, inference:, or user:")
	}
	var sc []string
	for _, s := range strings.Split(*scopes, ",") {
		if s = strings.TrimSpace(s); s != "" {
			sc = append(sc, s)
		}
	}
	if err := checkMint(*subject, sc, *ttl, *wildcard); err != nil {
		return err
	}
	iss, err := authn.LoadIssuer(*key)
	if err != nil {
		return err
	}
	tok, err := iss.Issue(authn.Principal{Subject: *subject, Kind: kind, Scopes: sc, Name: *name}, *ttl)
	if err != nil {
		return err
	}
	if err := writePrivate(*out, []byte(tok+"\n")); err != nil {
		return err
	}
	fmt.Printf("token for %s written to %s (expires %s)\n", *subject, *out, time.Now().Add(*ttl).UTC().Format(time.RFC3339))
	return nil
}

// checkMint refuses a lifetime outside 0 < ttl <= server.MintCap and,
// without allowWildcard, the scope * and each scope x:*. Principal.Has
// accepts x:* for every scope of x, so magi:* is as strong as * for that
// primitive. The cap is the cap of IssueServiceToken, so the command makes
// no token that the admin RPC refuses.
func checkMint(subject string, scopes []string, ttl time.Duration, allowWildcard bool) error {
	if limit, why := server.MintCap(subject, scopes); ttl <= 0 || ttl > limit {
		return fmt.Errorf("--ttl must be more than 0 and at most %s (%s) for %s", limit, server.CapDays(limit), why)
	}
	for _, s := range scopes {
		if !allowWildcard && (s == "*" || strings.HasSuffix(s, ":*")) {
			return fmt.Errorf("scope %q is a wildcard: give --allow-wildcard to mint it", s)
		}
	}
	return nil
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", env("MAGI_LISTEN", ":8080"), "listen address")
	keys := fs.String("auth-keys", env("MAGI_AUTH_KEYS", ""), "comma-separated issuer key files to accept (the issuer key is always accepted)")
	issuerKey := fs.String("issuer-key", env("MAGI_ISSUER_KEY", ""), "issuer private key file")
	publicURL := fs.String("public-url", env("MAGI_PUBLIC_URL", ""), "public base URL, such as https://magi.example.local")
	runtime := fs.String("linkkeys-runtime", env("MAGI_LINKKEYS_RUNTIME", ""), "private LinkKeys RP runtime JSON file (act-as grants)")
	dbURL := fs.String("database-url", env("MAGI_DATABASE_URL", ""), "PostgreSQL URL")
	sessionIdle := fs.Duration("session-idle", durEnv("MAGI_SESSION_IDLE", server.DefaultSessionIdle), "a login session ends after this time with no token issue or refresh")
	appKeysFile := fs.String("app-keys", env("MAGI_APP_KEYS", ""), "optional LinkKeys application key file (act-as grants)")
	fs.Parse(args)

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if *issuerKey == "" || *publicURL == "" || *dbURL == "" {
		return errors.New("MAGI_ISSUER_KEY, MAGI_PUBLIC_URL, and MAGI_DATABASE_URL are required")
	}
	if *appKeysFile != "" && *runtime == "" {
		return errors.New("MAGI_APP_KEYS needs MAGI_LINKKEYS_RUNTIME")
	}
	pub := strings.TrimRight(*publicURL, "/")
	if !strings.HasPrefix(pub, "https://") && !strings.HasPrefix(pub, "http://localhost") && !strings.HasPrefix(pub, "http://127.0.0.1") {
		return errors.New("MAGI_PUBLIC_URL must use https")
	}
	iss, err := authn.LoadIssuer(*issuerKey)
	if err != nil {
		return err
	}
	paths := []string{*issuerKey}
	for _, p := range strings.Split(*keys, ",") {
		if p = strings.TrimSpace(p); p != "" {
			paths = append(paths, p)
		}
	}
	v, err := authn.LoadVerifier(paths...)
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
	svc := &server.Service{DB: db, Issuer: iss, PublicURL: pub, SessionIdle: *sessionIdle, Log: log}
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

func durEnv(name string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(name)); err == nil {
		return d
	}
	return def
}

// stopMachine refuses renewal to every current token of a machine subject.
// The tokens stay valid until they expire (at most server.MachineTokenTTL).
func stopMachine(args []string) error {
	fs := flag.NewFlagSet("stop-machine", flag.ExitOnError)
	subject := fs.String("subject", "", "inference:<name> or runner:<name>")
	dbURL := fs.String("database-url", env("MAGI_DATABASE_URL", ""), "PostgreSQL URL")
	fs.Parse(args)
	if !strings.HasPrefix(*subject, "inference:") && !strings.HasPrefix(*subject, "runner:") {
		return errors.New("subject must start with inference: or runner:")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, *dbURL)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.StopMachine(ctx, *subject, time.Now().UnixMilli()); err != nil {
		return err
	}
	fmt.Printf("renewal stopped for %s; its tokens expire in at most %s\n", *subject, server.MachineTokenTTL)
	return nil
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
