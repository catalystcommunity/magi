package host

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/inference/api"
)

// fakeFiles is the model file part of the release service of Magi.
type fakeFiles struct {
	api.InferenceReleaseService
	mu    sync.Mutex
	files map[string][]byte // by artifact
	// starts counts the requests for the first part of a file.
	starts int
	// gate, when not nil, holds each part after the first one.
	gate chan struct{}
	// partEnd, when not 0, ends each answer at the next multiple of
	// partEnd, as Magi does at the end of an artifact part.
	partEnd uint64
}

func (f *fakeFiles) GetModelFile(ctx context.Context, req api.HostModelFileRequest) (api.HostModelFileResponse, error) {
	f.mu.Lock()
	body, ok := f.files[req.Artifact]
	if req.Offset == 0 {
		f.starts++
	}
	gate := f.gate
	f.mu.Unlock()
	if !ok {
		return api.HostModelFileResponse{}, rpc.NotFound("no model file %s", req.Artifact)
	}
	if req.Offset > 0 && gate != nil {
		<-gate
	}
	end := min(req.Offset+*req.Length, uint64(len(body)))
	if f.partEnd > 0 {
		end = min(end, (req.Offset/f.partEnd+1)*f.partEnd)
	}
	return api.HostModelFileResponse{Size: uint64(len(body)), Body: body[req.Offset:end]}, nil
}

func (f *fakeFiles) startCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts
}

// downloadHost is a host with the engines "local" and "careful". The model
// file of careful is dir/careful.gguf, and the host gets the files of its
// loads from fakeFiles, through the generated client on the real HTTP
// transport.
func downloadHost(t *testing.T, opts ...func(*Config)) (*env, *api.InferenceClient, *fakeFiles, string) {
	t.Helper()
	dir := t.TempDir()
	e, c := twoEngines(t, append([]func(*Config){fits, func(c *Config) {
		c.Engines[0].File = filepath.Join(dir, "careful.gguf")
	}}, opts...)...)
	f := &fakeFiles{files: map[string][]byte{}}
	rs := &rpc.Server{Verifier: e.h.ver}
	rs.Register("InferenceReleaseService", api.InferenceReleaseServiceOps(f))
	hs := httptest.NewServer(rpc.Mux(rs, nil))
	t.Cleanup(hs.Close)
	e.h.cfg.Artifacts = api.NewInferenceReleaseClient(rpc.NewClient(hs.URL, rpc.StaticToken(e.tok("inference:host"))))
	return e, c, f, filepath.Join(dir, "careful.gguf")
}

// modelFile makes a model file of n bytes, and its load.
func modelFile(t *testing.T, f *fakeFiles, n int) ([]byte, api.LoadFile) {
	t.Helper()
	b := make([]byte, n)
	rand.Read(b)
	sum := sha256.Sum256(b)
	ref := api.LoadFile{Artifact: "sha256:" + hex.EncodeToString(sum[:]), Sha256: hex.EncodeToString(sum[:]), Size: uint64(n)}
	f.mu.Lock()
	f.files[ref.Artifact] = b
	f.mu.Unlock()
	return b, ref
}

// smallParts makes the parts of a download small, so that a file of a
// test has more than one part.
func smallParts(t *testing.T) {
	old := partSize
	partSize = 1024
	t.Cleanup(func() { partSize = old })
}

// noPartFiles checks that no temporary file of a download is left.
func noPartFiles(t *testing.T, path string) {
	t.Helper()
	left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".*.part-*"))
	if len(left) > 0 {
		t.Fatalf("temporary files are left: %v", left)
	}
}

// downloads gives the downloads of the status.
func (e *env) downloads() []api.Download {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	return e.h.statusLocked().Downloads
}

// Magi ends an answer at the end of an artifact part of a model file, so
// an answer can have fewer bytes than the host asked for. The host asks
// again from the end of the answer.
func TestDownloadWithShortAnswers(t *testing.T) {
	smallParts(t)
	e, c, f, path := downloadHost(t)
	f.partEnd = 700
	body, ref := modelFile(t, f, 4000)
	if _, err := c.Load(context.Background(), api.LoadRequest{Model: "careful", File: &ref}); err != nil {
		t.Fatal(err)
	}
	waitEngine(t, e, "careful", "ready")
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(body) {
		t.Fatalf("the file on the disk: %d bytes, %v", len(got), err)
	}
	noPartFiles(t, path)
}

