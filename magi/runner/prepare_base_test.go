package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/authntest"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
	"github.com/catalystcommunity/magi/primitives/execution/envd"
	"github.com/catalystcommunity/magi/primitives/execution/sandbox"
	sourceserver "github.com/catalystcommunity/magi/primitives/source/server"
)

// evalUpstream makes a bare upstream whose default branch has two commits.
// It returns the URL of the upstream, and the hashes of the older and the
// newer commit.
func evalUpstream(t *testing.T) (up, base, head string) {
	t.Helper()
	up = t.TempDir()
	git(t, up, "init", "-q", "--bare", "--initial-branch=main", up)
	work := t.TempDir()
	git(t, work, "clone", "-q", up, work)
	os.WriteFile(filepath.Join(work, "greeting.txt"), []byte("hi\n"), 0o644)
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "start")
	base = git(t, work, "rev-parse", "HEAD")
	git(t, work, "push", "-q", "origin", "HEAD:main")
	os.WriteFile(filepath.Join(work, "greeting.txt"), []byte("hello\n"), 0o644)
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "newer")
	git(t, work, "push", "-q", "origin", "HEAD:main")
	head = git(t, work, "rev-parse", "HEAD")
	return up, base, head
}

// prepareVars runs the prepare step of a run against the upstream, with the
// given vars. It returns the runner, the outputs of the step, and the fake
// Magi that collects the notes. The fake Magi has no egress proxy, so the
// runner permits the host network.
func prepareVars(t *testing.T, up string, vars map[string]string) (*Runner, map[string]string, *fakeMagi, error) {
	t.Helper()
	return prepareWith(t, up, vars, func(r *Runner, _ *fakeMagi) { r.Cfg.Sandbox.AllowHostNetwork = true })
}

// prepareWith is prepareVars, with set to change the runner and the fake
// Magi before the step.
func prepareWith(t *testing.T, up string, vars map[string]string, set func(*Runner, *fakeMagi)) (*Runner, map[string]string, *fakeMagi, error) {
	t.Helper()
	box := sandbox.Config{}
	if p, err := exec.LookPath("bwrap"); err == nil {
		box.Bwrap = p
	} else if p, err := exec.LookPath("sandbox-exec"); err == nil {
		box.SandboxExec = p
	}
	iss := authntest.New(t)
	fake := &fakeMagi{artifacts: map[string][]byte{}}
	srv := &rpc.Server{Verifier: iss.Verifier(t), MaxBody: 64 << 20}
	srv.Register("RunnerService", magiapi.RunnerServiceOps(fake))
	ts := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(ts.Close)
	tok, _ := iss.Issue(authn.Principal{Subject: "runner:test", Kind: authn.KindService, Scopes: []string{"magi:runner"}}, time.Hour)

	self, _ := os.Executable()
	state := t.TempDir()
	box.Root, box.Envd, box.EnvdArgs = filepath.Join(state, "envs"), self, []string{"envd"}
	cfg := Config{Server: ts.URL, Name: "test", StateDir: state, Repos: map[string]Repo{"r": {Upstream: "file://" + up, DefaultBranch: "main", Publish: true}}}
	cfg.Author.Name, cfg.Author.Email = "Magi's runner", "magi@test.example"
	r := &Runner{Cfg: cfg, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Magi:   magiapi.NewRunnerClient(rpc.NewClient(ts.URL, rpc.StaticToken(tok))),
		Boxes:  &sandbox.Sandboxes{Cfg: box},
		Source: &sourceserver.Service{Dir: filepath.Join(state, "repos"), AllowFileUpstream: true}}
	set(r, fake)
	if r.Boxes.Cfg.Bwrap == "" && r.Boxes.Cfg.SandboxExec == "" {
		t.Skip("neither bubblewrap nor sandbox-exec is installed")
	}
	ctx := context.Background()
	if err := r.ensureRepos(ctx); err != nil {
		t.Fatal(err)
	}
	stopExec, err := r.startExec()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stopExec)
	t.Cleanup(func() { r.removeBox("run_1") })

	a := magiapi.RunnerAssignment{Run: "run_1", Step: "prepare", Claim: "c", Owner: "user:x@example.local", Vars: vars}
	res, err := r.prepare(ctx, a, magiapi.RunnerStep{Run: "run_1", Step: "prepare", Claim: "c"})
	return r, res.Outputs, fake, err
}

