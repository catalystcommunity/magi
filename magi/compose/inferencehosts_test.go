package compose

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	stdlog "log"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/authntest"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/revconn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	inferenceapi "github.com/catalystcommunity/magi/primitives/inference/api"
)

// reportHost is an inference host that reports its status. A silent host does not answer a status
// until the test ends.
type reportHost struct {
	inferenceapi.InferenceService
	status inferenceapi.Status
	silent chan struct{}
	// raw is the CBOR answer of a status of a host that runs an earlier
	// program; nil answers status with the encoder of this contract.
	raw []byte

	mu     sync.Mutex
	calls  int
	tokens []string // the tokens of the status calls
}

func (f *reportHost) Status(ctx context.Context, req inferenceapi.StatusRequest) (inferenceapi.Status, error) {
	p, _ := rpc.Caller(ctx)
	f.mu.Lock()
	f.calls++
	f.tokens = append(f.tokens, p.Token)
	f.mu.Unlock()
	if req.Detail == nil || !*req.Detail {
		return inferenceapi.Status{}, rpc.Invalid("the admin view needs the detail")
	}
	if f.silent != nil {
		select {
		case <-f.silent:
		case <-ctx.Done():
		}
		return inferenceapi.Status{}, errors.New("no answer")
	}
	return f.status, nil
}

func (f *reportHost) seen() (int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, append([]string{}, f.tokens...)
}

// hostsEnv connects the fake hosts to a pool, as inference hosts connect
// out to Magi (lib/revconn), and gives the token of Magi for the hosts.
func hostsEnv(t *testing.T, hosts map[string]*reportHost) (*revconn.Pool, string) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pool, key, _ := connectHosts(t, nil, slices.Collect(maps.Keys(hosts)), func(name string, ver *authn.Verifier) http.Handler {
		h := hosts[name]
		rs := &rpc.Server{Verifier: ver, Log: log}
		rs.Register("InferenceService", inferenceapi.InferenceServiceOps(h))
		var serve http.Handler = rpc.Mux(rs, nil)
		if h.raw != nil {
			mux := serve
			serve = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/rpc/InferenceService/status" {
					mux.ServeHTTP(w, r)
					return
				}
				h.mu.Lock()
				h.calls++
				h.tokens = append(h.tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
				h.mu.Unlock()
				w.Header().Set("Content-Type", "application/cbor")
				w.Write(h.raw)
			})
		}
		return serve
	})
	// A cleanup runs before the cleanups of connectHosts: a silent host
	// answers, so that its connection can end.
	t.Cleanup(func() {
		for _, h := range hosts {
			if h.silent != nil {
				close(h.silent)
			}
		}
	})
	return pool, key
}

