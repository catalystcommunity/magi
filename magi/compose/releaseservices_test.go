package compose

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"debug/elf"
	"encoding/json"
	"io"
	"log"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/authntest"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	releaseapi "github.com/catalystcommunity/magi/primitives/release/goapi"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// servicesRelease is a release controller with targets that records the
// release that the step creates and gives it as succeeded.
type servicesRelease struct {
	stepRelease
	mu      sync.Mutex
	targets []string
	created *releaseapi.CreateReleaseRequest
	// running are the images that the targets have now. As the real
	// controller, list-targets gives one only for a request with a name.
	running map[string]string
	// applied and notRendered go into each release that Create makes, as
	// the controller records them for a release with a render.
	applied, notRendered []string
}

func (f *servicesRelease) ListTargets(_ context.Context, r releaseapi.ListTargetsRequest) (releaseapi.ListTargetsResponse, error) {
	out := releaseapi.ListTargetsResponse{Targets: []releaseapi.Target{}}
	for _, t := range f.targets {
		if r.Name != nil && *r.Name != t {
			continue
		}
		tg := releaseapi.Target{Name: t, Namespace: "magi", Deployment: t, Container: t}
		if img := f.running[t]; r.Name != nil && img != "" {
			tg.Image = ptr(img)
		}
		out.Targets = append(out.Targets, tg)
	}
	return out, nil
}

func (f *servicesRelease) Create(_ context.Context, r releaseapi.CreateReleaseRequest) (releaseapi.Release, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = &r
	rel := releaseapi.Release{Id: "rel_new", Status: "succeeded", Reason: r.Reason, Items: []releaseapi.ReleaseItem{},
		Applied: f.applied, NotRendered: f.notRendered}
	for _, im := range r.Images {
		rel.Items = append(rel.Items, releaseapi.ReleaseItem{Target: im.Target, Image: im.Image, Status: "succeeded"})
	}
	f.releases = append(f.releases, rel)
	return rel, nil
}

func (f *servicesRelease) List(context.Context, releaseapi.ListReleasesRequest) (releaseapi.ListReleasesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return releaseapi.ListReleasesResponse{Releases: append([]releaseapi.Release{}, f.releases...)}, nil
}

func (f *servicesRelease) Get(_ context.Context, r releaseapi.GetReleaseRequest) (releaseapi.Release, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, rel := range f.releases {
		if rel.Id == r.Id {
			return rel, nil
		}
	}
	return releaseapi.Release{}, rpc.NotFound("no release %s", r.Id)
}

// The release of a change that touched services releases the services
// that the runner built and that have a release target, before Magi, in
// one release. A touched service with no target is named in the notice.
func TestReleaseRollsOutTheServicesOfTheChange(t *testing.T) {
	reg := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer reg.Close()
	host := strings.TrimPrefix(reg.URL, "http://")
	base, _ := random.Image(64, 1)
	baseRef, _ := name.NewTag(host+"/base:1", name.Insecure)
	if err := remote.Write(baseRef, base); err != nil {
		t.Fatal(err)
	}

	iss := authntest.New(t)
	srv := &rpc.Server{Verifier: iss.Verifier(t)}
	fa := &fakeArtifacts{body: map[string][]byte{}}
	rel := &servicesRelease{targets: []string{"magi", "conversation", "workflow"}}
	srv.Register("ArtifactService", artifactsapi.ArtifactServiceOps(fa))
	srv.Register("ReleaseService", releaseapi.ReleaseServiceOps(rel))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	defer h.Close()
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"artifacts:act-as"}}, time.Hour)
	sys := New(Config{Artifacts: h.URL, Release: h.URL, ServiceToken: tokens.Static(tok)}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sys.ReleaseCfg = ReleaseConfig{Registry: host, PullRegistry: "pull.example.local", BaseImage: baseRef.String(), Target: "magi"}
	ctx := sys.AsService(context.Background())
	put := func(body string) string {
		a, err := sys.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "application/octet-stream", Body: []byte(body), Labels: approvedBuild("r")})
		if err != nil {
			t.Fatal(err)
		}
		return a.Digest
	}
	a := workflowapi.Assignment{Run: "run_svc", Step: "release", Vars: map[string]string{
		"runner": "r", "gate": "task", "build.binary": put("magi-server"),
		"patch.files":    `[{"path":"contracts/conversation.csil"},{"path":"primitives/speech/server/x.go"},{"path":"magi/compose/x.go"}]`,
		"build.services": "speech,conversation", "build.service.conversation": put("conversation"), "build.service.speech": put("speech"),
	}}
	// speech has no release target: Magi with the new conversation alone
	// would be a new client of an old speech service. Nothing is released.
	res, err := sys.release(ctx, a, func(string) {})
	if err != nil || res.Outcome != "build-failed" || !strings.Contains(res.Outputs["release.output"], "speech (no release target)") || rel.created != nil {
		t.Fatalf("a release with a service that has no target: %+v, %v, %+v", res, err, rel.created)
	}
	// A service that the change touches with no build (an older runner) is
	// the same.
	rel.targets = append(rel.targets, "speech")
	delete(a.Vars, "build.service.speech")
	res, err = sys.release(ctx, a, func(string) {})
	if err != nil || res.Outcome != "build-failed" || !strings.Contains(res.Outputs["release.output"], "speech (no build)") || rel.created != nil {
		t.Fatalf("a release with a service that has no build: %+v, %v", res, err)
	}
	// Only conversation is touched and built: it goes before Magi.
	a.Vars["patch.files"] = `[{"path":"contracts/conversation.csil"},{"path":"primitives/notary/server/x.go"},{"path":"magi/compose/x.go"}]`
	res, err = sys.release(ctx, a, func(string) {})
	if err != nil || res.Outcome != "done" {
		t.Fatalf("release: %+v, %v", res, err)
	}
	if rel.created == nil || len(rel.created.Images) != 2 || rel.created.Images[0].Target != "conversation" || rel.created.Images[1].Target != "magi" {
		t.Fatalf("the release: %+v", rel.created)
	}
	img := rel.created.Images[0].Image
	if !strings.HasPrefix(img, "pull.example.local/magi/conversation:run-svc-") || !strings.Contains(img, "@sha256:") {
		t.Fatalf("the image of the service: %s", img)
	}
	// The image is in the registry, with the binary of the service.
	tag, _ := name.NewTag(host+"/magi/conversation:"+strings.SplitN(strings.SplitN(img, ":", 2)[1], "@", 2)[0], name.Insecure)
	if _, err := remote.Head(tag); err != nil {
		t.Fatalf("the image is not in the registry: %v", err)
	}
	// notary is not a service that the release knows: the person learns
	// that it is not deployed.
	if got := res.Outputs["release.undeployed"]; got != "notary" {
		t.Fatalf("release.undeployed = %q", got)
	}
}

// orderArtifacts records the reads of the builds and the image pushes of
// the release step in one log, in order: "stat <service>", "get
// <service>", and "push <repository>".
type orderArtifacts struct {
	*fakeArtifacts
	lmu     sync.Mutex
	service map[string]string // digest -> service
	log     []string
}

func (f *orderArtifacts) record(e string) {
	f.lmu.Lock()
	defer f.lmu.Unlock()
	f.log = append(f.log, e)
}

func (f *orderArtifacts) Stat(ctx context.Context, r artifactsapi.StatRequest) (artifactsapi.Artifact, error) {
	f.record("stat " + f.service[r.Digest])
	return f.fakeArtifacts.Stat(ctx, r)
}

func (f *orderArtifacts) Get(ctx context.Context, r artifactsapi.GetRequest) (artifactsapi.GetResponse, error) {
	f.record("get " + f.service[r.Digest])
	return f.fakeArtifacts.Get(ctx, r)
}