// A load that names a file that is not on the disk gets it, checks it,
// and then starts the engine.
func TestLoadDownloadsAMissingFile(t *testing.T) {
	smallParts(t)
	e, c, f, path := downloadHost(t)
	body, ref := modelFile(t, f, 4000)
	st, err := c.Load(context.Background(), api.LoadRequest{Model: "careful", File: &ref})
	if err != nil {
		t.Fatal(err)
	}
	if st.Engines[1].State != "starting" || len(st.Downloads) != 1 || st.Downloads[0].Path != path || st.Downloads[0].Total != 4000 ||
		st.Downloads[0].Sha256 != ref.Sha256 || strings.Join(st.Downloads[0].Models, ",") != "careful" {
		t.Fatalf("load with a download = %+v", st)
	}
	waitEngine(t, e, "careful", "ready")
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(body) {
		t.Fatalf("the file on the disk: %d bytes, %v", len(got), err)
	}
	noPartFiles(t, path)
	if len(e.downloads()) != 0 {
		t.Fatalf("downloads after the end: %+v", e.downloads())
	}
	// The host knows the hash: it does not hash the file again.
	if sum, ok := e.h.files.hashOf(path); !ok || sum != ref.Sha256 {
		t.Fatalf("hash of the downloaded file = %q %v", sum, ok)
	}
	if code, _, model := e.ask(t, "careful", ""); code != 200 || model != "careful" {
		t.Fatalf("engine after the download: %d %s", code, model)
	}
	// The file is there now: a second load gets nothing.
	e.advance(time.Hour)
	e.h.check(context.Background())
	waitEngine(t, e, "careful", "off")
	if _, err := c.Load(context.Background(), api.LoadRequest{Model: "careful", File: &ref}); err != nil {
		t.Fatal(err)
	}
	waitEngine(t, e, "careful", "ready")
	if n := f.startCount(); n != 1 {
		t.Fatalf("%d downloads, want 1", n)
	}
}

// A file with a wrong sha256 is deleted, and the engine does not start.
func TestDownloadWithAWrongHash(t *testing.T) {
	smallParts(t)
	e, c, f, path := downloadHost(t)
	_, ref := modelFile(t, f, 3000)
	got := ref.Sha256
	ref.Sha256 = strings.Repeat("0", 64)
	if _, err := c.Load(context.Background(), api.LoadRequest{Model: "careful", File: &ref}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 600 && len(e.downloads()) > 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	es := e.engine("careful")
	want := "download of " + path + ": the file has sha256 " + got + ", and the load names " + ref.Sha256 + "; the host deleted it"
	if es.State != "off" || deref(es.Reason) != want || es.HoldUntilMs != nil {
		t.Fatalf("engine after a wrong hash: %+v", es)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the file with the wrong hash is there: %v", err)
	}
	noPartFiles(t, path)
	if code, kind, _ := e.ask(t, "careful", ""); code != 503 || kind != "not_loaded" {
		t.Fatalf("a request after a wrong hash: %d %s", code, kind)
	}
}

// Two loads of the same file share one download. The status shows the
// bytes that the host has.
func TestTwoLoadsShareOneDownload(t *testing.T) {
	smallParts(t)
	e, c, f, path := downloadHost(t)
	f.gate = make(chan struct{})
	body, ref := modelFile(t, f, 4096)
	ctx := context.Background()
	if _, err := c.Load(ctx, api.LoadRequest{Model: "careful", File: &ref}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 600 && (len(e.downloads()) == 0 || e.downloads()[0].Done == 0); i++ {
		time.Sleep(10 * time.Millisecond)
	}
	st, err := c.Load(ctx, api.LoadRequest{Model: "careful", File: &ref})
	if err != nil || len(st.Downloads) != 1 || st.Downloads[0].Done != 1024 || st.Downloads[0].Total != 4096 {
		t.Fatalf("second load = %+v, %v", st.Downloads, err)
	}
	// A different file for the same path waits for no download.
	other := ref
	other.Sha256 = strings.Repeat("1", 64)
	if _, err := c.Load(ctx, api.LoadRequest{Model: "careful", File: &other}); rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), "the host gets a different file to "+path) {
		t.Fatalf("load of a different file to the same path: %v", err)
	}
	close(f.gate)
	waitEngine(t, e, "careful", "ready")
	if n := f.startCount(); n != 1 {
		t.Fatalf("%d downloads, want 1", n)
	}
	if got, _ := os.ReadFile(path); string(got) != string(body) {
		t.Fatal("the file on the disk is not the file of the load")
	}
}

