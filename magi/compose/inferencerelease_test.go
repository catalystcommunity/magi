package compose

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	"github.com/catalystcommunity/magi/lib/selfupdate"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	inferenceapi "github.com/catalystcommunity/magi/primitives/inference/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// releaseEnv is Magi with fake artifacts, and InferenceReleaseService on
// the real HTTP transport. client gives a client with a token of subject.
func releaseEnv(t *testing.T) (*System, *fakeArtifacts, func(subject string, scopes ...string) *inferenceapi.InferenceReleaseClient) {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	fa := &fakeArtifacts{body: map[string][]byte{}}
	as := &rpc.Server{Verifier: ver, Log: log}
	as.Register("ArtifactService", artifactsapi.ArtifactServiceOps(mergingArtifacts{fa}))
	ah := httptest.NewServer(rpc.Mux(as, nil))
	t.Cleanup(ah.Close)
	tok := func(sub string, scopes ...string) string {
		s, err := iss.Issue(authn.Principal{Subject: sub, Kind: authn.KindService, Scopes: scopes}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	sys := New(Config{Artifacts: ah.URL, ServiceToken: tok("service:magi", "artifacts:act-as")}, nil, log)
	ms := &rpc.Server{Verifier: ver, Log: log}
	ms.Register("InferenceReleaseService", inferenceapi.InferenceReleaseServiceOps(&InferenceReleases{S: sys}))
	mh := httptest.NewServer(rpc.Mux(ms, nil))
	t.Cleanup(mh.Close)
	return sys, fa, func(subject string, scopes ...string) *inferenceapi.InferenceReleaseClient {
		return inferenceapi.NewInferenceReleaseClient(rpc.NewClient(mh.URL, rpc.StaticToken(tok(subject, scopes...))))
	}
}

// inferenceBuild stores packages as the merge step does, and gives the
// assignment of the rollout step.
func inferenceBuild(t *testing.T, sys *System, version string, platforms ...string) workflowapi.Assignment {
	t.Helper()
	ctx := sys.AsService(context.Background())
	pk := map[string]string{}
	for _, p := range platforms {
		a, err := sys.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "application/gzip", Body: []byte("inference package " + version + " " + p),
			Labels: map[string]string{"kind": "inference-package-build", "version": version}})
		if err != nil {
			t.Fatal(err)
		}
		pk[p] = a.Digest
	}
	b, _ := json.Marshal(pk)
	return workflowapi.Assignment{Run: "run_" + version, Vars: map[string]string{"inference.version": version, "inference.packages": string(b)}}
}