// The release of a change of lib/ (run_tr3Y) rolls out each Go service.
// The step checks each build first and reads no body then: execution, the
// only build with a check of its bytes, is pushed first and checked before
// that push. Then it reads one build at a time and pushes its image before
// it reads the next build, and it reads magi-server last. Each build is
// read once. A change that also has a build of the release controller
// against the C library of the host stops in the first pass: the step read
// only that build, and it pushed nothing.
func TestReleaseOfALibChangeReadsOneBuildAtATime(t *testing.T) {
	fa := &orderArtifacts{fakeArtifacts: &fakeArtifacts{body: map[string][]byte{}}, service: map[string]string{}}
	regH := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	reg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The record goes before the answer: the step reads the next build
		// only after the answer.
		if repo, _, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v2/"), "/manifests/"); ok && r.Method == http.MethodPut {
			fa.record("push " + repo)
		}
		regH.ServeHTTP(w, r)
	}))
	defer reg.Close()
	host := strings.TrimPrefix(reg.URL, "http://")
	base, _ := random.Image(64, 1)
	baseRef, _ := name.NewTag(host+"/base:1", name.Insecure)
	if err := remote.Write(baseRef, base); err != nil {
		t.Fatal(err)
	}
	pushTree(t, host+"/magi/source:1", map[string]string{sourceBinary: "old source"})

	iss := authntest.New(t)
	srv := &rpc.Server{Verifier: iss.Verifier(t)}
	rel := &servicesRelease{targets: append([]string{"magi", controllerService}, autoServices...),
		running: map[string]string{sourceService: "pull.example.local/magi/source:1"}}
	srv.Register("ArtifactService", artifactsapi.ArtifactServiceOps(fa))
	srv.Register("ReleaseService", releaseapi.ReleaseServiceOps(rel))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	defer h.Close()
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"artifacts:act-as"}}, time.Hour)
	sys := New(Config{Artifacts: h.URL, Release: h.URL, ServiceToken: tokens.Static(tok)}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sys.ReleaseCfg = ReleaseConfig{Registry: host, PullRegistry: "pull.example.local", BaseImage: baseRef.String(), Target: "magi"}
	ctx := sys.AsService(context.Background())
	put := func(n string, body []byte) string {
		a, err := sys.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "application/octet-stream", Body: body, Labels: approvedBuild("r")})
		if err != nil {
			t.Fatal(err)
		}
		fa.service[a.Digest] = n
		return a.Digest
	}
	vars := map[string]string{"runner": "r", "gate": "task", "build.binary": put("magi", []byte("magi-server")),
		"build.services": "all services,release"}
	for _, n := range autoServices {
		body := []byte("build of " + n)
		if n == executionService {
			body = executionArchive(t, map[string]string{executionBinary: "new execution",
				executionEnvd + "envd-linux-amd64": "envd for amd64", executionEnvd + "envd-linux-arm64": "envd for arm64"})
		}
		vars["build.service."+n] = put(n, body)
	}

	bad := maps.Clone(vars)
	bad["patch.files"] = `[{"path":"lib/authn/verify.go"},{"path":"primitives/release/src/controller.rs"}]`
	bad["build.service."+controllerService] = put(controllerService, tinyELF(elf.EM_X86_64, "/lib64/ld-linux-x86-64.so.2", "libc.so.6"))
	fa.log = nil
	res, err := sys.release(ctx, workflowapi.Assignment{Run: "run_tr3Y", Step: "release", Vars: bad}, func(string) {})
	if err != nil || res.Outcome != "build-failed" || rel.created != nil ||
		!strings.Contains(res.Outputs["release.output"], "the build of the release controller is not a static linux/amd64 binary") {
		t.Fatalf("a dynamic build of the release controller: %+v, %v, %+v", res, err, rel.created)
	}
	want := []string{"stat magi"}
	for _, n := range []string{"artifacts", "conversation", "credentials", "execution", "identity", "knowledge", "models", controllerService} {
		want = append(want, "stat "+n)
	}
	want = append(want, "get "+controllerService)
	if !slices.Equal(fa.log, want) {
		t.Fatalf("a refused release:\n got %q\nwant %q", fa.log, want)
	}

	vars["patch.files"] = `[{"path":"lib/authn/verify.go"}]`
	fa.log = nil
	res, err = sys.release(ctx, workflowapi.Assignment{Run: "run_tr3Y", Step: "release", Vars: vars}, func(string) {})
	if err != nil || res.Outcome != "done" || res.Outputs["release.undeployed"] != "" {
		t.Fatalf("release: %+v, %v", res, err)
	}
	want = []string{"stat magi"}
	for _, n := range autoServices {
		want = append(want, "stat "+n)
	}
	for _, n := range append([]string{executionService}, slices.DeleteFunc(slices.Clone(autoServices), func(n string) bool { return n == executionService })...) {
		want = append(want, "get "+n, "push magi/"+n)
	}
	want = append(want, "get magi", "push magi/magi")
	if !slices.Equal(fa.log, want) {
		t.Fatalf("the reads and pushes:\n got %q\nwant %q", fa.log, want)
	}
	// The release lists the images in the order of the services, Magi last.
	var targets []string
	for _, im := range rel.created.Images {
		targets = append(targets, im.Target)
	}
	if !slices.Equal(targets, append(slices.Clone(autoServices), "magi")) {
		t.Fatalf("the targets of the release: %v", targets)
	}
}

// A change of lib/ needs each Go service in the release, execution and
// source too. After a release with all of them, nothing is left for the
// person. The egress proxy does not use lib/: a change of lib/ does not
// name it. A change of lib/authn-rs names no Go service.
func TestUndeployedAfterALibChange(t *testing.T) {
	vars := map[string]string{"patch.files": `[{"path":"lib/rpc/rpc.go"}]`}
	got := requiredServices(vars)
	if !slices.Equal(got, autoServices) || slices.Contains(got, egressService) || !slices.Contains(got, "execution") || !slices.Contains(got, "source") {
		t.Fatalf("required = %v", got)
	}
	var items []releaseapi.ReleaseItem
	for _, n := range append([]string{"magi"}, autoServices...) {
		items = append(items, releaseapi.ReleaseItem{Target: n})
	}
	if got := undeployedNames(vars, items); got != "" {
		t.Fatalf("undeployed = %q", got)
	}
	// A release of Magi alone leaves each of them to the person.
	if got := undeployedList(vars, items[:1]); !slices.Equal(got, autoServices) {
		t.Fatalf("undeployed after a release of Magi alone = %v", got)
	}
	for _, p := range []string{"primitives/execution/backend/k8s.go", "primitives/source/server/repo.go", "contracts/execution.csil", "contracts/source.csil"} {
		v := map[string]string{"patch.files": `[{"path":"` + p + `"}]`}
		if got := requiredServices(v); len(got) != 1 || !strings.Contains(p, got[0]) {
			t.Errorf("required for %s = %v", p, got)
		}
	}
	got = requiredServices(map[string]string{"patch.files": `[{"path":"lib/authn-rs/src/lib.rs"}]`})
	if len(got) == 0 {
		t.Fatal("required for lib/authn-rs is empty")
	}
	for _, n := range got {
		if slices.Contains(autoServices, n) {
			t.Fatalf("required for lib/authn-rs = %v, has the Go service %s", got, n)
		}
	}
}

// A change of lib/authn-rs, the token verifier of the Rust services, needs
// the release controller and the egress proxy in the release, and no Go
// service.
func TestAuthnRsChangeNeedsTheRustServices(t *testing.T) {
	vars := map[string]string{"patch.files": `[{"path":"lib/authn-rs/src/linkchain.rs"}]`}
	if got := requiredServices(vars); !slices.Equal(got, []string{egressService, controllerService}) {
		t.Fatalf("required = %v", got)
	}
	items := []releaseapi.ReleaseItem{{Target: "magi"}, {Target: egressService}}
	if got := undeployedNames(vars, items); got != controllerService {
		t.Fatalf("undeployed = %q", got)
	}
}

// A release that is kept because a newer one runs names the services of
// the change: the next release of Magi does not build them.
func TestKeptReleaseNamesTheServices(t *testing.T) {
	iss := authntest.New(t)
	srv := &rpc.Server{Verifier: iss.Verifier(t)}
	fa := &fakeArtifacts{body: map[string][]byte{}}
	rel := &servicesRelease{targets: []string{"magi", "conversation"}}
	srv.Register("ArtifactService", artifactsapi.ArtifactServiceOps(fa))
	srv.Register("ReleaseService", releaseapi.ReleaseServiceOps(rel))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	defer h.Close()
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"artifacts:act-as"}}, time.Hour)
	sys := New(Config{Artifacts: h.URL, Release: h.URL, ServiceToken: tokens.Static(tok)}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sys.ReleaseCfg = ReleaseConfig{Registry: "registry.example.local", PullRegistry: "registry.example.local", Target: "magi"}
	ctx := sys.AsService(context.Background())
	bin, _ := sys.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "application/octet-stream", Body: []byte("magi-server"), Labels: approvedBuild("r")})
	rel.releases = []releaseapi.Release{{Id: "rel_newer", Status: "succeeded", CreatedMs: bin.CreatedMs + 60_000}}
	a := workflowapi.Assignment{Run: "run_k", Step: "pr-release", Vars: map[string]string{"runner": "r", "gate": "review", "build.binary": bin.Digest,
		"patch.files": `[{"path":"contracts/conversation.csil"}]`}}
	res, err := sys.release(ctx, a, func(string) {})
	if err != nil || res.Outcome != "skipped" || res.Outputs["release.undeployed"] != "conversation" {
		t.Fatalf("kept release: %+v, %v", res, err)
	}
}