// A download must leave the minimum of free disk.
func TestDownloadKeepsTheFreeDisk(t *testing.T) {
	e, c, f, path := downloadHost(t, func(c *Config) { c.MinFreeDiskMiB = 1 })
	e.h.diskFree = func(string) (uint64, error) { return 3 << 20, nil }
	_, ref := modelFile(t, f, 2<<20+1)
	_, err := c.Load(context.Background(), api.LoadRequest{Model: "careful", File: &ref})
	want := "no_disk: " + path + " needs 2 MiB, and " + filepath.Dir(path) + " has 3 MiB free; the host keeps 1 MiB free (min_free_disk_mib)"
	if rpc.CodeOf(err) != 503 || !strings.Contains(err.Error(), want) {
		t.Fatalf("load with too little disk: %v", err)
	}
	if n := f.startCount(); n != 0 || len(e.downloads()) != 0 || e.engine("careful").State != "off" {
		t.Fatalf("a refused download started: %d requests, %+v", n, e.downloads())
	}
	// A file that leaves the minimum exactly is fine.
	_, ref = modelFile(t, f, 2<<20)
	if _, err := c.Load(context.Background(), api.LoadRequest{Model: "careful", File: &ref}); err != nil {
		t.Fatal(err)
	}
	waitEngine(t, e, "careful", "ready")
}

// A file that is on the disk stays: the host does not get it, and it does
// not replace a file of a different size.
func TestLoadOfAFileThatIsThere(t *testing.T) {
	e, c, f, path := downloadHost(t)
	body, ref := modelFile(t, f, 100)
	if err := os.WriteFile(path, body[:50], 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := c.Load(context.Background(), api.LoadRequest{Model: "careful", File: &ref})
	if rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), path+" is on the disk with 50 bytes, and the load names 100 bytes") {
		t.Fatalf("load with a different file on the disk: %v", err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Load(context.Background(), api.LoadRequest{Model: "careful", File: &ref}); err != nil {
		t.Fatal(err)
	}
	waitEngine(t, e, "careful", "ready")
	if n := f.startCount(); n != 0 {
		t.Fatalf("the host got a file that it has: %d requests", n)
	}
}

// A load checks the form of its file.
func TestLoadFileForm(t *testing.T) {
	_, c, _, _ := downloadHost(t)
	for _, bad := range []api.LoadFile{
		{Sha256: strings.Repeat("a", 64), Size: 1},
		{Artifact: "sha256:x", Sha256: strings.Repeat("a", 64)},
		{Artifact: "sha256:x", Sha256: strings.Repeat("A", 64), Size: 1},
	} {
		if _, err := c.Load(context.Background(), api.LoadRequest{Model: "careful", File: &bad}); rpc.CodeOf(err) != 400 {
			t.Fatalf("load with file %+v: %v", bad, err)
		}
	}
}

// The model file of an engine is file, else the file after -m or --model.
func TestModelFileOfAnEngine(t *testing.T) {
	abs := func(p string) string { a, _ := filepath.Abs(p); return a }
	for _, c := range []struct {
		e    Engine
		want string
	}{
		{Engine{Command: []string{"llama-server", "-m", "a.gguf", "--port", "1"}}, abs("a.gguf")},
		{Engine{Command: []string{"llama-server", "--model=b.gguf"}}, abs("b.gguf")},
		{Engine{Command: []string{"llama-server", "-m", "a.gguf"}, File: "/models/c.gguf"}, abs("/models/c.gguf")},
		{Engine{Command: []string{"llama-server", "--lora", "x.gguf"}}, ""},
	} {
		if got := c.e.modelFile(); got != c.want {
			t.Errorf("modelFile(%v) = %q, want %q", c.e.Command, got, c.want)
		}
	}
}
