package runner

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

	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/authn/tokens/tokenstest"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
)

const day = 24 * time.Hour

func writeRunnerConfig(t *testing.T, fields string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	data := `{"server":"https://magi.example.local","name":"r1","state_dir":"/tmp/s"` + fields + `}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// linkchain_url and credential_file replace token_file. One of the two
// alone stops the start with a message that names both.
func TestLoadConfigLinkchain(t *testing.T) {
	c, err := LoadConfig(writeRunnerConfig(t, `,"linkchain_url":"https://linkchain.example.local","credential_file":"/etc/magi/credential"`))
	if err != nil {
		t.Fatalf("linkchain without token_file: %v", err)
	}
	if c.LinkchainURL != "https://linkchain.example.local" || c.CredentialFile != "/etc/magi/credential" {
		t.Fatalf("config %+v", c)
	}
	for _, half := range []string{`,"linkchain_url":"https://linkchain.example.local"`, `,"credential_file":"/etc/magi/credential"`} {
		_, err := LoadConfig(writeRunnerConfig(t, `,"token_file":"/tmp/t"`+half))
		if err == nil || !strings.Contains(err.Error(), "linkchain_url and credential_file: set both, or neither") {
			t.Errorf("%s: %v", half, err)
		}
	}
	if _, err := LoadConfig(writeRunnerConfig(t, "")); err == nil || !strings.Contains(err.Error(), "token_file (or linkchain_url and credential_file)") {
		t.Errorf("no token: %v", err)
	}
}

// Without linkchain, the runner uses its token file and renews it through
// Magi, as before; no_renew turns the renewal off.
func TestTokenSourceFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	os.WriteFile(file, []byte("magi1.a.sig\n"), 0o600)
	for _, noRenew := range []bool{false, true} {
		src, err := TokenSource(Config{Server: "https://magi.example.local", TokenFile: file, NoRenew: noRenew}, nil)
		if err != nil {
			t.Fatal(err)
		}
		f, ok := src.(*tokens.File)
		if !ok || f.Path != file || (f.Refresh == nil) != noRenew {
			t.Fatalf("no_renew %v: %T %+v", noRenew, src, src)
		}
	}
}

// bearers is a Magi that keeps the bearer token of each request and
// refuses it.
type bearers struct {
	mu   sync.Mutex
	seen map[string]string // path: token
}

func (b *bearers) start(t *testing.T) string {
	t.Helper()
	b.seen = map[string]string{}
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.seen[r.URL.Path] = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"code":401,"message":"no"}`)
	}))
	t.Cleanup(hs.Close)
	return hs.URL
}

func (b *bearers) get(path string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.seen[path]
}

// With a linkchain credential, the runner sends the token of the audience
// magi that linkchain issued: on the RunnerService calls (the client of
// cmd/magi-runner), on the upgrades to Magi (egress, terminals), and in the
// model key file of the apprentice.
func TestRunnerSendsLinkchainToken(t *testing.T) {
	lc := tokenstest.Start(t, "runner:r1", true)
	now := time.Now()
	var magi bearers
	url := magi.start(t)
	state := t.TempDir()
	cfg := Config{Server: url, Name: "r1", StateDir: state, LinkchainURL: lc.URL, CredentialFile: lc.WriteCredential(t, now, now.Add(30*day)),
		TokenFile: filepath.Join(state, "not-used")}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	src, err := TokenSource(cfg, log)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := src.(*tokens.Linkchain); !ok {
		t.Fatalf("TokenSource gave %T, want the linkchain form", src)
	}
	r := &Runner{Cfg: cfg, Log: log, Tokens: src,
		Magi: magiapi.NewRunnerClient(Transport{Client: rpc.NewClient(url, tokens.Func(src, log))})}
	r.Magi.Hello(context.Background(), magiapi.RunnerHelloRequest{Version: "v1", Os: "linux", Arch: "amd64", Repos: []string{}, Publishes: []string{}})
	issued := lc.Issued()
	if len(issued) != 1 {
		t.Fatalf("linkchain issued %d tokens, want 1", len(issued))
	}
	if got := magi.get("/rpc/RunnerService/hello"); got != issued[0] {
		t.Fatalf("hello sent %q, want the linkchain token %q", got, issued[0])
	}
	r.dialMagi(context.Background(), "/runner/egress")
	if got := magi.get("/runner/egress"); got != issued[0] {
		t.Fatalf("the egress upgrade sent %q, want the linkchain token", got)
	}
	key := r.modelKeyFile()
	if key != filepath.Join(state, "magi-token") {
		t.Fatalf("model key file %s", key)
	}
	if b, err := os.ReadFile(key); err != nil || strings.TrimSpace(string(b)) != issued[0] {
		t.Fatalf("model key file: %q, %v", b, err)
	}
	if st, err := os.Stat(key); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("model key file mode: %v", err)
	}
	if env := strings.Join(r.apprenticeEnv(state), "\n"); !strings.Contains(env, "MAGI_MODEL_API_KEY_FILE="+key) {
		t.Fatalf("apprentice env:\n%s", env)
	}
}

// A runner with a machine credential renews it while it runs: at 2/3 of
// its life, linkchain gives a new credential, and the runner rewrites the
// credential file. The scope claim of the linkchain token approves the
// runner, so it claims the publish step too.
func TestRunRenewsLinkchainCredential(t *testing.T) {
	lc := tokenstest.Start(t, "runner:test", true)
	lc.Scope = "magi:runner magi:publish"
	now := time.Now()
	// 21 of 30 days have passed: the credential is due.
	cred := lc.WriteCredential(t, now.Add(-21*day), now.Add(9*day))
	old, _ := os.ReadFile(cred)
	want := map[string]int{}
	for _, step := range Steps {
		want["runner.test."+step] = 1
	}
	got := openClaims(t, nil, false, len(want), func(r *Runner) {
		r.Cfg.LinkchainURL, r.Cfg.CredentialFile = lc.URL, cred
		src, err := TokenSource(r.Cfg, r.Log)
		if err != nil {
			t.Fatal(err)
		}
		r.Tokens = src
	})
	if got["runner.test.publish"] != 1 {
		t.Fatalf("claims %v: the linkchain scope did not approve the runner", got)
	}
	tokenstest.WaitRewritten(t, cred, string(old))
	if n := lc.Renewals(); n != 1 {
		t.Fatalf("%d renewals, want 1", n)
	}
	if st, err := os.Stat(cred); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("credential file mode: %v", err)
	}
}