// The build script builds each Go service that is named, and each Go
// primitive for "all services", but not apprentice, inference, or a
// primitive with no command. A Dockerfile does not stop the build. The
// build of execution is an archive that the release step reads
// (executionFiles): the service for linux/amd64 and envd for linux/amd64
// and linux/arm64.
func TestServiceBuildScript(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go")
	}
	repo, out := t.TempDir(), filepath.Join(t.TempDir(), "a work dir")
	service := func(n string, cmds ...string) {
		d := filepath.Join(repo, "primitives", n)
		os.MkdirAll(d, 0o755)
		os.WriteFile(filepath.Join(d, "go.mod"), []byte("module example.local/"+n+"\n\ngo 1.22\n"), 0o644)
		for _, c := range cmds {
			os.MkdirAll(filepath.Join(d, "cmd", c), 0o755)
			os.WriteFile(filepath.Join(d, "cmd", c, "main.go"), []byte("package main\n\nfunc main() { println(\"main of cmd/"+c+"\") }\n"), 0o644)
		}
	}
	service("conversation", "conversation")
	service("workflow", "workflow")
	service("inference", "inference")
	service("nocmd")
	service("source", "source")
	service("execution", "execution", "envd")
	for _, n := range []string{"source", "execution"} {
		os.WriteFile(filepath.Join(repo, "primitives", n, "Dockerfile"), []byte("FROM scratch\n"), 0o644)
	}
	for _, f := range []string{"primitives/apprentice/magi_apprentice/__main__.py", "primitives/apprentice/magi_apprentice/sub/loop.py",
		"primitives/apprentice/magi_apprentice/__pycache__/loop.cpython-313.pyc", "primitives/apprentice/tests/test_loop.py",
		"clients/python/magi_workflow/__init__.py", "clients/python/magi_execution/__init__.py", "clients/python/magi_artifacts/__init__.py",
		"clients/python/magi_linkchain/__init__.py", "clients/python/magi_rpc.py", "clients/python/magi_conversation/__init__.py"} {
		os.MkdirAll(filepath.Join(repo, filepath.Dir(f)), 0o755)
		os.WriteFile(filepath.Join(repo, f), []byte("# "+f+"\n"), 0o644)
	}
	run := func(names ...string) string {
		c := exec.Command("sh", "-c", ServiceBuildScript(out, names))
		c.Dir = repo
		b, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("script: %v\n%s", err, b)
		}
		return strings.TrimSpace(string(b))
	}
	if got := run("conversation", "nocmd", "inference", "source", "execution", "bad name; rm -rf /"); got != "BUILT conversation\nBUILT source\nBUILT execution" {
		t.Fatalf("named: %q", got)
	}
	for _, n := range []string{"conversation", "source"} {
		b, err := os.ReadFile(filepath.Join(out, "out", "svc-"+n))
		if err != nil {
			t.Fatal(err)
		}
		if err := staticBinary(b); err != nil {
			t.Fatalf("the build of %s: %v", n, err)
		}
	}
	archive, err := os.ReadFile(filepath.Join(out, "out", "svc-execution"))
	if err != nil {
		t.Fatal(err)
	}
	var files []layerFile
	err = executionFiles(archive, func(p string, mode, size int64, body io.Reader) error {
		b, err := io.ReadAll(body)
		if err == nil && int64(len(b)) != size {
			t.Errorf("%s: size %d, %d bytes", p, size, len(b))
		}
		files = append(files, layerFile{path: p, mode: mode, body: b})
		return err
	})
	if err != nil {
		t.Fatalf("the build of execution %v", err)
	}
	machines := map[string]elf.Machine{executionBinary: elf.EM_X86_64,
		executionEnvd + "envd-linux-amd64": elf.EM_X86_64, executionEnvd + "envd-linux-arm64": elf.EM_AARCH64}
	if len(files) != len(machines) {
		t.Fatalf("the files of execution: %d", len(files))
	}
	for _, f := range files {
		ef, err := elf.NewFile(bytes.NewReader(f.body))
		if err != nil || ef.Machine != machines[f.path] || f.mode != 0o755 {
			t.Fatalf("%s: %v, %v, mode %o", f.path, err, ef, f.mode)
		}
		// The service and envd are two commands.
		want := "main of cmd/envd"
		if f.path == executionBinary {
			want = "main of cmd/execution"
		}
		if !bytes.Contains(f.body, []byte(want)) {
			t.Fatalf("%s is not the build of cmd/%s", f.path, want)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "out", "img-execution")); !os.IsNotExist(err) {
		t.Fatalf("the files of the archive stay: %v", err)
	}
	// "all services" (a change of lib/) does not name the apprentice: it
	// uses nothing of lib/.
	os.Remove(filepath.Join(out, "out", "svc-apprentice"))
	if got := run("all services"); got != "BUILT conversation\nBUILT execution\nBUILT source\nBUILT workflow" {
		t.Fatalf("all services: %q", got)
	}
	if _, err := os.Stat(filepath.Join(out, "out", "svc-apprentice")); !os.IsNotExist(err) {
		t.Fatalf("all services built the apprentice: %v", err)
	}

	// The build of the apprentice has its Python files at their paths in
	// the image, with no __pycache__, no tests, and no other client.
	if got := run("apprentice", "conversation"); got != "BUILT apprentice\nBUILT conversation" {
		t.Fatalf("the apprentice: %q", got)
	}
	archive, err = os.ReadFile(filepath.Join(out, "out", "svc-apprentice"))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	if err := apprenticeFiles(archive, func(p string, mode, size int64, body io.Reader) error {
		b, err := io.ReadAll(body)
		got[p] = string(b)
		return err
	}); err != nil {
		t.Fatalf("the build of the apprentice: %v", err)
	}
	want := map[string]string{
		apprenticeMain:                            "# primitives/apprentice/magi_apprentice/__main__.py\n",
		"/app/magi_apprentice/sub/loop.py":        "# primitives/apprentice/magi_apprentice/sub/loop.py\n",
		"/app/clients/magi_workflow/__init__.py":  "# clients/python/magi_workflow/__init__.py\n",
		"/app/clients/magi_execution/__init__.py": "# clients/python/magi_execution/__init__.py\n",
		"/app/clients/magi_artifacts/__init__.py": "# clients/python/magi_artifacts/__init__.py\n",
		"/app/clients/magi_linkchain/__init__.py": "# clients/python/magi_linkchain/__init__.py\n",
		"/app/clients/magi_rpc.py":                "# clients/python/magi_rpc.py\n",
	}
	if !maps.Equal(got, want) {
		t.Fatalf("the files of the apprentice: %v", slices.Sorted(maps.Keys(got)))
	}
	if _, err := os.Stat(filepath.Join(out, "out", "img-apprentice")); !os.IsNotExist(err) {
		t.Fatalf("the files of the archive stay: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "primitives/apprentice/magi_apprentice/__pycache__")); err != nil {
		t.Fatalf("the build changed the tree: %v", err)
	}
}

// apprenticeArchive is a build of the apprentice (svc-apprentice of
// ServiceBuildScript, tar -C DIR -czf ARCHIVE app) with the files of tree.
func apprenticeArchive(t *testing.T, tree map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "app/", Mode: 0o755})
	for _, p := range slices.Sorted(maps.Keys(tree)) {
		tw.WriteHeader(&tar.Header{Name: strings.TrimPrefix(p, "/"), Mode: 0o644, Size: int64(len(tree[p]))})
		tw.Write([]byte(tree[p]))
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	zw.Close()
	return buf.Bytes()
}

// releaseWorld is a registry with a static base image, and a release
// controller, an artifact service, and a conversation service behind the
// real transport, for the release step.
type releaseWorld struct {
	sys  *System
	host string // the registry, also the push address of Magi
	base name.Tag
	rel  *servicesRelease
	conv *noticeConv
	put  func([]byte) string
}

const releaseAdmin = "user:admin@example.local"

// releaseConv has no personas: the persona of a task that a notice wakes
// is not there.
type releaseConv struct{ *noticeConv }

func (releaseConv) GetPersona(context.Context, conversationapi.GetPersonaRequest) (conversationapi.Persona, error) {
	return conversationapi.Persona{}, rpc.NotFound("no persona")
}

func newReleaseWorld(t *testing.T, rel *servicesRelease) *releaseWorld {
	t.Helper()
	reg := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(reg.Close)
	host := strings.TrimPrefix(reg.URL, "http://")
	baseImg, _ := random.Image(64, 1)
	base, _ := name.NewTag(host+"/static:1", name.Insecure)
	if err := remote.Write(base, baseImg); err != nil {
		t.Fatal(err)
	}
	iss := authntest.New(t)
	srv := &rpc.Server{Verifier: iss.Verifier(t)}
	conv := &noticeConv{}
	srv.Register("ArtifactService", artifactsapi.ArtifactServiceOps(&fakeArtifacts{body: map[string][]byte{}}))
	srv.Register("ReleaseService", releaseapi.ReleaseServiceOps(rel))
	srv.Register("ConversationService", conversationapi.ConversationServiceOps(releaseConv{conv}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"artifacts:act-as", "conversation:act-as"}}, time.Hour)
	sys := New(Config{Artifacts: h.URL, Release: h.URL, Conversation: h.URL, ServiceToken: tokens.Static(tok), Admins: []string{releaseAdmin}}, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	sys.ReleaseCfg = ReleaseConfig{Registry: host, PullRegistry: "pull.example.local", BaseImage: base.String(), Target: "magi"}
	w := &releaseWorld{sys: sys, host: host, base: base, rel: rel, conv: conv}
	w.put = func(body []byte) string {
		a, err := sys.Artifacts.Put(sys.AsService(context.Background()), artifactsapi.PutRequest{MediaType: "application/octet-stream", Body: body, Labels: approvedBuild("r")})
		if err != nil {
			t.Fatal(err)
		}
		return a.Digest
	}
	return w
}

// assignment is the release step of run, after a merge that built
// magi-server and the services of builds.
func (w *releaseWorld) assignment(run, patch string, builds map[string][]byte) workflowapi.Assignment {
	a := workflowapi.Assignment{Run: run, Step: "release", Owner: "user:kim@example.local", Vars: map[string]string{
		"runner": "r", "gate": "task", "build.binary": w.put([]byte("magi-server")), "patch.files": patch, "title": "Change the proxy"}}
	var built []string
	for n, b := range builds {
		a.Vars["build.service."+n] = w.put(b)
		built = append(built, n)
	}
	a.Vars["build.services"] = strings.Join(built, ",")
	return a
}

// pushTree pushes an image with the files of tree (path -> content) on a
// random base to the registry at host.
func pushTree(t *testing.T, ref string, tree map[string]string) {
	t.Helper()
	base, _ := random.Image(64, 1)
	img, err := mutate.AppendLayers(base, tarLayer(t, tree))
	if err != nil {
		t.Fatal(err)
	}
	tag, _ := name.NewTag(ref, name.Insecure)
	if err := remote.Write(tag, img); err != nil {
		t.Fatal(err)
	}
}

// tarLayer is an image layer with the files of tree (path -> content) and
// their parent directories, as a COPY of docker writes them.
func tarLayer(t *testing.T, tree map[string]string) v1.Layer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dirs := map[string]bool{}
	for _, p := range slices.Sorted(maps.Keys(tree)) {
		rel := strings.TrimPrefix(p, "/")
		for i := range rel {
			if d := rel[:i+1]; rel[i] == '/' && !dirs[d] {
				dirs[d] = true
				tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d, Mode: 0o755})
			}
		}
		tw.WriteHeader(&tar.Header{Name: rel, Mode: 0o644, Size: int64(len(tree[p]))})
		tw.Write([]byte(tree[p]))
	}
	tw.Close()
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(buf.Bytes())), nil })
	if err != nil {
		t.Fatal(err)
	}
	return layer
}

// executionArchive is a build of execution (svc-execution of
// ServiceBuildScript, tar -C DIR -czf ARCHIVE .) with the files of tree.
func executionArchive(t *testing.T, tree map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: "./", Mode: 0o755})
	for _, p := range slices.Sorted(maps.Keys(tree)) {
		tw.WriteHeader(&tar.Header{Name: "." + p, Mode: 0o755, Size: int64(len(tree[p]))})
		tw.Write([]byte(tree[p]))
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	zw.Close()
	return buf.Bytes()
}

// treeOf gives the regular files of an image (path -> content).
func treeOf(t *testing.T, img v1.Image) map[string]string {
	t.Helper()
	rc := mutate.Extract(img)
	defer rc.Close()
	tr := tar.NewReader(rc)
	out := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			b, _ := io.ReadAll(tr)
			out["/"+strings.TrimPrefix(h.Name, "/")] = string(b)
		}
	}
}

