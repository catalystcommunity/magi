package runner

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/authntest"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/compose"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
	"github.com/catalystcommunity/magi/primitives/execution/envd"
	"github.com/catalystcommunity/magi/primitives/execution/sandbox"
	sourceserver "github.com/catalystcommunity/magi/primitives/source/server"
)

// The test binary is also the envd in the sandbox.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "envd" {
		envd.Main(os.Args[2:])
		return
	}
	if len(os.Args) > 2 && os.Args[1] == "fake-envd" {
		fakeEnvd(os.Args[2], os.Args[3:])
		return
	}
	os.Exit(m.Run())
}

// fakeMagi records what a runner sends.
type fakeMagi struct {
	mu        sync.Mutex
	posts     []string
	notes     []string
	costs     []*float64 // the cost of each note
	artifacts map[string][]byte
	proxy     *magiapi.RunnerEgressProxy
	hellos    int
	hello     magiapi.RunnerHelloRequest // the last hello
	completes []magiapi.RunnerCompleteRequest
}

func (f *fakeMagi) EgressAccess(context.Context, magiapi.RunnerStep) (magiapi.RunnerEgressAccessResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return magiapi.RunnerEgressAccessResponse{Proxy: f.proxy}, nil
}

func (f *fakeMagi) Claim(context.Context, magiapi.RunnerClaimRequest) (magiapi.RunnerClaimResponse, error) {
	return magiapi.RunnerClaimResponse{}, nil
}
func (f *fakeMagi) Heartbeat(context.Context, magiapi.RunnerStep) (magiapi.RunnerAck, error) {
	return magiapi.RunnerAck{Ok: true}, nil
}
func (f *fakeMagi) Progress(_ context.Context, req magiapi.RunnerProgressRequest) (magiapi.RunnerAck, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notes = append(f.notes, req.Note)
	f.costs = append(f.costs, req.CostUsd)
	return magiapi.RunnerAck{Ok: true}, nil
}
func (f *fakeMagi) Complete(_ context.Context, req magiapi.RunnerCompleteRequest) (magiapi.RunnerAck, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completes = append(f.completes, req)
	return magiapi.RunnerAck{Ok: true}, nil
}
func (f *fakeMagi) PutArtifact(_ context.Context, req magiapi.RunnerPutArtifactRequest) (magiapi.RunnerPutArtifactResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d := "sha256:" + req.Labels["kind"]
	f.artifacts[d] = req.Body
	return magiapi.RunnerPutArtifactResponse{Digest: d}, nil
}
func (f *fakeMagi) Post(_ context.Context, req magiapi.RunnerPostRequest) (magiapi.RunnerAck, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts = append(f.posts, req.Text)
	return magiapi.RunnerAck{Ok: true}, nil
}
func (f *fakeMagi) Hello(_ context.Context, req magiapi.RunnerHelloRequest) (magiapi.RunnerHelloResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hellos++
	f.hello = req
	return magiapi.RunnerHelloResponse{}, nil
}
func (f *fakeMagi) GetPackage(context.Context, magiapi.RunnerGetPackageRequest) (magiapi.RunnerGetPackageResponse, error) {
	return magiapi.RunnerGetPackageResponse{}, rpc.NotFound("no package")
}
func (f *fakeMagi) GetArtifact(_ context.Context, req magiapi.RunnerGetArtifactRequest) (magiapi.RunnerGetArtifactResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.artifacts[req.Digest]
	if !ok {
		return magiapi.RunnerGetArtifactResponse{}, rpc.NotFound("no artifact %s", req.Digest)
	}
	return magiapi.RunnerGetArtifactResponse{MediaType: "application/octet-stream", Body: b}, nil
}
func (f *fakeMagi) Terminals(ctx context.Context, _ magiapi.RunnerTerminalsRequest) (magiapi.RunnerTerminalsResponse, error) {
	select { // a long poll with no session
	case <-ctx.Done():
	case <-time.After(time.Second):
	}
	return magiapi.RunnerTerminalsResponse{Terminals: []magiapi.RunnerTerminal{}}, nil
}
func (f *fakeMagi) RunStatus(context.Context, magiapi.RunnerRunStatusRequest) (magiapi.RunnerRunStatusResponse, error) {
	return magiapi.RunnerRunStatusResponse{Status: "running"}, nil
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.local", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.local")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestCodeChangeOnRunner(t *testing.T) {
	box := sandbox.Config{}
	if p, err := exec.LookPath("bwrap"); err == nil {
		box.Bwrap = p
	} else if p, err := exec.LookPath("sandbox-exec"); err == nil {
		box.SandboxExec = p
	} else {
		t.Skip("neither bubblewrap nor sandbox-exec is installed")
	}
	// The upstream stands in for GitHub.
	up := t.TempDir()
	git(t, up, "init", "-q", "--bare", "--initial-branch=main", up)
	work := t.TempDir()
	git(t, work, "clone", "-q", up, work)
	os.MkdirAll(filepath.Join(work, "tools"), 0o755)
	os.WriteFile(filepath.Join(work, "tools", "check.sh"), []byte("#!/bin/sh\ngrep -q hello greeting.txt\n"), 0o755)
	os.WriteFile(filepath.Join(work, "greeting.txt"), []byte("hi\n"), 0o644)
	os.MkdirAll(filepath.Join(work, "primitives", "apprentice"), 0o755)
	dockerfile := "COPY primitives/apprentice/magi_apprentice /app/magi_apprentice\n"
	os.WriteFile(filepath.Join(work, "primitives", "apprentice", "Dockerfile"), []byte("FROM python:3.13-slim\n"+dockerfile), 0o644)
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "start")
	git(t, work, "push", "-q", "origin", "HEAD:main")

	iss := authntest.New(t)
	fake := &fakeMagi{artifacts: map[string][]byte{}}
	srv := &rpc.Server{Verifier: iss.Verifier(t), MaxBody: 64 << 20}
	srv.Register("RunnerService", magiapi.RunnerServiceOps(fake))
	ts := httptest.NewServer(rpc.Mux(srv, nil))
	defer ts.Close()
	tok, _ := iss.Issue(authn.Principal{Subject: "runner:test", Kind: authn.KindService, Scopes: []string{"magi:runner"}}, time.Hour)

	self, _ := os.Executable()
	state := t.TempDir()
	box.Root, box.Envd, box.EnvdArgs = filepath.Join(state, "envs"), self, []string{"envd"}
	// The repository has release builds, and the token has only
	// magi:runner: the runner merges and publishes, with no release build.
	cfg := Config{Server: ts.URL, Name: "test", StateDir: state,
		Repos: map[string]Repo{"r": {Upstream: "file://" + up, DefaultBranch: "main", Publish: true, Build: true}}}
	cfg.Author.Name, cfg.Author.Email = "Magi's runner", "magi@test.example"
	cfg.Sandbox.AllowHostNetwork = true // the fake Magi has no egress proxy
	r := &Runner{Cfg: cfg, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Tokens: tokens.Static(tok),
		Magi:   magiapi.NewRunnerClient(rpc.NewClient(ts.URL, rpc.StaticToken(tok))),
		Boxes:  &sandbox.Sandboxes{Cfg: box},
		Source: &sourceserver.Service{Dir: filepath.Join(state, "repos"), AllowFileUpstream: true}}
	ctx := context.Background()
	if err := r.ensureRepos(ctx); err != nil {
		t.Fatal(err)
	}
	stopExec, err := r.startExec()
	if err != nil {
		t.Fatal(err)
	}
	defer stopExec()

	vars := map[string]string{"repo": "r", "title": "Say hello", "check_command": "./tools/check.sh"}
	step := func(name string, h handler) Result {
		t.Helper()
		a := magiapi.RunnerAssignment{Run: "run_1", Step: name, Claim: "c", Owner: "user:x@example.local", Vars: vars}
		res, err := h(ctx, a, magiapi.RunnerStep{Run: "run_1", Step: name, Claim: "c"})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for k, v := range res.Outputs {
			vars[k] = v
		}
		return res
	}
	step("prepare", r.prepare)

	// The apprentice's tools reach the sandbox through the loopback API.
	if !strings.HasPrefix(r.execURL, "http://127.0.0.1:") {
		t.Fatalf("the execution API must be on loopback: %s", r.execURL)
	}
	b, _ := os.ReadFile(r.execTokenFile)
	ex := executionapi.NewExecutionClient(rpc.NewClient(r.execURL, rpc.StaticToken(string(b))))
	if _, err := ex.WriteFile(ctx, executionapi.WriteFileRequest{Environment: "run_1", Path: vars["workdir"] + "/greeting.txt", Body: []byte("hello\n")}); err != nil {
		t.Fatal(err)
	}
	// A new base of the apprentice: the image layering of the release
	// cannot carry it.
	if _, err := ex.WriteFile(ctx, executionapi.WriteFileRequest{Environment: "run_1", Path: vars["workdir"] + "/primitives/apprentice/Dockerfile",
		Body: []byte("FROM python:3.14-slim\n" + dockerfile)}); err != nil {
		t.Fatal(err)
	}
	if _, err := executionapi.NewExecutionClient(rpc.NewClient(r.execURL, nil)).Exec(ctx, executionapi.ExecRequest{Environment: "run_1", Argv: []string{"true"}}); rpc.CodeOf(err) != 401 {
		t.Fatalf("execution API without a token: %v", err)
	}

	if res := step("check", r.check); res.Outcome != "pass" {
		t.Fatalf("check = %+v", res)
	}
	if p := string(fake.artifacts[vars["patch"]]); !strings.Contains(p, "+hello") {
		t.Fatalf("patch = %q", p)
	}
	// Someone pushes to the upstream during review: merge goes on top.
	os.WriteFile(filepath.Join(work, "other.txt"), []byte("other\n"), 0o644)
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "other")
	git(t, work, "push", "-q", "origin", "HEAD:main")
	if res := step("merge", r.merge); res.Outcome != "done" {
		t.Fatalf("merge = %+v", res)
	}
	if got := git(t, up, "rev-parse", "main"); got == vars["merge.commit"] {
		t.Fatal("merge must not publish")
	}
	// The diff of the merged change against its base, not the commit that
	// came during review, names the apprentice for the release step.
	if vars[compose.HandBuildVar] != "apprentice" || !slices.ContainsFunc(fake.notes, func(n string) bool { return strings.Contains(n, "Dockerfile of apprentice") }) {
		t.Fatalf("%s = %q, notes %q", compose.HandBuildVar, vars[compose.HandBuildVar], fake.notes)
	}
	if _, ok := vars["build.binary"]; ok || !slices.ContainsFunc(fake.notes, func(n string) bool { return strings.Contains(n, notApprovedLine) }) {
		t.Fatalf("a merge without magi:publish: build.binary %q, notes %q", vars["build.binary"], fake.notes)
	}
	if res := step("publish", r.publish); res.Outcome != "done" {
		t.Fatalf("publish = %+v (posts %q)", res, fake.posts)
	}
	if got := git(t, up, "rev-parse", "main"); got != vars["merge.commit"] {
		t.Fatalf("upstream main %s, want the merge %s", got, vars["merge.commit"])
	}
	// The change is on top of the commit that came during review, with no
	// merge commit: the history stays a line, as a forge that permits only
	// rebase merges needs.
	if got := git(t, up, "log", "-1", "--format=%an <%ae>", "main"); got != "Magi's runner <magi@test.example>" {
		t.Fatalf("change author = %q", got)
	}
	if got := git(t, up, "log", "-1", "--format=%s", "main~1"); got != "other" {
		t.Fatalf("the commit before the change is %q, want the commit that came during review", got)
	}
	if merges := git(t, up, "rev-list", "--merges", "--count", "main"); merges != "0" {
		t.Fatalf("%s merge commits on main", merges)
	}
	git(t, work, "pull", "-q", "--ff-only", "origin", "main")
	if b, _ := os.ReadFile(filepath.Join(work, "greeting.txt")); string(b) != "hello\n" {
		t.Fatalf("published greeting.txt = %q", b)
	}
	// After the merge, another change reaches the default branch. The
	// rebuild of a release starts from the newest default branch: it has
	// this change and the other one. A repository that Magi does not
	// build skips it (approval_test.go has a runner without magi:publish).
	os.WriteFile(filepath.Join(work, "later.txt"), []byte("later\n"), 0o644)
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "later")
	git(t, work, "push", "-q", "origin", "HEAD:main")
	// The merge build left a file in the work directory at the path of a
	// file that the later commit adds: the rebuild has its own worktree.
	if _, err := ex.WriteFile(ctx, executionapi.WriteFileRequest{Environment: "run_1", Path: vars["workdir"] + "/later.txt", Body: []byte("build output\n")}); err != nil {
		t.Fatal(err)
	}
	for range 2 { // a second attempt of the step makes the worktree again
		commit, dir, err := r.checkoutDefault(ctx, "run_1", vars["workdir"], "r", "main")
		if err != nil || commit != git(t, up, "rev-parse", "main") {
			t.Fatalf("checkout of the default branch: %s, %v; upstream main %s", commit, err, git(t, up, "rev-parse", "main"))
		}
		if out, err := ex.Exec(ctx, executionapi.ExecRequest{Environment: "run_1", Argv: []string{"cat", dir + "/later.txt", dir + "/greeting.txt"}}); err != nil || string(out.Stdout) != "later\nhello\n" {
			t.Fatalf("the checkout: %+v, %v", out, err)
		}
	}
	repo := r.Cfg.Repos["r"]
	repo.Build = false
	r.Cfg.Repos["r"] = repo
	if res := step("rebuild", r.rebuild); res.Outcome != "skipped" {
		t.Fatalf("rebuild of a repository with no build = %+v", res)
	}
	step("cleanup", r.cleanup)
	if r.Boxes.Exists("run_1") {
		t.Fatal("cleanup left the environment")
	}
}

