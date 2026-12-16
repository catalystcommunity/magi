package compose

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"debug/elf"
	"encoding/json"
	"io"
	"log"
	"log/slog"
	"maps"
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

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}}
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
	a.Vars["patch.files"] = `[{"path":"contracts/conversation.csil"},{"path":"primitives/execution/server/x.go"},{"path":"magi/compose/x.go"}]`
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
	// execution has a Dockerfile: the person learns that it is not deployed.
	if got := res.Outputs["release.undeployed"]; got != "execution" {
		t.Fatalf("release.undeployed = %q", got)
	}
}

// A change of lib/ needs each Go service in the release; after a release
// with all of them, only the services with a Dockerfile are left for the
// person. The egress proxy does not use lib/: a change of lib/ does not
// name it.
func TestUndeployedAfterALibChange(t *testing.T) {
	vars := map[string]string{"patch.files": `[{"path":"lib/rpc/rpc.go"}]`}
	if got := requiredServices(vars); !slices.Equal(got, autoServices) || slices.Contains(got, egressService) {
		t.Fatalf("required = %v", got)
	}
	var items []releaseapi.ReleaseItem
	for _, n := range append([]string{"magi"}, autoServices...) {
		items = append(items, releaseapi.ReleaseItem{Target: n})
	}
	if got := undeployedNames(vars, items); got != "execution, source" {
		t.Fatalf("undeployed = %q", got)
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
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}}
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
// primitive with no command.
func TestServiceBuildScript(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go")
	}
	repo, out := t.TempDir(), filepath.Join(t.TempDir(), "a work dir")
	service := func(n string, cmd bool) {
		d := filepath.Join(repo, "primitives", n)
		os.MkdirAll(filepath.Join(d, "cmd", n), 0o755)
		os.WriteFile(filepath.Join(d, "go.mod"), []byte("module example.local/"+n+"\n\ngo 1.22\n"), 0o644)
		if cmd {
			os.WriteFile(filepath.Join(d, "cmd", n, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o644)
		} else {
			os.RemoveAll(filepath.Join(d, "cmd"))
		}
	}
	service("conversation", true)
	service("workflow", true)
	service("inference", true)
	service("nocmd", false)
	service("source", true)
	os.WriteFile(filepath.Join(repo, "primitives", "source", "Dockerfile"), []byte("FROM scratch\n"), 0o644)
	os.MkdirAll(filepath.Join(repo, "primitives", "apprentice"), 0o755)
	run := func(names ...string) string {
		c := exec.Command("sh", "-c", ServiceBuildScript(out, names))
		c.Dir = repo
		b, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("script: %v\n%s", err, b)
		}
		return strings.TrimSpace(string(b))
	}
	if got := run("conversation", "nocmd", "inference", "source", "bad name; rm -rf /"); got != "BUILT conversation" {
		t.Fatalf("named: %q", got)
	}
	if _, err := os.Stat(filepath.Join(out, "out", "svc-conversation")); err != nil {
		t.Fatal(err)
	}
	if got := run("all services"); got != "BUILT conversation\nBUILT workflow" {
		t.Fatalf("all services: %q", got)
	}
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
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}}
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
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	paths := slices.Sorted(maps.Keys(tree))
	for _, p := range paths {
		tw.WriteHeader(&tar.Header{Name: strings.TrimPrefix(p, "/"), Mode: 0o644, Size: int64(len(tree[p]))})
		tw.Write([]byte(tree[p]))
	}
	tw.Close()
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(buf.Bytes())), nil })
	if err != nil {
		t.Fatal(err)
	}
	base, _ := random.Image(64, 1)
	img, err := mutate.AppendLayers(base, layer)
	if err != nil {
		t.Fatal(err)
	}
	tag, _ := name.NewTag(ref, name.Insecure)
	if err := remote.Write(tag, img); err != nil {
		t.Fatal(err)
	}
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

