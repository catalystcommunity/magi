package runner

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestVCSStarLive does the life of a pull request on a real VCSStar
// instance: push two branches with the token helper of Git, open the pull
// request, read its state and its checks, merge it, and read the merge.
// It runs only with MAGI_TEST_VCSSTAR_URL (the origin of the instance),
// MAGI_TEST_VCSSTAR_TOKEN_FILE, and MAGI_TEST_VCSSTAR_REPO (org/name of a
// test repository in which the token can push and merge). It makes its
// own base branch, so the rules of the default branch do not matter, and
// it removes its branches at the end.
func TestVCSStarLive(t *testing.T) {
	origin, tokenFile, full := os.Getenv("MAGI_TEST_VCSSTAR_URL"), os.Getenv("MAGI_TEST_VCSSTAR_TOKEN_FILE"), os.Getenv("MAGI_TEST_VCSSTAR_REPO")
	if origin == "" || tokenFile == "" || full == "" {
		t.Skip("no VCSStar test instance (MAGI_TEST_VCSSTAR_URL, MAGI_TEST_VCSSTAR_TOKEN_FILE, MAGI_TEST_VCSSTAR_REPO)")
	}
	u, err := url.Parse(origin)
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{Cfg: Config{StateDir: t.TempDir(), Forges: map[string]Forge{u.Host: {Kind: "vcsstar", TokenFile: tokenFile}}},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	upstream := strings.TrimRight(origin, "/") + "/" + full + ".git"
	repo, _, ok := r.vcsOf(upstream)
	if !ok {
		t.Fatalf("%s is not a VCSStar address of the test runner", upstream)
	}
	env, err := r.gitAskpass()
	if err != nil || len(env) != 1 {
		t.Fatalf("the Git helper: %v, %v", env, err)
	}
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), append(env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=Magi test", "GIT_AUTHOR_EMAIL=magi@example.local", "GIT_COMMITTER_NAME=Magi test", "GIT_COMMITTER_EMAIL=magi@example.local")...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", args[0], err, out)
		}
		return strings.TrimSpace(string(out))
	}
	stamp := time.Now().UTC().Format("20060102-150405")
	base, head := "magi-test-base-"+stamp, "magi-test-head-"+stamp
	git("clone", "--quiet", "--depth", "1", upstream, ".")
	git("checkout", "--quiet", "-b", base)
	git("push", "--quiet", "origin", base)
	t.Cleanup(func() {
		cmd := exec.Command("git", "push", "--quiet", "origin", "--delete", base, head)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), append(env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_GLOBAL=/dev/null")...)
		cmd.Run()
	})
	git("checkout", "--quiet", "-b", head)
	if err := os.WriteFile(filepath.Join(dir, "magi-test-"+stamp+".txt"), []byte("A test of the VCSStar driver of Magi.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "--quiet", "-m", "test: the VCSStar driver of Magi ("+stamp+")")
	want := git("rev-parse", "HEAD")
	git("push", "--quiet", "origin", head)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	prURL, err := repo.vcsOpen(ctx, head, base, "test: the VCSStar driver of Magi", "Opened by a test of Magi. It merges and removes its branches.")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	got, number, ok := r.vcsOf(prURL)
	if !ok || number == 0 || got.name != repo.name {
		t.Fatalf("the address of the pull request: %q", prURL)
	}
	if again, err := repo.vcsOpen(ctx, head, base, "x", "y"); err != nil || again != prURL {
		t.Fatalf("a second open gives %q, %v; want the same pull request", again, err)
	}
	res, pr, err := repo.vcsState(ctx, number)
	if err != nil || res.Outcome != "open" || pr.HeadSha != want || pr.BaseRef != "refs/heads/"+base {
		t.Fatalf("state: %+v, head %s (want %s), base %s, %v", res, pr.HeadSha, want, pr.BaseRef, err)
	}
	ci, pr, err := repo.vcsCI(ctx, number, nil)
	if err != nil || ci.State != "green" {
		t.Fatalf("the checks of a branch with no rules: %+v, %v", ci, err)
	}
	if fb, err := repo.vcsFeedback(ctx, number, "", time.Now()); err != nil || fb.State != "" {
		t.Fatalf("feedback of a new pull request: %+v, %v", fb, err)
	}
	v, err := repo.vcsMerge(ctx, pr)
	if err != nil || !v.Merged || len(v.Sha) != 40 {
		t.Fatalf("merge: %+v, %v", v, err)
	}
	res, pr, err = repo.vcsState(ctx, number)
	if err != nil || res.Outcome != "merged" || res.Outputs["publish.commit"] != v.Sha {
		t.Fatalf("after the merge: %+v, %v", res, err)
	}
	git("fetch", "--quiet", "origin", base)
	if tip := git("rev-parse", "FETCH_HEAD"); tip != v.Sha {
		t.Fatalf("the base branch is at %s after the merge, want %s", tip, v.Sha)
	}
	fmt.Fprintf(os.Stderr, "live: pull request %s merged as %s (kind %s)\n", prURL, v.Sha[:12], deref(pr.MergeKind))
}
