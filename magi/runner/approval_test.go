package runner

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// The runner reads the scopes of its own token: a token with magi:publish
// approves it, a token without it, a file that is not there, and a file
// with no Magi token do not.
func TestTokenHas(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	dir := t.TempDir()
	file := func(name string, scopes ...string) string {
		tok, err := iss.Issue(authn.Principal{Subject: "runner:test", Kind: authn.KindService, Scopes: scopes}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	junk := filepath.Join(dir, "junk")
	os.WriteFile(junk, []byte("magi1.not-base64!.sig\n"), 0o600)
	for _, c := range []struct {
		file string
		want bool
	}{
		{file("both", "magi:runner", "magi:publish"), true},
		{file("runner", "magi:runner"), false},
		{file("none"), false},
		{filepath.Join(dir, "missing"), false},
		{junk, false},
		{"", false},
	} {
		if got := tokenHas(c.file, "magi:publish"); got != c.want {
			t.Errorf("%s: %v, want %v", c.file, got, c.want)
		}
	}
}

// syncBuffer is a log buffer that the loops of a runner can write at once.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A runner whose token has no magi:publish logs one clear line at start,
// and it does not claim the publish step: Magi refuses that claim. It
// claims each other step.
func TestRunnerWithoutPublishScope(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	tok, _ := iss.Issue(authn.Principal{Subject: "runner:test", Kind: authn.KindService, Scopes: []string{"magi:runner"}}, time.Hour)
	var log syncBuffer
	want := map[string]int{}
	for _, step := range Steps {
		if step != "publish" {
			want["runner.test."+step] = 1
		}
	}
	got := openClaims(t, nil, false, len(want), func(r *Runner) {
		if err := os.WriteFile(r.Cfg.TokenFile, []byte(tok), 0o600); err != nil {
			t.Fatal(err)
		}
		r.Log = slog.New(slog.NewTextHandler(&log, nil))
	})
	if len(got) != len(want) || got["runner.test.publish"] != 0 {
		t.Fatalf("claims %v, want %v", got, want)
	}
	var lines []string
	for _, l := range strings.Split(log.String(), "\n") {
		if strings.Contains(l, "magi:publish") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 || !strings.Contains(lines[0], notApprovedLine) {
		t.Fatalf("log lines about magi:publish: %q", lines)
	}
}

// A runner without magi:publish does no release build of the newest
// default branch for a repository with builds: the step is skipped, and
// the note tells why. The step does not reach the repository.
func TestRebuildWithoutPublishScope(t *testing.T) {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	tok, _ := iss.Issue(authn.Principal{Subject: "runner:test", Kind: authn.KindService, Scopes: []string{"magi:runner"}}, time.Hour)
	r, fake := restartRunner(t)
	if err := os.WriteFile(r.Cfg.TokenFile, []byte(tok), 0o600); err != nil {
		t.Fatal(err)
	}
	r.Cfg.Repos = map[string]Repo{"magi": {DefaultBranch: "main", Build: true, Publish: true}}
	st := magiapi.RunnerStep{Run: "run_1", Step: "rebuild", Claim: "c"}
	res, err := r.rebuild(context.Background(), magiapi.RunnerAssignment{Run: "run_1", Step: "rebuild", Claim: "c", Vars: map[string]string{"repo": "magi"}}, st)
	if err != nil || res.Outcome != "skipped" || res.Outputs["build.binary"] != "" {
		t.Fatalf("rebuild: %+v, %v", res, err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.notes) != 1 || !strings.Contains(fake.notes[0], notApprovedLine) {
		t.Fatalf("notes = %q", fake.notes)
	}
}
