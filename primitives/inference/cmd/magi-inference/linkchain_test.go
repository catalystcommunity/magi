package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/authn/tokens/tokenstest"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/inference/api"
)

const day = 24 * time.Hour

func writeHostConfig(t *testing.T, connect string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "host.json")
	body := `{"auth_keys": ["k"], "engine": {"command": ["llama-server"], "port": 18091, "model": "m"}, "connect": ` + connect + `}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// connect.linkchain_url and connect.credential_file replace token_file.
// One of the two alone stops the start with a message that names both. The
// state directory is then next to the credential: the host can write
// there.
func TestLoadConnectLinkchain(t *testing.T) {
	cfg, err := load(writeHostConfig(t, `{"url": "https://magi.example.local/inference/connect", "linkchain_url": "https://linkchain.example.local", "credential_file": "/etc/magi/linkchain/credential"}`))
	if err != nil {
		t.Fatalf("linkchain without token_file: %v", err)
	}
	if got := cfg.stateDir(); got != filepath.Clean("/etc/magi/linkchain") {
		t.Fatalf("state directory %s, want the directory of the credential", got)
	}
	for _, half := range []string{`"linkchain_url": "https://linkchain.example.local"`, `"credential_file": "/etc/magi/linkchain/credential"`} {
		_, err := load(writeHostConfig(t, `{"url": "https://magi.example.local/inference/connect", "token_file": "/etc/magi/host-token", `+half+`}`))
		if err == nil || !strings.Contains(err.Error(), "linkchain_url and credential_file: set both, or neither") {
			t.Errorf("%s: %v", half, err)
		}
	}
	if _, err := load(writeHostConfig(t, `{"url": "https://magi.example.local/inference/connect"}`)); err == nil || !strings.Contains(err.Error(), "connect needs url and token_file") {
		t.Errorf("no token: %v", err)
	}
}

// Without linkchain, the host uses token_file and renews it through Magi,
// as before; no_renew turns the renewal off.
func TestConnectSourceFile(t *testing.T) {
	for _, noRenew := range []bool{false, true} {
		c := &connect{URL: "https://magi.example.local/inference/connect", TokenFile: "/etc/magi/host-token", NoRenew: noRenew}
		src, err := c.source("https://magi.example.local", nil)
		if err != nil {
			t.Fatal(err)
		}
		if f, ok := src.(*tokens.File); !ok || f.Path != c.TokenFile || (f.Refresh == nil) != noRenew {
			t.Fatalf("no_renew %v: %T %+v", noRenew, src, src)
		}
	}
}

// With a linkchain credential, the host sends the token of the audience
// magi that linkchain issued to Magi, and it renews its machine credential
// and rewrites the file.
func TestConnectLinkchain(t *testing.T) {
	lc := tokenstest.Start(t, "inference:box", true)
	now := time.Now()
	// 21 of 30 days have passed: the credential is due.
	cred := lc.WriteCredential(t, now.Add(-21*day), now.Add(9*day))
	old, _ := os.ReadFile(cred)
	var mu sync.Mutex
	var auth string
	magi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auth = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"code":404,"message":"no release"}`)
	}))
	t.Cleanup(magi.Close)
	c := &connect{URL: magi.URL + "/inference/connect", LinkchainURL: lc.URL, CredentialFile: cred, TokenFile: "/etc/magi/not-used"}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	src, err := c.source(magi.URL, log)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := src.(*tokens.Linkchain); !ok {
		t.Fatalf("source gave %T, want the linkchain form", src)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { src.Keep(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	tokenstest.WaitRewritten(t, cred, string(old))
	if n := lc.Renewals(); n != 1 {
		t.Fatalf("%d renewals, want 1", n)
	}
	if st, err := os.Stat(cred); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("credential file mode: %v", err)
	}

	cl := api.NewInferenceReleaseClient(rpc.NewClient(magi.URL, tokens.Func(src, log)))
	cl.GetPackage(context.Background(), api.HostPackageRequest{Version: "v1", Os: "linux", Arch: "amd64"})
	issued := lc.Issued()
	mu.Lock()
	defer mu.Unlock()
	if len(issued) != 1 || auth != issued[0] {
		t.Fatalf("the host sent %q, linkchain issued %s", auth, strconv.Quote(strings.Join(issued, ",")))
	}
}
