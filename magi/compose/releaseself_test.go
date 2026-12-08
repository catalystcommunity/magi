package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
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
	sys := New(Config{Release: h.URL, Conversation: h.URL, ServiceToken: tok}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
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

// A change of the release controller builds its image on the base with
// the C library, and the release has the controller as an item.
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
	static, cc := push("static:1"), push("cc:1")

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
	sys := New(Config{Artifacts: h.URL, Release: h.URL, ServiceToken: tok}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	sys.ReleaseCfg = ReleaseConfig{Registry: host, PullRegistry: "pull.example.local", BaseImage: static.String(), Target: "magi"}
	ctx := sys.AsService(context.Background())
	put := func(body string) string {
		a, err := sys.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "application/octet-stream", Body: []byte(body)})
		if err != nil {
			t.Fatal(err)
		}
		return a.Digest
	}
	a := workflowapi.Assignment{Run: "run_ctl", Step: "release", Vars: map[string]string{
		"runner": "r", "gate": "task", "build.binary": put("magi-server"),
		"patch.files":    `[{"path":"primitives/release/src/controller.rs"},{"path":"magi/compose/x.go"}]`,
		"build.services": "release", "build.service.release": put("magi-release"),
	}}
	// With no base for the controller, nothing is released.
	if _, err := sys.release(ctx, a, func(string) {}); err == nil || !strings.Contains(err.Error(), "MAGI_IMAGE_BASE_CC") || rel.created != nil {
		t.Fatalf("no base: %v, %+v", err, rel.created)
	}
	sys.ReleaseCfg.CBaseImage = cc.String()
	res, err := sys.release(ctx, a, func(string) {})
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
	// The image has the layer of the base with the C library, and the
	// binary on it.
	ref, _ := name.NewTag(host+"/magi/release:"+strings.SplitN(strings.SplitN(img, ":", 2)[1], "@", 2)[0], name.Insecure)
	got, err := remote.Image(ref)
	if err != nil {
		t.Fatal(err)
	}
	ccImg, _ := remote.Image(cc)
	gl, _ := got.Layers()
	bl, _ := ccImg.Layers()
	gd, _ := gl[0].Digest()
	bd, _ := bl[0].Digest()
	if len(gl) != 2 || gd != bd {
		t.Fatalf("layers %d, first %s, base %s", len(gl), gd, bd)
	}
}

// The build script builds the release controller with cargo only when the
// change names it: "all services" (a change of lib/) does not.
func TestServiceBuildScriptBuildsTheReleaseController(t *testing.T) {
	if _, err := exec.LookPath("cargo"); err != nil {
		t.Skip("no cargo")
	}
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("the build of the controller is for linux/amd64")
	}
	repo, out := t.TempDir(), filepath.Join(t.TempDir(), "a work dir")
	d := filepath.Join(repo, "primitives", "release")
	os.MkdirAll(filepath.Join(d, "src"), 0o755)
	os.WriteFile(filepath.Join(d, "Cargo.toml"), []byte("[package]\nname = \"magi-release\"\nversion = \"0.1.0\"\nedition = \"2021\"\n"), 0o644)
	os.WriteFile(filepath.Join(d, "Cargo.lock"), []byte("version = 3\n\n[[package]]\nname = \"magi-release\"\nversion = \"0.1.0\"\n"), 0o644)
	os.WriteFile(filepath.Join(d, "src", "main.rs"), []byte("fn main() {}\n"), 0o644)
	run := func(names ...string) string {
		c := exec.Command("sh", "-c", ServiceBuildScript(out, names))
		c.Dir = repo
		c.Env = append(os.Environ(), "CARGO_TARGET_DIR="+filepath.Join(t.TempDir(), "target"), "CARGO_NET_OFFLINE=true")
		b, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("script: %v\n%s", err, b)
		}
		return strings.TrimSpace(string(b))
	}
	if got := run("all services"); got != "" {
		t.Fatalf("all services: %q", got)
	}
	if got := run("release"); got != "BUILT release" {
		t.Fatalf("release: %q", got)
	}
	if b, err := os.ReadFile(filepath.Join(out, "out", "svc-release")); err != nil || !strings.HasPrefix(string(b), "\x7fELF") {
		t.Fatalf("the binary: %v", err)
	}
}