// With an egress proxy from Magi, the sandbox has no network, and its
// proxy port reaches the proxy through GET /runner/egress on Magi.
// With MAGI_TEST_VM_KERNEL, the same test runs with a task VM.
func TestSandboxEgressThroughMagi(t *testing.T) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bubblewrap is not installed")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	t.Run("bubblewrap", func(t *testing.T) { egressThroughMagi(t, bwrap, nil) })
	t.Run("vm", func(t *testing.T) {
		k := os.Getenv("MAGI_TEST_VM_KERNEL")
		if k == "" {
			t.Skip("MAGI_TEST_VM_KERNEL is not set")
		}
		home, _ := os.UserHomeDir()
		hv := filepath.Join(home, ".local", "share", "magi-runner-tools", "vm", "cloud-hypervisor")
		fsd := "/usr/lib/virtiofsd"
		if _, err := os.Stat("/usr/libexec/virtiofsd"); err == nil {
			fsd = "/usr/libexec/virtiofsd"
		}
		egressThroughMagi(t, bwrap, &sandbox.VM{Kernel: k, Hypervisor: hv, Virtiofsd: fsd, MemoryMB: 1024})
	})
}

func egressThroughMagi(t *testing.T, bwrap string, vm *sandbox.VM) {
	// The egress proxy: it answers each request with the request line and
	// the proxy user, and keeps the request lines.
	var lines struct {
		sync.Mutex
		seen []string
	}
	pl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pl.Close()
	go func() {
		for {
			c, err := pl.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				req, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				lines.Lock()
				lines.seen = append(lines.seen, req.Method+" "+req.RequestURI)
				lines.Unlock()
				body := req.Method + " " + req.RequestURI + " " + req.Header.Get("Proxy-Authorization")
				io.WriteString(c, "HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: "+itoa(len(body))+"\r\n\r\n"+body)
			}()
		}
	}()
	iss := authntest.New(t)
	ver := iss.Verifier(t)
	fake := &fakeMagi{artifacts: map[string][]byte{}, proxy: &magiapi.RunnerEgressProxy{Environment: "run_2", Credential: "cred", Ca: []byte("ca")}}
	srv := &rpc.Server{Verifier: ver, MaxBody: 64 << 20}
	srv.Register("RunnerService", magiapi.RunnerServiceOps(fake))
	mux := rpc.Mux(srv, nil)
	mux.Handle("/runner/egress", compose.EgressTunnel(ver, &compose.EgressProxy{Addr: pl.Addr().String()}))
	ts := httptest.NewServer(mux)
	defer ts.Close()
	tok, _ := iss.Issue(authn.Principal{Subject: "runner:test", Kind: authn.KindService, Scopes: []string{"magi:runner"}}, time.Hour)
	state := t.TempDir()

	up := t.TempDir()
	git(t, up, "init", "-q", "--bare", "--initial-branch=main", up)
	work := t.TempDir()
	git(t, work, "clone", "-q", up, work)
	os.WriteFile(filepath.Join(work, "a.txt"), []byte("a\n"), 0o644)
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "start")
	git(t, work, "push", "-q", "origin", "HEAD:main")

	self, _ := os.Executable()
	box := sandbox.Config{Root: filepath.Join(state, "envs"), Envd: self, EnvdArgs: []string{"envd"}, Bwrap: bwrap, VM: vm}
	cfg := Config{Server: ts.URL, Name: "test", StateDir: state,
		Repos: map[string]Repo{"r": {Upstream: "file://" + up, DefaultBranch: "main"}}}
	r := &Runner{Cfg: cfg, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Tokens: tokens.Static(tok),
		Magi:   magiapi.NewRunnerClient(rpc.NewClient(ts.URL, rpc.StaticToken(tok))),
		Boxes:  &sandbox.Sandboxes{Cfg: box},
		Source: &sourceserver.Service{Dir: filepath.Join(state, "repos"), AllowFileUpstream: true}}
	ctx := context.Background()
	if err := r.ensureRepos(ctx); err != nil {
		t.Fatal(err)
	}
	a := magiapi.RunnerAssignment{Run: "run_2", Step: "prepare", Claim: "c", Owner: "user:x@example.local", Vars: map[string]string{"repo": "r", "title": "t"}}
	if _, err := r.prepare(ctx, a, magiapi.RunnerStep{Run: "run_2", Step: "prepare", Claim: "c"}); err != nil {
		t.Fatal(err)
	}
	defer r.removeBox("run_2")
	note := "The environment has its network through the egress proxy: the hosts that the egress policy allows are reachable."
	if vm != nil {
		note = "The environment is a VM. Its network goes through the egress proxy: the hosts that the egress policy allows are reachable."
	}
	if !hasNote(fake.notes, note) {
		t.Errorf("no note %q: %q", note, fake.notes)
	}
	res, err := r.exec(ctx, "run_2", "/work", `curl -sS --max-time 10 http://example.invalid/x; echo; cat "$SSL_CERT_FILE"`, 30000)
	if err != nil {
		t.Fatal(err)
	}
	want := "GET http://example.invalid/x Basic " + base64.StdEncoding.EncodeToString([]byte("run_2:cred")) + "\nca"
	if got := string(res.Stdout); got != want {
		t.Fatalf("through the proxy: %q %q, want %q", got, res.Stderr, want)
	}
	if res, _ := r.exec(ctx, "run_2", "/work", `curl -sS --noproxy '*' --max-time 3 `+ts.URL+`/`, 30000); res.ExitCode == 0 {
		t.Fatalf("the sandbox reached the network directly: %q", res.Stdout)
	}
	// Magi gave the sandbox of prepare no GH_TOKEN. githubCall gets the
	// placeholder of its own step from Magi and sets it for its script
	// only.
	if res, err := r.exec(ctx, "run_2", "/work", `printf %s "${GH_TOKEN-none}"`, 30000); err != nil || string(res.Stdout) != "none" {
		t.Fatalf("GH_TOKEN in the sandbox of prepare: %q %v", res.Stdout, err)
	}
	merge := magiapi.RunnerAssignment{Run: "run_2", Step: "pr-merge", Claim: "c", Owner: a.Owner, Vars: map[string]string{"environment": "run_2", "workdir": "/work"}}
	if gh, err := githubCall(r, ctx, merge, "GET", "repos/o/r/pulls/7", ""); err != nil || gh.Exit != 3 || !strings.Contains(gh.Text, "no GH_TOKEN") {
		t.Fatalf("githubCall with no GH_TOKEN from Magi: %+v %v", gh, err)
	}
	fake.mu.Lock()
	fake.proxy.Env = map[string]string{"GH_TOKEN": "magi-secret-github"}
	fake.mu.Unlock()
	gh, err := githubCall(r, ctx, merge, "GET", "repos/o/r/pulls/7", "")
	lines.Lock()
	asked := slices.Contains(lines.seen, "CONNECT api.github.com:443")
	lines.Unlock()
	if err != nil || gh.Exit == 3 || !asked {
		t.Fatalf("githubCall with GH_TOKEN from Magi: %+v %v; the proxy got %q", gh, err, lines.seen)
	}
	if res, _ := r.exec(ctx, "run_2", "/work", `printf %s "${GH_TOKEN-none}"`, 30000); string(res.Stdout) != "none" {
		t.Fatalf("githubCall left GH_TOKEN in the sandbox: %q", res.Stdout)
	}
	// A restarted runner serves the proxy of a kept environment again.
	// The old envd stops with the old runner (bubblewrap --die-with-parent;
	// a VM stops with its process group).
	r.mu.Lock()
	r.proxies["run_2"].Close()
	r.mu.Unlock()
	pid, _ := os.ReadFile(filepath.Join(r.Boxes.Dir("run_2"), "pid"))
	n, _ := strconv.Atoi(strings.TrimSpace(string(pid)))
	syscall.Kill(-n, syscall.SIGKILL)
	for r.Boxes.Alive("run_2") {
		time.Sleep(10 * time.Millisecond)
	}
	r2 := &Runner{Cfg: r.Cfg, Log: r.Log, Tokens: r.Tokens, Magi: r.Magi, Boxes: &sandbox.Sandboxes{Cfg: box}, Source: r.Source}
	defer r2.removeBox("run_2")
	res, err = r2.exec(ctx, "run_2", "/work", `curl -sS --max-time 10 http://example.invalid/y`, 30000)
	if err != nil || !strings.HasPrefix(string(res.Stdout), "GET http://example.invalid/y Basic ") {
		t.Fatalf("after a restart: %v %q %q", err, res.Stdout, res.Stderr)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// The tunnel needs a runner token.
func TestEgressTunnelNeedsRunner(t *testing.T) {
	iss := authntest.New(t)
	ver := iss.Verifier(t)
	ts := httptest.NewServer(compose.EgressTunnel(ver, &compose.EgressProxy{Addr: "127.0.0.1:1"}))
	defer ts.Close()
	user, _ := iss.Issue(authn.Principal{Subject: "user:x@example.local", Kind: authn.KindUser}, time.Hour)
	for _, tok := range []string{"", user} {
		req, _ := http.NewRequest("GET", ts.URL+"/runner/egress", nil)
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("token %q: %s", tok, res.Status)
		}
	}
}

