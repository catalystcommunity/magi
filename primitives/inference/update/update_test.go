package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	"github.com/catalystcommunity/magi/lib/selfupdate"
	api "github.com/catalystcommunity/magi/primitives/inference/api"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// fakeMagi is the release service of Magi for one host.
type fakeMagi struct {
	mu       sync.Mutex
	offer    *api.HostUpdate
	pkg      []byte
	pkgErr   error
	hellos   []api.HostHelloRequest
	callers  []string
	packages int
}

func (f *fakeMagi) Hello(ctx context.Context, req api.HostHelloRequest) (api.HostHelloResponse, error) {
	p, _ := rpc.Caller(ctx)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hellos = append(f.hellos, req)
	f.callers = append(f.callers, p.Subject)
	if f.offer == nil || f.offer.Version == req.Version {
		return api.HostHelloResponse{}, nil
	}
	u := *f.offer
	return api.HostHelloResponse{Update: &u}, nil
}

func (f *fakeMagi) GetPackage(ctx context.Context, req api.HostPackageRequest) (api.HostPackageResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.packages++
	if f.pkgErr != nil {
		return api.HostPackageResponse{}, f.pkgErr
	}
	if req.Os != runtime.GOOS || req.Arch != runtime.GOARCH {
		return api.HostPackageResponse{}, rpc.NotFound("no package for %s/%s", req.Os, req.Arch)
	}
	return api.HostPackageResponse{Digest: selfupdate.Digest(f.pkg), Body: f.pkg}, nil
}

// GetModelFile is not part of an update (host/download_test.go tests it).
func (f *fakeMagi) GetModelFile(context.Context, api.HostModelFileRequest) (api.HostModelFileResponse, error) {
	return api.HostModelFileResponse{}, rpc.NotFound("no model files")
}

func (f *fakeMagi) lastHello() api.HostHelloRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hellos[len(f.hellos)-1]
}