// A change of primitives/source gives one health event in the system feed:
// urgency normal, with the name and the commands to deploy it by hand. A
// later release that leaves source out sends no second event while the
// first is open. After the person acknowledged it, the next release that
// leaves source out tells it again; one that also leaves execution out
// names both.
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
	source := `[{"path":"primitives/source/server/repo.go"},{"path":"magi/compose/x.go"}]`
	release("run_s1", source)
	got := feed()
	if len(got) != 1 {
		t.Fatalf("events: %+v", got)
	}
	ev := got[0]
	if ev.Urgency != "normal" || ev.Title != "Deploy by hand: source" {
		t.Fatalf("the event: %+v", ev)
	}
	for _, want := range []string{`task "Change the proxy" (run_s1) changes source`,
		"tools/build-images.sh source\n", "python3 deploy/render.py --images .build/images.env --values VALUES.env --only source > out.json\n", "kubectl apply -f out.json\n"} {
		if !strings.Contains(ev.Text, want) {
			t.Fatalf("the event text has no %q: %s", want, ev.Text)
		}
	}
	release("run_s2", source)
	if got := feed(); len(got) != 1 {
		t.Fatalf("a second release with the first event open: %+v", got)
	}
	w.conv.ack(ev.Id)
	release("run_s3", `[{"path":"primitives/source/server/repo.go"},{"path":"primitives/execution/server/x.go"}]`)
	got = feed()
	if len(got) != 2 || got[1].Title != "Deploy by hand: execution, source" || got[1].Urgency != "normal" {
		t.Fatalf("after the acknowledgement: %+v", got)
	}
	// execution and source are in an open event now.
	release("run_s4", `[{"path":"primitives/execution/server/x.go"}]`)
	if got := feed(); len(got) != 2 {
		t.Fatalf("execution in an open event: %+v", got)
	}
}

// The image of egress that the release makes has the layout of the last
// stage of primitives/egress/Dockerfile, which tools/build-images.sh
// builds: the proxy binary, the plugins, the entrypoint, the environment,
// the user, and the ports.
func TestEgressImageFollowsTheDockerfile(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "primitives", "egress", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(b), "\n")
	last := 0
	for i, l := range lines {
		if strings.HasPrefix(l, "FROM ") {
			last = i
		}
	}
	var copies, env, ports []string
	var entry, user string
	for _, l := range lines[last:] {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		switch f[0] {
		case "COPY":
			copies = append(copies, f[len(f)-1])
		case "ENV":
			env = append(env, f[1:]...)
		case "EXPOSE":
			for _, p := range f[1:] {
				ports = append(ports, p+"/tcp")
			}
		case "ENTRYPOINT":
			entry = strings.Join(f[1:], " ")
		case "USER":
			user = f[1]
		}
	}
	if !slices.Contains(copies, egressBinary) || !slices.Contains(copies, strings.TrimSuffix(egressPlugins, "/")) {
		t.Errorf("COPY destinations %v, want %s and %s", copies, egressBinary, egressPlugins)
	}
	if entry != `["`+egressBinary+`"]` {
		t.Errorf("ENTRYPOINT %s", entry)
	}
	if user != egressUser || !slices.Equal(env, egressEnv) || !slices.Equal(ports, egressPorts) {
		t.Errorf("USER %q ENV %v EXPOSE %v", user, env, ports)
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
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}}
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
	values := "NAMESPACE=magi\nENV_NAMESPACE=magi-envs\nPUBLIC_HOST=magi.example.local\nMODEL_BASE_URL=http://model.example.local/v1\nMODEL_NAME=m\n" +
		"SPEECH_STT_URL=http://speech.example.local:1\nSPEECH_TTS_URL=http://speech.example.local:2\nALLOWED_DOMAINS=example.local\n" +
		"GATEWAY_NAME=gw\nGATEWAY_NAMESPACE=gw\nGATEWAY_SECTION=http\nENV_IMAGE=registry.example.local/dev-env:1\nGRANTS=true\n"
	run := func() string {
		t.Helper()
		os.WriteFile(filepath.Join(work, "render-values.env"), []byte(values), 0o600)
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
