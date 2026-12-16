package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"debug/elf"
	"encoding/binary"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	releaseapi "github.com/catalystcommunity/magi/primitives/release/goapi"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// awayRelease is a release controller that rolls out itself. The
// transport of the test closes each call while away is above 0, as when
// the controller has no pod. Release rel_1 is "rolling" for two reads;
// at the second read the controller goes away for 5 calls, and then the
// release succeeded.
type awayRelease struct {
	stepRelease
	mu      sync.Mutex
	gets    int
	created int
	away    atomic.Int32
	// never: the controller does not come back.
	never bool
}

func (f *awayRelease) release(status string) releaseapi.Release {
	return releaseapi.Release{Id: "rel_1", Status: status, Reason: ptr("run:run_away"), Items: []releaseapi.ReleaseItem{
		{Target: "magi", Status: status}, {Target: "release", Status: status},
	}}
}

func (f *awayRelease) Get(_ context.Context, r releaseapi.GetReleaseRequest) (releaseapi.Release, error) {
	if r.Id != "rel_1" {
		return releaseapi.Release{}, rpc.NotFound("release %s not found", r.Id)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	if f.gets == 2 {
		f.away.Store(5)
	}
	if f.gets <= 2 {
		return f.release("rolling"), nil
	}
	return f.release("succeeded"), nil
}

func (f *awayRelease) List(context.Context, releaseapi.ListReleasesRequest) (releaseapi.ListReleasesResponse, error) {
	return releaseapi.ListReleasesResponse{Releases: []releaseapi.Release{f.release("rolling")}}, nil
}

func (f *awayRelease) Create(context.Context, releaseapi.CreateReleaseRequest) (releaseapi.Release, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created++
	return f.release("pending"), nil
}

// awayEnv serves the release controller and the conversation through the
// real HTTP transport, and gives the system and the world of the
// conversation. It makes the waits of the release step short.
func awayEnv(t *testing.T, rel *awayRelease, away time.Duration) (*System, *turnWorld) {
	t.Helper()
	oldAway, oldPoll := releaseAway, releasePoll
	releaseAway, releasePoll = away, 10*time.Millisecond
	t.Cleanup(func() { releaseAway, releasePoll = oldAway, oldPoll })
	w := &turnWorld{keys: map[string]string{}, runs: map[string]workflowapi.Run{}}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}}
	srv.Register("ReleaseService", safeOps(releaseapi.ReleaseServiceOps(rel)))
	srv.Register("ConversationService", safeOps(conversationapi.ConversationServiceOps(w)))
	mux := rpc.Mux(srv, nil)
	h := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/rpc/ReleaseService/") && (rel.never || rel.away.Load() > 0) {
			rel.away.Add(-1)
			if c, _, err := rw.(http.Hijacker).Hijack(); err == nil {
				c.Close()
			}
			return
		}
		mux.ServeHTTP(rw, r)
	}))
	t.Cleanup(h.Close)
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService,
		Scopes: []string{"release:operate", "release:read", "conversation:act-as", "conversation:admin"}}, time.Hour)
	sys := New(Config{Release: h.URL, Conversation: h.URL, ServiceToken: tokens.Static(tok)}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sys.ReleaseCfg = ReleaseConfig{Registry: "registry.example.local", PullRegistry: "registry.example.local", Target: "magi"}
	return sys, w
}

func awayAssignment() workflowapi.Assignment {
	return workflowapi.Assignment{Run: "run_away", Step: "release", Owner: "user:a@example.local", Vars: map[string]string{
		"stream": "str_1", "gate": "task", "runner": "r", "build.binary": "sha256:unused",
		"patch.files": `[{"path":"primitives/release/src/controller.rs"},{"path":"primitives/release/deploy/rbac.yaml"},{"path":"magi/compose/x.go"}]`,
	}}
}