// A change of primitives/egress gives an egress image in the release
// request, before Magi: the new static proxy binary on the static base,
// with the plugins of the image that egress runs now (the policy grants
// them by their digests), and the entrypoint, environment, and user of the
// Dockerfile. The release leaves no service out, so no health event goes.
func TestReleaseRollsOutEgress(t *testing.T) {
	rel := &servicesRelease{targets: []string{"magi", "egress"}}
	w := newReleaseWorld(t, rel)
	plugins := map[string]string{
		"/opt/magi/plugins/placeholders.wasm": "old placeholders plugin",
		"/opt/magi/plugins/magi_review.wasm":  "old review plugin",
		"/opt/magi/plugins/SHA256SUMS":        "0123  placeholders.wasm\n4567  magi_review.wasm\n",
	}
	running := map[string]string{"/usr/local/bin/magi-egress": "old proxy", "/etc/other": "not a plugin"}
	for p, c := range plugins {
		running[p] = c
	}
	pushTree(t, w.host+"/magi/egress:20261123", running)
	rel.running = map[string]string{"egress": "pull.example.local/magi/egress:20261123"}
	ctx := w.sys.AsService(context.Background())

	// A build against the C library of the host would not start on the
	// static base: nothing is released.
	patch := `[{"path":"primitives/egress/src/proxy.rs"},{"path":"magi/compose/x.go"}]`
	a := w.assignment("run_eg", patch, map[string][]byte{"egress": tinyELF(elf.EM_X86_64, "/lib64/ld-linux-x86-64.so.2", "libc.so.6")})
	res, err := w.sys.release(ctx, a, func(string) {})
	if err != nil || res.Outcome != "build-failed" || rel.created != nil ||
		!strings.Contains(res.Outputs["release.output"], "the build of the egress proxy is not a static linux/amd64 binary (it has a program interpreter (PT_INTERP)") {
		t.Fatalf("dynamic build: %+v, %v, %+v", res, err, rel.created)
	}

	proxy := tinyELF(elf.EM_X86_64, "")
	a = w.assignment("run_eg", patch, map[string][]byte{"egress": proxy})
	res, err = w.sys.release(ctx, a, func(string) {})
	if err != nil || res.Outcome != "done" {
		t.Fatalf("release: %+v, %v", res, err)
	}
	if rel.created == nil || len(rel.created.Images) != 2 || rel.created.Images[0].Target != "egress" || rel.created.Images[1].Target != "magi" {
		t.Fatalf("the release: %+v", rel.created)
	}
	img := rel.created.Images[0].Image
	if !strings.HasPrefix(img, "pull.example.local/magi/egress:run-eg-") || !strings.Contains(img, "@sha256:") {
		t.Fatalf("the image of egress: %s", img)
	}
	if got := res.Outputs["release.undeployed"]; got != "" {
		t.Fatalf("release.undeployed = %q", got)
	}
	for _, n := range w.conv.sent() {
		if n.Persona == SystemFeed {
			t.Fatalf("a health event: %+v", n)
		}
	}

	ref, _ := name.NewTag(w.host+"/magi/egress:"+strings.SplitN(strings.SplitN(img, ":", 2)[1], "@", 2)[0], name.Insecure)
	got, err := remote.Image(ref)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"/usr/local/bin/magi-egress": string(proxy)}
	for p, c := range plugins {
		want[p] = c
	}
	tree := treeOf(t, got)
	// The random base layer has its own files.
	for p := range tree {
		if !strings.HasPrefix(p, "/usr/") && !strings.HasPrefix(p, "/opt/") && !strings.HasPrefix(p, "/etc/") {
			delete(tree, p)
		}
	}
	if !maps.Equal(tree, want) {
		t.Fatalf("the files of the image: %v", slices.Sorted(maps.Keys(tree)))
	}
	baseImg, _ := remote.Image(w.base)
	gl, _ := got.Layers()
	bl, _ := baseImg.Layers()
	gd, _ := gl[0].Digest()
	bd, _ := bl[0].Digest()
	if len(gl) != 2 || gd != bd {
		t.Fatalf("layers %d, first %s, base %s", len(gl), gd, bd)
	}
	cfg, _ := got.ConfigFile()
	c := cfg.Config
	if !slices.Equal(c.Entrypoint, []string{"/usr/local/bin/magi-egress"}) || c.User != "65532:65532" ||
		!slices.Contains(c.Env, "MAGI_LISTEN=:8080") || !slices.Contains(c.Env, "MAGI_EGRESS_PROXY_LISTEN=:3128") {
		t.Fatalf("the configuration: %+v", c)
	}
	if _, ok := c.ExposedPorts["3128/tcp"]; !ok {
		t.Fatalf("the ports: %v", c.ExposedPorts)
	}
}

// A change of execution and source rolls out both before Magi, and leaves
// nothing to the person: release.undeployed is empty, and no "Deploy by
// hand" event goes. The image of execution is the static base with the
// service, envd for amd64 and arm64, and the environment and the
// entrypoint of its Dockerfile. The image of source is the image that
// source runs now (debian with git, the user 10001), with the new binary
// in place of the old one: a second release does not add a layer. A build
// of execution with no envd for arm64, and a source that runs no image
// that the release can read, stop the release before any push.
func TestReleaseRollsOutExecutionAndSource(t *testing.T) {
	rel := &servicesRelease{targets: []string{"magi", "execution", "source"}}
	w := newReleaseWorld(t, rel)
	ctx := w.sys.AsService(context.Background())

	// The image that source runs: a base, a layer with git, and a top
	// layer with only the binary, as primitives/source/Dockerfile makes it.
	debian, _ := random.Image(64, 1)
	running, err := mutate.AppendLayers(debian, tarLayer(t, map[string]string{"/usr/bin/git": "git"}),
		tarLayer(t, map[string]string{sourceBinary: "old source"}))
	if err != nil {
		t.Fatal(err)
	}
	cf, _ := running.ConfigFile()
	cf = cf.DeepCopy()
	cf.Config.User, cf.Config.Entrypoint = "10001:10001", []string{sourceBinary}
	cf.Config.Env = []string{"PATH=/usr/bin", "MAGI_SOURCE_DIR=/var/lib/magi/source", "HOME=/var/lib/magi"}
	if running, err = mutate.ConfigFile(running, cf); err != nil {
		t.Fatal(err)
	}
	runningTag, _ := name.NewTag(w.host+"/magi/source:20261123", name.Insecure)
	if err := remote.Write(runningTag, running); err != nil {
		t.Fatal(err)
	}
	runningLayers, _ := running.Layers()

	patch := `[{"path":"primitives/execution/backend/k8s.go"},{"path":"primitives/source/server/repo.go"},{"path":"magi/compose/x.go"}]`
	execTree := map[string]string{executionBinary: "new execution",
		executionEnvd + "envd-linux-amd64": "envd for amd64", executionEnvd + "envd-linux-arm64": "envd for arm64"}
	builds := func(tree map[string]string) map[string][]byte {
		return map[string][]byte{"execution": executionArchive(t, tree), "source": []byte("new source")}
	}
	// pushed tells if the release pushed an image to the repository: a
	// tag other than the tag of the running image.
	pushed := func(repo string) bool {
		r, _ := name.NewRepository(w.host+"/magi/"+repo, name.Insecure)
		tags, _ := remote.List(r)
		return slices.ContainsFunc(tags, func(tag string) bool { return tag != runningTag.TagStr() })
	}

	noArm := maps.Clone(execTree)
	delete(noArm, executionEnvd+"envd-linux-arm64")
	rel.running = map[string]string{"source": "pull.example.local/magi/source:20261123"}
	res, err := w.sys.release(ctx, w.assignment("run_xs", patch, builds(noArm)), func(string) {})
	if err != nil || res.Outcome != "build-failed" || rel.created != nil ||
		!strings.Contains(res.Outputs["release.output"], "the build of execution has no /usr/local/lib/magi/envd/envd-linux-arm64.") {
		t.Fatalf("a build of execution with no envd for arm64: %+v, %v, %+v", res, err, rel.created)
	}
	rel.running = nil
	res, err = w.sys.release(ctx, w.assignment("run_xs", patch, builds(execTree)), func(string) {})
	if err != nil || res.Outcome != "build-failed" || rel.created != nil ||
		!strings.Contains(res.Outputs["release.output"], "the image of source must have the base of the image that source runs now, but the release controller does not tell the image that source runs now.") {
		t.Fatalf("no running image of source: %+v, %v, %+v", res, err, rel.created)
	}
	if pushed("execution") || pushed("source") {
		t.Fatal("a release that did not start pushed an image")
	}

	rel.running = map[string]string{"source": "pull.example.local/magi/source:20261123"}
	res, err = w.sys.release(ctx, w.assignment("run_xs", patch, builds(execTree)), func(string) {})
	if err != nil || res.Outcome != "done" || res.Outputs["release.undeployed"] != "" {
		t.Fatalf("release: %+v, %v", res, err)
	}
	for _, n := range w.conv.sent() {
		if w.conv.fromFeed(n) {
			t.Fatalf("a health event: %+v", n)
		}
	}
	got := rel.created
	if got == nil || len(got.Images) != 3 || got.Images[0].Target != "execution" || got.Images[1].Target != "source" || got.Images[2].Target != "magi" {
		t.Fatalf("the release: %+v", got)
	}
	image := func(i int) v1.Image {
		t.Helper()
		ref, ok := strings.CutPrefix(got.Images[i].Image, "pull.example.local/")
		if !ok {
			t.Fatalf("the image of %s: %s", got.Images[i].Target, got.Images[i].Image)
		}
		r, err := name.ParseReference(w.host+"/"+ref, name.Insecure)
		if err != nil {
			t.Fatal(err)
		}
		img, err := remote.Image(r)
		if err != nil {
			t.Fatal(err)
		}
		return img
	}

	ex := image(0)
	tree := treeOf(t, ex)
	maps.DeleteFunc(tree, func(p, _ string) bool { return !strings.HasPrefix(p, "/usr/local/") })
	if !maps.Equal(tree, execTree) {
		t.Fatalf("the files of execution: %v", tree)
	}
	baseImg, _ := remote.Image(w.base)
	el, _ := ex.Layers()
	bl, _ := baseImg.Layers()
	ed, _ := el[0].Digest()
	bd, _ := bl[0].Digest()
	if len(el) != 2 || ed != bd {
		t.Fatalf("execution: layers %d, first %s, base %s", len(el), ed, bd)
	}
	ec, _ := ex.ConfigFile()
	if !slices.Equal(ec.Config.Entrypoint, []string{executionBinary}) || !slices.Contains(ec.Config.Env, executionEnv) {
		t.Fatalf("the configuration of execution: %+v", ec.Config)
	}

	// checkSource checks the image of source with the binary body: the
	// layers of the running image below its top layer, then the binary.
	checkSource := func(img v1.Image, body string) {
		t.Helper()
		ls, _ := img.Layers()
		if len(ls) != len(runningLayers) {
			t.Fatalf("source: %d layers, the running image has %d", len(ls), len(runningLayers))
		}
		for i := range len(ls) - 1 {
			a, _ := ls[i].Digest()
			b, _ := runningLayers[i].Digest()
			if a != b {
				t.Fatalf("source: layer %d is %s, the running image has %s", i, a, b)
			}
		}
		tr := treeOf(t, img)
		if tr[sourceBinary] != body || tr["/usr/bin/git"] != "git" {
			t.Fatalf("the files of source: %s = %q, git %q", sourceBinary, tr[sourceBinary], tr["/usr/bin/git"])
		}
		c, _ := img.ConfigFile()
		if c.Config.User != "10001:10001" || !slices.Contains(c.Config.Env, "MAGI_SOURCE_DIR=/var/lib/magi/source") ||
			!slices.Equal(c.Config.Entrypoint, []string{sourceBinary}) || c.Architecture != cf.Architecture || c.OS != cf.OS {
			t.Fatalf("the configuration of source: %+v", c)
		}
	}
	checkSource(image(1), "new source")

	// The next release starts from the image of this release, as the
	// controller gives it (with its digest).
	rel.running["source"] = got.Images[1].Image
	rel.releases, rel.created = nil, nil
	res, err = w.sys.release(ctx, w.assignment("run_xs2", `[{"path":"contracts/source.csil"}]`, map[string][]byte{"source": []byte("newer source")}), func(string) {})
	if err != nil || res.Outcome != "done" {
		t.Fatalf("the second release: %+v, %v", res, err)
	}
	got = rel.created
	if got == nil || len(got.Images) != 2 || got.Images[0].Target != "source" {
		t.Fatalf("the second release: %+v", got)
	}
	checkSource(image(0), "newer source")
}