// statusMagi answers run-status for each run of status, and sends each run
// that the runner asks about to asked.
type statusMagi struct {
	*fakeMagi
	status map[string]magiapi.RunnerRunStatusResponse
	asked  chan string
}

func (f *statusMagi) RunStatus(_ context.Context, r magiapi.RunnerRunStatusRequest) (magiapi.RunnerRunStatusResponse, error) {
	defer func() { f.asked <- r.Run }()
	return f.status[r.Run], nil
}

// collect removes the environment of a run that Magi releases (an eval run
// at review), as for a run that ended. The environment of a normal task
// that waits for review stays: a revise needs it.
func TestCollectRemovesReleasedEnvironment(t *testing.T) {
	iss := authntest.New(t)
	fake := &statusMagi{fakeMagi: &fakeMagi{artifacts: map[string][]byte{}}, asked: make(chan string, 8), status: map[string]magiapi.RunnerRunStatusResponse{
		"run_eval":   {Status: "waiting", Release: ptr(true)},
		"run_normal": {Status: "waiting"},
	}}
	srv := &rpc.Server{Verifier: iss.Verifier(t)}
	srv.Register("RunnerService", magiapi.RunnerServiceOps(fake))
	ts := httptest.NewServer(rpc.Mux(srv, nil))
	defer ts.Close()
	tok, _ := iss.Issue(authn.Principal{Subject: "runner:test", Kind: authn.KindService, Scopes: []string{"magi:runner"}}, time.Hour)
	boxes := &sandbox.Sandboxes{Cfg: sandbox.Config{Root: t.TempDir()}}
	for id := range fake.status {
		if err := os.MkdirAll(filepath.Join(boxes.WorkDir(id), "repo"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	r := &Runner{Cfg: Config{StateDir: t.TempDir(), Name: "test"}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Magi: magiapi.NewRunnerClient(rpc.NewClient(ts.URL, rpc.StaticToken(tok))), Boxes: boxes}
	// Copies of outside workers: of each run, and two that were set aside
	// 8 days and 1 day ago.
	workers := filepath.Join(r.Cfg.StateDir, "workers")
	now := time.Now()
	old, recent := "run_x.work"+asideMark+now.Add(-8*24*time.Hour).UTC().Format(asideTime), "run_x.work"+asideMark+now.Add(-24*time.Hour).UTC().Format(asideTime)
	for _, name := range []string{"run_eval.work", "run_evaluate.work", "run_normal.work", old, recent} {
		if err := os.MkdirAll(filepath.Join(workers, name, "view", "tree"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.collect(ctx); close(done) }()
	// One pass asks about each environment, then waits two minutes.
	for range fake.status {
		select {
		case <-fake.asked:
		case <-time.After(10 * time.Second):
			t.Fatal("collect did not ask about each environment")
		}
	}
	cancel()
	<-done
	if boxes.Exists("run_eval") {
		t.Fatal("the environment of the released eval run is still there")
	}
	if !dirExists(filepath.Join(boxes.WorkDir("run_normal"), "repo")) {
		t.Fatal("the environment of the normal task at review was removed")
	}
	// The copy of the removed run is set aside, not removed. The copy that
	// was set aside 8 days ago goes.
	aside, _ := filepath.Glob(filepath.Join(workers, "run_eval.work"+asideMark+"*"))
	if len(aside) != 1 || !dirExists(filepath.Join(aside[0], "view", "tree")) {
		t.Errorf("the copies of the removed run that were set aside: %q", aside)
	}
	for name, want := range map[string]bool{"run_eval.work": false, "run_evaluate.work": true, "run_normal.work": true, old: false, recent: true} {
		if got := dirExists(filepath.Join(workers, name)); got != want {
			t.Errorf("%s is there: %v, want %v", name, got, want)
		}
	}
}
