package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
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
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "hosts", KeyID: "h1", Key: priv}
	ver := &authn.Verifier{Issuer: "hosts", Keys: map[string]ed25519.PublicKey{"h1": pub}}
	key, err := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"inference:use"}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	pool := &revconn.Pool{}
	srv := httptest.NewTLSServer(pool.Handler(func(r *http.Request) (string, error) {
		name, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer host:")
		if !ok {
			return "", errors.New("a host token is required")
		}
		return name, nil
	}))
	t.Cleanup(srv.Close)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for name, h := range hosts {
		rs := &rpc.Server{Verifier: ver, Log: log}
		rs.Register("InferenceService", inferenceapi.InferenceServiceOps(h))
		a := &revconn.Agent{URL: srv.URL + "/connect", Token: func() string { return "host:" + name }, Idle: 2, HTTP: srv.Client()}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { a.Serve(ctx, rpc.Mux(rs, nil)); close(done) }()
		t.Cleanup(func() {
			if h.silent != nil {
				close(h.silent)
			}
			cancel()
			<-done
		})
	}
	for i := 0; ; i++ {
		n := 0
		for _, a := range pool.Agents() {
			if a.Idle > 0 {
				n++
			}
		}
		if n == len(hosts) {
			break
		}
		if i == 500 {
			t.Fatalf("the hosts did not connect: %+v", pool.Agents())
		}
		time.Sleep(10 * time.Millisecond)
	}
	return pool, key
}

// An admin gets the report of each host. Magi asks the hosts at the same
// time: two hosts that do not answer cost one wait of 3 s, and each is in
// the answer with its error.
func TestAdminInferenceHosts(t *testing.T) {
	alpha := &reportHost{status: inferenceapi.Status{State: "ready", Model: "qwen", InFlight: 1,
		Gpus:   []inferenceapi.Gpu{{Name: "NVIDIA RTX 4080", TotalMib: ptr(uint64(16000)), UsedMib: ptr(uint64(9000))}},
		Models: []string{"qwen", "qwen-notes"},
		Engines: []inferenceapi.EngineStatus{
			{Model: "qwen", Models: []string{"qwen", "qwen-notes"}, State: "ready", Port: 18091, InFlight: 1, UsedMib: ptr(uint64(7000)), NeedMib: ptr(uint64(7000))},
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
	sys.InferenceHosts = &InferenceHosts{Pool: pool, Key: key}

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

// A person who is not an admin gets 403, and no host gets a call.
func TestAdminInferenceHostsDenied(t *testing.T) {
	alpha := &reportHost{status: inferenceapi.Status{State: "ready", Model: "qwen"}}
	pool, key := hostsEnv(t, map[string]*reportHost{"alpha": alpha})
	sys, mc, as := adminEnv(t, Config{Admins: []string{"user:admin@example.local"}}, nil)
	sys.InferenceHosts = &InferenceHosts{Pool: pool, Key: key}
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