// The release step resumes in a new Magi process while the controller
// rolls out itself. Calls that do not reach the controller are no
// failure: the step waits, and then it gets the result. The change of
// the Role goes to the person.
func TestReleaseStepWaitsForTheController(t *testing.T) {
	rel := &awayRelease{}
	rel.away.Store(3)
	sys, w := awayEnv(t, rel, 10*time.Second)
	var notes []string
	res, err := sys.release(sys.AsService(context.Background()), awayAssignment(), func(s string) { notes = append(notes, s) })
	if err != nil || res.Outcome != "done" || res.Outputs["release.status"] != "succeeded" || res.Outputs["release.id"] != "rel_1" {
		t.Fatalf("release: %+v, %v", res, err)
	}
	if rel.created != 0 {
		t.Fatalf("the step created %d releases", rel.created)
	}
	if rel.gets != 3 || rel.away.Load() > 0 {
		t.Fatalf("gets %d, away %d", rel.gets, rel.away.Load())
	}
	waits := 0
	for _, n := range notes {
		if strings.Contains(n, "The release controller does not answer") {
			waits++
		}
	}
	if waits != 2 {
		t.Fatalf("notes of the wait: %d in %q", waits, notes)
	}
	// The controller is an item of the release: nothing is left for the
	// person but the Role.
	if _, ok := res.Outputs["release.undeployed"]; ok {
		t.Fatalf("release.undeployed = %q", res.Outputs["release.undeployed"])
	}
	const role = "The Role of the release controller changed: apply primitives/release/deploy/rbac.yaml"
	if res.Outputs["release.manual"] != "apply primitives/release/deploy/rbac.yaml" {
		t.Fatalf("release.manual = %q", res.Outputs["release.manual"])
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	posted := false
	for _, u := range w.utts {
		posted = posted || u.Text == role
	}
	if !posted || !strings.Contains(strings.Join(notes, "\n"), role) {
		t.Fatalf("no notice of the Role: notes %q, posts %+v", notes, w.utts)
	}
}

// A controller that does not come back: after the time limit the step
// tells the person, and it does not start a second release.
func TestReleaseStepReportsAControllerThatStaysAway(t *testing.T) {
	rel := &awayRelease{never: true}
	sys, w := awayEnv(t, rel, 100*time.Millisecond)
	ctx := sys.AsService(context.Background())
	res, err := sys.release(ctx, awayAssignment(), func(string) {})
	if err != nil || res.Outcome != "rolled-back" || res.Outputs["release.status"] != "unknown" || res.Outputs["task.result"] != "release-unknown" {
		t.Fatalf("release: %+v, %v", res, err)
	}
	if rel.created != 0 {
		t.Fatalf("the step created %d releases", rel.created)
	}
	res, err = sys.waitRelease(ctx, awayAssignment(), "rel_1", func(string) {})
	if err != nil || res.Outputs["release.id"] != "rel_1" || res.Outputs["release.status"] != "unknown" {
		t.Fatalf("wait: %+v, %v", res, err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	told := false
	for _, u := range w.utts {
		told = told || strings.Contains(u.Text, "I do not know the result of release rel_1")
	}
	if !told {
		t.Fatalf("no report: %+v", w.utts)
	}
}

// An answer of the controller is not an outage: a release that it does
// not have ends the wait at once with its error.
func TestReleaseStepDoesNotWaitForAMissingRelease(t *testing.T) {
	rel := &awayRelease{}
	sys, _ := awayEnv(t, rel, time.Hour)
	ctx, cancel := context.WithTimeout(sys.AsService(context.Background()), 10*time.Second)
	defer cancel()
	var notes []string
	_, err := sys.waitRelease(ctx, awayAssignment(), "rel_missing", func(s string) { notes = append(notes, s) })
	if err == nil || errors.Is(err, context.DeadlineExceeded) || !rpc.FromService(err) || !strings.Contains(err.Error(), "release rel_missing not found") {
		t.Fatalf("err = %v", err)
	}
	if len(notes) != 0 {
		t.Fatalf("notes: %q", notes)
	}
}

// A change of the release controller builds its image on the static base
// of the Go services, and the release has the controller as an item. A
// build of the controller that is not static starts no release and
// pushes no image.
func TestReleaseRollsOutTheController(t *testing.T) {
	reg := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer reg.Close()
	host := strings.TrimPrefix(reg.URL, "http://")
	push := func(ref string) name.Tag {
		img, _ := random.Image(64, 1)
		tag, _ := name.NewTag(host+"/"+ref, name.Insecure)
		if err := remote.Write(tag, img); err != nil {
			t.Fatal(err)
		}
		return tag
	}
	static := push("static:1")

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}}
	fa := &fakeArtifacts{body: map[string][]byte{}}
	rel := &servicesRelease{targets: []string{"magi", "release"}}
	srv.Register("ArtifactService", artifactsapi.ArtifactServiceOps(fa))
	srv.Register("ReleaseService", releaseapi.ReleaseServiceOps(rel))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	defer h.Close()
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"artifacts:act-as"}}, time.Hour)
	sys := New(Config{Artifacts: h.URL, Release: h.URL, ServiceToken: tokens.Static(tok)}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sys.ReleaseCfg = ReleaseConfig{Registry: host, PullRegistry: "pull.example.local", BaseImage: static.String(), Target: "magi"}
	ctx := sys.AsService(context.Background())
	put := func(body []byte) string {
		a, err := sys.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "application/octet-stream", Body: body, Labels: approvedBuild("r")})
		if err != nil {
			t.Fatal(err)
		}
		return a.Digest
	}
	a := workflowapi.Assignment{Run: "run_ctl", Step: "release", Vars: map[string]string{
		"runner": "r", "gate": "task", "build.binary": put([]byte("magi-server")),
		"patch.files":    `[{"path":"primitives/release/src/controller.rs"},{"path":"magi/compose/x.go"}]`,
		"build.services": "release", "build.service.release": put(tinyELF(elf.EM_X86_64, "/lib64/ld-linux-x86-64.so.2", "libc.so.6")),
	}}
	// A build against the C library of the host: nothing is pushed or
	// released.
	res, err := sys.release(ctx, a, func(string) {})
	if err != nil || res.Outcome != "build-failed" || rel.created != nil {
		t.Fatalf("dynamic build: %+v, %v, %+v", res, err, rel.created)
	}
	if msg := res.Outputs["release.output"]; !strings.Contains(msg, "the build of the release controller is not a static linux/amd64 binary (it has a program interpreter (PT_INTERP)") ||
		!strings.Contains(msg, "x86_64-unknown-linux-musl") || !strings.Contains(msg, "tools/install-runner.sh") {
		t.Fatalf("the message: %q", msg)
	}
	regName, _ := name.NewRegistry(host, name.Insecure)
	if repos, err := remote.Catalog(ctx, regName); err != nil || len(repos) != 1 || repos[0] != "static" {
		t.Fatalf("the registry has %v, %v", repos, err)
	}
	a.Vars["build.service.release"] = put(tinyELF(elf.EM_X86_64, ""))
	res, err = sys.release(ctx, a, func(string) {})
	if err != nil || res.Outcome != "done" {
		t.Fatalf("release: %+v, %v", res, err)
	}
	if rel.created == nil || len(rel.created.Images) != 2 || rel.created.Images[0].Target != "release" || rel.created.Images[1].Target != "magi" {
		t.Fatalf("the release: %+v", rel.created)
	}
	if got := res.Outputs["release.undeployed"]; got != "" {
		t.Fatalf("release.undeployed = %q", got)
	}
	img := rel.created.Images[0].Image
	if !strings.HasPrefix(img, "pull.example.local/magi/release:run-ctl-") || !strings.Contains(img, "@sha256:") {
		t.Fatalf("the image of the controller: %s", img)
	}
	// The image has the layer of the static base, and the binary on it.
	ref, _ := name.NewTag(host+"/magi/release:"+strings.SplitN(strings.SplitN(img, ":", 2)[1], "@", 2)[0], name.Insecure)
	got, err := remote.Image(ref)
	if err != nil {
		t.Fatal(err)
	}
	baseImg, _ := remote.Image(static)
	gl, _ := got.Layers()
	bl, _ := baseImg.Layers()
	gd, _ := gl[0].Digest()
	bd, _ := bl[0].Digest()
	if len(gl) != 2 || gd != bd {
		t.Fatalf("layers %d, first %s, base %s", len(gl), gd, bd)
	}
}