// serve gives a client of the fake through the real HTTP transport, with
// the token of host "box".
func serve(t *testing.T, f *fakeMagi) *api.InferenceReleaseClient {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(nil)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	s := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}}
	s.Register("InferenceReleaseService", api.InferenceReleaseServiceOps(f))
	hs := httptest.NewServer(rpc.Mux(s, nil))
	t.Cleanup(hs.Close)
	tok, err := iss.Issue(authn.Principal{Subject: "inference:box", Kind: authn.KindService, Scopes: []string{"inference:host"}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return api.NewInferenceReleaseClient(rpc.NewClient(hs.URL, rpc.StaticToken(tok)))
}

// pack gives a package with a program that is a shell script.
func pack(t *testing.T, script string) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	tw := tar.NewWriter(zw)
	body := "#!/bin/sh\n" + script + "\n"
	tw.WriteHeader(&tar.Header{Name: Program, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
	tw.Write([]byte(body))
	tw.Close()
	zw.Close()
	return b.Bytes()
}

type host struct {
	u        *Updater
	restart  chan struct{}
	drained  chan struct{}
	reopened chan struct{}
}

// newHost is a supervised host that runs v1 from its state directory.
func newHost(t *testing.T, f *fakeMagi, v1 string) *host {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	d := selfupdate.Dir{State: t.TempDir(), Program: Program}
	if err := d.Install("v1", pack(t, v1)); err != nil {
		t.Fatal(err)
	}
	h := &host{restart: make(chan struct{}), drained: make(chan struct{}, 1), reopened: make(chan struct{}, 1)}
	h.u = &Updater{Dir: d, Version: "v1", Magi: serve(t, f), Supervised: true, Log: quiet,
		SelfTest: func(ctx context.Context, exe string) error {
			out, err := exec.CommandContext(ctx, exe, "selftest").CombinedOutput()
			if err != nil {
				return fmt.Errorf("%v: %s", err, out)
			}
			return nil
		},
		Drain:   func(context.Context, time.Duration, string) error { h.drained <- struct{}{}; return nil },
		Reopen:  func() { h.reopened <- struct{}{} },
		Restart: func() { close(h.restart) }}
	return h
}

func offer(f *fakeMagi, version string, pkg []byte, digest string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if digest == "" {
		digest = selfupdate.Digest(pkg)
	}
	f.pkg = pkg
	f.offer = &api.HostUpdate{Version: version, Digest: digest, Size: uint64(len(pkg))}
}

// waitFor waits until cond is true.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timeout: %s", what)
}

// A good release: the host downloads it with its host key, checks it,
// waits until no request is in flight, starts the trial, and restarts.
func TestUpdate(t *testing.T) {
	f := &fakeMagi{}
	h := newHost(t, f, "exec sleep 60")
	offer(f, "v2", pack(t, `[ "$1" = selftest ] && exit 0; exec sleep 60`), "")
	if err := h.u.Hello(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-h.restart:
	case <-time.After(5 * time.Second):
		t.Fatalf("no restart; update error %q", h.u.Dir.UpdateError())
	}
	select {
	case <-h.drained:
	default:
		t.Fatal("the switch did not wait for the requests in flight")
	}
	if v := h.u.Dir.Current(); v != "v2" {
		t.Fatalf("current = %q, want v2", v)
	}
	if tr, ok := h.u.Dir.Trial(); !ok || tr.Version != "v2" || tr.Previous != "v1" {
		t.Fatalf("trial %+v %v", tr, ok)
	}
	hello := f.lastHello()
	if hello.Version != "v1" || hello.Os != runtime.GOOS || hello.Arch != runtime.GOARCH || hello.UpdateError != nil {
		t.Fatalf("hello %+v", hello)
	}
	if f.callers[0] != "inference:box" {
		t.Fatalf("caller %q, want the host key", f.callers[0])
	}
	// The first hello marks the running release healthy (its trial ends).
	if b, _ := os.ReadFile(filepath.Join(h.u.Dir.State, "healthy")); string(b) != "v1" {
		t.Fatalf("healthy = %q", b)
	}
}

// A package with a different digest is not installed. The host reports
// the error, and does not ask for that release again.
func TestUpdateBadDigest(t *testing.T) {
	f := &fakeMagi{}
	h := newHost(t, f, "exec sleep 60")
	pkg := pack(t, `exit 0`)
	offer(f, "v2", pkg, selfupdate.Digest([]byte("a different package")))
	if err := h.u.Hello(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the update error", func() bool { return h.u.Dir.UpdateError() != "" })
	if e := h.u.Dir.UpdateError(); !strings.Contains(e, "update to v2 failed") || !strings.Contains(e, "the package digest is "+selfupdate.Digest(pkg)) {
		t.Fatalf("update error %q", e)
	}
	select {
	case <-h.restart:
		t.Fatal("a restart after a bad digest")
	case <-h.drained:
		t.Fatal("a drain after a bad digest")
	default:
	}
	if v := h.u.Dir.Current(); v != "v1" {
		t.Fatalf("current = %q", v)
	}
	if _, err := os.Stat(filepath.Join(h.u.Dir.Releases(), "v2")); err == nil {
		t.Fatal("the package was unpacked")
	}
	waitFor(t, "the end of the update", func() bool { h.u.mu.Lock(); defer h.u.mu.Unlock(); return !h.u.updating })
	h.u.Hello(context.Background())
	if e := f.lastHello().UpdateError; e == nil || !strings.Contains(*e, "v2") {
		t.Fatalf("the next hello has no update error: %+v", f.lastHello())
	}
}

// A failed download is not an error of the release: the next hello tries
// again.
func TestUpdateDownloadFails(t *testing.T) {
	f := &fakeMagi{}
	h := newHost(t, f, "exec sleep 60")
	offer(f, "v2", pack(t, `exit 0`), "")
	f.pkgErr = rpc.Unavailable("artifacts are away")
	h.u.Hello(context.Background())
	waitFor(t, "the end of the update", func() bool {
		h.u.mu.Lock()
		defer h.u.mu.Unlock()
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.packages == 1 && !h.u.updating
	})
	if e := h.u.Dir.UpdateError(); e != "" {
		t.Fatalf("update error %q", e)
	}
	f.mu.Lock()
	f.pkgErr = nil
	f.mu.Unlock()
	h.u.Hello(context.Background())
	select {
	case <-h.restart:
	case <-time.After(5 * time.Second):
		t.Fatalf("no restart after the second hello; update error %q", h.u.Dir.UpdateError())
	}
}

// The switch waits until no request is in flight: the trial starts only
// after Drain returns.
func TestUpdateWaitsForTheRequestsInFlight(t *testing.T) {
	f := &fakeMagi{}
	h := newHost(t, f, "exec sleep 60")
	release := make(chan struct{})
	draining := make(chan struct{})
	h.u.Drain = func(ctx context.Context, wait time.Duration, why string) error {
		if wait != DrainWait || why != "update to v2" {
			t.Errorf("Drain(%s, %q)", wait, why)
		}
		close(draining)
		<-release
		return nil
	}
	offer(f, "v2", pack(t, `exit 0`), "")
	h.u.Hello(context.Background())
	<-draining
	time.Sleep(100 * time.Millisecond)
	if _, ok := h.u.Dir.Trial(); ok || h.u.Dir.Current() != "v1" {
		t.Fatalf("the switch did not wait: current %q", h.u.Dir.Current())
	}
	select {
	case <-h.restart:
		t.Fatal("a restart while a request is in flight")
	default:
	}
	close(release)
	select {
	case <-h.restart:
	case <-time.After(5 * time.Second):
		t.Fatal("no restart after the requests ended")
	}
	if h.u.Dir.Current() != "v2" {
		t.Fatalf("current %q", h.u.Dir.Current())
	}
}

// A new version that does not start: the supervisor goes back to the old
// version, and the old version reports the error to Magi.
func TestUpdateRollsBackANewVersionThatFailsToStart(t *testing.T) {
	f := &fakeMagi{}
	h := newHost(t, f, "")
	state := h.u.Dir.State
	// v1, which runs again after the rollback, marks itself healthy as
	// its hello does.
	v1 := filepath.Join(h.u.Dir.Releases(), "v1", Program)
	os.WriteFile(v1, []byte("#!/bin/sh\necho -n v1 > "+state+"/healthy; echo ran >> "+state+"/v1.log; exec sleep 60\n"), 0o755)
	// v2 passes its self-test, and fails when it starts.
	offer(f, "v2", pack(t, `[ "$1" = selftest ] && exit 0; echo ran >> `+state+`/v2.log; exit 3`), "")
	h.u.Hello(context.Background())
	select {
	case <-h.restart:
	case <-time.After(5 * time.Second):
		t.Fatalf("no restart; update error %q", h.u.Dir.UpdateError())
	}
	// The host process ends; the supervisor starts the current release.
	s := &selfupdate.Supervisor{Dir: h.u.Dir, Log: quiet, RestartDelay: 10 * time.Millisecond}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	waitFor(t, "the rollback to v1", func() bool {
		b, _ := os.ReadFile(filepath.Join(state, "v1.log"))
		return len(b) > 0
	})
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if v := h.u.Dir.Current(); v != "v1" {
		t.Fatalf("current = %q, want v1", v)
	}
	if b, _ := os.ReadFile(filepath.Join(state, "v2.log")); strings.Count(string(b), "ran") != 2 {
		t.Fatalf("v2 ran %q, want 2 times", b)
	}
	// v1 says hello with the error; Magi uses it to not offer v2 again.
	old := &Updater{Dir: h.u.Dir, Version: "v1", Magi: h.u.Magi, Log: quiet}
	f.mu.Lock()
	f.offer = nil
	f.mu.Unlock()
	if err := old.Hello(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e := f.lastHello().UpdateError; e == nil || !strings.Contains(*e, "update to v2 failed") || !strings.Contains(*e, "back on v1") {
		t.Fatalf("hello after the rollback: %+v", f.lastHello())
	}
}

// A host that no supervisor runs does not install a release.
func TestUpdateNeedsASupervisor(t *testing.T) {
	f := &fakeMagi{}
	h := newHost(t, f, "exec sleep 60")
	h.u.Supervised = false
	offer(f, "v2", pack(t, `exit 0`), "")
	if err := h.u.Hello(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if f.packages != 0 || h.u.Dir.Current() != "v1" {
		t.Fatalf("an unsupervised host downloaded %d packages, current %q", f.packages, h.u.Dir.Current())
	}
}

// A self-test that fails keeps the old release and records the error.
func TestUpdateSelfTestFails(t *testing.T) {
	f := &fakeMagi{}
	h := newHost(t, f, "exec sleep 60")
	offer(f, "v2", pack(t, `echo "config: bad" >&2; exit 2`), "")
	h.u.Hello(context.Background())
	waitFor(t, "the update error", func() bool { return h.u.Dir.UpdateError() != "" })
	if e := h.u.Dir.UpdateError(); !strings.Contains(e, "self-test") {
		t.Fatalf("update error %q", e)
	}
	if h.u.Dir.Current() != "v1" {
		t.Fatalf("current %q", h.u.Dir.Current())
	}
}