// connectHosts connects a host with the handler of serve for each name to
// a pool, as inference hosts connect out to Magi (lib/revconn). ver checks
// the token of Magi, which connectHosts gives: a token of iss (nil: a new
// issuer) for service:magi with the scopes inference:use and
// models:measure, as the own token of Magi has them. later connects one
// more host and does not wait for it, as a host after a restart of Magi.
func connectHosts(t *testing.T, iss *authntest.Issuer, names []string, serve func(name string, ver *authn.Verifier) http.Handler) (pool *revconn.Pool, key string, later func(name string)) {
	t.Helper()
	if iss == nil {
		iss = authntest.New(t)
	}
	ver := iss.Verifier(t)
	key, err := iss.Issue(authn.Principal{Subject: "service:magi", Scopes: []string{"inference:use", "models:measure"}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	pool = &revconn.Pool{}
	srv := httptest.NewUnstartedServer(pool.Handler(func(r *http.Request) (string, error) {
		name, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer host:")
		if !ok {
			return "", errors.New("a host token is required")
		}
		return name, nil
	}))
	// An agent that dials again while the test ends fails its handshake:
	// no error of the test.
	srv.Config.ErrorLog = stdlog.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	later = func(name string) {
		a := &revconn.Agent{URL: srv.URL + "/connect", Token: func() string { return "host:" + name }, Idle: 2, HTTP: srv.Client()}
		h := serve(name, ver)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { a.Serve(ctx, h); close(done) }()
		t.Cleanup(func() {
			cancel()
			<-done
		})
	}
	for _, name := range names {
		later(name)
	}
	for i := 0; ; i++ {
		n := 0
		for _, a := range pool.Agents() {
			if a.Idle > 0 {
				n++
			}
		}
		if n == len(names) {
			break
		}
		if i == 500 {
			t.Fatalf("the hosts did not connect: %+v", pool.Agents())
		}
		time.Sleep(10 * time.Millisecond)
	}
	return pool, key, later
}

// An admin gets the report of each host. Magi asks the hosts at the same
// time: two hosts that do not answer cost one wait of 3 s, and each is in
// the answer with its error.
func TestAdminInferenceHosts(t *testing.T) {
	alpha := &reportHost{status: inferenceapi.Status{State: "ready", Model: "qwen", InFlight: 1,
		Gpus:   []inferenceapi.Gpu{{Name: "NVIDIA RTX 4080", TotalMib: ptr(uint64(16000)), UsedMib: ptr(uint64(9000))}},
		Models: []string{"qwen", "qwen-notes"},
		Engines: []inferenceapi.EngineStatus{
			{Model: "qwen", Models: []string{"qwen", "qwen-notes"}, State: "ready", Port: 18091, InFlight: 1, UsedMib: ptr(uint64(7000)), UsedMeasure: ptr("gpu_used"), NeedMib: ptr(uint64(7000))},
			{Model: "gemma", Models: []string{"gemma"}, State: "starting", Port: 18092, NeedMib: ptr(uint64(6000)), HoldUntilMs: ptr(uint64(1770000900000))},
		},
		Downloads: []inferenceapi.Download{{Artifact: "sha256:cd34", Sha256: "cd34", Path: "/models/gemma.gguf", Done: 1 << 30, Total: 8 << 30, Models: []string{"gemma"}}},
		ModelFiles: []inferenceapi.ModelFile{
			{Dir: "/models", Path: "qwen.gguf", Size: 20 << 30, Format: "gguf", State: "hashed", Sha256: ptr("ab12"), Engines: []string{"qwen"}},
			{Dir: "/models", Path: "gemma.gguf", Size: 8 << 30, Format: "gguf", State: "hashing", Engines: []string{"gemma"}},
		}}}
	beta := &reportHost{silent: make(chan struct{})}
	gamma := &reportHost{silent: make(chan struct{})}
	pool, key := hostsEnv(t, map[string]*reportHost{"alpha": alpha, "beta": beta, "gamma": gamma})
	sys, mc, as := adminEnv(t, Config{Admins: []string{"user:admin@example.local"}}, nil)
	sys.InferenceHosts = &InferenceHosts{Pool: pool, Token: tokens.Static(key)}

	admin := as("user:admin@example.local")
	start := time.Now()
	r, err := mc.AdminInferenceHosts(admin, magiapi.AdminInferenceHostsRequest{})
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if took < inferenceHostWait || took >= 2*inferenceHostWait {
		t.Fatalf("the answer took %s, want the wait of one host (%s)", took, inferenceHostWait)
	}
	if len(r.Hosts) != 3 {
		t.Fatalf("hosts %+v, want 3", r.Hosts)
	}
	a := r.Hosts[0]
	if a.Name != "alpha" || !a.Connected || a.Error != nil || a.Status == nil || a.SeenMs == 0 || a.AtMs < a.SeenMs {
		t.Fatalf("alpha %+v", a)
	}
	st := *a.Status
	if st.State != "ready" || st.Model != "qwen" || st.InFlight != 1 || len(st.Engines) != 2 || strings.Join(st.Models, ",") != "qwen,qwen-notes" {
		t.Fatalf("alpha status %+v", st)
	}
	if e := st.Engines[0]; e.Model != "qwen" || e.State != "ready" || e.Port != 18091 || e.InFlight != 1 || *e.UsedMib != 7000 || strings.Join(e.Models, ",") != "qwen,qwen-notes" {
		t.Fatalf("first engine %+v", e)
	}
	// How the host measured the memory of the engine.
	if m := st.Engines[0].UsedMeasure; m == nil || *m != "gpu_used" {
		t.Fatalf("measure of the first engine %v", m)
	}
	if e := st.Engines[1]; e.Model != "gemma" || e.State != "starting" || *e.NeedMib != 6000 || e.UsedMib != nil || *e.HoldUntilMs != 1770000900000 {
		t.Fatalf("second engine %+v", e)
	}
	if len(st.Downloads) != 1 || st.Downloads[0].Path != "/models/gemma.gguf" || st.Downloads[0].Done != 1<<30 || st.Downloads[0].Total != 8<<30 || st.Downloads[0].Models[0] != "gemma" {
		t.Fatalf("alpha downloads %+v", st.Downloads)
	}
	if len(st.Gpus) != 1 || st.Gpus[0].Name != "NVIDIA RTX 4080" || *st.Gpus[0].TotalMib != 16000 || *st.Gpus[0].UsedMib != 9000 || st.Gpus[0].Util != nil {
		t.Fatalf("alpha GPUs %+v", st.Gpus)
	}
	if len(st.ModelFiles) != 2 {
		t.Fatalf("alpha model files %+v", st.ModelFiles)
	}
	if f := st.ModelFiles[0]; f.Path != "qwen.gguf" || f.Dir != "/models" || f.Size != 20<<30 || f.State != "hashed" || *f.Sha256 != "ab12" || f.Engines[0] != "qwen" {
		t.Fatalf("first model file %+v", f)
	}
	if f := st.ModelFiles[1]; f.State != "hashing" || f.Sha256 != nil {
		t.Fatalf("second model file %+v", f)
	}
	for i, name := range []string{"beta", "gamma"} {
		h := r.Hosts[i+1]
		if h.Name != name || !h.Connected || h.Status != nil || h.Error == nil || !strings.Contains(*h.Error, "deadline exceeded") || h.AtMs == 0 {
			t.Fatalf("%s %+v, want the error of the wait", name, h)
		}
	}
	// The hosts get the key of Magi, not the token of the admin.
	if n, toks := alpha.seen(); n != 1 || toks[0] != key {
		t.Fatalf("alpha saw %d calls with %v", n, toks)
	}
}

// A host program from before more engines at once has no engine list:
// the admin view shows its model as its one engine.
func TestAdminInferenceStatusOneEngine(t *testing.T) {
	st := adminInferenceStatus(inferenceapi.Status{State: "off", Model: "gemma"})
	if len(st.Engines) != 1 || st.Engines[0].Model != "gemma" || st.Engines[0].State != "off" || st.Gpus == nil || st.Models == nil || st.ModelFiles == nil || st.Downloads == nil {
		t.Fatalf("status %+v", st)
	}
}

// kv is an entry of a CBOR map of cborOf.
type kv struct {
	k string
	v any
}

// cborOf encodes text, uint64, lists, and maps ([]kv) by hand: the status
// of an earlier host program must not come from the encoder of this
// contract.
func cborOf(v any) []byte {
	head := func(major byte, n uint64) []byte {
		switch {
		case n < 24:
			return []byte{major<<5 | byte(n)}
		case n < 1<<8:
			return []byte{major<<5 | 24, byte(n)}
		case n < 1<<16:
			return []byte{major<<5 | 25, byte(n >> 8), byte(n)}
		default:
			return binary.BigEndian.AppendUint64([]byte{major<<5 | 27}, n)
		}
	}
	switch x := v.(type) {
	case uint64:
		return head(0, x)
	case string:
		return append(head(3, uint64(len(x))), x...)
	case []any:
		out := head(4, uint64(len(x)))
		for _, e := range x {
			out = append(out, cborOf(e)...)
		}
		return out
	case []kv:
		out := head(5, uint64(len(x)))
		for _, e := range x {
			out = append(out, cborOf(e.k)...)
			out = append(out, cborOf(e.v)...)
		}
		return out
	}
	panic(fmt.Sprintf("cborOf: %T", v))
}

// A host whose update went back runs the earlier program for good. Its
// status has no engines and no downloads; the admin report still shows its
// version and its update error, and its model as its one engine.
func TestAdminInferenceHostOfAnEarlierProgram(t *testing.T) {
	old := &reportHost{raw: cborOf([]kv{
		{"state", "ready"},
		{"model", "gemma"},
		{"in_flight", uint64(1)},
		{"gpus", []any{[]kv{{"name", "NVIDIA RTX 3070 Laptop GPU"}, {"total_mib", uint64(8192)}}}},
		{"models", []any{"gemma"}},
		{"model_files", []any{[]kv{{"dir", "C:/models"}, {"path", "gemma.gguf"}, {"size", uint64(8 << 30)}, {"format", "gguf"},
			{"state", "hashed"}, {"sha256", "ab12"}, {"engines", []any{"gemma"}}}}},
		{"version", "v41"},
		{"update_error", "update to v42 failed: exited with code 3 before its first hello; back on v41"},
	})}
	pool, key := hostsEnv(t, map[string]*reportHost{"old": old})
	sys, mc, as := adminEnv(t, Config{Admins: []string{"user:admin@example.local"}}, nil)
	sys.InferenceHosts = &InferenceHosts{Pool: pool, Token: tokens.Static(key)}
	r, err := mc.AdminInferenceHosts(as("user:admin@example.local"), magiapi.AdminInferenceHostsRequest{})
	if err != nil || len(r.Hosts) != 1 {
		t.Fatalf("report %+v, %v", r, err)
	}
	h := r.Hosts[0]
	if h.Name != "old" || h.Error != nil || h.Status == nil {
		t.Fatalf("host of the earlier program %+v (error %q)", h, deref(h.Error))
	}
	st := *h.Status
	if deref(st.Version) != "v41" || deref(st.UpdateError) != "update to v42 failed: exited with code 3 before its first hello; back on v41" {
		t.Fatalf("version and update error %+v", st)
	}
	if len(st.Engines) != 1 || st.Engines[0].Model != "gemma" || st.Engines[0].State != "ready" || st.Engines[0].InFlight != 1 || st.Downloads == nil || len(st.Downloads) != 0 {
		t.Fatalf("engines and downloads %+v", st)
	}
	if len(st.ModelFiles) != 1 || st.ModelFiles[0].Path != "gemma.gguf" || len(st.Gpus) != 1 || *st.Gpus[0].TotalMib != 8192 {
		t.Fatalf("model files and GPUs %+v", st)
	}
	if n, toks := old.seen(); n != 1 || toks[0] != key {
		t.Fatalf("the host saw %d calls with %v", n, toks)
	}
}

// A person who is not an admin gets 403, and no host gets a call.
func TestAdminInferenceHostsDenied(t *testing.T) {
	alpha := &reportHost{status: inferenceapi.Status{State: "ready", Model: "qwen"}}
	pool, key := hostsEnv(t, map[string]*reportHost{"alpha": alpha})
	sys, mc, as := adminEnv(t, Config{Admins: []string{"user:admin@example.local"}}, nil)
	sys.InferenceHosts = &InferenceHosts{Pool: pool, Token: tokens.Static(key)}
	_, err := mc.AdminInferenceHosts(as("user:a@example.local"), magiapi.AdminInferenceHostsRequest{})
	if rpc.CodeOf(err) != 403 || !strings.Contains(err.Error(), "operator call needs scope") {
		t.Fatalf("a non-admin got %v, want 403", err)
	}
	if n, _ := alpha.seen(); n != 0 {
		t.Fatalf("the host got %d calls from a non-admin", n)
	}
	// The same caller with the operator scope reads the hosts: the 403
	// came from the role check.
	r, err := mc.AdminInferenceHosts(as("user:a@example.local", ScopeOperate), magiapi.AdminInferenceHostsRequest{})
	if err != nil || len(r.Hosts) != 1 || r.Hosts[0].Status == nil {
		t.Fatalf("an operator got %+v, %v", r, err)
	}
}

// swapToken is a Source whose token a test changes, as linkchain renews
// the token of Magi.
type swapToken struct {
	mu  sync.Mutex
	tok string
}

func (s *swapToken) Token(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tok, nil
}

func (s *swapToken) set(tok string) {
	s.mu.Lock()
	s.tok = tok
	s.mu.Unlock()
}

// Magi sends its own linkchain token to the hosts, and asks its Source at
// each call: a token that linkchain renewed goes to the hosts without a
// restart. A host refuses a magi1 token, and the call does not reach the
// operation.
func TestInferenceHostsGetTheOwnTokenOfMagi(t *testing.T) {
	iss := authntest.New(t)
	alpha := &reportHost{status: inferenceapi.Status{State: "ready", Model: "qwen"}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	pool, first, _ := connectHosts(t, iss, []string{"alpha"}, func(name string, ver *authn.Verifier) http.Handler {
		rs := &rpc.Server{Verifier: ver, Log: log}
		rs.Register("InferenceService", inferenceapi.InferenceServiceOps(alpha))
		return rpc.Mux(rs, nil)
	})
	src := &swapToken{tok: first}
	ih := &InferenceHosts{Pool: pool, Token: src}
	ctx := context.Background()
	if _, err := ih.refresh(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	second := iss.Token(t, "service:magi", "inference:use")
	src.set(second)
	if _, err := ih.refresh(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	if n, toks := alpha.seen(); n != 2 || toks[0] != first || toks[1] != second {
		t.Fatalf("the host saw %d calls with %v, want the first token and then the renewed one", n, toks)
	}
	src.set(authntest.Magi1("service:magi", "inference:use"))
	if _, err := ih.refresh(ctx, "alpha"); err == nil {
		t.Fatal("a host accepted a magi1 token")
	}
	if n, _ := alpha.seen(); n != 2 {
		t.Fatalf("the call with a magi1 token reached the host: %d calls", n)
	}
}