// tinyELF gives a small ELF64 executable for machine. interp gives it a
// PT_INTERP segment, and needed gives it a dynamic section with DT_NEEDED
// entries: the two marks of a dynamically linked binary. With neither, it
// is a static binary.
func tinyELF(machine elf.Machine, interp string, needed ...string) []byte {
	le := binary.LittleEndian
	type prog struct {
		typ       elf.ProgType
		off, size uint64
	}
	type sect struct {
		name, link         uint32
		typ                elf.SectionType
		off, size, entsize uint64
	}
	nprog := 1
	if interp != "" {
		nprog++
	}
	if len(needed) > 0 {
		nprog++
	}
	data := make([]byte, 64+56*nprog)
	add := func(b []byte) (uint64, uint64) {
		off := uint64(len(data))
		data = append(data, b...)
		return off, uint64(len(b))
	}
	var progs []prog
	sects := []sect{{}}
	if interp != "" {
		off, n := add(append([]byte(interp), 0))
		progs = append(progs, prog{elf.PT_INTERP, off, n})
	}
	// The names of the sections: .dynstr at 1, .dynamic at 9, .shstrtab at 18.
	if len(needed) > 0 {
		str, dyn := []byte{0}, []byte{}
		for _, l := range needed {
			dyn = le.AppendUint64(dyn, uint64(elf.DT_NEEDED))
			dyn = le.AppendUint64(dyn, uint64(len(str)))
			str = append(append(str, l...), 0)
		}
		dyn = append(dyn, make([]byte, 16)...)
		off, n := add(str)
		sects = append(sects, sect{name: 1, typ: elf.SHT_STRTAB, off: off, size: n})
		off, n = add(dyn)
		sects = append(sects, sect{name: 9, link: uint32(len(sects) - 1), typ: elf.SHT_DYNAMIC, off: off, size: n, entsize: 16})
		progs = append(progs, prog{elf.PT_DYNAMIC, off, n})
	}
	off, n := add([]byte("\x00.dynstr\x00.dynamic\x00.shstrtab\x00"))
	sects = append(sects, sect{name: 18, typ: elf.SHT_STRTAB, off: off, size: n})
	progs = append(progs, prog{elf.PT_LOAD, 0, uint64(len(data))})
	shoff := uint64(len(data))
	for _, sh := range sects {
		data = le.AppendUint32(data, sh.name)
		data = le.AppendUint32(data, uint32(sh.typ))
		data = le.AppendUint64(data, 0) // flags
		data = le.AppendUint64(data, 0) // addr
		data = le.AppendUint64(data, sh.off)
		data = le.AppendUint64(data, sh.size)
		data = le.AppendUint32(data, sh.link)
		data = le.AppendUint32(data, 0) // info
		data = le.AppendUint64(data, 1) // addralign
		data = le.AppendUint64(data, sh.entsize)
	}
	h := append([]byte{0x7f, 'E', 'L', 'F', byte(elf.ELFCLASS64), byte(elf.ELFDATA2LSB), byte(elf.EV_CURRENT)}, make([]byte, 9)...)
	h = le.AppendUint16(h, uint16(elf.ET_EXEC))
	h = le.AppendUint16(h, uint16(machine))
	h = le.AppendUint32(h, uint32(elf.EV_CURRENT))
	h = le.AppendUint64(h, 0x401000) // entry
	h = le.AppendUint64(h, 64)       // phoff
	h = le.AppendUint64(h, shoff)
	h = le.AppendUint32(h, 0) // flags
	h = le.AppendUint16(h, 64)
	h = le.AppendUint16(h, 56)
	h = le.AppendUint16(h, uint16(len(progs)))
	h = le.AppendUint16(h, 64)
	h = le.AppendUint16(h, uint16(len(sects)))
	h = le.AppendUint16(h, uint16(len(sects)-1))
	for _, p := range progs {
		h = le.AppendUint32(h, uint32(p.typ))
		h = le.AppendUint32(h, uint32(elf.PF_R))
		h = le.AppendUint64(h, p.off)
		h = le.AppendUint64(h, 0x400000+p.off) // vaddr
		h = le.AppendUint64(h, 0x400000+p.off) // paddr
		h = le.AppendUint64(h, p.size)
		h = le.AppendUint64(h, p.size)
		h = le.AppendUint64(h, 0x1000)
	}
	copy(data, h)
	return data
}

