package server

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/authntest"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/source/api"
)

func ptr[T any](v T) *T { return &v }

// must returns v. An error panics, which fails the test with a stack trace.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func code(t *testing.T, err error, want int) {
	t.Helper()
	if got := rpc.CodeOf(err); got != want {
		t.Fatalf("want code %d, got %v", want, err)
	}
}

const (
	alice = "user:alice@example.local"
	bob   = "user:bob@example.local"
)

type env struct {
	url                    string
	dir                    string
	tokens                 map[string]string
	alice, bob, magi, anon *api.SourceClient
	admin                  *api.SourceClient
	logs                   *syncBuffer
}

// syncBuffer is the log of the service; the rpc server writes from other
// goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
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

func newEnv(t *testing.T) *env {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	iss := authntest.New(t)
	s := &rpc.Server{Verifier: iss.Verifier(t), MaxBody: MaxRequest}
	e := &env{dir: t.TempDir(), tokens: map[string]string{}, logs: &syncBuffer{}}
	ts := httptest.NewServer(Handler(s, &Service{Dir: e.dir, AllowFileUpstream: true, Log: slog.New(slog.NewTextHandler(e.logs, nil))}))
	t.Cleanup(ts.Close)
	e.url = ts.URL
	client := func(p authn.Principal) *api.SourceClient {
		tok, err := iss.Issue(p, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		e.tokens[p.Subject] = tok
		return api.NewSourceClient(rpc.NewClient(ts.URL, rpc.StaticToken(tok)))
	}
	e.alice = client(authn.Principal{Subject: alice, Kind: authn.KindUser})
	e.bob = client(authn.Principal{Subject: bob, Kind: authn.KindUser})
	e.magi = client(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{ScopeActAs}})
	e.admin = client(authn.Principal{Subject: "service:operator", Kind: authn.KindService, Scopes: []string{ScopeAdmin}})
	e.anon = api.NewSourceClient(rpc.NewClient(ts.URL, nil))
	return e
}

// cloneURL returns the clone URL with the token of subject as password.
func (e *env) cloneURL(repo api.Repository, subject string) string {
	u, _ := url.Parse(e.url + repo.ClonePath)
	if subject != "" {
		u.User = url.UserPassword("x", e.tokens[subject])
	}
	return u.String()
}

// sh runs git in dir with an isolated configuration and returns stdout.
func sh(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	home := t.TempDir()
	cmd.Env = append(os.Environ(), "HOME="+home, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.local", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.local")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return stdout.String(), &gitError{args: args, code: cmd.ProcessState.ExitCode(), stderr: stderr.String()}
	}
	return strings.TrimSpace(stdout.String()), nil
}

