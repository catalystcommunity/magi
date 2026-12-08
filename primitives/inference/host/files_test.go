package host

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/inference/api"
)

// writeGGUF writes a small GGUF file. With typ, the header has general.type
// after a string and an array, so that the reader skips both. body makes
// files of different sizes and sums.
func writeGGUF(t *testing.T, path, typ, body string) {
	t.Helper()
	var b []byte
	u32 := func(v uint32) { b = binary.LittleEndian.AppendUint32(b, v) }
	u64 := func(v uint64) { b = binary.LittleEndian.AppendUint64(b, v) }
	str := func(s string) { u64(uint64(len(s))); b = append(b, s...) }
	kv := uint64(2)
	if typ != "" {
		kv = 3
	}
	b = append(b, "GGUF"...)
	u32(3)
	u64(0)
	u64(kv)
	str("general.architecture")
	u32(ggufString)
	str("llama")
	str("tokenizer.ggml.scores")
	u32(ggufArray)
	u32(6) // float32
	u64(3)
	u32(0)
	u32(0)
	u32(0)
	if typ != "" {
		str("general.type")
		u32(ggufString)
		str(typ)
	}
	b = append(b, body...)
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// sumOf is the sha256 of the content of a file.
func sumOf(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func sizeOf(t *testing.T, path string) uint64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(fi.Size())
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// counted makes m count its hashes. The real hash runs.
func counted(m *modelFiles) *[]string {
	var calls []string
	m.hash = func(ctx context.Context, p string) (string, error) {
		calls = append(calls, filepath.Base(p))
		return sha256File(ctx, p)
	}
	return &calls
}

// byPath gives the report by path, and fails when it has not n files.
func byPath(t *testing.T, r []api.ModelFile, n int) map[string]api.ModelFile {
	t.Helper()
	out := map[string]api.ModelFile{}
	for _, f := range r {
		out[f.Path] = f
	}
	if len(r) != n || len(out) != n {
		t.Fatalf("report has %d files, want %d: %+v", len(r), n, r)
	}
	return out
}

// modelTree makes the model files of TestModelFilesHashOnce: two engines
// that name files, and a model directory of the config.
func modelTree(t *testing.T) (root string, engines []Engine) {
	root = t.TempDir()
	models, extra := filepath.Join(root, "models"), filepath.Join(root, "extra")
	writeFile(t, filepath.Join(models, "readme.txt"), "not a model")
	writeFile(t, filepath.Join(models, "next.gguf.part"), "a download")
	writeGGUF(t, filepath.Join(models, "base.gguf"), "model", "base weights")
	writeGGUF(t, filepath.Join(models, "notes-lora.gguf"), "", "notes adapter")
	writeFile(t, filepath.Join(models, "qwen", "model.safetensors"), "qwen weights")
	writeFile(t, filepath.Join(models, "qwen", "config.json"), `{"model_type":"qwen3"}`)
	writeFile(t, filepath.Join(extra, "other.gguf"), "")
	writeGGUF(t, filepath.Join(extra, "other.gguf"), "adapter", "other adapter")
	engines = []Engine{
		{Command: []string{"llama-server", "-m", filepath.Join(models, "base.gguf"), "--lora", filepath.Join(models, "notes-lora.gguf"),
			"--lora-init-without-apply", "--port", "18091"}, Model: "base"},
		{Command: []string{"vllm", "serve", "--model=" + filepath.Join(models, "qwen")}, Model: "qwen"},
		{Command: []string{"llama-server", "-m", filepath.Join(models, "base.gguf"), "--port", "18092"}, Model: "base-long"},
	}
	return root, engines
}

// The host reports each model file with its format, size, sha256, and
// engines. It hashes each file one time: a second start reads the cache,
// and a file that changed is hashed again.
func TestModelFilesHashOnce(t *testing.T) {
	root, engines := modelTree(t)
	models, extra := filepath.Join(root, "models"), filepath.Join(root, "extra")
	cache := filepath.Join(root, "state", "model-files.json")
	os.MkdirAll(filepath.Dir(cache), 0o700)
	ctx := context.Background()

	m := newModelFiles(engines, []string{extra}, cache, quietLog())
	calls := counted(m)
	m.pass(ctx)
	if len(*calls) != 5 {
		t.Fatalf("first start hashed %v, want the 5 files", *calls)
	}
	first := m.Report()
	got := byPath(t, first, 4)
	qwenLines := fmt.Sprintf("%s  config.json\n%s  model.safetensors\n",
		sumOf(t, filepath.Join(models, "qwen", "config.json")), sumOf(t, filepath.Join(models, "qwen", "model.safetensors")))
	qwenSum := sha256.Sum256([]byte(qwenLines))
	want := map[string]api.ModelFile{
		"base.gguf": {Dir: models, Path: "base.gguf", Format: "gguf", State: "hashed", Engines: []string{"base", "base-long"},
			Size: sizeOf(t, filepath.Join(models, "base.gguf")), Sha256: ptr(sumOf(t, filepath.Join(models, "base.gguf")))},
		"notes-lora.gguf": {Dir: models, Path: "notes-lora.gguf", Format: "adapter-gguf", State: "hashed", Engines: []string{"base"},
			Size: sizeOf(t, filepath.Join(models, "notes-lora.gguf")), Sha256: ptr(sumOf(t, filepath.Join(models, "notes-lora.gguf")))},
		"qwen": {Dir: models, Path: "qwen", Format: "safetensors", State: "hashed", Engines: []string{"qwen"},
			Size:   sizeOf(t, filepath.Join(models, "qwen", "config.json")) + sizeOf(t, filepath.Join(models, "qwen", "model.safetensors")),
			Sha256: ptr(hex.EncodeToString(qwenSum[:]))},
		"other.gguf": {Dir: extra, Path: "other.gguf", Format: "adapter-gguf", State: "hashed", Engines: []string{},
			Size: sizeOf(t, filepath.Join(extra, "other.gguf")), Sha256: ptr(sumOf(t, filepath.Join(extra, "other.gguf")))},
	}
	for p, w := range want {
		if !reflect.DeepEqual(got[p], w) {
			t.Errorf("%s:\n got %+v\nwant %+v", p, got[p], w)
		}
	}

	// A second start: the cache has each hash.
	m = newModelFiles(engines, []string{extra}, cache, quietLog())
	calls = counted(m)
	m.pass(ctx)
	if len(*calls) != 0 {
		t.Fatalf("second start hashed %v, want no hash", *calls)
	}
	if !reflect.DeepEqual(m.Report(), first) {
		t.Fatalf("second start report:\n got %+v\nwant %+v", m.Report(), first)
	}

	// A new content, and a new time with the same size: both hash again.
	writeGGUF(t, filepath.Join(extra, "other.gguf"), "adapter", "other adapter, version 2")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(models, "base.gguf"), later, later); err != nil {
		t.Fatal(err)
	}
	m = newModelFiles(engines, []string{extra}, cache, quietLog())
	calls = counted(m)
	m.pass(ctx)
	if strings.Join(*calls, ",") != "base.gguf,other.gguf" {
		t.Fatalf("after a change hashed %v, want base.gguf,other.gguf", *calls)
	}
	got = byPath(t, m.Report(), 4)
	if o := got["other.gguf"]; *o.Sha256 != sumOf(t, filepath.Join(extra, "other.gguf")) || o.Size != sizeOf(t, filepath.Join(extra, "other.gguf")) {
		t.Fatalf("changed file: %+v", o)
	}
}

// A file that changes while the host hashes it is hashed again. A file
// that does not stop to change stays "hashing" until the next scan.
func TestModelFilesChangeWhileHashed(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.gguf")
	writeGGUF(t, path, "", "first")
	engines := []Engine{{Command: []string{"llama-server", "-m", path}, Model: "a"}}
	m := newModelFiles(engines, nil, "", quietLog())
	n := 0
	m.hash = func(ctx context.Context, p string) (string, error) {
		n++
		sum, err := sha256File(ctx, p)
		if n == 1 {
			// The download goes on while the host reads the file.
			writeGGUF(t, path, "", "first and more")
		}
		return sum, err
	}
	m.pass(context.Background())
	got := byPath(t, m.Report(), 1)["a.gguf"]
	if n != 2 || got.State != "hashed" || *got.Sha256 != sumOf(t, path) || got.Size != sizeOf(t, path) {
		t.Fatalf("after %d hashes: %+v, want 2 hashes and the sum of the new content", n, got)
	}

	n = 0
	m = newModelFiles(engines, nil, "", quietLog())
	m.hash = func(ctx context.Context, p string) (string, error) {
		n++
		writeGGUF(t, path, "", strings.Repeat("x", n))
		return "", nil
	}
	m.pass(context.Background())
	got = byPath(t, m.Report(), 1)["a.gguf"]
	if n != hashTries || got.State != "hashing" || got.Sha256 != nil {
		t.Fatalf("after %d hashes: %+v, want %d hashes and the state hashing", n, got, hashTries)
	}
}

// A file that the host cannot read has the state "error" and the error.
// The host does not try it again until it changes.
func TestModelFilesHashError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.gguf")
	writeGGUF(t, path, "", "weights")
	m := newModelFiles(nil, []string{dir}, "", quietLog())
	n := 0
	m.hash = func(context.Context, string) (string, error) { n++; return "", errors.New("read error on the disk") }
	m.pass(context.Background())
	m.pass(context.Background())
	got := byPath(t, m.Report(), 1)["a.gguf"]
	if n != 1 || got.State != "error" || got.Error == nil || !strings.Contains(*got.Error, "read error on the disk") || got.Sha256 != nil {
		t.Fatalf("after %d hashes: %+v", n, got)
	}
}

