package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log"
	"log/slog"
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
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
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
}

func (f *servicesRelease) ListTargets(context.Context, releaseapi.ListTargetsRequest) (releaseapi.ListTargetsResponse, error) {
	out := releaseapi.ListTargetsResponse{Targets: []releaseapi.Target{}}
	for _, t := range f.targets {
		out.Targets = append(out.Targets, releaseapi.Target{Name: t, Namespace: "magi", Deployment: t, Container: t})
	}
	return out, nil
}

func (f *servicesRelease) Create(_ context.Context, r releaseapi.CreateReleaseRequest) (releaseapi.Release, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = &r
	rel := releaseapi.Release{Id: "rel_new", Status: "succeeded", Reason: r.Reason, Items: []releaseapi.ReleaseItem{}}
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
	sys := New(Config{Artifacts: h.URL, Release: h.URL, ServiceToken: tok}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sys.ReleaseCfg = ReleaseConfig{Registry: host, PullRegistry: "pull.example.local", BaseImage: baseRef.String(), Target: "magi"}
	ctx := sys.AsService(context.Background())
	put := func(body string) string {
		a, err := sys.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "application/octet-stream", Body: []byte(body)})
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
// person.
func TestUndeployedAfterALibChange(t *testing.T) {
	vars := map[string]string{"patch.files": `[{"path":"lib/rpc/rpc.go"}]`}
	if got := requiredServices(vars); !slices.Equal(got, autoServices) {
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
	sys := New(Config{Artifacts: h.URL, Release: h.URL, ServiceToken: tok}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sys.ReleaseCfg = ReleaseConfig{Registry: "registry.example.local", PullRegistry: "registry.example.local", Target: "magi"}
	ctx := sys.AsService(context.Background())
	bin, _ := sys.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "application/octet-stream", Body: []byte("magi-server")})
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