// The release step accepts only a static x86-64 binary of the release
// controller: the image base has no C library.
func TestStaticBinary(t *testing.T) {
	if err := staticBinary(tinyELF(elf.EM_X86_64, "")); err != nil {
		t.Fatalf("static: %v", err)
	}
	for _, c := range []struct {
		name string
		bin  []byte
		want string
	}{
		{"interpreter", tinyELF(elf.EM_X86_64, "/lib64/ld-linux-x86-64.so.2"), "it has a program interpreter (PT_INTERP): it is dynamically linked"},
		{"needed", tinyELF(elf.EM_X86_64, "", "libc.so.6", "libgcc_s.so.1"), "it needs the shared libraries libc.so.6, libgcc_s.so.1 (DT_NEEDED)"},
		{"arm64", tinyELF(elf.EM_AARCH64, ""), "an ELF file for ELFCLASS64 EM_AARCH64, not for x86-64"},
		{"not ELF", []byte("#!/bin/sh\nexit 0\n"), "not an ELF file"},
	} {
		if err := staticBinary(c.bin); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	// Real binaries of the host tools: a Go program with no cgo is static,
	// and a C program of the C compiler is dynamic.
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module tiny\n\ngo 1.21\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644)
	gobuild := exec.Command("go", "build", "-buildvcs=false", "-o", "static", ".")
	gobuild.Dir = dir
	gobuild.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	if b, err := gobuild.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "static")); staticBinary(b) != nil {
		t.Fatalf("a Go binary: %v", staticBinary(b))
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		return
	}
	if _, err := exec.LookPath("cc"); err != nil {
		t.Log("no C compiler: no test of a real dynamic binary")
		return
	}
	os.WriteFile(filepath.Join(dir, "main.c"), []byte("#include <stdio.h>\nint main(void) { puts(\"x\"); return 0; }\n"), 0o644)
	if b, err := exec.Command("cc", "-o", filepath.Join(dir, "dynamic"), filepath.Join(dir, "main.c")).CombinedOutput(); err != nil {
		t.Fatalf("cc: %v\n%s", err, b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "dynamic")); staticBinary(b) == nil || !strings.Contains(staticBinary(b).Error(), "PT_INTERP") {
		t.Fatalf("a C binary: %v", staticBinary(b))
	}
}