// A status with detail does not wait for a hash: while the host hashes a
// file, the status has the file with the state "hashing".
func TestStatusDoesNotWaitForAHash(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.gguf")
	writeGGUF(t, path, "", "twenty gigabytes")
	pub, priv, _ := ed25519.GenerateKey(nil)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	h := New(Config{Engine: Engine{Command: []string{os.Args[0], "-m", path}, Port: freePort(t), Model: "local"},
		Rules: DefaultRules(), Interval: time.Hour, HashCache: filepath.Join(dir, "model-files.json")}, &fakeSampler{}, ver, quietLog())
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.files.hash = func(ctx context.Context, p string) (string, error) {
		once.Do(func() { close(started) })
		select {
		case <-release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return sha256File(ctx, p)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the host did not start to hash")
	}

	rs := &rpc.Server{Verifier: ver}
	rs.Register("InferenceService", api.InferenceServiceOps(h))
	hs := httptest.NewServer(rpc.Mux(rs, nil))
	t.Cleanup(hs.Close)
	tok, err := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{Scope}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	c := api.NewInferenceClient(rpc.NewClient(hs.URL, rpc.StaticToken(tok)))
	sctx, scancel := context.WithTimeout(ctx, 2*time.Second)
	defer scancel()
	st, err := c.Status(sctx, api.StatusRequest{Detail: ptr(true)})
	if err != nil {
		t.Fatalf("status while the host hashes: %v", err)
	}
	if len(st.ModelFiles) != 1 || st.ModelFiles[0].State != "hashing" || st.ModelFiles[0].Sha256 != nil || st.ModelFiles[0].Path != "big.gguf" {
		t.Fatalf("model files while the host hashes: %+v", st.ModelFiles)
	}
	plain, err := c.Status(sctx, api.StatusRequest{})
	if err != nil || plain.ModelFiles != nil {
		t.Fatalf("status without detail: %+v, %v", plain, err)
	}

	close(release)
	for i := 0; ; i++ {
		st, err = c.Status(ctx, api.StatusRequest{Detail: ptr(true)})
		if err == nil && len(st.ModelFiles) == 1 && st.ModelFiles[0].State == "hashed" {
			break
		}
		if i == 200 {
			t.Fatalf("the hash did not come: %+v, %v", st.ModelFiles, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if *st.ModelFiles[0].Sha256 != sumOf(t, path) || strings.Join(st.ModelFiles[0].Engines, ",") != "local" {
		t.Fatalf("model file after the hash: %+v", st.ModelFiles[0])
	}
}