// The release leaves egress out when the change has new plugins (the
// policy grants the old digests), when the installation has no target for
// egress, and when egress does not run an image of the registry of Magi.
// Magi still rolls out, and the health event names egress with the reason.
func TestReleaseLeavesEgressOut(t *testing.T) {
	cases := []struct {
		name, patch string
		targets     []string
		running     string
		want        string
	}{
		{"new plugins", `[{"path":"primitives/egress/plugins/placeholders/src/lib.rs"},{"path":"primitives/egress/src/proxy.rs"}]`,
			[]string{"magi", "egress"}, "pull.example.local/magi/egress:1", "put the digests of /opt/magi/plugins/SHA256SUMS of the new image in the plugin grants"},
		{"no target", `[{"path":"primitives/egress/src/proxy.rs"}]`, []string{"magi"}, "", "when the release controller has a target for it"},
		{"another registry", `[{"path":"primitives/egress/src/proxy.rs"}]`,
			[]string{"magi", "egress"}, "registry.example.local/magi/egress:1", "egress runs an image of the registry of Magi"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rel := &servicesRelease{targets: tc.targets, running: map[string]string{"egress": tc.running}}
			w := newReleaseWorld(t, rel)
			res, err := w.sys.release(w.sys.AsService(context.Background()), w.assignment("run_out", tc.patch, map[string][]byte{"egress": tinyELF(elf.EM_X86_64, "")}), func(string) {})
			if err != nil || res.Outcome != "done" || res.Outputs["release.undeployed"] != "egress" {
				t.Fatalf("release: %+v, %v", res, err)
			}
			if rel.created == nil || len(rel.created.Images) != 1 || rel.created.Images[0].Target != "magi" {
				t.Fatalf("the release: %+v", rel.created)
			}
			var feed []conversationapi.Notice
			for _, n := range w.conv.sent() {
				if w.conv.fromFeed(n) {
					feed = append(feed, n)
				}
			}
			if len(feed) != 1 || feed[0].Title != "Deploy by hand: egress" || !strings.Contains(feed[0].Text, tc.want) ||
				!strings.Contains(feed[0].Text, "tools/build-images.sh egress\n") {
				t.Fatalf("the health event: %+v", feed)
			}
		})
	}
}

// A change of a primitive that the release does not roll out (notary: no
// release target, and not one of autoServices) gives one health event in
// the system feed: urgency normal, with the name and the commands to
// deploy it by hand. A later release that leaves notary out sends no
// second event while the first is open. After the person acknowledged it,
// the next release that leaves notary out tells it again; one that also
// leaves scribe out names both.
func TestLeftOutServiceRaisesOneHealthEvent(t *testing.T) {
	rel := &servicesRelease{targets: []string{"magi"}}
	w := newReleaseWorld(t, rel)
	ctx := w.sys.AsService(context.Background())
	feed := func() []conversationapi.Notice {
		var out []conversationapi.Notice
		for _, n := range w.conv.sent() {
			if w.conv.fromFeed(n) {
				out = append(out, n)
			}
		}
		return out
	}
	release := func(run, patch string) {
		t.Helper()
		res, err := w.sys.release(ctx, w.assignment(run, patch, nil), func(string) {})
		if err != nil || res.Outcome != "done" {
			t.Fatalf("release %s: %+v, %v", run, res, err)
		}
	}
	notary := `[{"path":"primitives/notary/server/seal.go"},{"path":"magi/compose/x.go"}]`
	release("run_s1", notary)
	got := feed()
	if len(got) != 1 {
		t.Fatalf("events: %+v", got)
	}
	ev := got[0]
	if ev.Urgency != "normal" || ev.Title != "Deploy by hand: notary" {
		t.Fatalf("the event: %+v", ev)
	}
	for _, want := range []string{`task "Change the proxy" (run_s1) changes notary`,
		"tools/build-images.sh notary\n", "python3 deploy/render.py --images .build/images.env --values VALUES.env --only notary > out.json\n", "kubectl apply --server-side --field-manager=magi-release -f out.json\n"} {
		if !strings.Contains(ev.Text, want) {
			t.Fatalf("the event text has no %q: %s", want, ev.Text)
		}
	}
	release("run_s2", notary)
	if got := feed(); len(got) != 1 {
		t.Fatalf("a second release with the first event open: %+v", got)
	}
	w.conv.ack(ev.Id)
	release("run_s3", `[{"path":"primitives/notary/server/seal.go"},{"path":"primitives/scribe/server/x.go"}]`)
	got = feed()
	if len(got) != 2 || got[1].Title != "Deploy by hand: notary, scribe" || got[1].Urgency != "normal" {
		t.Fatalf("after the acknowledgement: %+v", got)
	}
	// notary and scribe are in an open event now.
	release("run_s4", `[{"path":"primitives/scribe/server/x.go"}]`)
	if got := feed(); len(got) != 2 {
		t.Fatalf("scribe in an open event: %+v", got)
	}
}

// The image of egress that the release makes has the layout of the last
// stage of primitives/egress/Dockerfile, which tools/build-images.sh
// builds: the proxy binary, the plugins, the entrypoint, the environment,
// the user, and the ports.
func TestEgressImageFollowsTheDockerfile(t *testing.T) {
	st := lastStage(t, "egress")
	if !slices.Contains(st.copies, egressBinary) || !slices.Contains(st.copies, strings.TrimSuffix(egressPlugins, "/")) {
		t.Errorf("COPY destinations %v, want %s and %s", st.copies, egressBinary, egressPlugins)
	}
	if st.entry != `["`+egressBinary+`"]` {
		t.Errorf("ENTRYPOINT %s", st.entry)
	}
	if st.user != egressUser || !slices.Equal(st.env, egressEnv) || !slices.Equal(st.ports, egressPorts) {
		t.Errorf("USER %q ENV %v EXPOSE %v", st.user, st.env, st.ports)
	}
}

// dockerStage is the last stage of a Dockerfile.
type dockerStage struct {
	text                 string // the whole Dockerfile
	from                 string
	copies, env, ports   []string
	entry, user, topStep string // topStep: the last RUN, COPY, or ADD
}

// lastStage reads the last stage of primitives/<name>/Dockerfile.
func lastStage(t *testing.T, name string) dockerStage {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "primitives", name, "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	st := dockerStage{text: string(b)}
	lines := strings.Split(string(b), "\n")
	last := 0
	for i, l := range lines {
		if strings.HasPrefix(l, "FROM ") {
			last = i
		}
	}
	for _, l := range lines[last:] {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "FROM":
			st.from = f[1]
		case "COPY":
			st.copies = append(st.copies, f[len(f)-1])
		case "ENV":
			st.env = append(st.env, f[1:]...)
		case "EXPOSE":
			for _, p := range f[1:] {
				st.ports = append(st.ports, p+"/tcp")
			}
		case "ENTRYPOINT":
			st.entry = strings.Join(f[1:], " ")
		case "USER":
			st.user = f[1]
		}
		if f[0] == "RUN" || f[0] == "COPY" || f[0] == "ADD" {
			st.topStep = l
		}
	}
	if st.from == "" {
		t.Fatalf("primitives/%s/Dockerfile has no FROM", name)
	}
	return st
}

// The images of execution and source that the release makes follow the
// last stage of their Dockerfiles, which tools/build-images.sh builds for
// the first install. execution: the static base of the release, the
// service, envd for each architecture, the environment, and the
// entrypoint. source: the last step copies only the binary, so its top
// layer is the layer that a release replaces; the image has a user of its
// own, which the release keeps.
func TestExecutionAndSourceImagesFollowTheDockerfiles(t *testing.T) {
	ex := lastStage(t, "execution")
	if ex.from != defaultImageBase {
		t.Errorf("execution: FROM %s, the release puts it on %s", ex.from, defaultImageBase)
	}
	if !slices.Contains(ex.copies, executionBinary) || !slices.Contains(ex.copies, executionEnvd) {
		t.Errorf("execution: COPY destinations %v, want %s and %s", ex.copies, executionBinary, executionEnvd)
	}
	if !strings.Contains(ex.text, "for a in "+strings.Join(executionArches, " ")+";") || !strings.Contains(ex.text, "envd-linux-$a") {
		t.Errorf("execution: the Dockerfile does not build envd-linux-<arch> for %v", executionArches)
	}
	if !slices.Equal(ex.env, []string{executionEnv}) || ex.entry != `["`+executionBinary+`"]` {
		t.Errorf("execution: ENV %v ENTRYPOINT %s", ex.env, ex.entry)
	}
	src := lastStage(t, "source")
	if f := strings.Fields(src.topStep); len(f) < 2 || f[0] != "COPY" || f[len(f)-1] != sourceBinary {
		t.Errorf("source: the last step is %q, want a COPY of %s", src.topStep, sourceBinary)
	}
	if src.entry != `["`+sourceBinary+`"]` || src.user == "" {
		t.Errorf("source: ENTRYPOINT %s USER %q", src.entry, src.user)
	}
}

