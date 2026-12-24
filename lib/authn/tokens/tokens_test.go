package tokens_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/linkchain/tokensource"

	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/authn/tokens/tokenstest"
)

const day = 24 * time.Hour

// clock is a fake clock that the fake linkchain and the Source share.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

// The linkchain form gives the token of the audience magi that linkchain
// issued. It keeps the token until 2/3 of its life, and then gives a new
// one without a new Source.
func TestLinkchainToken(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	c := &clock{t: t0}
	lc := tokenstest.Start(t, "service:magi", false)
	lc.Now = c.Now
	path := lc.WriteCredential(t, t0, t0.Add(90*day))
	src, err := tokens.Load(tokens.Config{LinkchainURL: lc.URL, CredentialFile: path, Options: []tokensource.Option{tokensource.WithClock(c.Now)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := src.(*tokens.Linkchain); !ok {
		t.Fatalf("Load gave %T, want the linkchain form", src)
	}
	ctx := context.Background()
	tok1, err := src.Token(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := lc.Issued(); len(got) != 1 || got[0] != tok1 {
		t.Fatalf("Token gave %q, linkchain issued %q", tok1, got)
	}
	c.Set(t0.Add(40*time.Minute - time.Second))
	if tok, err := src.Token(ctx); err != nil || tok != tok1 {
		t.Fatalf("before 2/3 of the life: %q, %v; want the kept token", tok, err)
	}
	c.Set(t0.Add(40 * time.Minute))
	tok2, err := src.Token(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if tok2 == tok1 || len(lc.Issued()) != 2 || lc.Issued()[1] != tok2 {
		t.Fatalf("at 2/3 of the life: %q, want the second token of %q", tok2, lc.Issued())
	}
}

// Keep renews a machine credential at 2/3 of its life and writes the new
// credential to the file with mode 600. Token then uses the new credential.
func TestKeepRenewsMachineCredential(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	c := &clock{t: t0}
	lc := tokenstest.Start(t, "runner:r1", true)
	lc.Now = c.Now
	path := lc.WriteCredential(t, t0, t0.Add(30*day))
	old := read(t, path)
	logs := &syncWriter{w: &bytes.Buffer{}}
	l, err := tokens.NewLinkchain(lc.URL, path, slog.New(slog.NewTextHandler(logs, nil)), tokensource.WithClock(c.Now))
	if err != nil {
		t.Fatal(err)
	}
	tokens.SetKeepEvery(l, 10*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { l.Keep(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	// Before 2/3 of the life: no renewal.
	time.Sleep(50 * time.Millisecond)
	if n := lc.Renewals(); n != 0 {
		t.Fatalf("%d renewals before 2/3 of the life", n)
	}
	c.Set(t0.Add(20 * day))
	renewed := strings.TrimSpace(tokenstest.WaitRewritten(t, path, old+"\n"))
	if n := lc.Renewals(); n != 1 {
		t.Fatalf("%d renewals at 2/3 of the life, want 1", n)
	}
	if renewed == old {
		t.Fatal("the credential file was not rewritten")
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("credential file mode: %v, %v; want 600", st.Mode().Perm(), err)
	}
	if got, err := l.Credential(ctx); err != nil || got != renewed {
		t.Fatalf("Credential gives another credential than the file (%v)", err)
	}
	if _, err := l.Token(ctx); err != nil {
		t.Fatalf("a token with the renewed credential: %v", err)
	}
	for i := 0; i < 300 && !strings.Contains(logs.String(), "linkchain credential renewed"); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "linkchain credential renewed") {
		t.Fatalf("no log line of the renewal: %s", logs.String())
	}
}

// A service credential does not renew: linkchain refuses, the file stays,
// and the tokens come from the old credential until it expires.
func TestServiceCredentialDoesNotRenew(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	c := &clock{t: t0}
	lc := tokenstest.Start(t, "service:magi", false)
	lc.Now = c.Now
	path := lc.WriteCredential(t, t0, t0.Add(90*day))
	cred := read(t, path)
	l, err := tokens.NewLinkchain(lc.URL, path, nil, tokensource.WithClock(c.Now))
	if err != nil {
		t.Fatal(err)
	}
	c.Set(t0.Add(61 * day))
	if _, err := l.Token(context.Background()); err != nil {
		t.Fatalf("a token after a refused renewal: %v", err)
	}
	if lc.Renewals() != 0 || read(t, path) != cred {
		t.Fatal("a service credential was renewed")
	}
}

// A magi1 token in the credential file stops the start: tokensource would
// send it to linkchain (its legacy renewal), and Magi has no magi1 tokens.
// Nothing goes to linkchain.
func TestMagi1CredentialRefused(t *testing.T) {
	lc := tokenstest.Start(t, "runner:r1", true)
	path := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(path, []byte("magi1.eyJzdWIiOiJydW5uZXI6cjEifQ.c2ln\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := tokens.Load(tokens.Config{LinkchainURL: lc.URL, CredentialFile: path})
	if !errors.Is(err, tokens.ErrMagi1) || !strings.Contains(err.Error(), path) {
		t.Fatalf("Load: %v, want ErrMagi1 with the path", err)
	}
	if n := len(lc.Issued()) + lc.Renewals(); n != 0 {
		t.Fatalf("%d calls went to linkchain", n)
	}
}

type syncWriter struct {
	mu sync.Mutex
	w  *bytes.Buffer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func (s *syncWriter) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.String()
}

// The token file form reads the file at each call: a new token in the
// file is used without a new Source. A magi1 token in the file is an
// error. Keep returns at once: a static token does not renew.
func TestFileReadsEachCall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	os.WriteFile(path, []byte("access-a\n"), 0o600)
	src, err := tokens.Load(tokens.Config{TokenFile: path})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := src.(*tokens.File); !ok {
		t.Fatalf("Load gave %T, want the token file", src)
	}
	ctx := context.Background()
	if tok, err := src.Token(ctx); err != nil || tok != "access-a" {
		t.Fatalf("token %q, %v", tok, err)
	}
	os.WriteFile(path, []byte("access-b\n"), 0o600)
	if tok, err := src.Token(ctx); err != nil || tok != "access-b" {
		t.Fatalf("after a new token: %q, %v", tok, err)
	}
	os.WriteFile(path, nil, 0o600)
	if _, err := src.Token(ctx); err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Fatalf("empty file: %v", err)
	}
	os.WriteFile(path, []byte("magi1.a.sig\n"), 0o600)
	if tok, err := src.Token(ctx); !errors.Is(err, tokens.ErrMagi1) || tok != "" {
		t.Fatalf("magi1 token: %q, %v; want ErrMagi1", tok, err)
	}
	done := make(chan struct{})
	go func() { src.Keep(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Keep of a token file did not return")
	}
}

// With the linkchain values and a token file, the linkchain form wins.
func TestLinkchainWinsOverTokenFile(t *testing.T) {
	lc := tokenstest.Start(t, "service:magi", false)
	now := time.Now()
	cred := lc.WriteCredential(t, now, now.Add(90*day))
	file := filepath.Join(t.TempDir(), "token")
	os.WriteFile(file, []byte("access-file\n"), 0o600)
	src, err := tokens.Load(tokens.Config{LinkchainURL: lc.URL, CredentialFile: cred, TokenFile: file})
	if err != nil {
		t.Fatal(err)
	}
	tok, err := src.Token(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if tok == "access-file" || len(lc.Issued()) != 1 || lc.Issued()[0] != tok {
		t.Fatalf("token %q, want the linkchain token", tok)
	}
}

// Only one of the two linkchain values is ErrHalf, and no value is
// ErrNone, also with a token file for Load.
func TestLoadNeedsBothValues(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	os.WriteFile(file, []byte("access-file\n"), 0o600)
	for name, env := range map[string][2]string{
		"url only":        {"https://linkchain.example.local", ""},
		"credential only": {"", "/etc/magi/linkchain/credential"},
	} {
		if _, err := tokens.Load(tokens.Config{LinkchainURL: env[0], CredentialFile: env[1], TokenFile: file}); !errors.Is(err, tokens.ErrHalf) {
			t.Errorf("%s: Load: %v, want ErrHalf", name, err)
		}
	}
	if src, err := tokens.Load(tokens.Config{}); !errors.Is(err, tokens.ErrNone) || src != nil {
		t.Fatalf("no values: %v, %v; want ErrNone", src, err)
	}
}

// FromEnv needs the two linkchain variables. One of them alone, or none,
// stops the start, with a message that names both.
func TestFromEnvNeedsLinkchain(t *testing.T) {
	for name, env := range map[string][2]string{
		"none":            {"", ""},
		"url only":        {"https://linkchain.example.local", ""},
		"credential only": {"", "/etc/magi/linkchain/credential"},
	} {
		t.Setenv(tokens.EnvLinkchainURL, env[0])
		t.Setenv(tokens.EnvLinkchainCredentialFile, env[1])
		_, err := tokens.FromEnv(nil)
		if err == nil || !strings.Contains(err.Error(), "MAGI_LINKCHAIN_URL and MAGI_LINKCHAIN_CREDENTIAL_FILE are required") {
			t.Errorf("%s: %v", name, err)
		}
	}
	lc := tokenstest.Start(t, "service:magi", false)
	now := time.Now()
	t.Setenv(tokens.EnvLinkchainURL, lc.URL)
	t.Setenv(tokens.EnvLinkchainCredentialFile, lc.WriteCredential(t, now, now.Add(90*day)))
	src, err := tokens.FromEnv(nil)
	if err != nil {
		t.Fatal(err)
	}
	if tok, err := src.Token(context.Background()); err != nil || len(lc.Issued()) != 1 || tok != lc.Issued()[0] {
		t.Fatalf("token %q, %v; want the linkchain token", tok, err)
	}
}

// A credential file that is not there stops the start of the linkchain
// form.
func TestFromEnvLinkchainNeedsCredentialFile(t *testing.T) {
	t.Setenv(tokens.EnvLinkchainURL, "https://linkchain.example.local")
	t.Setenv(tokens.EnvLinkchainCredentialFile, filepath.Join(t.TempDir(), "none"))
	if _, err := tokens.FromEnv(nil); err == nil || !strings.Contains(err.Error(), "credential file: open") {
		t.Fatalf("missing credential file: %v", err)
	}
}

// Func gives the token, and "" with a log line on a failure.
func TestFunc(t *testing.T) {
	if got := tokens.Func(tokens.Static("t1"), nil)(); got != "t1" {
		t.Fatalf("Func gave %q", got)
	}
	var logs bytes.Buffer
	f := tokens.Func(&tokens.File{Path: filepath.Join(t.TempDir(), "none")}, slog.New(slog.NewTextHandler(&logs, nil)))
	if got := f(); got != "" || !strings.Contains(logs.String(), "own token") {
		t.Fatalf("Func gave %q, log %q", got, logs.String())
	}
	if got := tokens.Func(nil, nil)(); got != "" {
		t.Fatalf("Func(nil) gave %q", got)
	}
}
