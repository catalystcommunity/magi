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
		args := append([]string{"--key", key, "--subject", "service:x", "--scopes", scopes, "--ttl", ttl, "--out", filepath.Join(dir, fmt.Sprint("t", n))}, more...)
		return mint(args)
	}
	for _, c := range []struct {
		scopes, ttl string
		more        []string
		want        string // empty: the mint passes
	}{
		{"a", "8760h", nil, ""},
		{"a", "8761h", nil, "at most 8760h0m0s (365 days)"},
		{"a", "0s", nil, "more than 0"},
		{"a", "-1h", nil, "more than 0"},
		{"*", "720h", nil, `scope "*" is a wildcard: give --allow-wildcard`},
		{"a,magi:*", "720h", nil, `scope "magi:*" is a wildcard: give --allow-wildcard`},
		{"*", "720h", []string{"--allow-wildcard"}, ""},
		{"magi:*", "720h", []string{"--allow-wildcard"}, ""},
		{"magi:runner", "720h", nil, ""},
	} {
		err := run(c.scopes, c.ttl, c.more...)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("mint --scopes %s --ttl %s %v: err = %v, want %q", c.scopes, c.ttl, c.more, err, c.want)
		}
	}
}

// The cap of mint is the cap of IssueServiceToken: the admin RPC (real
// HTTP transport, generated client) accepts maxMintTTL and refuses one
// second more.
func TestMintTTLCap(t *testing.T) {
	keys := testenv.NewKeys(t)
	s := &rpc.Server{Verifier: keys.Verifier(t)}
	server.Register(s, &server.Service{Issuer: keys.Issuer})
	hs := httptest.NewServer(rpc.Mux(s, nil))
	t.Cleanup(hs.Close)
	admin := api.NewIdentityClient(rpc.NewClient(hs.URL, rpc.StaticToken(keys.Token(t, "service:ops", server.ScopeAdmin))))
	ctx := context.Background()
	limit := uint64(maxMintTTL / time.Second)
	if _, err := admin.IssueServiceToken(ctx, api.IssueServiceTokenRequest{Subject: "service:x", TtlSeconds: limit}); err != nil {
		t.Fatalf("ttl %d: %v", limit, err)
	}
	if _, err := admin.IssueServiceToken(ctx, api.IssueServiceTokenRequest{Subject: "service:x", TtlSeconds: limit + 1}); rpc.CodeOf(err) != 400 {
		t.Fatalf("ttl %d err = %v, want 400", limit+1, err)
	}
}