// The prepare step of an eval run starts the branch at the base, and reports
// the full hash of that base.
func TestPrepareWithBase(t *testing.T) {
	up, base, head := evalUpstream(t)
	r, out, fake, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say hello", "base": base[:7]})
	if err != nil {
		t.Fatal(err)
	}
	if out["base_commit"] != base {
		t.Fatalf("base_commit = %q, want the full hash %q", out["base_commit"], base)
	}
	if out["base_commit"] == head {
		t.Fatal("the branch must start at the base, not at the head of the default branch")
	}
	// A base that is not hex of 7 to 40 characters fails before the script.
	if _, _, _, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say hello", "base": "nothex"}); err == nil ||
		!strings.Contains(err.Error(), "is not a commit") {
		t.Fatalf("a base that is not hex: %v", err)
	}
	// A base that the history does not have fails the step.
	if _, _, _, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say hello", "base": "0123456789abcdef"}); err == nil ||
		!strings.Contains(err.Error(), "clone failed") {
		t.Fatalf("a base that is not in the history: %v", err)
	}

	// The review note of an eval run tells the reviewer that it never merges.
	if err := r.writeFile(context.Background(), "run_1", out["workdir"]+"/greeting.txt", []byte("hello there\n")); err != nil {
		t.Fatal(err)
	}
	vars := map[string]string{"repo": "r", "title": "Say hello", "base": base[:7], "check_command": "true"}
	for k, v := range out {
		vars[k] = v
	}
	a := magiapi.RunnerAssignment{Run: "run_1", Step: "check", Claim: "c", Owner: "user:x@example.local", Vars: vars}
	if _, err := r.check(context.Background(), a, magiapi.RunnerStep{Run: "run_1", Step: "check", Claim: "c"}); err != nil {
		t.Fatal(err)
	}
	if !hasNote(fake.notes, "Eval run (base "+base[:7]+"): it ends at review; approve and revise are refused, and the runner releases its environment.") {
		t.Fatalf("no note of the eval run: %q", fake.notes)
	}
}

// A sandbox with no route through the egress proxy fails closed: prepare
// fails with a refusal and starts no sandbox, unless the runner
// configuration sets sandbox.allow_host_network.
func TestPrepareWithNoProxyRouteFailsClosed(t *testing.T) {
	up, _, _ := evalUpstream(t)
	vars := map[string]string{"repo": "r", "title": "Say hello"}

	r, _, _, err := prepareWith(t, up, vars, func(*Runner, *fakeMagi) {})
	want := "the sandbox did not start: Magi has no egress proxy for runners. A sandbox gets the network of the runner machine only when the runner configuration permits it. Set MAGI_EGRESS_PROXY on Magi, or set sandbox.allow_host_network to true in the runner configuration"
	if err == nil || err.Error() != want {
		t.Fatalf("no egress proxy: %v\nwant: %s", err, want)
	}
	if r.Boxes.Exists("run_1") {
		t.Fatal("a refused step started a sandbox")
	}

	// A sandbox kind that cannot use the proxy (Seatbelt) fails the same
	// way when Magi has a proxy. The refusal comes before the sandbox
	// starts, so the test needs no sandbox-exec.
	r, _, _, err = prepareWith(t, up, vars, func(r *Runner, f *fakeMagi) {
		r.Boxes.Cfg.SandboxExec = "/no-such-dir/sandbox-exec"
		f.proxy = &magiapi.RunnerEgressProxy{Environment: "run_1", Credential: "cred", Ca: []byte("ca")}
	})
	want = "the sandbox did not start: this sandbox kind (Seatbelt) shares the network of the runner machine and cannot use the egress proxy. A sandbox gets the network of the runner machine only when the runner configuration permits it. Use a task VM (sandbox.vm), or set sandbox.allow_host_network to true in the runner configuration"
	if err == nil || err.Error() != want {
		t.Fatalf("a sandbox kind with no proxy: %v\nwant: %s", err, want)
	}
	if r.Boxes.Exists("run_1") {
		t.Fatal("a refused step started a sandbox")
	}

	// With the setting, the sandbox starts on the host network.
	r, _, fake, err := prepareVars(t, up, vars)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Boxes.Alive("run_1") || r.Boxes.Proxied("run_1") {
		t.Fatalf("the sandbox must run with no proxy: alive %v, proxied %v", r.Boxes.Alive("run_1"), r.Boxes.Proxied("run_1"))
	}
	if !hasNote(fake.notes, "The environment uses the network of the runner machine (no egress proxy).") {
		t.Fatalf("no note of the host network: %q", fake.notes)
	}
}