// A host learns the inference host release with its host key, and gets
// the package of its platform. Magi does not offer a release to a host
// that went back from it, or to a host with no package.
func TestInferenceReleases(t *testing.T) {
	sys, _, client := releaseEnv(t)
	ctx := sys.AsService(context.Background())
	host := client("inference:box", ScopeInferenceHost)
	hello := func(version, goos, updateError string) *inferenceapi.HostUpdate {
		t.Helper()
		req := inferenceapi.HostHelloRequest{Version: version, Os: goos, Arch: "amd64"}
		if updateError != "" {
			req.UpdateError = &updateError
		}
		res, err := host.Hello(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		return res.Update
	}
	if u := hello("dev", "linux", ""); u != nil {
		t.Fatalf("an update with no release: %+v", u)
	}
	var notes []string
	res, err := sys.fleetRollout(ctx, inferenceProgram, inferenceBuild(t, sys, "abc123", "linux/amd64", "windows/amd64"), func(s string) { notes = append(notes, s) })
	if err != nil || res.Outcome != "done" || res.Outputs["rollout.inference"] != "abc123" {
		t.Fatalf("rollout %+v %v", res, err)
	}
	if len(notes) != 1 || notes[0] != "Inference host release abc123: 2 packages." {
		t.Fatalf("notes %q", notes)
	}
	u := hello("dev", "linux", "")
	if u == nil || u.Version != "abc123" || u.Size != uint64(len("inference package abc123 linux/amd64")) {
		t.Fatalf("update %+v", u)
	}
	pkg, err := host.GetPackage(context.Background(), inferenceapi.HostPackageRequest{Version: "abc123", Os: "linux", Arch: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if string(pkg.Body) != "inference package abc123 linux/amd64" || pkg.Digest != u.Digest {
		t.Fatalf("package %q %s, want digest %s", pkg.Body, pkg.Digest, u.Digest)
	}
	if w := hello("dev", "windows", ""); w == nil || w.Digest == u.Digest {
		t.Fatalf("windows update %+v", w)
	}
	if u := hello("abc123", "linux", ""); u != nil {
		t.Fatalf("an update for the release that runs: %+v", u)
	}
	if u := hello("dev", "linux", "update to abc123 failed: exited with code 3 before its first hello; back on dev"); u != nil {
		t.Fatalf("an update that the host went back from: %+v", u)
	}
	if u := hello("dev", "darwin", ""); u != nil {
		t.Fatalf("an update with no package for the platform: %+v", u)
	}
	_, err = host.GetPackage(context.Background(), inferenceapi.HostPackageRequest{Version: "abc123", Os: "darwin", Arch: "arm64"})
	if rpc.CodeOf(err) != 404 {
		t.Fatalf("a package for no platform: %v", err)
	}
	// A runner package is not an inference host package.
	if _, err := sys.putFleetPackage(ctx, runnerProgram, "run999", "linux", "amd64", []byte("runner package")); err != nil {
		t.Fatal(err)
	}
	_, err = host.GetPackage(context.Background(), inferenceapi.HostPackageRequest{Version: "run999", Os: "linux", Arch: "amd64"})
	if rpc.CodeOf(err) != 404 {
		t.Fatalf("a runner package for a host: %v", err)
	}
	// Only an inference host.
	for _, c := range []*inferenceapi.InferenceReleaseClient{client("runner:r1", "magi:runner"), client("inference:box"), client("service:magi", ScopeInferenceHost)} {
		if _, err := c.Hello(context.Background(), inferenceapi.HostHelloRequest{Version: "dev", Os: "linux", Arch: "amd64"}); rpc.CodeOf(err) != 403 {
			t.Fatalf("hello of a different caller: %v", err)
		}
		if _, err := c.GetPackage(context.Background(), inferenceapi.HostPackageRequest{Version: "abc123", Os: "linux", Arch: "amd64"}); rpc.CodeOf(err) != 403 {
			t.Fatalf("get-package of a different caller: %v", err)
		}
	}
}

// A host reads a model file in parts with its host token. It reads only
// an artifact with the label kind "model-file": for any other artifact the
// answer is 404, as for an artifact that is not there.
func TestInferenceModelFile(t *testing.T) {
	sys, _, client := releaseEnv(t)
	ctx := sys.AsService(context.Background())
	put := func(body []byte, kind string) string {
		t.Helper()
		a, err := sys.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "application/octet-stream", Body: body, Labels: map[string]string{"kind": kind}})
		if err != nil {
			t.Fatal(err)
		}
		return a.Digest
	}
	file := put([]byte("0123456789"), "model-file")
	host := client("inference:box", ScopeInferenceHost)
	bg := context.Background()
	part := func(digest string, off uint64, n *uint64) (inferenceapi.HostModelFileResponse, error) {
		return host.GetModelFile(bg, inferenceapi.HostModelFileRequest{Artifact: digest, Offset: off, Length: n})
	}
	if r, err := part(file, 0, ptr(uint64(4))); err != nil || r.Size != 10 || string(r.Body) != "0123" {
		t.Fatalf("first part = %+v, %v", r, err)
	}
	if r, err := part(file, 8, ptr(uint64(4))); err != nil || r.Size != 10 || string(r.Body) != "89" {
		t.Fatalf("last part = %+v, %v", r, err)
	}
	if r, err := part(file, 3, nil); err != nil || string(r.Body) != "3456789" {
		t.Fatalf("part with no length = %+v, %v", r, err)
	}
	if _, err := part(file, 10, nil); rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), "offset 10 is not in the 10 bytes of "+file) {
		t.Fatalf("a part after the end: %v", err)
	}
	// A part is at most 8 MiB.
	big := put(make([]byte, 9<<20), "model-file")
	if r, err := part(big, 0, ptr(uint64(16<<20))); err != nil || r.Size != 9<<20 || len(r.Body) != 8<<20 {
		t.Fatalf("a part of more than 8 MiB: %d of %d, %v", len(r.Body), r.Size, err)
	}
	// Only a model file.
	pkg := put([]byte("inference package"), "inference-package")
	if _, err := part(pkg, 0, nil); rpc.CodeOf(err) != 404 || !strings.Contains(err.Error(), "no model file "+pkg) {
		t.Fatalf("a package as a model file: %v", err)
	}
	missing := "sha256:" + strings.Repeat("ab", 32)
	if _, err := part(missing, 0, nil); rpc.CodeOf(err) != 404 || !strings.Contains(err.Error(), "no model file "+missing) {
		t.Fatalf("an artifact that is not there: %v", err)
	}
	// Only an inference host.
	for _, c := range []*inferenceapi.InferenceReleaseClient{client("runner:r1", "magi:runner"), client("inference:box"), client("service:magi", ScopeInferenceHost)} {
		if _, err := c.GetModelFile(bg, inferenceapi.HostModelFileRequest{Artifact: file}); rpc.CodeOf(err) != 403 {
			t.Fatalf("get-model-file of a different caller: %v", err)
		}
	}
}

