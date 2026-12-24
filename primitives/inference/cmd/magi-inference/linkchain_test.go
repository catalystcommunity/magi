package main

import (
	"context"
	"errors"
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
	body := `{"linkchain_issuer": "https://linkchain.example.local", "linkchain_jwks": "https://linkchain.example.local/jwks/magi.json", "engine": {"command": ["llama-server"], "port": 18091, "model": "m"}, "connect": ` + connect + `}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// connect needs url, linkchain_url, and credential_file. One of the two
// linkchain values alone, or a token_file, stops the start with a message
// that names all three. The state directory is next to the credential:
// the host can write there.
func TestLoadConnectLinkchain(t *testing.T) {
	cfg, err := load(writeHostConfig(t, `{"url": "https://magi.example.local/inference/connect", "linkchain_url": "https://linkchain.example.local", "credential_file": "/etc/magi/linkchain/credential"}`))
	if err != nil {
		t.Fatalf("linkchain: %v", err)
	}
	if got := cfg.stateDir(); got != filepath.Clean("/etc/magi/linkchain") {
		t.Fatalf("state directory %s, want the directory of the credential", got)
	}
	for _, fields := range []string{
		`"linkchain_url": "https://linkchain.example.local"`,
		`"credential_file": "/etc/magi/linkchain/credential"`,
		`"token_file": "/etc/magi/host-token"`,
	} {
		_, err := load(writeHostConfig(t, `{"url": "https://magi.example.local/inference/connect", `+fields+`}`))
		if err == nil || !strings.Contains(err.Error(), "connect needs url, linkchain_url, and credential_file") {
			t.Errorf("%s: %v", fields, err)
		}
	}
}

// A magi1 token in the credential file stops the host: it never goes to
// linkchain.
func TestConnectRefusesMagi1(t *testing.T) {
	cred := filepath.Join(t.TempDir(), "credential")
	os.WriteFile(cred, []byte("magi1.a.sig\n"), 0o600)
	c := &connect{URL: "https://magi.example.local/inference/connect", LinkchainURL: "https://linkchain.example.local", CredentialFile: cred}
	if _, err := c.source(nil); !errors.Is(err, tokens.ErrMagi1) {
		t.Fatalf("magi1 credential: %v, want ErrMagi1", err)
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
	c := &connect{URL: magi.URL + "/inference/connect", LinkchainURL: lc.URL, CredentialFile: cred}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	src, err := c.source(log)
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