// fakeEnvd serves the real envd.Server on the host, with the flags of a
// Seatbelt sandbox. It logs each write ("NAME BYTES APPEND") to log. A
// write to a file whose name starts with "noappend" loses its append, as
// with an envd that has no append mode, and one to "corrupt" gets a
// changed last byte.
func fakeEnvd(log string, args []string) {
	fs := flag.NewFlagSet("fake-envd", flag.ExitOnError)
	listen := fs.String("listen", "", "")
	tokenFile := fs.String("token-file", "", "")
	dir := fs.String("dir", "", "")
	addrFile := fs.String("addr-file", "", "")
	fs.Parse(args)
	tok, err := os.ReadFile(*tokenFile)
	if err != nil {
		panic(err)
	}
	srv := &envd.Server{Token: strings.TrimSpace(string(tok)), Dir: *dir}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		panic(err)
	}
	os.WriteFile(*addrFile+".tmp", []byte(ln.Addr().String()), 0o600)
	os.Rename(*addrFile+".tmp", *addrFile)
	http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == envd.PathWrite {
			b, _ := io.ReadAll(r.Body)
			var req executionapi.WriteFileRequest
			json.Unmarshal(b, &req)
			name := filepath.Base(req.Path)
			f, _ := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			fmt.Fprintf(f, "%s %d %v\n", name, len(req.Body), req.Append != nil && *req.Append)
			f.Close()
			switch {
			case strings.HasPrefix(name, "noappend"):
				req.Append = nil
			case strings.HasPrefix(name, "corrupt") && req.Append != nil && len(req.Body) > 0:
				req.Body[len(req.Body)-1] ^= 1
			}
			b, _ = json.Marshal(req)
			r.Body = io.NopCloser(bytes.NewReader(b))
			r.ContentLength = int64(len(b))
		}
		srv.ServeHTTP(w, r)
	}))
}

