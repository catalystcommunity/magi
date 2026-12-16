package compose

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/linkchain/tokensource"

	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/authn/tokens/tokenstest"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// bearerRecorder is a workflow service that keeps the bearer token of each
// call and answers 404.
type bearerRecorder struct {
	mu   sync.Mutex
	seen []string
}

func (b *bearerRecorder) start(t *testing.T) string {
	t.Helper()
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.seen = append(b.seen, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"code":404,"message":"no run"}`)
	}))
	t.Cleanup(hs.Close)
	return hs.URL
}

// call makes one call of background work (AsService) through the generated
// workflow client, and gives the bearer token that the service got.
func (b *bearerRecorder) call(t *testing.T, s *System) string {
	t.Helper()
	s.Workflow.GetRun(s.AsService(context.Background()), workflowapi.GetRunRequest{Id: "r1"})
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.seen) == 0 {
		t.Fatal("the workflow service got no call")
	}
	return b.seen[len(b.seen)-1]
}

func clearLinkchainEnv(t *testing.T) {
	t.Setenv(tokens.EnvLinkchainURL, "")
	t.Setenv(tokens.EnvLinkchainCredentialFile, "")
	t.Setenv("MAGI_SERVICE_TOKEN_FILE", "")
}

// With MAGI_LINKCHAIN_URL and MAGI_LINKCHAIN_CREDENTIAL_FILE, Magi sends
// the token of the audience magi that linkchain issued, also when
// MAGI_SERVICE_TOKEN_FILE is set.
func TestServiceTokenFromLinkchain(t *testing.T) {
	clearLinkchainEnv(t)
	lc := tokenstest.Start(t, "service:magi", false)
	now := time.Now()
	t.Setenv(tokens.EnvLinkchainURL, lc.URL)
	t.Setenv(tokens.EnvLinkchainCredentialFile, lc.WriteCredential(t, now, now.Add(90*24*time.Hour)))
	file := filepath.Join(t.TempDir(), "token")
	os.WriteFile(file, []byte("magi1.file.sig\n"), 0o600)
	t.Setenv("MAGI_SERVICE_TOKEN_FILE", file)
	var rec bearerRecorder
	t.Setenv("MAGI_WORKFLOW_URL", rec.start(t))
	cfg, err := ConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	s := New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	got := rec.call(t, s)
	if issued := lc.Issued(); len(issued) != 1 || got != issued[0] {
		t.Fatalf("Magi sent %q, linkchain issued %q", got, issued)
	}
}

// Magi asks the Source at each call: a token that linkchain renewed is
// used without a restart.
func TestServiceTokenRenewedWithoutRestart(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	var mu sync.Mutex
	at := t0
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return at }
	lc := tokenstest.Start(t, "service:magi", false)
	lc.Now = now
	src, err := tokens.NewLinkchain(lc.URL, lc.WriteCredential(t, t0, t0.Add(90*24*time.Hour)), nil, tokensource.WithClock(now))
	if err != nil {
		t.Fatal(err)
	}
	var rec bearerRecorder
	s := New(Config{Workflow: rec.start(t), ServiceToken: src}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	first := rec.call(t, s)
	if again := rec.call(t, s); again != first {
		t.Fatal("a second call before 2/3 of the life sent another token")
	}
	mu.Lock()
	at = t0.Add(40 * time.Minute) // 2/3 of the life of a token of 1 hour
	mu.Unlock()
	second := rec.call(t, s)
	issued := lc.Issued()
	if len(issued) != 2 || first != issued[0] || second != issued[1] {
		t.Fatalf("Magi sent %q then %q, linkchain issued %q", first, second, issued)
	}
}

// One of the two linkchain variables alone stops the start, with a message
// that names both.
func TestServiceTokenHalfLinkchainRefused(t *testing.T) {
	for _, v := range []string{tokens.EnvLinkchainURL, tokens.EnvLinkchainCredentialFile} {
		clearLinkchainEnv(t)
		t.Setenv(v, "https://linkchain.example.local")
		_, err := ConfigFromEnv()
		if err == nil || !strings.Contains(err.Error(), "set both MAGI_LINKCHAIN_URL and MAGI_LINKCHAIN_CREDENTIAL_FILE, or neither") {
			t.Errorf("only %s: %v", v, err)
		}
	}
}

// Without the linkchain variables, Magi sends the token of
// MAGI_SERVICE_TOKEN_FILE as before. It reads the file at each call, so a
// new token in the file is used without a restart.
func TestServiceTokenFile(t *testing.T) {
	clearLinkchainEnv(t)
	file := filepath.Join(t.TempDir(), "token")
	os.WriteFile(file, []byte("magi1.a.sig\n"), 0o600)
	t.Setenv("MAGI_SERVICE_TOKEN_FILE", file)
	var rec bearerRecorder
	t.Setenv("MAGI_WORKFLOW_URL", rec.start(t))
	cfg, err := ConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	s := New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if got := rec.call(t, s); got != "magi1.a.sig" {
		t.Fatalf("Magi sent %q", got)
	}
	os.WriteFile(file, []byte("magi1.b.sig\n"), 0o600)
	if got := rec.call(t, s); got != "magi1.b.sig" {
		t.Fatalf("after a new file: Magi sent %q", got)
	}
	t.Setenv("MAGI_SERVICE_TOKEN_FILE", filepath.Join(t.TempDir(), "none"))
	if _, err := ConfigFromEnv(); err == nil || !strings.Contains(err.Error(), "token file: open") {
		t.Fatalf("a missing token file: %v", err)
	}
}
