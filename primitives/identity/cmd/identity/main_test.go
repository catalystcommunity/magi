package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	rp "github.com/catalystcommunity/linkkeys/sdks/regular-rp/go"
	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/identity/api"
	"github.com/catalystcommunity/magi/primitives/identity/internal/testenv"
	"github.com/catalystcommunity/magi/primitives/identity/server"
)

func TestKeygenAndMint(t *testing.T) {
	dir := t.TempDir()
	key, pub, tok := filepath.Join(dir, "key.json"), filepath.Join(dir, "key.pub.json"), filepath.Join(dir, "token.txt")
	if err := keygen([]string{"--issuer", "magi", "--out", key, "--public", pub}); err != nil {
		t.Fatal(err)
	}
	if err := keygen([]string{"--out", key}); err == nil {
		t.Fatal("keygen overwrote an existing key")
	}
	if err := mint([]string{"--key", key, "--subject", "service:x", "--scopes", "a, b", "--ttl", "720h", "--out", tok}); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{key, tok} {
		if st, _ := os.Stat(f); st.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v", f, st.Mode())
		}
	}
	if b, _ := os.ReadFile(pub); strings.Contains(string(b), "private_key") {
		t.Fatal("public key file has the private key")
	}
	v, err := authn.LoadVerifier(pub)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(tok)
	p, err := v.Verify(strings.TrimSpace(string(b)))
	if err != nil || p.Subject != "service:x" || p.Kind != authn.KindService || len(p.Scopes) != 2 || p.Expires-p.IssuedAt != 720*3600 {
		t.Fatalf("token = %+v, %v", p, err)
	}
	if err := mint([]string{"--key", key, "--subject", "x", "--out", filepath.Join(dir, "t2")}); err == nil {
		t.Fatal("mint accepted a subject without a kind")
	}
}

// mint refuses a lifetime outside the cap and a wildcard scope without
// --allow-wildcard. Each error names its limit.
func TestMintLimits(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "key.json")
	if err := keygen([]string{"--out", key}); err != nil {
		t.Fatal(err)
	}
	n := 0
	run := func(scopes, ttl string, more ...string) error {
		n++
		// A user subject: a service subject has no cap of 7 days.
		args := append([]string{"--key", key, "--subject", "user:a@example.local", "--scopes", scopes, "--ttl", ttl, "--out", filepath.Join(dir, fmt.Sprint("t", n))}, more...)
		return mint(args)
	}
	for _, c := range []struct {
		scopes, ttl string
		more        []string
		want        string // empty: the mint passes
	}{
		{"a", "8760h", nil, ""},
		{"a", "8761h", nil, "at most 8760h0m0s (365 days) for a minted token"},
		{"a", "0s", nil, "more than 0"},
		{"a", "-1h", nil, "more than 0"},
		{"*", "168h", nil, `scope "*" is a wildcard: give --allow-wildcard`},
		{"a,magi:*", "168h", nil, `scope "magi:*" is a wildcard: give --allow-wildcard`},
		{"*", "168h", []string{"--allow-wildcard"}, ""},
		{"magi:*", "168h", []string{"--allow-wildcard"}, ""},
		{"magi:*", "169h", []string{"--allow-wildcard"}, `at most 168h0m0s (7 days) for the strong scope "magi:*"`},
		{"a,magi:operate", "169h", nil, `at most 168h0m0s (7 days) for the strong scope "magi:operate"`},
		{"magi:runner", "720h", nil, ""},
	} {
		err := run(c.scopes, c.ttl, c.more...)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("mint --scopes %s --ttl %s %v: err = %v, want %q", c.scopes, c.ttl, c.more, err, c.want)
		}
	}
}