// The rollout sets the release only when each package that the merge
// built is there. A package that is not there fails the step, and the
// release stays.
func TestInferenceRolloutNeedsEachPackage(t *testing.T) {
	sys, fa, _ := releaseEnv(t)
	ctx := sys.AsService(context.Background())
	a := inferenceBuild(t, sys, "abc123", "linux/amd64", "windows/amd64")
	var pk map[string]string
	json.Unmarshal([]byte(a.Vars["inference.packages"]), &pk)
	// The windows package is gone.
	fa.mu.Lock()
	for i, x := range fa.list {
		if x.Digest == pk["windows/amd64"] {
			fa.list = append(fa.list[:i], fa.list[i+1:]...)
			break
		}
	}
	fa.mu.Unlock()
	_, err := sys.fleetRollout(ctx, inferenceProgram, a, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "inference host package windows/amd64") {
		t.Fatalf("rollout with a missing package: %v", err)
	}
	if rel, ok, err := sys.fleetRelease(ctx, inferenceProgram); ok || err != nil {
		t.Fatalf("a release was set: %+v %v", rel, err)
	}
	// A change that does not touch the inference host has no packages.
	if res, err := sys.fleetRollout(ctx, inferenceProgram, workflowapi.Assignment{Vars: map[string]string{}}, func(string) {}); err != nil || res.Outcome != "skipped" {
		t.Fatalf("rollout without packages: %+v %v", res, err)
	}
}

// The rollout step makes the runner and the inference host releases of
// one merge; each program keeps its own release.
func TestRolloutRunnerAndInference(t *testing.T) {
	sys, _, _ := releaseEnv(t)
	ctx := sys.AsService(context.Background())
	a := inferenceBuild(t, sys, "abc123", "linux/amd64")
	r, err := sys.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "application/gzip", Body: []byte("runner package abc123")})
	if err != nil {
		t.Fatal(err)
	}
	rp, _ := json.Marshal(map[string]string{"linux/amd64": r.Digest})
	a.Vars["runner.version"], a.Vars["runner.packages"] = "abc123", string(rp)
	res, err := sys.rollout(ctx, a, func(string) {})
	if err != nil || res.Outcome != "done" || res.Outputs["rollout.version"] != "abc123" || res.Outputs["rollout.inference"] != "abc123" {
		t.Fatalf("rollout %+v %v", res, err)
	}
	run, _, _ := sys.fleetRelease(ctx, runnerProgram)
	inf, _, _ := sys.fleetRelease(ctx, inferenceProgram)
	if run.Packages["linux/amd64"] == inf.Packages["linux/amd64"] || run.Version != "abc123" || inf.Version != "abc123" {
		t.Fatalf("runner release %+v, inference host release %+v", run, inf)
	}
	// Only the inference host changed in the next merge.
	b := inferenceBuild(t, sys, "def456", "linux/amd64")
	res, err = sys.rollout(ctx, b, func(string) {})
	if err != nil || res.Outcome != "done" || res.Outputs["rollout.inference"] != "def456" || res.Outputs["rollout.version"] != "" {
		t.Fatalf("rollout of the inference host only: %+v %v", res, err)
	}
	if run, _, _ := sys.fleetRelease(ctx, runnerProgram); run.Version != "abc123" {
		t.Fatalf("the runner release changed: %+v", run)
	}
}