func gitOK(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := sh(t, dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func commitFile(t *testing.T, dir, name, content, msg string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gitOK(t, dir, "add", name)
	gitOK(t, dir, "commit", "-q", "-m", msg)
}

func TestValidation(t *testing.T) {
	for _, n := range []string{"", "A", "-x", ".x", "a/b", "a b", "x.git", strings.Repeat("a", 65)} {
		if validName(n) == nil {
			t.Errorf("name %q accepted", n)
		}
	}
	for _, n := range []string{"magi", "a.b-c_d", "0"} {
		if validName(n) != nil {
			t.Errorf("name %q rejected", n)
		}
	}
	ctx := context.Background()
	for _, b := range []string{"", "-f", "a..b", "a b", "refs/heads/x", "x.lock", "a~1"} {
		if validBranch(ctx, b) == nil {
			t.Errorf("branch %q accepted", b)
		}
	}
	if validBranch(ctx, "feature/x") != nil {
		t.Error("feature/x rejected")
	}
}

func TestSource(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	repo := must(e.alice.CreateRepo(ctx, api.CreateRepoRequest{Name: "demo"}))
	if repo.Owner != alice || repo.DefaultBranch != "main" || repo.ClonePath != "/git/demo.git" {
		t.Fatalf("repo: %+v", repo)
	}
	_, err := e.alice.CreateRepo(ctx, api.CreateRepoRequest{Name: "demo"})
	code(t, err, 409)
	_, err = e.alice.CreateRepo(ctx, api.CreateRepoRequest{Name: "Bad/Name"})
	code(t, err, 400)
	_, err = e.alice.CreateRepo(ctx, api.CreateRepoRequest{Name: "x", DefaultBranch: ptr("a..b")})
	code(t, err, 400)
	_, err = e.alice.Bundle(ctx, api.BundleRequest{Repo: "demo"})
	code(t, err, 409)

	// Clone the empty repository, commit, and push over smart HTTP.
	work := t.TempDir()
	gitOK(t, work, "clone", "-q", e.cloneURL(repo, alice), "w")
	w := filepath.Join(work, "w")
	commitFile(t, w, "a.txt", "one\ntwo\nthree\n", "first")
	gitOK(t, w, "push", "-q", "origin", "HEAD:main")

	// Branch "clean" changes b.txt. Branch "conflict" changes a.txt line two.
	gitOK(t, w, "checkout", "-q", "-b", "clean")
	commitFile(t, w, "b.txt", "new\n", "add b")
	gitOK(t, w, "checkout", "-q", "-b", "conflict", "main")
	commitFile(t, w, "a.txt", "one\nTWO-conflict\nthree\n", "conflict a")
	gitOK(t, w, "checkout", "-q", "main")
	gitOK(t, w, "branch", "behind")
	commitFile(t, w, "a.txt", "one\nTWO-main\nthree\n", "main a")
	gitOK(t, w, "push", "-q", "origin", "main", "clean", "conflict", "behind")

	refs := must(e.alice.ListRefs(ctx, api.ListRefsRequest{Repo: "demo"}))
	if len(refs.Refs) != 4 {
		t.Fatalf("refs: %+v", refs.Refs)
	}
	got := must(e.alice.GetRepo(ctx, api.GetRepoRequest{Name: "demo"}))
	if got != repo {
		t.Fatalf("get-repo: %+v", got)
	}

	// diff uses the merge base of base and head.
	d := must(e.alice.Diff(ctx, api.DiffRequest{Repo: "demo", Base: "main", Head: "clean"}))
	if len(d.Files) != 1 || d.Files[0] != (api.FileChange{Path: "b.txt", Additions: 1}) || !strings.Contains(d.Patch, "+new") || d.Truncated {
		t.Fatalf("diff: %+v", d)
	}
	if d.HeadCommit != gitOK(t, w, "rev-parse", "clean") || d.BaseCommit != gitOK(t, w, "rev-parse", "main") {
		t.Fatal("diff commits")
	}
	if d := must(e.alice.Diff(ctx, api.DiffRequest{Repo: "demo", Base: "main", Head: "conflict", MaxBytes: ptr(uint64(10))})); !d.Truncated || len(d.Patch) != 10 {
		t.Fatalf("truncated diff: %+v", d)
	}
	_, err = e.alice.Diff(ctx, api.DiffRequest{Repo: "demo", Base: "main", Head: "nope"})
	code(t, err, 404)
	_, err = e.alice.Diff(ctx, api.DiffRequest{Repo: "demo", Base: "--output=/tmp/x", Head: "main"})
	code(t, err, 400)

	// merge: fast-forward only refused, conflict, clean, then fast-forward.
	r := must(e.alice.Merge(ctx, api.MergeRequest{Repo: "demo", Source: "clean", Target: "main", FastForwardOnly: ptr(true)}))
	if r.Merged {
		t.Fatalf("ff-only merged: %+v", r)
	}
	main0 := gitOK(t, w, "rev-parse", "main")
	r = must(e.alice.Merge(ctx, api.MergeRequest{Repo: "demo", Source: "conflict", Target: "main"}))
	if r.Merged || r.Commit != main0 || !strings.Contains(*r.Message, "a.txt") {
		t.Fatalf("conflict: %+v", r)
	}
	r = must(e.alice.Merge(ctx, api.MergeRequest{Repo: "demo", Source: "clean", Target: "main", Message: ptr("Merge clean")}))
	if !r.Merged || r.Commit == main0 {
		t.Fatalf("clean merge: %+v", r)
	}
	gitOK(t, w, "fetch", "-q", "origin")
	if gitOK(t, w, "rev-parse", "origin/main") != r.Commit || gitOK(t, w, "log", "-1", "--format=%s%n%P", r.Commit) != "Merge clean\n"+main0+" "+gitOK(t, w, "rev-parse", "clean") {
		t.Fatal("merge commit")
	}
	if gitOK(t, w, "show", "origin/main:b.txt") != "new" {
		t.Fatal("merged content")
	}
	if ff := must(e.alice.Merge(ctx, api.MergeRequest{Repo: "demo", Source: "main", Target: "behind", FastForwardOnly: ptr(true)})); !ff.Merged || ff.Commit != r.Commit {
		t.Fatalf("fast-forward: %+v", ff)
	}
	if got := gitOK(t, w, "ls-remote", "origin", "refs/heads/behind"); !strings.HasPrefix(got, r.Commit) {
		t.Fatalf("fast-forward ref: %s", got)
	}
	if up := must(e.alice.Merge(ctx, api.MergeRequest{Repo: "demo", Source: "behind", Target: "main"})); !up.Merged || up.Commit != r.Commit {
		t.Fatalf("up to date: %+v", up)
	}
	_, err = e.alice.Merge(ctx, api.MergeRequest{Repo: "demo", Source: "clean", Target: "missing"})
	code(t, err, 404)

	// delete-branch.
	if d := must(e.alice.DeleteBranch(ctx, api.DeleteBranchRequest{Repo: "demo", Branch: "clean"})); !d.Deleted {
		t.Fatal("not deleted")
	}
	if d := must(e.alice.DeleteBranch(ctx, api.DeleteBranchRequest{Repo: "demo", Branch: "clean"})); d.Deleted {
		t.Fatal("deleted twice")
	}
	_, err = e.alice.DeleteBranch(ctx, api.DeleteBranchRequest{Repo: "demo", Branch: "main"})
	code(t, err, 400)

	// bundle, then seed a new repository from it.
	b := must(e.alice.Bundle(ctx, api.BundleRequest{Repo: "demo"}))
	copyRepo := must(e.alice.CreateRepo(ctx, api.CreateRepoRequest{Name: "copy", SeedBundle: &b.Bundle}))
	cr := must(e.alice.ListRefs(ctx, api.ListRefsRequest{Repo: copyRepo.Name}))
	if len(cr.Refs) != 3 {
		t.Fatalf("seeded refs: %+v", cr.Refs)
	}
	gitOK(t, work, "clone", "-q", e.cloneURL(copyRepo, alice), "c")
	if gitOK(t, filepath.Join(work, "c"), "rev-parse", "HEAD") != r.Commit {
		t.Fatal("seeded clone HEAD")
	}
	_, err = e.alice.CreateRepo(ctx, api.CreateRepoRequest{Name: "badseed", SeedBundle: ptr([]byte("nope"))})
	code(t, err, 400)

	if l := must(e.alice.ListRepos(ctx, api.ListReposRequest{})); len(l.Repositories) != 2 {
		t.Fatalf("list: %+v", l)
	}
	if l := must(e.alice.ListRepos(ctx, api.ListReposRequest{Limit: ptr(uint64(1))})); len(l.Repositories) != 1 {
		t.Fatalf("list limit: %+v", l)
	}
}

func TestAccess(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	repo := must(e.alice.CreateRepo(ctx, api.CreateRepoRequest{Name: "private"}))

	_, err := e.anon.GetRepo(ctx, api.GetRepoRequest{Name: "private"})
	code(t, err, 401)
	_, err = e.bob.GetRepo(ctx, api.GetRepoRequest{Name: "private"})
	code(t, err, 404)
	_, err = e.bob.ListRefs(ctx, api.ListRefsRequest{Repo: "private"})
	code(t, err, 404)
	_, err = e.bob.Diff(ctx, api.DiffRequest{Repo: "private", Base: "main", Head: "main"})
	code(t, err, 404)
	_, err = e.bob.Merge(ctx, api.MergeRequest{Repo: "private", Source: "a", Target: "main"})
	code(t, err, 404)
	_, err = e.bob.DeleteBranch(ctx, api.DeleteBranchRequest{Repo: "private", Branch: "x"})
	code(t, err, 404)
	_, err = e.bob.Bundle(ctx, api.BundleRequest{Repo: "private"})
	code(t, err, 404)
	_, err = e.bob.CreateRepo(ctx, api.CreateRepoRequest{Name: "forged", Owner: ptr(alice)})
	code(t, err, 403)
	_, err = e.bob.ListRepos(ctx, api.ListReposRequest{Owner: ptr(alice)})
	code(t, err, 403)
	if l := must(e.bob.ListRepos(ctx, api.ListReposRequest{})); len(l.Repositories) != 0 {
		t.Fatal("bob lists alice's repository")
	}

	// Git HTTP: no credentials, a bad token, a magi1 token of the owner,
	// and another user are refused.
	work := t.TempDir()
	tok := e.tokens[alice]
	i := strings.LastIndexByte(tok, '.') + 20
	c := byte('A')
	if tok[i] == 'A' {
		c = 'B'
	}
	e.tokens["tampered"] = tok[:i] + string(c) + tok[i+1:]
	e.tokens["magi1"] = authntest.Magi1(alice)
	for _, u := range []string{e.cloneURL(repo, ""), e.cloneURL(repo, "tampered"), e.cloneURL(repo, "magi1"), e.cloneURL(repo, bob)} {
		if out, err := sh(t, work, "clone", "-q", u, "denied"); err == nil {
			t.Fatalf("clone allowed: %s", out)
		}
	}
	for _, p := range []string{"/git/private.git/HEAD", "/git/private.git/objects/info/packs", "/git/private.git/magi.json"} {
		resp, err := http.Get(e.url + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s: %d", p, resp.StatusCode)
		}
	}

	// Bob cannot push to alice's repository.
	gitOK(t, work, "init", "-q", "-b", "main", "b")
	bw := filepath.Join(work, "b")
	commitFile(t, bw, "x", "x", "x")
	if _, err := sh(t, bw, "push", "-q", e.cloneURL(repo, bob), "main"); err == nil {
		t.Fatal("bob pushed")
	}

	// A service with act-as creates a repository for alice and pushes to it.
	svcRepo := must(e.magi.CreateRepo(ctx, api.CreateRepoRequest{Name: "for-alice", Owner: ptr(alice), DefaultBranch: ptr("trunk")}))
	if svcRepo.Owner != alice {
		t.Fatalf("act-as owner: %s", svcRepo.Owner)
	}
	gitOK(t, bw, "push", "-q", e.cloneURL(svcRepo, "service:magi"), "main:trunk")
	if refs := must(e.alice.ListRefs(ctx, api.ListRefsRequest{Repo: "for-alice"})); len(refs.Refs) != 1 || refs.Refs[0].Name != "refs/heads/trunk" {
		t.Fatalf("act-as push: %+v", refs)
	}
	if l := must(e.magi.ListRepos(ctx, api.ListReposRequest{Owner: ptr(alice)})); len(l.Repositories) != 2 {
		t.Fatalf("act-as list: %+v", l)
	}
	// Alice clones it.
	gitOK(t, work, "clone", "-q", e.cloneURL(svcRepo, alice), "a")
}

func TestPushBundle(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	repo := must(e.alice.CreateRepo(ctx, api.CreateRepoRequest{Name: "pb"}))
	work := t.TempDir()
	gitOK(t, work, "init", "-q", "-b", "main", "w")
	w := filepath.Join(work, "w")
	commitFile(t, w, "a", "a\n", "a")
	bundle := func(args ...string) []byte {
		f := filepath.Join(work, "out.bundle")
		gitOK(t, w, append([]string{"bundle", "create", "-q", f}, args...)...)
		return must(os.ReadFile(f))
	}
	push := func(b []byte, force bool) (api.PushBundleResponse, error) {
		return e.alice.PushBundle(ctx, api.PushBundleRequest{Repo: repo.Name, Bundle: b, Force: &force})
	}

	// An empty repository takes its default branch from a bundle.
	if r := must(push(bundle("main"), false)); len(r.Updated) != 1 || r.Updated[0].Name != "refs/heads/main" || r.Updated[0].Commit != gitOK(t, w, "rev-parse", "main") {
		t.Fatalf("first import: %+v", r)
	}
	// A bundle with a prerequisite adds a branch. The same bundle again changes nothing.
	gitOK(t, w, "checkout", "-q", "-b", "feature")
	commitFile(t, w, "b", "b\n", "b")
	fb := bundle("feature", "^main")
	if r := must(push(fb, false)); len(r.Updated) != 1 || r.Updated[0].Name != "refs/heads/feature" {
		t.Fatalf("feature import: %+v", r)
	}
	if r := must(push(fb, false)); len(r.Updated) != 0 {
		t.Fatalf("repeat import: %+v", r)
	}
	// A rewritten branch needs force.
	gitOK(t, w, "commit", "-q", "--amend", "-m", "b2")
	_, err := push(bundle("feature", "^main"), false)
	code(t, err, 409)
	must(push(bundle("feature", "^main"), true))
	// The default branch needs force.
	gitOK(t, w, "checkout", "-q", "main")
	commitFile(t, w, "c", "c\n", "c")
	_, err = push(bundle("main"), false)
	code(t, err, 409)
	must(push(bundle("main"), true))
	refs := must(e.alice.ListRefs(ctx, api.ListRefsRequest{Repo: repo.Name}))
	if len(refs.Refs) != 2 || refs.Refs[0].Commit != gitOK(t, w, "rev-parse", "feature") || refs.Refs[1].Commit != gitOK(t, w, "rev-parse", "main") {
		t.Fatalf("refs: %+v", refs.Refs)
	}

	// Only refs/heads/ refs are imported; bad bundles are refused.
	gitOK(t, w, "tag", "v1")
	_, err = push(bundle("refs/tags/v1"), false)
	code(t, err, 400)
	_, err = push([]byte("not a bundle"), false)
	code(t, err, 400)
	_, err = e.bob.PushBundle(ctx, api.PushBundleRequest{Repo: repo.Name, Bundle: fb})
	code(t, err, 404)

	// bundle with refs returns only the named branch.
	b := must(e.alice.Bundle(ctx, api.BundleRequest{Repo: repo.Name, Refs: []string{"feature"}}))
	f := filepath.Join(work, "one.bundle")
	os.WriteFile(f, b.Bundle, 0o600)
	if heads := gitOK(t, w, "bundle", "list-heads", f); strings.Count(heads, "\n") != 0 || !strings.HasSuffix(heads, " refs/heads/feature") {
		t.Fatalf("list-heads: %q", heads)
	}
	_, err = e.alice.Bundle(ctx, api.BundleRequest{Repo: repo.Name, Refs: []string{"missing"}})
	code(t, err, 404)
	_, err = e.alice.Bundle(ctx, api.BundleRequest{Repo: repo.Name, Refs: []string{"--all"}})
	code(t, err, 400)
	if r := must(e.alice.ListRefs(ctx, api.ListRefsRequest{Repo: repo.Name})); len(r.Refs) != 2 {
		t.Fatalf("import refs left behind: %+v", r.Refs)
	}
}

// The upstream stands in for GitHub: create fetches from it, sync
// fast-forwards, publish pushes without force.
func TestUpstreamSyncAndPublish(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	up := t.TempDir()
	gitOK(t, up, "init", "-q", "--bare", "--initial-branch=main", up)
	work := t.TempDir()
	gitOK(t, work, "clone", "-q", up, work)
	commitFile(t, work, "a.txt", "one\n", "one")
	gitOK(t, work, "push", "-q", "origin", "HEAD:main")
	upURL := "file://" + up

	if _, err := e.alice.CreateRepo(ctx, api.CreateRepoRequest{Name: "r", Upstream: &upURL}); rpc.CodeOf(err) != 403 {
		t.Fatalf("upstream without admin: %v", err)
	}
	for _, bad := range []string{"/etc", "ext::sh -c x", "http://example.local/r.git", "-u x@y:z"} {
		if _, err := e.admin.CreateRepo(ctx, api.CreateRepoRequest{Name: "bad", Upstream: &bad}); rpc.CodeOf(err) != 400 {
			t.Fatalf("upstream %q: %v", bad, err)
		}
	}
	repo := must(e.admin.CreateRepo(ctx, api.CreateRepoRequest{Name: "r", Owner: ptr(alice), Upstream: &upURL}))
	head := gitOK(t, work, "rev-parse", "HEAD")
	if r := must(e.alice.Sync(ctx, api.SyncRequest{Repo: "r"})); r.Status != "current" || r.Commit != head {
		t.Fatalf("sync after create = %+v", r)
	}

	// New upstream commit: sync fast-forwards.
	commitFile(t, work, "b.txt", "two\n", "two")
	gitOK(t, work, "push", "-q", "origin", "HEAD:main")
	head = gitOK(t, work, "rev-parse", "HEAD")
	if r := must(e.alice.Sync(ctx, api.SyncRequest{Repo: "r"})); r.Status != "updated" || r.Commit != head {
		t.Fatalf("sync = %+v", r)
	}

	// A local commit (a merged task): sync says ahead, publish pushes it.
	local := t.TempDir()
	gitOK(t, local, "clone", "-q", e.cloneURL(repo, alice), local)
	commitFile(t, local, "c.txt", "three\n", "three")
	gitOK(t, local, "push", "-q", "origin", "HEAD:refs/heads/task")
	must(e.alice.Merge(ctx, api.MergeRequest{Repo: "r", Source: "task", Target: "main"}))
	if r := must(e.alice.Sync(ctx, api.SyncRequest{Repo: "r"})); r.Status != "ahead" {
		t.Fatalf("sync with local commit = %+v", r)
	}
	p := must(e.alice.Publish(ctx, api.PublishRequest{Repo: "r"}))
	if !p.Pushed || gitOK(t, up, "rev-parse", "main") != p.Commit {
		t.Fatalf("publish = %+v", p)
	}

	// Both move: sync changes nothing, publish refuses.
	gitOK(t, work, "pull", "-q", "--ff-only", "origin", "main")
	commitFile(t, work, "d.txt", "four\n", "four")
	gitOK(t, work, "push", "-q", "origin", "HEAD:main")
	commitFile(t, local, "e.txt", "five\n", "five")
	gitOK(t, local, "push", "-q", "origin", "HEAD:refs/heads/task2")
	must(e.alice.Merge(ctx, api.MergeRequest{Repo: "r", Source: "task2", Target: "main"}))
	if r := must(e.alice.Sync(ctx, api.SyncRequest{Repo: "r"})); r.Status != "diverged" {
		t.Fatalf("sync diverged = %+v", r)
	}
	if p := must(e.alice.Publish(ctx, api.PublishRequest{Repo: "r"})); p.Pushed {
		t.Fatalf("publish over upstream commits = %+v", p)
	}
	if _, err := e.bob.Sync(ctx, api.SyncRequest{Repo: "r"}); rpc.CodeOf(err) != 404 {
		t.Fatalf("bob sync: %v", err)
	}

	// A branch for a pull request: pushed also when main diverged.
	pb := must(e.alice.Publish(ctx, api.PublishRequest{Repo: "r", Branch: ptr("magi/run_1"), Commit: ptr("task2")}))
	if !pb.Pushed || gitOK(t, up, "rev-parse", "magi/run_1") != gitOK(t, local, "rev-parse", "HEAD") {
		t.Fatalf("publish branch = %+v", pb)
	}
	// A new commit of the task replaces the branch.
	commitFile(t, local, "f.txt", "six\n", "six")
	gitOK(t, local, "push", "-q", "origin", "HEAD:refs/heads/task2")
	if p := must(e.alice.Publish(ctx, api.PublishRequest{Repo: "r", Branch: ptr("magi/run_1"), Commit: ptr("task2")})); !p.Pushed {
		t.Fatalf("publish branch again = %+v", p)
	}
	// Someone else pushed to the branch: Magi does not overwrite it.
	gitOK(t, work, "push", "-q", "--force", "origin", "HEAD:refs/heads/magi/run_1")
	commitFile(t, local, "g.txt", "seven\n", "seven")
	gitOK(t, local, "push", "-q", "origin", "HEAD:refs/heads/task2")
	if p := must(e.alice.Publish(ctx, api.PublishRequest{Repo: "r", Branch: ptr("magi/run_1"), Commit: ptr("task2")})); p.Pushed {
		t.Fatalf("publish over another push = %+v", p)
	}
	for _, bad := range []string{"main", "-x", "a b"} {
		if _, err := e.alice.Publish(ctx, api.PublishRequest{Repo: "r", Branch: &bad}); rpc.CodeOf(err) != 400 {
			t.Fatalf("branch %q: %v", bad, err)
		}
	}
	if _, err := e.alice.Publish(ctx, api.PublishRequest{Repo: "r", Branch: ptr("magi/x"), Commit: ptr("--all")}); rpc.CodeOf(err) != 400 {
		t.Fatalf("commit option: %v", err)
	}
}

// The output of a failed fetch can have the upstream URL with its host and
// credentials. The answer does not have it; the log of the service has it.
func TestUpstreamFetchErrorStaysInTheLog(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	const host = "db.example.local:5432"
	check := func(what string, err error) {
		t.Helper()
		var re *rpc.Error
		if !errors.As(err, &re) || re.Code != 503 || re.Message != "fetch from upstream failed" {
			t.Fatalf("%s: got %v, want 503 fetch from upstream failed", what, err)
		}
		if !strings.Contains(e.logs.String(), host) {
			t.Fatalf("%s: the log does not have the Git error:\n%s", what, e.logs.String())
		}
	}
	// A file URL stands in for a remote upstream: its path has the host.
	up := filepath.Join(t.TempDir(), host, "up.git")
	missing := "file://" + up
	_, err := e.admin.CreateRepo(ctx, api.CreateRepoRequest{Name: "gone", Upstream: &missing})
	check("create", err)

	if err := os.MkdirAll(up, 0o755); err != nil {
		t.Fatal(err)
	}
	gitOK(t, up, "init", "-q", "--bare", "--initial-branch=main", up)
	work := t.TempDir()
	gitOK(t, work, "clone", "-q", up, work)
	commitFile(t, work, "a.txt", "one\n", "one")
	gitOK(t, work, "push", "-q", "origin", "HEAD:main")
	must(e.admin.CreateRepo(ctx, api.CreateRepoRequest{Name: "r", Owner: ptr(alice), Upstream: &missing}))
	if err := os.RemoveAll(up); err != nil {
		t.Fatal(err)
	}
	e.logs.mu.Lock()
	e.logs.b.Reset()
	e.logs.mu.Unlock()
	_, err = e.alice.Sync(ctx, api.SyncRequest{Repo: "r"})
	check("sync", err)
}
