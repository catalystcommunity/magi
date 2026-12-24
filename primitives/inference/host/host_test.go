package host

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/inference/api"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/authntest"
)

// The test binary is also the fake engine.
func TestMain(m *testing.M) {
	if dir := os.Getenv("FAKE_NVIDIA_SMI"); dir != "" && len(os.Args) > 1 {
		// The test binary is also nvidia-smi: it prints the file of the
		// query (measure_test.go).
		for flag, file := range map[string]string{"--query-gpu=": "gpus.csv", "--query-compute-apps=": "apps.csv"} {
			if strings.HasPrefix(os.Args[1], flag) {
				b, err := os.ReadFile(filepath.Join(dir, file))
				if err != nil {
					os.Exit(1)
				}
				os.Stdout.Write(b)
				os.Exit(0)
			}
		}
	}
	port, name := os.Getenv("FAKE_ENGINE_PORT"), "local"
	if len(os.Args) == 4 && os.Args[1] == "fake-engine" {
		// A second engine of a host: its own port and model name.
		port, name = os.Args[2], os.Args[3]
	}
	if port != "" {
		http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {})
		http.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			if strings.Contains(string(b), "slow") {
				time.Sleep(600 * time.Millisecond)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"model":%q,"echo":%q,"auth":%q}`, name, b, r.Header.Get("Authorization"))
		})
		fakeDecideEngine()
		fakeHeadEngine()
		// A restart uses the port of the engine that the host just stopped,
		// and on a loaded machine that process can still hold it.
		for i := 0; i < 100; i++ {
			if l, err := net.Listen("tcp", "127.0.0.1:"+port); err == nil {
				http.Serve(l, nil)
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type fakeSampler struct {
	mu sync.Mutex
	s  Sample
	// by gives the sample for the engine processes when it is set.
	by func(pids []int) Sample
}

func (f *fakeSampler) Sample(_ context.Context, pids []int) Sample {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.by != nil {
		return f.by(pids)
	}
	return f.s
}

func (f *fakeSampler) setBy(by func(pids []int) Sample) { f.mu.Lock(); f.by = by; f.mu.Unlock() }

func (f *fakeSampler) set(s Sample) { f.mu.Lock(); f.s = s; f.mu.Unlock() }

// freePort returns a free port for the fake engine, below the ephemeral
// range (32768 and up on Linux, 49152 and up on macOS). A port that the
// kernel gave for ":0" can go to another test before the engine binds it,
// which happens on a loaded machine.
func freePort(t *testing.T) int {
	for i := 0; i < 200; i++ {
		port := 20000 + rand.IntN(12000)
		if l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); err == nil {
			l.Close()
			return port
		}
	}
	t.Fatal("no free port")
	return 0
}

type env struct {
	h         *Host
	s         *fakeSampler
	srv       *httptest.Server
	tok       func(scopes ...string) string
	iss       *authntest.Issuer
	now       time.Time
	mu        sync.Mutex
	stop      context.CancelFunc
	releaseMu sync.Mutex
	releaseCh map[string]chan struct{}
	releaseN  int
}

func setup(t *testing.T, startWait time.Duration, opts ...func(*Config)) *env {
	iss := authntest.New(t)
	ver := iss.Verifier(t)
	port := freePort(t)
	os.Setenv("FAKE_ENGINE_PORT", fmt.Sprint(port))
	t.Cleanup(func() { os.Unsetenv("FAKE_ENGINE_PORT") })
	e := &env{s: &fakeSampler{s: Sample{GPUUtil: 0, GPUUsedMiB: 1000, GPUTotalMiB: 16000}}, now: time.Now(), iss: iss}
	rules := DefaultRules()
	rules.QuietFor = Duration(30 * time.Second)
	cfg := Config{
		Engine: Engine{Command: []string{os.Args[0]}, Port: port, Model: "local"}, Rules: rules,
		IdleStop: 10 * time.Minute, StartWait: startWait, Interval: time.Hour,
	}
	for _, o := range opts {
		o(&cfg)
	}
	e.h = New(cfg, e.s, ver, slog.New(slog.NewTextHandler(io.Discard, nil)))
	e.h.now = func() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.now }
	ctx, cancel := context.WithCancel(context.Background())
	e.stop = cancel
	done := make(chan struct{})
	go func() { e.h.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done; time.Sleep(100 * time.Millisecond) })
	e.releaseCh = make(map[string]chan struct{})
	openAI := e.h.OpenAI()
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		openAI.ServeHTTP(w, r)
		key := r.Header.Get("X-Release-Key")
		if key != "" {
			e.releaseMu.Lock()
			done := e.releaseCh[key]
			delete(e.releaseCh, key)
			e.releaseMu.Unlock()
			if done != nil {
				close(done)
			}
		}
	}))
	t.Cleanup(e.srv.Close)
	e.tok = func(scopes ...string) string {
		tok, err := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: scopes}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	return e
}

// releaseSignal creates a per-request release signal. The caller sets the
// X-Release-Key header to the returned key, and waits on the returned
// channel after reading the response body.
func (e *env) releaseSignal(t *testing.T) (key string, done chan struct{}) {
	t.Helper()
	done = make(chan struct{})
	e.releaseMu.Lock()
	// A count, not a time: two requests can start in the same moment.
	e.releaseN++
	key = fmt.Sprint(e.releaseN)
	e.releaseCh[key] = done
	e.releaseMu.Unlock()
	return key, done
}

func (e *env) advance(d time.Duration) { e.mu.Lock(); e.now = e.now.Add(d); e.mu.Unlock() }

func (e *env) chat(t *testing.T, tok string) (int, string, string) {
	t.Helper()
	key, done := e.releaseSignal(t)
	req, _ := http.NewRequest("POST", e.srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"local"}`))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("X-Release-Key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		// Errorf, not Fatal: a test calls the helpers from a second
		// goroutine too, and Fatal must come from the goroutine of the test.
		t.Errorf("chat: the handler did not end its request within 2 seconds")
	}
	var out struct {
		Error struct{ Type string } `json:"error"`
	}
	json.Unmarshal(b, &out)
	return resp.StatusCode, out.Error.Type, string(b)
}