// The prepare step writes a bundle larger than one part in parts, checks
// it in the environment, and clones it. A fake sandbox-exec runs the fake
// envd on the host, so the test needs no sandbox.
func TestPrepareBundleInParts(t *testing.T) {
	up := t.TempDir()
	git(t, up, "init", "-q", "--bare", "--initial-branch=main", up)
	work := t.TempDir()
	git(t, work, "clone", "-q", up, work)
	// Random bytes do not compress: the bundle is larger than two parts.
	big := make([]byte, 2*envd.WritePartBytes+(4<<20))
	rand.NewChaCha8([32]byte{1}).Read(big)
	os.WriteFile(filepath.Join(work, "big.bin"), big, 0o644)
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "big")
	git(t, work, "push", "-q", "origin", "HEAD:main")
	head := git(t, work, "rev-parse", "HEAD")

	bin := t.TempDir()
	sbx := filepath.Join(bin, "sandbox-exec")
	// sandbox-exec -p PROFILE ENVD ARGS: run ENVD ARGS with no sandbox.
	if err := os.WriteFile(sbx, []byte("#!/bin/sh\nshift 2\nexec \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(bin, "writes.log")
	writes := func() []string {
		b, _ := os.ReadFile(log)
		os.Remove(log)
		return strings.Fields(strings.ReplaceAll(string(b), " ", "_"))
	}
	r, out, _, err := prepareWith(t, up, map[string]string{"repo": "r", "title": "Big"}, func(r *Runner, _ *fakeMagi) {
		r.Cfg.Sandbox.AllowHostNetwork = true
		r.Boxes.Cfg.Bwrap, r.Boxes.Cfg.SandboxExec = "", sbx
		r.Boxes.Cfg.EnvdArgs = []string{"fake-envd", log}
	})
	if err != nil {
		t.Fatal(err)
	}
	if out["base_commit"] != head {
		t.Fatalf("base_commit = %q, want %q", out["base_commit"], head)
	}
	st, err := os.Stat(filepath.Join(r.Boxes.WorkDir("run_1"), "repo.bundle"))
	if err != nil {
		t.Fatal(err)
	}
	last := st.Size() - 2*envd.WritePartBytes
	want := []string{"repo.bundle_16777216_false", "repo.bundle_16777216_true", "repo.bundle_" + strconv.FormatInt(last, 10) + "_true"}
	if got := writes(); last <= 0 || last > envd.WritePartBytes || !slices.Equal(got, want) {
		t.Fatalf("writes of the bundle of %d bytes:\n%q\nwant\n%q", st.Size(), got, want)
	}
	if b, err := os.ReadFile(filepath.Join(r.Boxes.WorkDir("run_1"), "repo", "big.bin")); err != nil || !bytes.Equal(b, big) {
		t.Fatalf("the clone of the bundle: %d bytes, %v", len(b), err)
	}

	ctx := context.Background()
	w := r.Boxes.Work("run_1")
	// A body of one part goes in one write; one byte more takes two.
	for _, c := range []struct {
		name string
		size int
		want []string
	}{
		{"at", envd.WritePartBytes, []string{"at_16777216_false"}},
		{"past", envd.WritePartBytes + 1, []string{"past_16777216_false", "past_1_true"}},
	} {
		body := big[:c.size]
		if err := r.writeFile(ctx, "run_1", w+"/"+c.name, body); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := writes(); !slices.Equal(got, c.want) {
			t.Fatalf("%s: writes %q, want %q", c.name, got, c.want)
		}
		if b, _ := os.ReadFile(filepath.Join(r.Boxes.WorkDir("run_1"), c.name)); !bytes.Equal(b, body) {
			t.Fatalf("%s: the file has %d bytes, want the body of %d", c.name, len(b), len(body))
		}
	}

	// An envd with no append mode keeps only the last part: the size check
	// finds it.
	body := big[:envd.WritePartBytes+5]
	err = r.writeFile(ctx, "run_1", w+"/noappend", body)
	if want := w + "/noappend has 5 bytes in the environment after the write in parts, want 16777221"; err == nil || err.Error() != want {
		t.Fatalf("no append: %v\nwant %s", err, want)
	}
	// A file of the right size with other bytes: the sha256 check finds it.
	err = r.writeFile(ctx, "run_1", w+"/corrupt", body)
	sum := sha256.Sum256(body)
	if want := "the sha256 of " + w + "/corrupt in the environment is "; err == nil || !strings.HasPrefix(err.Error(), want) ||
		!strings.Contains(err.Error(), ", want "+hex.EncodeToString(sum[:])+":") || strings.Contains(err.Error(), `is ""`) {
		t.Fatalf("corrupt: %v", err)
	}
}