// fakeRepo writes a release controller and an egress proxy that build with
// no dependencies. The egress proxy has a library and a plugin crate, as
// the real one: the build makes only the binary magi-egress.
func fakeRepo(t *testing.T) string {
	repo := t.TempDir()
	for _, n := range []string{"release", "egress"} {
		d := filepath.Join(repo, "primitives", n)
		os.MkdirAll(filepath.Join(d, "src"), 0o755)
		os.WriteFile(filepath.Join(d, "Cargo.toml"), []byte("[package]\nname = \"magi-"+n+"\"\nversion = \"0.1.0\"\nedition = \"2021\"\n"), 0o644)
		os.WriteFile(filepath.Join(d, "Cargo.lock"), []byte("version = 3\n\n[[package]]\nname = \"magi-"+n+"\"\nversion = \"0.1.0\"\n"), 0o644)
		os.WriteFile(filepath.Join(d, "src", "main.rs"), []byte("fn main() {}\n"), 0o644)
	}
	os.WriteFile(filepath.Join(repo, "primitives", "egress", "src", "lib.rs"), []byte("pub fn proxy() {}\n"), 0o644)
	os.MkdirAll(filepath.Join(repo, "primitives", "egress", "plugins"), 0o755)
	os.WriteFile(filepath.Join(repo, "primitives", "egress", "plugins", "Cargo.toml"), []byte("this is not built\n"), 0o644)
	return repo
}