// The admin report shows the release of each host, why its last update
// failed, and the release that the hosts must run.
func TestAdminInferenceHostsVersion(t *testing.T) {
	alpha := &reportHost{status: inferenceapi.Status{State: "ready", Model: "qwen", Version: ptr("abc123"),
		UpdateError: ptr("update to def456 failed: not healthy after 3m0s; back on abc123")}}
	beta := &reportHost{status: inferenceapi.Status{State: "off", Model: "gemma"}} // an old host program
	pool, key := hostsEnv(t, map[string]*reportHost{"alpha": alpha, "beta": beta})
	fa := &fakeArtifacts{body: map[string][]byte{}}
	sys, mc, as := adminEnv(t, Config{Admins: []string{"user:admin@example.local"}},
		map[string]map[string]func(context.Context, []byte) ([]byte, error){"ArtifactService": artifactsapi.ArtifactServiceOps(mergingArtifacts{fa})})
	sys.InferenceHosts = &InferenceHosts{Pool: pool, Key: key}
	admin := as("user:admin@example.local")
	r, err := mc.AdminInferenceHosts(admin, magiapi.AdminInferenceHostsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if r.Release != nil {
		t.Fatalf("a release with none set: %q", *r.Release)
	}
	ctx := sys.AsService(context.Background())
	if _, err := sys.putFleetPackage(ctx, inferenceProgram, "def456", "linux", "amd64", []byte("package")); err != nil {
		t.Fatal(err)
	}
	if _, err := sys.setFleetRelease(ctx, inferenceProgram, "def456"); err != nil {
		t.Fatal(err)
	}
	if r, err = mc.AdminInferenceHosts(admin, magiapi.AdminInferenceHostsRequest{}); err != nil {
		t.Fatal(err)
	}
	if deref(r.Release) != "def456" || len(r.Hosts) != 2 {
		t.Fatalf("report %+v", r)
	}
	a, b := r.Hosts[0].Status, r.Hosts[1].Status
	if a == nil || deref(a.Version) != "abc123" || !strings.Contains(deref(a.UpdateError), "update to def456 failed") {
		t.Fatalf("alpha %+v", a)
	}
	if b == nil || b.Version != nil || b.UpdateError != nil {
		t.Fatalf("beta %+v", b)
	}
}

// The merge step builds the inference host packages when the change
// touches the inference host program: its module, a module of lib/ that
// it uses, or the generated client that its command uses.
func TestInferenceChanged(t *testing.T) {
	vars := func(paths ...string) map[string]string {
		var files []map[string]string
		for _, p := range paths {
			files = append(files, map[string]string{"path": p})
		}
		b, _ := json.Marshal(files)
		return map[string]string{"patch.files": string(b)}
	}
	for _, c := range []struct {
		paths []string
		want  bool
	}{
		{[]string{"primitives/inference/host/host.go"}, true},
		{[]string{"magi/compose/x.go", "lib/selfupdate/dir.go"}, true},
		{[]string{"lib/revconn/revconn.go"}, true},
		{[]string{"contracts/inference.csil"}, true},
		{[]string{"primitives/identity/api/types.gen.go"}, true},
		{[]string{"primitives/identity/server/server.go"}, false},
		{[]string{"primitives/inference-other/x.go"}, false},
		{[]string{"magi/compose/inferencehosts.go", "docs/models.md"}, false},
		{nil, false},
	} {
		if got := InferenceChanged(vars(c.paths...)); got != c.want {
			t.Errorf("InferenceChanged(%v) = %v, want %v", c.paths, got, c.want)
		}
	}
	// Each module that primitives/inference builds with is in the list.
	f, err := os.Open("../../primitives/inference/go.mod")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		_, target, ok := strings.Cut(sc.Text(), "=> ../../")
		if !ok {
			_, target, ok = strings.Cut(sc.Text(), "=> ../")
			target = "primitives/" + target
		}
		if !ok {
			continue
		}
		n++
		dir := path.Clean(strings.TrimSpace(target)) + "/"
		if strings.HasPrefix(dir, "primitives/") {
			// A primitive gives only its generated client to a command.
			dir += "api/"
		}
		if !InferenceChanged(vars(dir + "x.go")) {
			t.Errorf("a change of %s does not build the inference host packages", dir)
		}
	}
	if n < 4 {
		t.Fatalf("read %d replace lines of primitives/inference/go.mod", n)
	}
}

func (f *fakeArtifacts) Stat(_ context.Context, r artifactsapi.StatRequest) (artifactsapi.Artifact, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.list {
		if a.Digest == r.Digest {
			return a, nil
		}
	}
	return artifactsapi.Artifact{}, rpc.NotFound("no artifact")
}

// mergingArtifacts keeps one record for each digest, and a put of the
// same body adds its labels, as primitives/artifacts does. The merge step
// and the rollout put the same package body with different labels.
type mergingArtifacts struct{ *fakeArtifacts }

func (f mergingArtifacts) Put(ctx context.Context, r artifactsapi.PutRequest) (artifactsapi.Artifact, error) {
	f.mu.Lock()
	for i, a := range f.list {
		if a.Digest == selfupdate.Digest(r.Body) {
			labels := map[string]string{}
			for k, v := range a.Labels {
				labels[k] = v
			}
			for k, v := range r.Labels {
				labels[k] = v
			}
			f.list[i].Labels = labels
			out := f.list[i]
			f.mu.Unlock()
			return out, nil
		}
	}
	f.mu.Unlock()
	return f.fakeArtifacts.Put(ctx, r)
}