// The cap of mint is the cap of IssueServiceToken for each class of token:
// a machine subject, a strong scope, a service subject, and the others.
// mint and the admin RPC (real HTTP transport, generated client) accept the
// cap and refuse one second more, with an error that names the cap and the
// reason. The RPC issues no user tokens, so a user row tests mint only.
func TestMintTTLCap(t *testing.T) {
	keys := testenv.NewKeys(t)
	s := &rpc.Server{Verifier: keys.Verifier(t)}
	server.Register(s, &server.Service{Issuer: keys.Issuer})
	hs := httptest.NewServer(rpc.Mux(s, nil))
	t.Cleanup(hs.Close)
	admin := api.NewIdentityClient(rpc.NewClient(hs.URL, rpc.StaticToken(keys.Token(t, "service:ops", server.ScopeAdmin))))
	ctx := context.Background()
	dir := t.TempDir()
	key := filepath.Join(dir, "key.json")
	if err := keygen([]string{"--out", key}); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, c := range []struct {
		subject string
		scopes  []string
		limit   time.Duration
		why     string
	}{
		{"runner:x", []string{"magi:runner"}, 720 * time.Hour, "the machine subject runner:x"},
		// An approved runner (magi/README.md, "Runners"): magi:publish is
		// not a strong scope.
		{"runner:x", []string{"magi:runner", "magi:publish"}, 720 * time.Hour, "the machine subject runner:x"},
		{"inference:y", []string{"inference:host"}, 720 * time.Hour, "the machine subject inference:y"},
		{"runner:x", []string{"magi:runner", "magi:operate"}, 168 * time.Hour, `the strong scope "magi:operate"`},
		{"inference:y", []string{"x:admin"}, 168 * time.Hour, `the strong scope "x:admin"`},
		{"runner:x", []string{"*"}, 168 * time.Hour, `the strong scope "*"`},
		{"user:a@example.local", []string{"a", "magi:operate"}, 168 * time.Hour, `the strong scope "magi:operate"`},
		{"service:magi", []string{"conversation:admin", "release:operate"}, 8760 * time.Hour, "the service subject service:magi"},
		{"service:x", []string{"a"}, 8760 * time.Hour, "the service subject service:x"},
		{"user:a@example.local", []string{"a"}, 8760 * time.Hour, "a minted token"},
	} {
		secs := uint64(c.limit / time.Second)
		if !strings.HasPrefix(c.subject, "user:") {
			if _, err := admin.IssueServiceToken(ctx, api.IssueServiceTokenRequest{Subject: c.subject, Scopes: c.scopes, TtlSeconds: secs}); err != nil {
				t.Errorf("rpc %s %v ttl %d: %v", c.subject, c.scopes, secs, err)
			}
			_, err := admin.IssueServiceToken(ctx, api.IssueServiceTokenRequest{Subject: c.subject, Scopes: c.scopes, TtlSeconds: secs + 1})
			if want := fmt.Sprintf("ttl_seconds must be 1 to %d (%d days) for %s", secs, c.limit/(24*time.Hour), c.why); rpc.CodeOf(err) != 400 || err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("rpc %s %v ttl %d: err = %v, want 400 %q", c.subject, c.scopes, secs+1, err, want)
			}
		}
		mintTTL := func(ttl time.Duration) error {
			n++
			return mint([]string{"--key", key, "--subject", c.subject, "--scopes", strings.Join(c.scopes, ","), "--ttl", ttl.String(),
				"--allow-wildcard", "--out", filepath.Join(dir, fmt.Sprint("t", n))})
		}
		if err := mintTTL(c.limit); err != nil {
			t.Errorf("mint %s %v --ttl %s: %v", c.subject, c.scopes, c.limit, err)
		}
		err := mintTTL(c.limit + time.Second)
		if want := fmt.Sprintf("at most %s (%d days) for %s", c.limit, c.limit/(24*time.Hour), c.why); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("mint %s %v --ttl %s: err = %v, want %q", c.subject, c.scopes, c.limit+time.Second, err, want)
		}
	}
}

// pq-migrate needs no home domain when the keys are post-quantum. With old
// keys and no home domain it fails and leaves the file as it was.
func TestAppKeysPQMigrate(t *testing.T) {
	dir := t.TempDir()
	rt := filepath.Join(dir, "runtime.json")
	// Nothing listens on port 1: a request fails at once.
	os.WriteFile(rt, []byte(`{"rp_domain": "example.local", "tcp_address": "127.0.0.1:1", "fingerprints": ["`+strings.Repeat("ab", 32)+`"], "api_key": "k"}`), 0o600)
	keys := filepath.Join(dir, "keys.json")
	if err := appKeys([]string{"generate", "--file", keys, "--domain", "home.example.local", "--user-id", "magi-app", "--instance-id", "magi-1"}); err != nil {
		t.Fatal(err)
	}
	if err := appKeys([]string{"pq-migrate", "--file", keys, "--linkkeys-runtime", rt}); err != nil {
		t.Fatalf("post-quantum keys: %v", err)
	}

	old := filepath.Join(dir, "old.json")
	const oldFile = `{"application": {"subject_domain": "home.example.local", "subject_user_id": "magi-app", "application_id": "magi"}, "instance_id": "magi-1",
 "keys": [{"key_id": "sign-1", "seed": "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}, {"key_id": "sign-2", "seed": "AgAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}]}`
	os.WriteFile(old, []byte(oldFile), 0o600)
	err := appKeys([]string{"pq-migrate", "--file", old, "--linkkeys-runtime", rt})
	if !rp.ClassicalAcceptedAt(time.Now()) {
		if err == nil || strings.Contains(err.Error(), "run the command again") {
			t.Fatalf("old keys after the sunset: %v", err)
		}
	} else if err == nil || !strings.Contains(err.Error(), "run the command again") {
		t.Fatalf("old keys with no home domain: %v", err)
	}
	if b, _ := os.ReadFile(old); string(b) != oldFile {
		t.Fatal("the failed migration changed the file")
	}
	if err := appKeys([]string{"pq-migrate", "--file", old}); err == nil {
		t.Fatal("pq-migrate with no runtime file")
	}
	if err := appKeys(nil); err == nil || !strings.Contains(err.Error(), "pq-migrate") {
		t.Fatalf("usage: %v", err)
	}
}