// runBuild runs ServiceBuildScript for names in repo with the PATH, and
// gives its output and error.
func runBuild(t *testing.T, repo, out, path string, names ...string) (string, error) {
	c := exec.Command("sh", "-c", ServiceBuildScript(out, names))
	c.Dir = repo
	c.Env = append(os.Environ(), "PATH="+path, "CARGO_TARGET_DIR="+filepath.Join(t.TempDir(), "target"), "CARGO_NET_OFFLINE=true")
	b, err := c.CombinedOutput()
	return strings.TrimSpace(string(b)), err
}

// fakeRustc writes a rustc into dir that prints libdir for
// --print target-libdir and a version for --version.
func fakeRustc(t *testing.T, dir, libdir string) {
	t.Helper()
	script := "#!/bin/sh\ncase \"$1\" in --version) echo 'rustc 1.99.0 (fake)' ;; *) echo " + libdir + " ;; esac\n"
	if err := os.WriteFile(filepath.Join(dir, "rustc"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// With a rustc that is not the one of rustup (the rustc of the host, which
// has no standard library for musl), the build of the controller fails.
// Its message names that rustc and the fix in the runner configuration.
// It builds nothing.
func TestServiceBuildScriptNeedsTheMuslTarget(t *testing.T) {
	bin := t.TempDir()
	cargo := filepath.Join(t.TempDir(), "cargo-ran")
	fakeRustc(t, bin, filepath.Join(bin, "no-such-dir"))
	os.WriteFile(filepath.Join(bin, "cargo"), []byte("#!/bin/sh\ntouch "+cargo+"\n"), 0o755)
	for _, n := range []string{"release", "egress"} {
		repo, out := fakeRepo(t), t.TempDir()
		got, err := runBuild(t, repo, out, bin+":"+os.Getenv("PATH"), n)
		want := "rustc is " + filepath.Join(bin, "rustc") + ", which has no x86_64-unknown-linux-musl; put TOOLS/cargo/bin first on sandbox.env.PATH and set RUSTUP_HOME"
		if err == nil || !strings.Contains(got, want) || !strings.Contains(got, "the release controller (primitives/release) and the egress proxy (primitives/egress)") || strings.Contains(got, "BUILT") {
			t.Fatalf("build of %s: %v\n%s", n, err, got)
		}
		if _, err := os.Stat(cargo); err == nil {
			t.Fatalf("cargo ran for %s", n)
		}
		if _, err := os.Stat(filepath.Join(out, "out", "svc-"+n)); err == nil {
			t.Fatalf("a binary of %s", n)
		}
	}
}

// RustTargetCheck tells the cause of each missing target: a rustc that is
// not the one of rustup, or a toolchain of rustup without the target. A
// target with a standard library passes.
func TestRustTargetCheck(t *testing.T) {
	run := func(path string, targets ...RustTarget) (string, error) {
		c := exec.Command("sh", "-c", RustTargetCheck(targets...)+"echo CHECKED")
		c.Env = append(os.Environ(), "PATH="+path)
		b, err := c.CombinedOutput()
		return string(b), err
	}
	musl, wasm := rustTarget("x86_64-unknown-linux-musl"), rustTarget("wasm32-wasip2")

	// The toolchain of rustup: rustup is next to rustc.
	tools := t.TempDir()
	lib := filepath.Join(t.TempDir(), "lib")
	fakeRustc(t, tools, lib)
	os.WriteFile(filepath.Join(tools, "rustup"), []byte("#!/bin/sh\n"), 0o755)
	path := tools + ":/usr/bin:/bin"
	got, err := run(path, musl, wasm)
	for _, target := range []string{musl.Name, wasm.Name} {
		want := "The Rust toolchain of rustup (" + filepath.Join(tools, "rustc") + ") has no target " + target + ". Run tools/install-runner.sh again"
		if err == nil || !strings.Contains(got, want) || strings.Contains(got, "CHECKED") {
			t.Fatalf("no target %s: %v\n%s", target, err, got)
		}
	}
	if !strings.Contains(got, "because the check (tools/check.sh) builds the egress plugins") {
		t.Fatalf("the reason of %s: %s", wasm.Name, got)
	}

	// With a standard library for the target, the check passes.
	os.MkdirAll(lib, 0o755)
	os.WriteFile(filepath.Join(lib, "libstd-0123.rlib"), nil, 0o644)
	if got, err := run(path, musl, wasm); err != nil || strings.TrimSpace(got) != "CHECKED" {
		t.Fatalf("a target with its standard library: %v\n%s", err, got)
	}

	// The same rustc with no rustup next to it is not the one of rustup.
	os.Remove(filepath.Join(tools, "rustup"))
	os.Remove(filepath.Join(lib, "libstd-0123.rlib"))
	got, err = run(path, wasm)
	if want := "rustc is " + filepath.Join(tools, "rustc") + ", which has no wasm32-wasip2; put TOOLS/cargo/bin first on sandbox.env.PATH and set RUSTUP_HOME"; err == nil || !strings.Contains(got, want) {
		t.Fatalf("not the rustc of rustup: %v\n%s", err, got)
	}

	// Each target of the list has a reason.
	for _, rt := range RustTargets {
		if rt.Name == "" || rt.Why == "" {
			t.Fatalf("target %+v", rt)
		}
	}
}

// The build script builds the release controller and the egress proxy
// with cargo only when the change names them: "all services" (a change of
// lib/) does not. Each binary is static.
func TestServiceBuildScriptBuildsTheReleaseController(t *testing.T) {
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("no cargo")
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("the build of the controller is for linux/amd64")
	}
	if lib, err := exec.Command("rustc", "--print", "target-libdir", "--target", "x86_64-unknown-linux-musl").Output(); err != nil {
		t.Skip("no rustc")
	} else if m, _ := filepath.Glob(filepath.Join(strings.TrimSpace(string(lib)), "libstd-*.rlib")); len(m) == 0 {
		t.Skip("no Rust target x86_64-unknown-linux-musl (TestServiceBuildScriptNeedsTheMuslTarget tests that case)")
	}
	repo, out := fakeRepo(t), filepath.Join(t.TempDir(), "a work dir")
	run := func(names ...string) string {
		got, err := runBuild(t, repo, out, os.Getenv("PATH"), names...)
		if err != nil {
			t.Fatalf("script: %v\n%s", err, got)
		}
		return got
	}
	if got := run("all services"); got != "" {
		t.Fatalf("all services: %q", got)
	}
	if got := run("release"); got != "BUILT release" {
		t.Fatalf("release: %q", got)
	}
	if _, err := os.Stat(filepath.Join(out, "out", "svc-egress")); err == nil {
		t.Fatal("egress was built, but the change does not name it")
	}
	if got := run("egress", "release"); got != "BUILT release\nBUILT egress" {
		t.Fatalf("egress and release: %q", got)
	}
	for _, n := range []string{"release", "egress"} {
		b, err := os.ReadFile(filepath.Join(out, "out", "svc-"+n))
		if err != nil {
			t.Fatal(err)
		}
		if err := staticBinary(b); err != nil {
			t.Fatalf("the binary of %s: %v", n, err)
		}
	}
}