// newPrimitiveRender is the render (deploy/render.py --release) of a commit
// that adds the primitive notary: a target for it in the ConfigMap
// release-targets, its Deployment, and a new env of magi.
func newPrimitiveRender(t *testing.T) string {
	t.Helper()
	targets, _ := json.Marshal(map[string]any{"targets": []map[string]any{
		{"name": "magi", "namespace": "magi", "deployment": "magi", "container": "magi"},
		{"name": "conversation", "namespace": "magi", "deployment": "conversation", "container": "conversation"},
		{"name": "notary", "namespace": "magi", "deployment": "notary", "container": "notary"},
		{"name": "release", "namespace": "magi", "deployment": "release", "container": "release", "controller": true},
	}})
	b, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": []any{
		map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"name": "release-targets", "namespace": "magi"},
			"data": map[string]string{"targets.json": string(targets)}},
		map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "metadata": map[string]any{"name": "notary", "namespace": "magi"},
			"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{
				map[string]any{"name": "notary", "image": "magi-release-image/notary"}}}}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A change adds a primitive (run_2VIh: credentials). Its name is not in
// autoServices of the running Magi, and the release controller has no
// target for it yet. The image list comes from the render of the released
// commit: the release builds and pushes the image of the new primitive,
// puts it before Magi, and gives the render to the controller, which
// applies the new objects. The step tells what the controller applied and
// what the render no longer has.
func TestReleaseOfANewPrimitiveTakesTheTargetsOfTheRender(t *testing.T) {
	reg := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer reg.Close()
	host := strings.TrimPrefix(reg.URL, "http://")
	base, _ := random.Image(64, 1)
	baseRef, _ := name.NewTag(host+"/base:1", name.Insecure)
	if err := remote.Write(baseRef, base); err != nil {
		t.Fatal(err)
	}
	iss := authntest.New(t)
	srv := &rpc.Server{Verifier: iss.Verifier(t)}
	fa := &fakeArtifacts{body: map[string][]byte{}}
	// The live targets: no notary.
	rel := &servicesRelease{targets: []string{"magi", "conversation", "release"},
		applied: []string{"changed ConfigMap/release-targets", "created Deployment/notary", "changed Deployment/magi"}, notRendered: []string{"Deployment/old-tool"}}
	srv.Register("ArtifactService", artifactsapi.ArtifactServiceOps(fa))
	srv.Register("ReleaseService", releaseapi.ReleaseServiceOps(rel))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	defer h.Close()
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"artifacts:act-as"}}, time.Hour)
	sys := New(Config{Artifacts: h.URL, Release: h.URL, ServiceToken: tokens.Static(tok)}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sys.ReleaseCfg = ReleaseConfig{Registry: host, PullRegistry: "pull.example.local", BaseImage: baseRef.String(), Target: "magi"}
	ctx := sys.AsService(context.Background())
	put := func(body string, labels map[string]string) string {
		a, err := sys.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "application/octet-stream", Body: []byte(body), Labels: labels})
		if err != nil {
			t.Fatal(err)
		}
		return a.Digest
	}
	render := newPrimitiveRender(t)
	vars := func(run string) workflowapi.Assignment {
		return workflowapi.Assignment{Run: run, Step: "release", Vars: map[string]string{
			"runner": "r", "gate": "task", "build.binary": put("magi-server", approvedBuild("r")),
			"patch.files":    `[{"path":"primitives/notary/cmd/notary/main.go"},{"path":"deploy/render.py"},{"path":"magi/compose/x.go"}]`,
			"build.services": "notary", "build.service.notary": put("notary-server", approvedBuild("r")),
		}}
	}

	// Without a render (an older runner), the live targets decide: notary
	// is left out, as before this change.
	res, err := sys.release(ctx, vars("run_old"), func(string) {})
	if err != nil || res.Outcome != "done" || res.Outputs["release.undeployed"] != "notary" {
		t.Fatalf("a release with no render: %+v, %v", res, err)
	}
	if len(rel.created.Images) != 1 || rel.created.Manifests != nil {
		t.Fatalf("a release with no render: %+v", rel.created)
	}
	// The fake gives each release the same id.
	rel.releases = nil

	// A render that no approved runner made is refused. (The artifacts are
	// stored by their digest, so this render has other bytes.)
	a := vars("run_bad")
	a.Vars["build.render"] = put(render+"\n", map[string]string{"kind": "render"})
	rel.created = nil
	res, err = sys.release(ctx, a, func(string) {})
	if err != nil || res.Outcome != "build-failed" || !strings.Contains(res.Outputs["release.output"], "the render of the deploy manifests") || rel.created != nil {
		t.Fatalf("a render of no approved runner: %+v, %v, %+v", res, err, rel.created)
	}

	a = vars("run_new")
	a.Vars["build.render"] = put(render, approvedBuild("r"))
	var notes []string
	res, err = sys.release(ctx, a, func(n string) { notes = append(notes, n) })
	if err != nil || res.Outcome != "done" {
		t.Fatalf("release: %+v, %v", res, err)
	}
	got := rel.created
	if got == nil || len(got.Images) != 2 || got.Images[0].Target != "notary" || got.Images[1].Target != "magi" {
		t.Fatalf("the release: %+v", got)
	}
	if got.Manifests == nil || *got.Manifests != render {
		t.Fatalf("the release has not the render of the commit: %v", got.Manifests)
	}
	img := got.Images[0].Image
	if !strings.HasPrefix(img, "pull.example.local/magi/notary:run-new-") || !strings.Contains(img, "@sha256:") {
		t.Fatalf("the image of the new primitive: %s", img)
	}
	tag, _ := name.NewTag(host+"/magi/notary:"+strings.SplitN(strings.SplitN(img, ":", 2)[1], "@", 2)[0], name.Insecure)
	if _, err := remote.Head(tag); err != nil {
		t.Fatalf("the image of the new primitive is not in the registry: %v", err)
	}
	if res.Outputs["release.undeployed"] != "" {
		t.Fatalf("release.undeployed = %q", res.Outputs["release.undeployed"])
	}
	if res.Outputs["release.applied"] != "changed ConfigMap/release-targets, created Deployment/notary, changed Deployment/magi" ||
		res.Outputs["release.not_rendered"] != "Deployment/old-tool" {
		t.Fatalf("outputs: %v", res.Outputs)
	}
	if !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "created Deployment/notary") }) {
		t.Fatalf("notes: %q", notes)
	}
}

// The release targets of a render come from its ConfigMap
// release-targets. A render with no such ConfigMap is an error that says
// so.
func TestRenderTargets(t *testing.T) {
	got, err := renderTargets([]byte(newPrimitiveRender(t)))
	if err != nil || !got["notary"] || !got["magi"] || len(got) != 4 {
		t.Fatalf("targets: %v, %v", got, err)
	}
	if _, err := renderTargets([]byte(`{"kind":"List","items":[]}`)); err == nil || !strings.Contains(err.Error(), "no ConfigMap release-targets") {
		t.Fatalf("no ConfigMap: %v", err)
	}
	if _, err := renderTargets([]byte(`[`)); err == nil {
		t.Fatal("a render that is not JSON passed")
	}
}

// renderValues is a values file of deploy/render.py.
const renderValues = "NAMESPACE=magi\nENV_NAMESPACE=magi-envs\nPUBLIC_HOST=magi.example.local\nMODEL_BASE_URL=http://model.example.local/v1\nMODEL_NAME=m\n" +
	"SPEECH_STT_URL=http://speech.example.local:1\nSPEECH_TTS_URL=http://speech.example.local:2\nLINKCHAIN_URL=https://linkchain.example.local\n" +
	"LINKCHAIN_ISSUER=https://linkchain.example.local\nLINKCHAIN_JWKS=https://linkchain.example.local/jwks/magi.json\n" +
	"GATEWAY_NAME=gw\nGATEWAY_NAMESPACE=gw\nGATEWAY_SECTION=http\nENV_IMAGE=registry.example.local/dev-env:1\nGRANTS=true\n"