func (e *env) state() string {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	return e.h.statusLocked().State
}

func (e *env) inFlight() int {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	return e.h.inFlight
}

func waitState(t *testing.T, e *env, want string) {
	t.Helper()
	for i := 0; i < 600; i++ { // 30 s: the fake engine starts slowly on a loaded machine
		if e.state() == want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("state %s, want %s", e.state(), want)
}

// The host serves only Magi: a linkchain token of service:magi with
// inference:use. No token and a magi1 token get 401. A token of another
// subject, also with the scope, and a token without the scope get 403. The
// same holds for the OpenAI API and for InferenceService through the HTTP
// transport.
func TestAuth(t *testing.T) {
	e := setup(t, 0)
	other := e.iss.Token(t, "service:other", Scope)
	runner := e.iss.Token(t, "runner:box", Scope)
	magi1 := authntest.Magi1("service:magi", Scope)
	for name, c := range map[string]struct {
		tok  string
		want int
	}{
		"no token":      {"", 401},
		"magi1 token":   {magi1, 401},
		"no scope":      {e.tok("other:scope"), 403},
		"other service": {other, 403},
		"a runner":      {runner, 403},
	} {
		if code, _, _ := e.chat(t, c.tok); code != c.want {
			t.Errorf("%s: %d, want %d", name, code, c.want)
		}
	}
	if e.state() != "off" {
		t.Fatalf("refused requests must not start the engine: %s", e.state())
	}
	rs := &rpc.Server{Verifier: e.h.ver}
	rs.Register("InferenceService", api.InferenceServiceOps(e.h))
	hs := httptest.NewServer(rpc.Mux(rs, nil))
	t.Cleanup(hs.Close)
	status := func(tok string) error {
		_, err := api.NewInferenceClient(rpc.NewClient(hs.URL, rpc.StaticToken(tok))).Status(context.Background(), api.StatusRequest{})
		return err
	}
	if err := status(e.tok(Scope)); err != nil {
		t.Fatalf("the token of Magi: %v", err)
	}
	for name, c := range map[string]struct {
		tok  string
		want int
	}{
		"magi1 token":   {magi1, 401},
		"other service": {other, 403},
		"no scope":      {e.tok("other:scope"), 403},
	} {
		if err := status(c.tok); rpc.CodeOf(err) != c.want {
			t.Errorf("status, %s: %v, want %d", name, err, c.want)
		}
	}
}

func TestColdStartThenServe(t *testing.T) {
	e := setup(t, 0)
	tok := e.tok(Scope)
	if code, kind, _ := e.chat(t, tok); code != 503 || kind != "warming" {
		t.Fatalf("cold: %d %s", code, kind)
	}
	waitState(t, e, "ready")
	code, _, body := e.chat(t, tok)
	if code != 200 || !strings.Contains(body, `"auth":""`) {
		t.Fatalf("ready: %d %s (the caller's token must not reach the engine)", code, body)
	}
	// Idle stop.
	e.advance(11 * time.Minute)
	e.h.check(context.Background())
	waitState(t, e, "off")
}

func TestWaitForColdStart(t *testing.T) {
	e := setup(t, 20*time.Second)
	if code, _, body := e.chat(t, e.tok(Scope)); code != 200 {
		t.Fatalf("waited start: %d %s", code, body)
	}
}

func TestBusyMachineYields(t *testing.T) {
	e := setup(t, 20*time.Second)
	tok := e.tok(Scope)
	if code, _, _ := e.chat(t, tok); code != 200 {
		t.Fatal("first request")
	}
	// A compile starts: the idle engine stops and new work is refused.
	e.s.set(Sample{CPULoad: 0.1, GPUUtil: 0, GPUUsedMiB: 7000, GPUTotalMiB: 16000, Processes: []string{"bash", "rustc"}})
	e.h.check(context.Background())
	waitState(t, e, "busy")
	if code, kind, _ := e.chat(t, tok); code != 503 || kind != "host_busy" {
		t.Fatalf("busy: %d %s", code, kind)
	}
	// Quiet again, but not for long enough.
	e.s.set(Sample{GPUUtil: 0, GPUUsedMiB: 1000, GPUTotalMiB: 16000})
	e.h.check(context.Background())
	e.advance(10 * time.Second)
	e.h.check(context.Background())
	if e.state() != "busy" {
		t.Fatalf("quiet too soon: %s", e.state())
	}
	e.advance(25 * time.Second)
	e.h.check(context.Background())
	if code, _, body := e.chat(t, tok); code != 200 {
		t.Fatalf("after quiet: %d %s", code, body)
	}
}

// The engine's own GPU use while it loads and just after an answer does not
// make the machine busy. Other GPU use after that does.
func TestOwnGPUUseIsNotBusy(t *testing.T) {
	e := setup(t, 20*time.Second)
	// The first sample of Run must not see the GPU use of the engine with
	// no engine running: that is a busy machine, and the engine does not start.
	waitFirstSample(t, e)
	e.s.set(Sample{GPUUtil: 90, GPUUsedMiB: 9000, GPUTotalMiB: 16000})
	e.h.mu.Lock()
	e.h.startLocked(0)
	e.h.mu.Unlock()
	e.h.check(context.Background()) // loading
	if st := e.state(); st == "busy" || st == "off" {
		t.Fatalf("loading engine stopped: %s", st)
	}
	e.s.set(Sample{GPUUtil: 0, GPUUsedMiB: 9000, GPUTotalMiB: 16000})
	if code, _, body := e.chat(t, e.tok(Scope)); code != 200 {
		t.Fatalf("chat: %d %s", code, body)
	}
	e.s.set(Sample{GPUUtil: 90, GPUUsedMiB: 9000, GPUTotalMiB: 16000})
	e.advance(5 * time.Second)
	e.h.check(context.Background()) // just after the answer
	if st := e.state(); st != "ready" {
		t.Fatalf("after answer: %s", st)
	}
	e.advance(30 * time.Second)
	e.h.check(context.Background()) // someone else uses the GPU
	waitState(t, e, "busy")
}

func TestRules(t *testing.T) {
	r := DefaultRules()
	cases := []struct {
		s               Sample
		running, active bool
		busy            bool
	}{
		{Sample{CPULoad: 0.9, GPUUtil: -1, GPUTotalMiB: -1}, false, false, true},
		{Sample{GPUUtil: 90, GPUUsedMiB: 2000, GPUTotalMiB: 16000}, false, false, true}, // a game
		{Sample{GPUUtil: 90, GPUUsedMiB: 9000, GPUTotalMiB: 16000}, true, true, false},  // the engine itself
		{Sample{GPUUtil: 0, GPUUsedMiB: 12000, GPUTotalMiB: 16000}, false, false, true}, // no room to start
		{Sample{GPUUtil: 0, GPUUsedMiB: 12000, GPUTotalMiB: 16000}, true, false, false}, // the room is the engine's
		{Sample{GPUUtil: -1, GPUUsedMiB: -1, GPUTotalMiB: -1}, false, false, false},     // no GPU data
	}
	for i, c := range cases {
		if got := r.busyReason(c.s, c.running, c.active) != ""; got != c.busy {
			t.Errorf("case %d: busy = %v", i, got)
		}
	}
}

// The status with detail has the facts for a placement: the GPUs, the GPU
// memory of the engine, and the model names. Without detail it has none.
func TestStatusDetail(t *testing.T) {
	e := setup(t, 5*time.Second, func(c *Config) {
		c.Engine.Models = map[string]Variant{"local-notes": {}, "local-decide": {}}
	})
	e.s.set(Sample{GPUUtil: 3, GPUUsedMiB: 9000, GPUTotalMiB: 16000, EngineMiB: map[int]int{4242: 7000}, GPUs: []GPU{
		{Name: "NVIDIA RTX 4080", TotalMiB: 16000, UsedMiB: 9000, Util: 3},
		{Name: "AMD 7480", TotalMiB: 8176, UsedMiB: 7069, Util: -1},
	}})
	e.h.check(context.Background())
	rs := &rpc.Server{Verifier: e.h.ver}
	rs.Register("InferenceService", api.InferenceServiceOps(e.h))
	hs := httptest.NewServer(rpc.Mux(rs, nil))
	t.Cleanup(hs.Close)
	c := api.NewInferenceClient(rpc.NewClient(hs.URL, rpc.StaticToken(e.tok(Scope))))
	ctx := context.Background()
	plain, err := c.Status(ctx, api.StatusRequest{})
	if err != nil || plain.Gpus != nil || plain.Models != nil {
		t.Fatalf("plain status = %+v, %v", plain, err)
	}
	st, err := c.Status(ctx, api.StatusRequest{Detail: ptr(true)})
	if err != nil || len(st.Gpus) != 2 {
		t.Fatalf("status = %+v, %v", st, err)
	}
	if g := st.Gpus[0]; g.Name != "NVIDIA RTX 4080" || *g.TotalMib != 16000 || *g.UsedMib != 9000 || *g.Util != 3 {
		t.Fatalf("first GPU = %+v", g)
	}
	// A value that the host cannot read is absent.
	if g := st.Gpus[1]; *g.TotalMib != 8176 || g.Util != nil {
		t.Fatalf("second GPU = %+v", g)
	}
	if strings.Join(st.Models, ",") != "local,local-decide,local-notes" {
		t.Fatalf("models = %v", st.Models)
	}
	// The engine does not run: its memory is not in the status.
	if st.Engines[0].UsedMib != nil {
		t.Fatalf("engine memory with no engine: %d", *st.Engines[0].UsedMib)
	}
}

// Linux tells the memory of a GPU that has no nvidia-smi.
func TestSysGPUs(t *testing.T) {
	root := t.TempDir()
	card := func(name string, files map[string]string) {
		dir := filepath.Join(root, name, "device")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for f, v := range files {
			os.WriteFile(filepath.Join(dir, f), []byte(v+"\n"), 0o644)
		}
	}
	card("card0", map[string]string{"vendor": "0x1002", "device": "0x7480", "mem_info_vram_total": "8573157376", "mem_info_vram_used": "7412670464", "gpu_busy_percent": "12"})
	card("card0-DP-1", map[string]string{"vendor": "0x1002"})
	card("card1", map[string]string{"vendor": "0x8086", "device": "0x46a6"})
	card("card2", map[string]string{"vendor": "0x10de", "device": "0x2704", "mem_info_vram_total": "1"})
	got := sysGPUs(root)
	want := []GPU{{Name: "AMD 7480", TotalMiB: 8176, UsedMiB: 7069, Util: 12}, {Name: "Intel 46a6", TotalMiB: -1, UsedMiB: -1, Util: -1}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("GPUs = %+v, want %+v", got, want)
	}
	if len(sysGPUs(filepath.Join(root, "none"))) != 0 {
		t.Fatal("a directory that is not there")
	}
}

// gateSampler implements Sampler but blocks the first caller on gate.
type gateSampler struct {
	mu      sync.Mutex
	n       int
	entered chan int
	gate    chan struct{}
}

func (s *gateSampler) Sample(context.Context, []int) Sample {
	s.mu.Lock()
	s.n++
	k := s.n
	s.mu.Unlock()
	s.entered <- k
	if k == 1 {
		<-s.gate
	}
	return Sample{GPUs: []GPU{{Name: fmt.Sprint(k)}}}
}

func TestOneCheckAtATime(t *testing.T) {
	s := &gateSampler{entered: make(chan int, 2), gate: make(chan struct{})}
	h := New(Config{Engine: Engine{Port: 1, Model: "local"}, Rules: DefaultRules()}, s, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx := context.Background()
	done := make(chan struct{}, 2)
	closed := false
	t.Cleanup(func() {
		if !closed {
			close(s.gate)
		}
	})
	go func() { h.check(ctx); done <- struct{}{} }()
	select {
	case <-s.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first check did not enter Sample")
	}
	// Prove checkMu is held (TryLock fails) and mu is not held (TryLock succeeds).
	if h.checkMu.TryLock() {
		h.checkMu.Unlock()
		t.Fatal("checkMu is not held while first check is in Sample")
	}
	if !h.mu.TryLock() {
		t.Fatal("mu is held while first check is in Sample")
	}
	h.mu.Unlock()
	if len(h.sample.GPUs) != 0 {
		t.Fatalf("sample has %d GPUs while first check is blocked", len(h.sample.GPUs))
	}
	// Start the second check only to prove the order of the stored samples.
	go func() { h.check(ctx); done <- struct{}{} }()
	// Release the first check so both can complete.
	closed = true
	close(s.gate)
	select {
	case <-s.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("second check did not enter Sample")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("first check did not finish")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("second check did not finish")
	}
	h.mu.Lock()
	if h.sample.GPUs[0].Name != "2" {
		t.Fatalf("first GPU = %q, want 2", h.sample.GPUs[0].Name)
	}
	h.mu.Unlock()
}