// The release targets of deploy/render.py are Magi, the release
// controller, the apprentice, and autoServices: the list of the release
// step and the list of the render are equal. Each Go service has its
// health check at /healthz on port 8080. The apprentice has no HTTP port,
// so its target has no health check.
func TestRenderTargetsAreTheAutoServices(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	values := filepath.Join(t.TempDir(), "values.env")
	os.WriteFile(values, []byte(renderValues), 0o600)
	b, err := exec.Command("python3", "../../deploy/render.py", "--release", "--values", values).Output()
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	var list struct {
		Items []struct {
			Metadata struct{ Name string } `json:"metadata"`
			Data     map[string]string     `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		t.Fatal(err)
	}
	var ts struct {
		Targets []struct {
			Name       string `json:"name"`
			HealthPath string `json:"health_path"`
			HealthPort int    `json:"health_port"`
		} `json:"targets"`
	}
	for _, o := range list.Items {
		if o.Metadata.Name == "release-targets" {
			if err := json.Unmarshal([]byte(o.Data["targets.json"]), &ts); err != nil {
				t.Fatal(err)
			}
		}
	}
	if len(ts.Targets) == 0 {
		t.Fatal("the render has no release targets")
	}
	var services []string
	apprentice := false
	for _, tg := range ts.Targets {
		if tg.Name == "magi" || tg.Name == controllerService {
			continue
		}
		if tg.Name == apprenticeService {
			apprentice = true
			if tg.HealthPath != "" || tg.HealthPort != 0 {
				t.Errorf("the health check of the apprentice: %s on %d", tg.HealthPath, tg.HealthPort)
			}
			continue
		}
		services = append(services, tg.Name)
		if tg.HealthPath != "/healthz" || tg.HealthPort != 8080 {
			t.Errorf("the health check of %s: %s on %d", tg.Name, tg.HealthPath, tg.HealthPort)
		}
	}
	if !apprentice {
		t.Error("the render has no release target for the apprentice")
	}
	slices.Sort(services)
	if !slices.Equal(services, autoServices) {
		t.Fatalf("the release targets of the render: %v, autoServices: %v", services, autoServices)
	}
}

// RenderScript renders the deploy manifests of the tree with the values
// file and placeholder images, and removes the values file. A tree whose
// render.py has no --release renders nothing.
func TestRenderScript(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	repo, work := t.TempDir(), t.TempDir()
	src, err := os.ReadFile("../../deploy/render.py")
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(repo, "deploy"), 0o755)
	os.WriteFile(filepath.Join(repo, "deploy/render.py"), src, 0o644)
	run := func() string {
		t.Helper()
		os.WriteFile(filepath.Join(work, "render-values.env"), []byte(renderValues), 0o600)
		c := exec.Command("sh", "-c", RenderScript(work))
		c.Dir = repo
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("render: %v\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(work, "render-values.env")); !os.IsNotExist(err) {
			t.Fatalf("the values file stays: %v", err)
		}
		return string(out)
	}
	if out := run(); !strings.Contains(out, "RENDERED") {
		t.Fatalf("output: %q", out)
	}
	b, err := os.ReadFile(filepath.Join(work, "out/render.json"))
	if err != nil {
		t.Fatal(err)
	}
	targets, err := renderTargets(b)
	if err != nil || !targets["credentials"] {
		t.Fatalf("targets of the render: %v, %v", targets, err)
	}
	if !strings.Contains(string(b), `"image": "magi-release-image/credentials"`) || strings.Contains(string(b), "MISSING") {
		t.Fatalf("the render has no placeholder images:\n%.2000s", b)
	}
	// An older render.py has no --release.
	os.WriteFile(filepath.Join(repo, "deploy/render.py"), []byte("print('old')\n"), 0o644)
	os.Remove(filepath.Join(work, "out/render.json"))
	if out := run(); strings.Contains(out, "RENDERED") {
		t.Fatalf("an older render.py: %q", out)
	}
}

// A change of the Python files of the apprentice rolls it out before
// Magi. The image is the image that the apprentice runs now (Python, the
// user 10001, its environment, and its entrypoint), with the files of the
// build in place of the old ones: a module that the change removes is not
// in the image, and a second release replaces the layer of the first one.
// A build with no entrypoint module, a build with a file outside the
// paths of the image, and an apprentice that runs no image that the
// release can read stop the release before any push.
func TestReleaseRollsOutTheApprentice(t *testing.T) {
	rel := &servicesRelease{targets: []string{"magi", "apprentice"}}
	w := newReleaseWorld(t, rel)
	ctx := w.sys.AsService(context.Background())

	// The image that the apprentice runs, as primitives/apprentice/Dockerfile
	// makes it: Python, the COPY of the files, then the RUN of useradd.
	python, _ := random.Image(64, 1)
	oldFiles := map[string]string{
		apprenticeMain:                           "old main",
		"/app/magi_apprentice/loop.py":           "old loop",
		"/app/magi_apprentice/removed.py":        "a module that the change removes",
		"/app/clients/magi_workflow/__init__.py": "old workflow client",
		"/app/clients/magi_rpc.py":               "old rpc",
	}
	running, err := mutate.AppendLayers(python, tarLayer(t, map[string]string{"/usr/local/bin/python3": "python"}),
		tarLayer(t, oldFiles), tarLayer(t, map[string]string{"/etc/passwd": "magi:x:10001:10001::/home/magi:/usr/sbin/nologin"}))
	if err != nil {
		t.Fatal(err)
	}
	cf, _ := running.ConfigFile()
	cf = cf.DeepCopy()
	cf.Config.User, cf.Config.Entrypoint, cf.Config.Cmd = "10001", []string{"python", "-m", "magi_apprentice"}, []string{"worker"}
	cf.Config.Env = []string{"PATH=/usr/local/bin", "PYTHONPATH=/app:/app/clients", "PYTHONDONTWRITEBYTECODE=1"}
	if running, err = mutate.ConfigFile(running, cf); err != nil {
		t.Fatal(err)
	}
	runningTag, _ := name.NewTag(w.host+"/magi/apprentice:20261220", name.Insecure)
	if err := remote.Write(runningTag, running); err != nil {
		t.Fatal(err)
	}
	runningLayers, _ := running.Layers()
	pushed := func() bool {
		r, _ := name.NewRepository(w.host+"/magi/apprentice", name.Insecure)
		tags, _ := remote.List(r)
		return slices.ContainsFunc(tags, func(tag string) bool { return tag != runningTag.TagStr() })
	}

	patch := `[{"path":"primitives/apprentice/magi_apprentice/loop.py"},{"path":"primitives/apprentice/magi_apprentice/removed.py"},{"path":"magi/compose/x.go"}]`
	newFiles := map[string]string{
		apprenticeMain:                           "new main",
		"/app/magi_apprentice/loop.py":           "new loop",
		"/app/magi_apprentice/added.py":          "a new module",
		"/app/clients/magi_workflow/__init__.py": "new workflow client",
		"/app/clients/magi_rpc.py":               "new rpc",
	}
	rel.running = map[string]string{"apprentice": "pull.example.local/magi/apprentice:20261220"}
	noMain := maps.Clone(newFiles)
	delete(noMain, apprenticeMain)
	outside := maps.Clone(newFiles)
	outside["/app/tests/test_loop.py"] = "a test"
	for _, c := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"no main", noMain, "the build of the apprentice has no " + apprenticeMain + "."},
		{"a file outside", outside, "the build of the apprentice has /app/tests/test_loop.py, which is not a file of the image."},
	} {
		res, err := w.sys.release(ctx, w.assignment("run_ap", patch, map[string][]byte{"apprentice": apprenticeArchive(t, c.files)}), func(string) {})
		if err != nil || res.Outcome != "build-failed" || rel.created != nil || !strings.Contains(res.Outputs["release.output"], c.want) {
			t.Fatalf("%s: %+v, %v, %+v", c.name, res, err, rel.created)
		}
	}
	rel.running = nil
	res, err := w.sys.release(ctx, w.assignment("run_ap", patch, map[string][]byte{"apprentice": apprenticeArchive(t, newFiles)}), func(string) {})
	if err != nil || res.Outcome != "build-failed" || rel.created != nil ||
		!strings.Contains(res.Outputs["release.output"], "the image of the apprentice must have the base of the image that the apprentice runs now (Python), but the release controller does not tell the image that apprentice runs now.") {
		t.Fatalf("no running image: %+v, %v, %+v", res, err, rel.created)
	}
	if pushed() {
		t.Fatal("a release that did not start pushed an image")
	}

	rel.running = map[string]string{"apprentice": "pull.example.local/magi/apprentice:20261220"}
	res, err = w.sys.release(ctx, w.assignment("run_ap", patch, map[string][]byte{"apprentice": apprenticeArchive(t, newFiles)}), func(string) {})
	if err != nil || res.Outcome != "done" || res.Outputs["release.undeployed"] != "" {
		t.Fatalf("release: %+v, %v", res, err)
	}
	for _, n := range w.conv.sent() {
		if w.conv.fromFeed(n) {
			t.Fatalf("a health event: %+v", n)
		}
	}
	got := rel.created
	if got == nil || len(got.Images) != 2 || got.Images[0].Target != "apprentice" || got.Images[1].Target != "magi" {
		t.Fatalf("the release: %+v", got)
	}
	image := func(ref string) v1.Image {
		t.Helper()
		rest, ok := strings.CutPrefix(ref, "pull.example.local/")
		if !ok || !strings.Contains(rest, "magi/apprentice:run-ap") || !strings.Contains(rest, "@sha256:") {
			t.Fatalf("the image of the apprentice: %s", ref)
		}
		r, err := name.ParseReference(w.host+"/"+rest, name.Insecure)
		if err != nil {
			t.Fatal(err)
		}
		img, err := remote.Image(r)
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	// check checks an image of a release: the layers of the running image,
	// then one layer, the files of the build in /app, and the
	// configuration of the running image.
	check := func(img v1.Image, files map[string]string) {
		t.Helper()
		ls, _ := img.Layers()
		if len(ls) != len(runningLayers)+1 {
			t.Fatalf("%d layers, the running image has %d", len(ls), len(runningLayers))
		}
		for i := range runningLayers {
			a, _ := ls[i].Digest()
			b, _ := runningLayers[i].Digest()
			if a != b {
				t.Fatalf("layer %d is %s, the running image has %s", i, a, b)
			}
		}
		tree := treeOf(t, img)
		if tree["/usr/local/bin/python3"] != "python" || tree["/etc/passwd"] == "" {
			t.Fatalf("the image lost the files of its base: %v", slices.Sorted(maps.Keys(tree)))
		}
		maps.DeleteFunc(tree, func(p, _ string) bool { return !strings.HasPrefix(p, "/app/") })
		if !maps.Equal(tree, files) {
			t.Fatalf("the files of the apprentice: %v", tree)
		}
		c, _ := img.ConfigFile()
		if c.Config.User != "10001" || !slices.Equal(c.Config.Entrypoint, cf.Config.Entrypoint) || !slices.Equal(c.Config.Cmd, []string{"worker"}) ||
			!slices.Equal(c.Config.Env, cf.Config.Env) || c.Architecture != cf.Architecture || c.OS != cf.OS {
			t.Fatalf("the configuration: %+v", c.Config)
		}
	}
	check(image(got.Images[0].Image), newFiles)

	// The next release starts from the image of this release. A change
	// of a client only gives the same paths: the old layer goes, so the
	// image keeps its number of layers, and removed.py stays hidden.
	newer := maps.Clone(newFiles)
	newer["/app/clients/magi_workflow/__init__.py"] = "newer workflow client"
	delete(newer, "/app/magi_apprentice/added.py")
	rel.running["apprentice"] = got.Images[0].Image
	rel.releases, rel.created = nil, nil
	res, err = w.sys.release(ctx, w.assignment("run_ap2", `[{"path":"clients/python/magi_workflow/__init__.py"}]`,
		map[string][]byte{"apprentice": apprenticeArchive(t, newer)}), func(string) {})
	if err != nil || res.Outcome != "done" {
		t.Fatalf("the second release: %+v, %v", res, err)
	}
	if got = rel.created; got == nil || len(got.Images) != 2 || got.Images[0].Target != "apprentice" {
		t.Fatalf("the second release: %+v", got)
	}
	check(image(got.Images[0].Image), newer)
}

// The image of the apprentice that the release makes follows
// primitives/apprentice/Dockerfile, which tools/build-images.sh builds for
// the first install: apprenticeCopies are its COPY lines, the entrypoint
// runs apprenticeMain, and the files are below /app, which the release
// keeps the user and the environment for. The last step is not a COPY, so
// the release does not take the layer of the Dockerfile for its own.
func TestApprenticeImageFollowsTheDockerfile(t *testing.T) {
	st := lastStage(t, "apprentice")
	var copies []struct{ from, to string }
	for _, l := range strings.Split(st.text, "\n") {
		if f := strings.Fields(l); len(f) == 3 && f[0] == "COPY" {
			copies = append(copies, struct{ from, to string }{f[1], f[2]})
		}
	}
	if len(copies) == 0 || !slices.Equal(copies, apprenticeCopies) {
		t.Errorf("the COPY lines %v, apprenticeCopies %v", copies, apprenticeCopies)
	}
	if st.entry != `["python", "-m", "magi_apprentice"]` || apprenticeMain != "/app/magi_apprentice/__main__.py" {
		t.Errorf("ENTRYPOINT %s, apprenticeMain %s", st.entry, apprenticeMain)
	}
	if !slices.Contains(st.env, "PYTHONPATH=/app:/app/clients") || st.user == "" {
		t.Errorf("ENV %v USER %q", st.env, st.user)
	}
	if f := strings.Fields(st.topStep); len(f) == 0 || f[0] != "RUN" {
		t.Errorf("the last step is %q, want a RUN", st.topStep)
	}
	for _, c := range apprenticeCopies {
		if _, err := os.Stat(filepath.Join("..", "..", c.from)); err != nil {
			t.Errorf("COPY %s: %v", c.from, err)
		}
	}
	if _, err := os.Stat(filepath.Join("..", "..", "primitives/apprentice", strings.TrimPrefix(apprenticeMain, "/app/"))); err != nil {
		t.Errorf("apprenticeMain: %v", err)
	}
}

// Each COPY line that the release follows (layeredDockerfiles) is a COPY
// line of the Dockerfile of its service. The apprentice follows all of
// its COPY lines (TestApprenticeImageFollowsTheDockerfile).
func TestLayeredDockerfilesFollowTheDockerfiles(t *testing.T) {
	var services []string
	for _, d := range layeredDockerfiles {
		services = append(services, d.service)
		b, err := os.ReadFile(filepath.Join("..", "..", d.path))
		if err != nil {
			t.Fatal(err)
		}
		var copies []string
		for _, l := range strings.Split(string(b), "\n") {
			if f := strings.Fields(l); len(f) > 1 && f[0] == "COPY" {
				copies = append(copies, strings.Join(f[1:], " "))
			}
		}
		if len(d.copies) == 0 {
			t.Errorf("%s: no COPY lines", d.service)
		}
		for _, c := range d.copies {
			if !slices.Contains(copies, c) {
				t.Errorf("%s: COPY %s is not in %s (its COPY lines: %q)", d.service, c, d.path, copies)
			}
		}
	}
	if want := []string{apprenticeService, executionService, sourceService, egressService}; !slices.Equal(services, want) {
		t.Errorf("the layered services %v, want %v", services, want)
	}
}

// HandBuilds reads the diff of DockerfileDiffScript in a repository with
// the Dockerfiles of the layered services. A change of a FROM, RUN, ENV,
// or USER line, or of a COPY line that the release does not follow, names
// the service. A move of a COPY line that the release follows, a comment,
// and the Python files of the apprentice name nothing.
func TestHandBuildsFromTheDiff(t *testing.T) {
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q", "--initial-branch=main")
	for _, d := range layeredDockerfiles {
		b, err := os.ReadFile(filepath.Join("..", "..", d.path))
		if err != nil {
			t.Fatal(err)
		}
		os.MkdirAll(filepath.Join(repo, filepath.Dir(d.path)), 0o755)
		writeIn(t, repo, d.path, string(b))
	}
	loop := "primitives/apprentice/magi_apprentice/loop.py"
	os.MkdirAll(filepath.Join(repo, filepath.Dir(loop)), 0o755)
	writeIn(t, repo, loop, "old loop\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "base")
	base := gitIn(t, repo, "rev-parse", "HEAD")

	// replace changes old to new in the file p, which must have old.
	replace := func(t *testing.T, p, old, new string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(repo, p))
		if err != nil || !strings.Contains(string(b), old) {
			t.Fatalf("%s has no %q (%v)", p, old, err)
		}
		writeIn(t, repo, p, strings.Replace(string(b), old, new, 1))
	}
	rpcCopy := "COPY clients/python/magi_rpc.py /app/clients/magi_rpc.py\n"
	cases := []struct {
		name   string
		change func(t *testing.T)
		want   []string
	}{
		{"the FROM line of the apprentice", func(t *testing.T) {
			replace(t, apprenticeDockerfile, "FROM python:3.13-slim", "FROM python:3.14-slim")
		}, []string{apprenticeService}},
		{"a RUN line of execution", func(t *testing.T) {
			replace(t, "primitives/execution/Dockerfile", "-o /out/execution ./cmd/execution", "-tags netgo -o /out/execution ./cmd/execution")
		}, []string{executionService}},
		{"the ENV line of egress and the USER line of source", func(t *testing.T) {
			replace(t, "primitives/egress/Dockerfile", "ENV MAGI_LISTEN=:8080", "ENV MAGI_LISTEN=:8081")
			replace(t, "primitives/source/Dockerfile", "USER 10001:10001", "USER 10002:10002")
		}, []string{egressService, sourceService}},
		{"a COPY line that the release does not follow", func(t *testing.T) {
			replace(t, apprenticeDockerfile, rpcCopy, rpcCopy+"COPY primitives/apprentice/tools /app/tools\n")
		}, []string{apprenticeService}},
		{"a move of a COPY line that the release follows", func(t *testing.T) {
			replace(t, apprenticeDockerfile, rpcCopy, "")
			replace(t, apprenticeDockerfile, "COPY primitives/apprentice/magi_apprentice /app/magi_apprentice\n",
				"COPY primitives/apprentice/magi_apprentice /app/magi_apprentice\n"+rpcCopy)
		}, nil},
		{"a comment and the Python files", func(t *testing.T) {
			replace(t, apprenticeDockerfile, "# Build from the repository root:", "# Build from the root of the repository:")
			writeIn(t, repo, loop, "new loop\n")
		}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gitIn(t, repo, "checkout", "-q", "-f", "-B", "change", base)
			c.change(t)
			gitIn(t, repo, "add", "-A")
			gitIn(t, repo, "commit", "-q", "-m", c.name)
			cmd := exec.Command("sh", "-c", DockerfileDiffScript(base, gitIn(t, repo, "rev-parse", "HEAD")))
			cmd.Dir = repo
			cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("the diff script: %v", err)
			}
			if got := HandBuilds(string(out)); !slices.Equal(got, c.want) {
				t.Errorf("HandBuilds = %v, want %v; the diff:\n%s", got, c.want, out)
			}
		})
	}
}

// A change of a Dockerfile that the image layering cannot carry (the
// variable HandBuildVar of the merge step) leaves the service out, as a
// change of the plugins of egress: Magi rolls out, the service does not,
// and the health event tells the hand build. A change of only the Python
// files or of only the COPY lines of the apprentice releases it as before.
func TestReleaseLeavesAHandBuildOut(t *testing.T) {
	files := map[string]string{apprenticeMain: "new main", "/app/magi_apprentice/loop.py": "new loop"}
	builds := map[string][]byte{"apprentice": apprenticeArchive(t, files),
		"execution": executionArchive(t, map[string]string{executionBinary: "execution", executionEnvd + "envd-linux-amd64": "a", executionEnvd + "envd-linux-arm64": "b"})}
	cases := []struct {
		name, patch, hand string
		released          []string
		left              string
	}{
		{"the FROM line of the apprentice", `[{"path":"primitives/apprentice/Dockerfile"},{"path":"primitives/apprentice/magi_apprentice/loop.py"}]`,
			"apprentice", []string{"magi"}, "apprentice"},
		{"a RUN line of execution", `[{"path":"primitives/execution/Dockerfile"}]`, "execution", []string{"magi"}, "execution"},
		{"only the Python files of the apprentice", `[{"path":"primitives/apprentice/magi_apprentice/loop.py"}]`, "", []string{"apprentice", "magi"}, ""},
		{"only the COPY lines of the apprentice", `[{"path":"primitives/apprentice/Dockerfile"},{"path":"clients/python/magi_rpc.py"}]`,
			"", []string{"apprentice", "magi"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rel := &servicesRelease{targets: []string{"magi", "apprentice", "execution"},
				running: map[string]string{"apprentice": "pull.example.local/magi/apprentice:1"}}
			w := newReleaseWorld(t, rel)
			pushTree(t, w.host+"/magi/apprentice:1", map[string]string{apprenticeMain: "old main"})
			a := w.assignment("run_hand", tc.patch, builds)
			a.Vars[HandBuildVar] = tc.hand
			res, err := w.sys.release(w.sys.AsService(context.Background()), a, func(string) {})
			if err != nil || res.Outcome != "done" || res.Outputs["release.undeployed"] != tc.left {
				t.Fatalf("release: %+v, %v", res, err)
			}
			var targets []string
			for _, im := range rel.created.Images {
				targets = append(targets, im.Target)
			}
			if !slices.Equal(targets, tc.released) {
				t.Fatalf("the release has %v, want %v", targets, tc.released)
			}
			var feed []conversationapi.Notice
			for _, n := range w.conv.sent() {
				if w.conv.fromFeed(n) {
					feed = append(feed, n)
				}
			}
			if tc.left == "" {
				if len(feed) != 0 {
					t.Fatalf("a health event: %+v", feed)
				}
				return
			}
			if len(feed) != 1 || feed[0].Title != "Deploy by hand: "+tc.left || !strings.Contains(feed[0].Text, "tools/build-images.sh "+tc.left+"\n") ||
				!strings.Contains(feed[0].Text, "--only "+tc.left+" > out.json\nkubectl apply") ||
				!strings.Contains(feed[0].Text, "The change changes the Dockerfile of "+tc.left+" in more than the COPY lines that a release follows") {
				t.Fatalf("the health event: %+v", feed)
			}
			// With the render of the commit, the release leaves it out too.
			if got := renderedServices(a.Vars, map[string]bool{"magi": true, tc.left: true}, "magi"); len(got) != 0 {
				t.Fatalf("renderedServices = %v", got)
			}
		})
	}
}
