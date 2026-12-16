package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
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
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/model"
	inferenceapi "github.com/catalystcommunity/magi/primitives/inference/api"
	modelsapi "github.com/catalystcommunity/magi/primitives/models/api"
)

// engineHost is an inference host with the engines of its configuration
// and one GPU. A load starts an engine when the GPU has room, after it
// stops idle engines, also the first; the engine is ready
// after polls status calls. A chat request for a model of an engine that
// is not ready gets 503 with the error type "not_loaded".
type engineHost struct {
	inferenceapi.InferenceService
	mu      sync.Mutex
	engines []inferenceapi.EngineStatus
	// total and used: the GPU memory in MiB; used counts the engines that
	// run, and a test can add the desktop of the owner.
	total, used uint64
	// agents are model names of command-line agents (no engine).
	agents []string
	// busy: the owner uses the machine, with this reason.
	busy string
	// inFlight are the requests in flight that the host reports.
	inFlight uint64
	// polls is how many status calls answer "starting" after a load (the
	// earlier program: also before a load).
	polls int
	// gone: when the polls end, the engine stops with this reason.
	gone string
	// slow delays each status call after a load.
	slow time.Duration
	// earlier: the host runs the program from before more engines at
	// once; active is its engine. single: such a host with one engine.
	// later: the next status changes the engine to this model.
	earlier, single bool
	active, later   string
	// down: the host does not answer status and load. noGPU: the host
	// reports no GPU (an engine on the CPU). gpus: the host reports these
	// GPUs, not one GPU of total and used.
	down, noGPU bool
	gpus        []inferenceapi.Gpu
	// fail: a load fails with this error.
	fail string

	loads    []inferenceapi.LoadRequest
	releases []string
	statuses int
	chats    map[string]int
	keys     []string
	loaded   bool
	decides  int
}

// eng is an engine of a configuration.
func eng(model, state string, need uint64) inferenceapi.EngineStatus {
	return inferenceapi.EngineStatus{Model: model, Models: []string{model}, State: state, Port: 18090, NeedMib: ptr(need)}
}

func newEngineHost(total uint64, engines ...inferenceapi.EngineStatus) *engineHost {
	f := &engineHost{total: total, engines: engines, chats: map[string]int{}}
	for _, e := range engines {
		if e.State == "ready" || e.State == "starting" {
			f.used += *e.NeedMib
		}
	}
	return f
}

// engine gives the index of the engine of model, or -1.
func (f *engineHost) engine(model string) int {
	return slices.IndexFunc(f.engines, func(e inferenceapi.EngineStatus) bool { return slices.Contains(e.Models, model) })
}

// set changes the state of the engine of model, as the host does when a
// hold ends.
func (f *engineHost) set(model, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.engines[f.engine(model)].State = state
}

func (f *engineHost) statusLocked() inferenceapi.Status {
	st := inferenceapi.Status{Model: f.engines[0].Model, InFlight: f.inFlight, Models: []string{}, Engines: []inferenceapi.EngineStatus{},
		Gpus: []inferenceapi.Gpu{{Name: "GPU", TotalMib: ptr(f.total), UsedMib: ptr(f.used)}}}
	if f.noGPU {
		st.Gpus = nil
	}
	if f.gpus != nil {
		st.Gpus = slices.Clone(f.gpus)
	}
	ready, starting := false, false
	for _, e := range f.engines {
		if f.busy != "" && e.State == "off" {
			e.Reason = ptr("machine busy: " + f.busy)
		}
		st.Engines = append(st.Engines, e)
		if e.State == "ready" || e.State == "starting" {
			st.Models = append(st.Models, e.Models...)
		}
		ready = ready || e.State == "ready"
		starting = starting || e.State == "starting"
	}
	st.Models = append(st.Models, f.agents...)
	switch {
	case f.busy != "":
		// As the host: also while an engine has requests in flight.
		st.State, st.Reason = "busy", ptr(f.busy)
	case ready:
		st.State = "ready"
	case starting:
		st.State = "starting"
	default:
		st.State = "off"
	}
	return st
}

func (f *engineHost) Status(context.Context, inferenceapi.StatusRequest) (inferenceapi.Status, error) {
	f.mu.Lock()
	slow := f.slow
	if !f.loaded {
		slow = 0
	}
	f.mu.Unlock()
	time.Sleep(slow)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return inferenceapi.Status{}, rpc.Unavailable("the host does not answer")
	}
	f.statuses++
	if f.loaded && f.polls > 0 {
		if f.polls--; f.polls == 0 {
			for i, e := range f.engines {
				if e.State != "starting" {
					continue
				}
				f.engines[i].State = "ready"
				if f.gone != "" {
					f.engines[i].State, f.engines[i].Reason = "off", ptr(f.gone)
					f.used -= *e.NeedMib
				}
			}
		}
	}
	return f.statusLocked(), nil
}

func (f *engineHost) Load(_ context.Context, r inferenceapi.LoadRequest) (inferenceapi.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return inferenceapi.Status{}, rpc.Unavailable("the host does not answer")
	}
	f.loads = append(f.loads, r)
	f.loaded = true
	if f.busy != "" {
		return inferenceapi.Status{}, rpc.Unavailable("host_busy: the host is busy: %s", f.busy)
	}
	if f.fail != "" {
		return inferenceapi.Status{}, rpc.Unavailable("%s", f.fail)
	}
	i := f.engine(r.Model)
	if i < 0 {
		return inferenceapi.Status{}, rpc.NotFound("no model %q on this host", r.Model)
	}
	e := &f.engines[i]
	if e.State == "off" {
		need := *e.NeedMib
		for j := len(f.engines) - 1; j >= 0 && f.used+need > f.total; j-- {
			if o := &f.engines[j]; j != i && o.State == "ready" && o.InFlight == 0 {
				o.State, o.Reason = "off", ptr("stopped to make room for "+e.Model)
				f.used -= *o.NeedMib
			}
		}
		// As the host: with no engine next to it, an engine needs only the
		// total memory of the GPU.
		alone := !slices.ContainsFunc(f.engines, func(o inferenceapi.EngineStatus) bool {
			return o.Model != e.Model && (o.State == "ready" || o.State == "starting")
		})
		if need > f.total || (!alone && f.used+need > f.total) {
			return inferenceapi.Status{}, rpc.Unavailable("no_room: %s needs %d MiB", e.Model, need)
		}
		f.used += need
		e.State, e.Reason = "ready", nil
		if f.polls > 0 {
			e.State = "starting"
		}
	}
	return f.statusLocked(), nil
}

// Release stops the engine of the model as the host does when it has a
// hold and no request in flight.
func (f *engineHost) Release(_ context.Context, r inferenceapi.ReleaseRequest) (inferenceapi.Status, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append(f.releases, r.Model)
	i := f.engine(r.Model)
	if i < 0 {
		return inferenceapi.Status{}, rpc.NotFound("no model %q on this host", r.Model)
	}
	if e := &f.engines[i]; e.HoldUntilMs != nil && e.InFlight == 0 && e.State == "ready" {
		e.State, e.Reason, e.HoldUntilMs = "off", ptr("released"), nil
		f.used -= *e.NeedMib
	}
	return f.statusLocked(), nil
}

// Decide answers yes for the first question when the engine of the model
// is ready.
func (f *engineHost) Decide(_ context.Context, r inferenceapi.DecideRequest) (inferenceapi.DecideResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := f.engine(deref(r.Model)); i < 0 || f.engines[i].State != "ready" {
		return inferenceapi.DecideResponse{}, rpc.Unavailable("not_loaded: %s", deref(r.Model))
	}
	f.decides++
	return inferenceapi.DecideResponse{Model: deref(r.Model), Answers: []inferenceapi.Answer{{Id: r.Questions[0].Id, Probs: []float64{0.9, 0.1}, Answer: "yes", Confidence: 0.9}}}, nil
}

// earlierStatus is the status of the earlier host program, encoded by
// hand: one engine at a time, and model is the engine that it runs or
// starts next.
func (f *engineHost) earlierStatus() []byte {
	state := "ready"
	if f.polls > 0 {
		f.polls--
		state = "starting"
	}
	st := []kv{{"state", state}, {"model", f.active}, {"in_flight", uint64(0)}, {"models", []any{f.active}}, {"version", "v41"}}
	if !f.single {
		var all []any
		for _, e := range f.engines {
			all = append(all, e.Model)
		}
		st = append(st, kv{"loadable", all}, kv{"hold_until_ms", uint64(1 << 41)})
	}
	return cborOf(st)
}

// serveEarlier answers load and status as the earlier host program.
func (f *engineHost) serveEarlier(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasSuffix(r.URL.Path, "/load") {
		req, err := inferenceapi.DecodeLoadRequest(b)
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		f.loads = append(f.loads, req)
		f.active = req.Model
	} else if f.later != "" {
		f.active, f.later = f.later, ""
	}
	w.Header().Set("Content-Type", "application/cbor")
	w.Write(f.earlierStatus())
}

func (f *engineHost) chat(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	m, _ := body["model"].(string)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = append(f.keys, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	ready := slices.Contains(f.agents, m)
	if f.earlier {
		ready = ready || m == f.active
	} else if i := f.engine(m); i >= 0 && f.busy == "" {
		ready = ready || f.engines[i].State == "ready"
	}
	w.Header().Set("Content-Type", "application/json")
	if !ready {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(503)
		fmt.Fprintf(w, `{"error":{"type":"not_loaded","message":"model %s is not loaded"}}`, m)
		return
	}
	f.chats[m]++
	fmt.Fprintf(w, `{"model":%q,"choices":[{"message":{"role":"assistant","content":"ok"}}]}`, m)
}

// seen gives the loads, the status calls, and the chats of the host.
func (f *engineHost) seen() ([]inferenceapi.LoadRequest, int, map[string]int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]inferenceapi.LoadRequest{}, f.loads...), f.statuses, maps.Clone(f.chats)
}

// placeTest is a model proxy and a model router with a catalog of models
// of the inference hosts, and fake hosts that connect out to Magi
// through lib/revconn, as real hosts do.
type placeTest struct {
	url, runner string
	ih          *InferenceHosts
	router      *ModelRouter
	cat         *proxyCatalog
	key         string
	// connect connects one more host and does not wait for it.
	connect func(name string, f *engineHost)
}

// freeModel is a model of the inference hosts with no host.
func freeModel(name string, need uint64) modelsapi.Model {
	return modelsapi.Model{Name: name, Endpoint: modelsapi.Endpoint{Model: name, KeyRef: ptr("inference")},
		Inference: &modelsapi.Inference{NeedMib: ptr(need)}, Enabled: true}
}

// placeEnv starts the hosts and a proxy. def is the model of the default
// of the coding task ("" for no default); models are the catalog, and a
// select with no name gives them in this order.
func placeEnv(t *testing.T, hosts map[string]*engineHost, def string, models ...modelsapi.Model) *placeTest {
	t.Helper()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	pool, key, later := connectHosts(t, slices.Collect(maps.Keys(hosts)), func(name string, ver *authn.Verifier) http.Handler {
		f := hosts[name]
		rs := &rpc.Server{Verifier: ver, Log: quiet}
		rs.Register("InferenceService", inferenceapi.InferenceServiceOps(f))
		mux := rpc.Mux(rs, nil)
		mux.HandleFunc("/v1/chat/completions", f.chat)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			earlier := f.earlier
			f.mu.Unlock()
			if earlier && (r.URL.Path == "/rpc/InferenceService/load" || r.URL.Path == "/rpc/InferenceService/status") {
				f.serveEarlier(w, r)
				return
			}
			mux.ServeHTTP(w, r)
		})
	})
	ih := &InferenceHosts{Pool: pool, Key: key, place: &placer{Hold: 20 * time.Minute, Wait: 5 * time.Second, Poll: 5 * time.Millisecond}}
	cat := &proxyCatalog{models: map[string]modelsapi.Model{}}
	for _, m := range models {
		cat.models[m.Name] = m
		cat.chain = append(cat.chain, m.Name)
	}
	if def != "" {
		cat.tasks = map[string]modelsapi.Selector{"step." + CodeChange + ".work": {Name: ptr(def)}}
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService}, time.Hour)
	cs := &rpc.Server{Verifier: ver, Log: quiet}
	cs.Register("ModelService", modelsapi.ModelServiceOps(cat))
	ch := httptest.NewServer(rpc.Mux(cs, nil))
	t.Cleanup(ch.Close)
	router := &ModelRouter{Catalog: modelsapi.NewModelClient(rpc.NewClient(ch.URL, rpc.StaticToken(tok))), Token: tokens.Static(tok),
		Keys: map[string]string{"inference": key}, Transport: pool.Transport(nil), Hosts: ih, Log: quiet}
	fixed := &model.Client{BaseURL: "http://fixed.invalid", Model: "fixed-model", APIKey: "provider-key"}
	pm := http.NewServeMux()
	pm.Handle("/runner/v1/chat/completions", ModelProxy(ver, fixed, router, quiet))
	pm.Handle("/runner/v1/models/", RunnerModelLimits(ver, fixed, router))
	proxy := httptest.NewServer(pm)
	t.Cleanup(proxy.Close)
	runner, _ := iss.Issue(authn.Principal{Subject: "runner:ht0", Kind: authn.KindService, Scopes: []string{ScopeRunner}}, time.Hour)
	connect := func(name string, f *engineHost) {
		hosts[name] = f
		later(name)
	}
	return &placeTest{url: proxy.URL + "/runner/v1", runner: runner, ih: ih, router: router, cat: cat, key: key, connect: connect}
}

// round runs one round of the placement controller on the hosts and the
// catalog of p, and gives the placement.
func (p *placeTest) round() magiapi.AdminPlacement {
	sys := &System{InferenceHosts: p.ih, Router: p.router, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	sys.placeRound(context.Background(), func(context.Context, string, callNotice) error { return nil })
	return sys.placing.view()
}

// call sends one chat request of a runner for model.
func (p *placeTest) call(t *testing.T, model string) (int, string) {
	t.Helper()
	return callProxy(t, p.url+"/chat/completions", p.runner, `{"model":"`+model+`","messages":[]}`)
}

// A request goes to the host that has the model loaded. The placement
// uses the reports that Magi has: a request makes no status call, and no
// load. The host gets the key of Magi.
func TestPlacementToTheHostWithTheModel(t *testing.T) {
	a := newEngineHost(24000, eng("gemma-4-12b", "ready", 9000))
	b := newEngineHost(24000, eng("gemma-4-12b", "off", 9000))
	p := placeEnv(t, map[string]*engineHost{"a": a, "b": b}, "gemma-4-12b", freeModel("gemma-4-12b", 9000))
	if got := p.ih.current(context.Background()); len(got) != 2 {
		t.Fatalf("reports %v", got)
	}
	for range 3 {
		if code, body := p.call(t, "coder"); code != 200 || !strings.Contains(body, `"model":"gemma-4-12b"`) {
			t.Fatalf("call: %d %s", code, body)
		}
	}
	aLoads, aStatus, aChats := a.seen()
	bLoads, bStatus, bChats := b.seen()
	if aChats["gemma-4-12b"] != 3 || len(bChats) != 0 || len(aLoads)+len(bLoads) != 0 {
		t.Fatalf("chats a %v b %v, loads a %v b %v", aChats, bChats, aLoads, bLoads)
	}
	if aStatus != 1 || bStatus != 1 {
		t.Fatalf("the requests asked the hosts for status: a %d, b %d calls", aStatus, bStatus)
	}
	if a.keys[0] != p.key {
		t.Fatalf("the host got the key %q", a.keys[0])
	}
}

// Of two hosts with the model ready, the one with fewer requests in
// flight takes the request. The requests that Magi sent after the last
// report count too.
func TestPlacementToTheLessBusyHost(t *testing.T) {
	a := newEngineHost(24000, eng("gemma-4-12b", "ready", 9000))
	b := newEngineHost(24000, eng("gemma-4-12b", "ready", 9000))
	a.inFlight = 1
	p := placeEnv(t, map[string]*engineHost{"a": a, "b": b}, "gemma-4-12b", freeModel("gemma-4-12b", 9000))
	if code, body := p.call(t, "gemma-4-12b"); code != 200 {
		t.Fatalf("call: %d %s", code, body)
	}
	if _, _, chats := b.seen(); chats["gemma-4-12b"] != 1 {
		t.Fatalf("the less busy host did not get the request: b %v", chats)
	}
	pm := placedOf(p.cat.models["gemma-4-12b"])
	ctx := context.Background()
	first, done1, err := p.ih.route(ctx, *pm, false)
	if err != nil || first != hostRoot("b") {
		t.Fatalf("first route %q %v", first, err)
	}
	// b has one request of Magi in flight, as a has in its report: a
	// tie, and the name decides.
	second, done2, err := p.ih.route(ctx, *pm, false)
	if err != nil || second != hostRoot("a") {
		t.Fatalf("second route %q %v, want a", second, err)
	}
	done1(200)
	done2(200)
	if third, done3, err := p.ih.route(ctx, *pm, false); err != nil || third != hostRoot("b") {
		t.Fatalf("third route %q %v, want b again", third, err)
	} else {
		done3(200)
	}
}

// No host has the model loaded: Magi loads it on a host whose
// configuration has an engine for it and that has room, with its model
// file, and waits until it is ready. The next request finds it loaded.
func TestPlacementLoadsWhenNoHostHasIt(t *testing.T) {
	a := newEngineHost(24000, eng("qwen3.6-35b-a3b", "ready", 14000), eng("gemma-4-12b", "off", 9000))
	a.polls = 3
	b := newEngineHost(24000, eng("qwen3.6-35b-a3b", "ready", 14000))
	m := freeModel("gemma-4-12b", 9000)
	sha := strings.Repeat("cd", 32)
	m.Inference.File = &modelsapi.FileRef{Artifact: "sha256:" + sha, Sha256: sha, Size: 7 << 30}
	p := placeEnv(t, map[string]*engineHost{"a": a, "b": b}, "", m)
	for range 2 {
		if code, body := p.call(t, "gemma-4-12b"); code != 200 || !strings.Contains(body, `"model":"gemma-4-12b"`) {
			t.Fatalf("call: %d %s", code, body)
		}
	}
	loads, _, chats := a.seen()
	if len(loads) != 1 || loads[0].Model != "gemma-4-12b" || deref(loads[0].HoldSeconds) != 1200 || loads[0].File == nil ||
		loads[0].File.Sha256 != sha || loads[0].File.Size != 7<<30 || loads[0].File.Artifact != "sha256:"+sha {
		t.Fatalf("loads %+v", loads)
	}
	if chats["gemma-4-12b"] != 2 || a.polls != 0 {
		t.Fatalf("chats %v, %d polls left: the call did not wait for the engine", chats, a.polls)
	}
	if bl, _, _ := b.seen(); len(bl) != 0 {
		t.Fatalf("a host with no engine for the model got loads %+v", bl)
	}
}

// No host can load the model: the route goes on to its next model, in a
// persona turn (the chain of the router) and in a code change (the proxy).
// The first model of a code change can make the host stop idle engines,
// but not an engine of a role with the importance 60 or more: here the
// first engine of the host, which serves the persona turn.
func TestPlacementNextModelWhenNoneCanLoad(t *testing.T) {
	a := newEngineHost(16000, eng("qwen3.6-35b-a3b", "ready", 14000), eng("gemma-4-12b", "off", 9000))
	p := placeEnv(t, map[string]*engineHost{"a": a}, "gemma-4-12b", freeModel("gemma-4-12b", 9000), freeModel("qwen3.6-35b-a3b", 14000))
	p.cat.tasks["persona-turn"] = modelsapi.Selector{Name: ptr("gemma-4-12b")}
	if got := rolesText(p.round()); !strings.Contains(got, "persona-turn(80) ready qwen3.6-35b-a3b@a") {
		t.Fatalf("roles %s", got)
	}
	static := model.Chain{{BaseURL: "http://static.invalid", Model: "static", HTTP: &http.Client{}}}
	msg, err := p.router.For("persona-turn", static).Chat(context.Background(), []model.Message{{Role: "user", Content: "hello"}}, nil, 10)
	if err != nil || msg.Served != "qwen3.6-35b-a3b" || len(msg.Skipped) != 1 ||
		msg.Skipped[0] != "gemma-4-12b: gemma-4-12b: no host has it loaded or room to load it (a: no_room)" {
		t.Fatalf("persona turn: %+v %v", msg, err)
	}
	if code, body := p.call(t, "coder"); code != 200 || !strings.Contains(body, `"model":"qwen3.6-35b-a3b"`) {
		t.Fatalf("code change: %d %s", code, body)
	}
	if loads, _, _ := a.seen(); len(loads) != 0 {
		t.Fatalf("loads %+v", loads)
	}
}

// A later model of a route loads only where the GPU memory is free; the
// first model can make the host stop an idle engine.
func TestPlacementEvictsOnlyForTheFirstModel(t *testing.T) {
	a := newEngineHost(24000, eng("qwen3.6-35b-a3b", "ready", 10000), eng("embed", "ready", 8000), eng("qwen3.8-27b-gsq", "off", 8000))
	p := placeEnv(t, map[string]*engineHost{"a": a}, "nowhere", freeModel("nowhere", 1000), freeModel("qwen3.8-27b-gsq", 8000))
	if code, body := p.call(t, "coder"); code != 503 || !strings.Contains(body, "qwen3.8-27b-gsq: no host has it loaded or room to load it (a: no_room)") {
		t.Fatalf("a later model: %d %s", code, body)
	}
	if code, body := p.call(t, "qwen3.8-27b-gsq"); code != 200 || !strings.Contains(body, `"model":"qwen3.8-27b-gsq"`) {
		t.Fatalf("the first model: %d %s", code, body)
	}
	if loads, _, _ := a.seen(); len(loads) != 1 || a.engines[1].State != "off" {
		t.Fatalf("loads %+v, engines %+v", loads, a.engines)
	}
}

// The defect of 2026-12-09 on ht0-vr1 (RTX 3090, 24576 MiB): the engine
// took all free memory at its first load, and its measure (23851 MiB) is
// more than the free memory (23483 MiB; the desktop of the owner uses the
// rest). With no other engine on the GPU, a request loads it again.
func TestPlacementLoadsAnEngineThatFillsTheGPU(t *testing.T) {
	a := newEngineHost(24576, eng("qwen4-35b-a3b", "off", 23851))
	a.used = 1093
	p := placeEnv(t, map[string]*engineHost{"a": a}, "", freeModel("qwen4-35b-a3b", 23851))
	if code, body := p.call(t, "qwen4-35b-a3b"); code != 200 || !strings.Contains(body, `"model":"qwen4-35b-a3b"`) {
		t.Fatalf("call: %d %s", code, body)
	}
	if loads, _, _ := a.seen(); len(loads) != 1 || a.engines[0].State != "ready" {
		t.Fatalf("loads %+v, engines %+v", loads, a.engines)
	}
}

// hasRoom: an engine with no engine next to it, also after the stops,
// needs only the total memory of the GPU. Next to an engine that runs, it
// needs the free memory.
func TestHasRoomOfAnEngineThatFillsTheGPU(t *testing.T) {
	gpu := []inferenceapi.Gpu{{Name: "RTX 3090", TotalMib: ptr(uint64(24576)), UsedMib: ptr(uint64(1093))}}
	big := eng("qwen4-35b-a3b", "off", 0)
	busy := eng("dec", "ready", 2000)
	busy.InFlight = 1
	cases := []struct {
		name   string
		others []inferenceapi.EngineStatus
		need   uint64
		evict  bool
		uses   map[string]uint64
		want   bool
	}{
		{"alone, 23483 MiB free", nil, 23851, false, nil, true},
		{"alone, all the GPU", nil, 24576, false, nil, true},
		{"alone, above the GPU", nil, 24577, true, nil, false},
		{"next to an engine that runs", []inferenceapi.EngineStatus{eng("dec", "ready", 2000)}, 23851, false, nil, false},
		{"next to an engine that starts", []inferenceapi.EngineStatus{eng("dec", "starting", 2000)}, 23851, true, nil, false},
		{"next to an engine with a request in flight", []inferenceapi.EngineStatus{busy}, 23851, true, nil, false},
		{"next to an engine of an important role", []inferenceapi.EngineStatus{eng("dec", "ready", 2000)}, 23851, true, map[string]uint64{"dec": importanceDecide}, false},
		{"the host stops the idle engine", []inferenceapi.EngineStatus{eng("dec", "ready", 2000)}, 23851, true, nil, true},
	}
	for _, c := range cases {
		st := inferenceapi.Status{Gpus: gpu, Engines: append([]inferenceapi.EngineStatus{big}, c.others...)}
		if got := hasRoom(st, big, c.need, c.evict, c.uses); got != c.want {
			t.Errorf("%s: hasRoom = %v, want %v", c.name, got, c.want)
		}
	}
}

// The defect of 2026-12-08: the first engine of the host is idle and
// serves the work of a code change (importance 20). A runner call names a
// different engine of the host: the host stops the first engine and loads
// it. In the next round, the controller does not stop the engine of the
// request for the role: the engine served a request in the hold of a
// request load.
func TestPlacementRunnerLoadStopsAnIdleFirstEngine(t *testing.T) {
	a := newEngineHost(24000, eng("qwen3.6-35b-a3b", "ready", 22000), eng("qwen4-35b-a3b", "off", 22000))
	p := placeEnv(t, map[string]*engineHost{"a": a}, "qwen3.6-35b-a3b", freeModel("qwen3.6-35b-a3b", 22000), freeModel("qwen4-35b-a3b", 22000))
	work := "step." + CodeChange + ".work"
	p.cat.byTask = map[string][]string{work: {"qwen3.6-35b-a3b"}}
	if got := rolesText(p.round()); got != work+"(20) ready qwen3.6-35b-a3b@a" {
		t.Fatalf("roles %s", got)
	}
	if code, body := p.call(t, "qwen4-35b-a3b"); code != 200 || !strings.Contains(body, `"model":"qwen4-35b-a3b"`) {
		t.Fatalf("runner call: %d %s", code, body)
	}
	loads, _, _ := a.seen()
	if len(loads) != 1 || loads[0].Model != "qwen4-35b-a3b" || a.engines[0].State != "off" || a.engines[1].State != "ready" {
		t.Fatalf("loads %+v, engines %+v", loads, a.engines)
	}
	pl := p.round()
	if got := rolesText(pl); got != work+"(20) none @" {
		t.Fatalf("roles %s", got)
	}
	if why := deref(pl.Roles[0].Reason); !strings.Contains(why, "qwen4-35b-a3b served a request in the hold of a request load") {
		t.Fatalf("reason %q", why)
	}
	if loads, _, _ := a.seen(); len(loads) != 1 || a.engines[1].State != "ready" {
		t.Fatalf("the controller stopped the engine of the request: loads %+v, engines %+v", loads, a.engines)
	}
}

// A host that is busy with the work of its owner gets no request and no
// load, also when it still has the model ready.
func TestPlacementSkipsABusyHost(t *testing.T) {
	a := newEngineHost(24000, eng("gemma-4-12b", "off", 9000))
	a.busy = "process vrserver"
	b := newEngineHost(24000, eng("gemma-4-12b", "off", 9000))
	p := placeEnv(t, map[string]*engineHost{"a": a, "b": b}, "", freeModel("gemma-4-12b", 9000))
	if code, body := p.call(t, "gemma-4-12b"); code != 200 {
		t.Fatalf("call: %d %s", code, body)
	}
	aLoads, _, aChats := a.seen()
	bLoads, _, bChats := b.seen()
	if len(aLoads) != 0 || len(aChats) != 0 || len(bLoads) != 1 || bChats["gemma-4-12b"] != 1 {
		t.Fatalf("a: loads %+v chats %v; b: loads %+v chats %v", aLoads, aChats, bLoads, bChats)
	}

	// The owner started a game: the host stopped its idle engines, and
	// one engine still has the model ready for its requests in flight.
	c := newEngineHost(24000, eng("gemma-4-12b", "ready", 9000), eng("qwen3.6-35b-a3b", "off", 14000))
	c.busy = "process game.exe"
	d := newEngineHost(24000, eng("gemma-4-12b", "ready", 9000))
	d.inFlight = 3
	p = placeEnv(t, map[string]*engineHost{"c": c, "d": d}, "", freeModel("gemma-4-12b", 9000))
	if code, body := p.call(t, "gemma-4-12b"); code != 200 {
		t.Fatalf("call: %d %s", code, body)
	}
	if _, _, chats := c.seen(); len(chats) != 0 {
		t.Fatalf("the busy host got chats %v", chats)
	}

	// The busy rule started while the only engine of a host has a request
	// in flight: no engine stopped yet, and the status says busy. Magi
	// skips the host, although it has fewer requests in flight.
	g := newEngineHost(24000, eng("gemma-4-12b", "ready", 9000))
	g.engines[0].InFlight, g.inFlight = 1, 1
	g.busy = "process rustc is running"
	h := newEngineHost(24000, eng("gemma-4-12b", "ready", 9000))
	h.inFlight = 3
	p = placeEnv(t, map[string]*engineHost{"g": g, "h": h}, "", freeModel("gemma-4-12b", 9000))
	if code, body := p.call(t, "gemma-4-12b"); code != 200 {
		t.Fatalf("call: %d %s", code, body)
	}
	if loads, _, chats := g.seen(); len(loads) != 0 || len(chats) != 0 {
		t.Fatalf("the busy host with a request in flight got loads %+v chats %v", loads, chats)
	}
	if _, _, chats := h.seen(); chats["gemma-4-12b"] != 1 {
		t.Fatalf("the host that is not busy got chats %v", chats)
	}

	// The only host is busy: the route has no host, and the runner gets
	// a refusal.
	p = placeEnv(t, map[string]*engineHost{"a": a}, "", freeModel("gemma-4-12b", 9000))
	if code, body := p.call(t, "gemma-4-12b"); code != 503 || !strings.Contains(body, "(a: busy)") {
		t.Fatalf("only a busy host: %d %s", code, body)
	}

	// The owner's work ended: no engine runs, the state is not "busy",
	// and an engine still tells why it stopped. The host is in the
	// placement again, and a load starts the engine.
	e := newEngineHost(24000, eng("gemma-4-12b", "off", 9000))
	e.engines[0].Reason = ptr("machine busy: process rustc is running")
	p = placeEnv(t, map[string]*engineHost{"e": e}, "", freeModel("gemma-4-12b", 9000))
	if code, body := p.call(t, "gemma-4-12b"); code != 200 {
		t.Fatalf("a host that was busy earlier: %d %s", code, body)
	}
	if loads, _, chats := e.seen(); len(loads) != 1 || chats["gemma-4-12b"] != 1 {
		t.Fatalf("a host that was busy earlier: loads %+v chats %v", loads, chats)
	}
}

// A busy host still serves its agents: a request for its agent goes to
// it through the proxy. A request for a model of its engines goes to a
// different host, also while the busy host has that model ready.
func TestPlacementBusyHostServesItsAgent(t *testing.T) {
	studio := newEngineHost(24000, eng("gemma-4-12b", "ready", 9000))
	studio.agents = []string{"claude-opus-5-5"}
	studio.busy = "GPU use is 100%"
	tower := newEngineHost(24000, eng("gemma-4-12b", "ready", 9000))
	tower.inFlight = 3
	agent := modelsapi.Model{Name: "claude-opus-5-5-cli", Endpoint: modelsapi.Endpoint{Model: "claude-opus-5-5", KeyRef: ptr("inference")},
		Inference: &modelsapi.Inference{Host: ptr("studio")}, Tags: []string{"agent"}, Enabled: true}
	p := placeEnv(t, map[string]*engineHost{"studio": studio, "tower": tower}, "", agent, freeModel("gemma-4-12b", 9000))
	if code, body := p.call(t, "claude-opus-5-5-cli"); code != 200 || !strings.Contains(body, `"model":"claude-opus-5-5"`) {
		t.Fatalf("agent on a busy host: %d %s", code, body)
	}
	if code, body := p.call(t, "gemma-4-12b"); code != 200 || !strings.Contains(body, `"model":"gemma-4-12b"`) {
		t.Fatalf("GPU model: %d %s", code, body)
	}
	sLoads, _, sChats := studio.seen()
	vLoads, _, vChats := tower.seen()
	if sChats["claude-opus-5-5"] != 1 || sChats["gemma-4-12b"] != 0 || len(sLoads) != 0 || vChats["gemma-4-12b"] != 1 || len(vLoads) != 0 {
		t.Fatalf("studio: chats %v loads %+v; tower: chats %v loads %+v", sChats, sLoads, vChats, vLoads)
	}
}

// A pinned model goes only to its host: a command-line agent that the
// other host also has, and an engine model that the other host has ready
// (its host loads it). A pin to a host that is not connected gives no
// host.
func TestPlacementPinnedModel(t *testing.T) {
	studio := newEngineHost(24000, eng("gemma-4-12b", "off", 9000))
	studio.agents = []string{"claude-opus-5-5"}
	other := newEngineHost(24000, eng("gemma-4-12b", "ready", 9000))
	other.agents = []string{"claude-opus-5-5"}
	agent := modelsapi.Model{Name: "claude-opus-5-5-cli", Endpoint: modelsapi.Endpoint{Model: "claude-opus-5-5", KeyRef: ptr("inference")},
		Inference: &modelsapi.Inference{Host: ptr("studio")}, Enabled: true}
	gemma := freeModel("gemma-4-12b-studio", 9000)
	gemma.Endpoint.Model, gemma.Inference.Host = "gemma-4-12b", ptr("studio")
	gone := freeModel("gone", 1000)
	gone.Inference.Host = ptr("laptop")
	p := placeEnv(t, map[string]*engineHost{"studio": studio, "other": other}, "", agent, gemma, gone)
	for _, name := range []string{"claude-opus-5-5-cli", "claude-opus-5-5-cli", "gemma-4-12b-studio"} {
		if code, body := p.call(t, name); code != 200 {
			t.Fatalf("%s: %d %s", name, code, body)
		}
	}
	sLoads, _, sChats := studio.seen()
	oLoads, _, oChats := other.seen()
	if sChats["claude-opus-5-5"] != 2 || sChats["gemma-4-12b"] != 1 || len(sLoads) != 1 || len(oChats) != 0 || len(oLoads) != 0 {
		t.Fatalf("studio: chats %v loads %+v; other: chats %v loads %+v", sChats, sLoads, oChats, oLoads)
	}
	_, _, err := p.ih.route(context.Background(), *placedOf(gone), true)
	if err == nil || err.Error() != "gone: no host has it loaded or room to load it (no host is connected)" {
		t.Fatalf("a pin to a host that is not connected: %v", err)
	}
}

// The report said that the host has the model, but its hold ended: the
// host refuses with "not_loaded", and the proxy places the call again
// from a new report. The host loads the model, and the call gets its
// answer.
func TestPlacementAfterAnOldReport(t *testing.T) {
	a := newEngineHost(24000, eng("gemma-4-12b", "ready", 9000))
	p := placeEnv(t, map[string]*engineHost{"a": a}, "", freeModel("gemma-4-12b", 9000))
	p.ih.current(context.Background())
	a.set("gemma-4-12b", "off")
	a.used = 0
	if code, body := p.call(t, "gemma-4-12b"); code != 200 {
		t.Fatalf("call: %d %s", code, body)
	}
	if loads, statuses, chats := a.seen(); len(loads) != 1 || statuses != 2 || chats["gemma-4-12b"] != 1 {
		t.Fatalf("loads %+v, %d status calls, chats %v", loads, statuses, chats)
	}
}

// The engine of a load stops before it is ready (a wrong sha256 of its
// file): the route has no host, and the runner gets the reason.
func TestPlacementLoadOfAnEngineThatStops(t *testing.T) {
	a := newEngineHost(24000, eng("gemma-4-12b", "off", 9000))
	a.polls, a.gone = 2, "download of /models/gemma.gguf: the file has sha256 00, and the load names 11; the host deleted it"
	p := placeEnv(t, map[string]*engineHost{"a": a}, "", freeModel("gemma-4-12b", 9000))
	code, body := p.call(t, "gemma-4-12b")
	if code != 503 || !strings.Contains(body, "load on a: the engine is off: download of /models/gemma.gguf") {
		t.Fatalf("an engine that stopped: %d %s", code, body)
	}
}

// A load waits at most the timeout of the route (timeout_s of the model),
// with one deadline: a status call that does not answer in the time that
// is left ends at that deadline, not at the limit of one call.
func TestPlacementLoadUsesTheTimeOfTheRoute(t *testing.T) {
	a := newEngineHost(24000, eng("gemma-4-12b", "off", 9000))
	a.polls, a.slow = 1000, 700*time.Millisecond
	m := freeModel("gemma-4-12b", 9000)
	m.Endpoint.TimeoutS = ptr(uint64(1))
	p := placeEnv(t, map[string]*engineHost{"a": a}, "", m)
	p.ih.current(context.Background())
	start := time.Now()
	_, _, err := p.ih.route(context.Background(), *placedOf(m), true)
	took := time.Since(start)
	if err == nil || err.Error() != "gemma-4-12b: load on a: not ready in the time of the route" {
		t.Fatalf("route: %v", err)
	}
	if took < time.Second || took > 1300*time.Millisecond {
		t.Fatalf("the load ended after %s, want the deadline of 1 s", took)
	}
}

// During the roll-out of a release (or after an update went back) a host
// runs the earlier program: its load and status answers have no engines.
// The placement reads models, loadable, and state, loads the model, waits
// until it is ready, and the call gets its answer.
func TestPlacementOnAHostOfTheEarlierProgram(t *testing.T) {
	a := newEngineHost(24000, eng("usual", "ready", 9000), eng("careful", "off", 9000))
	a.earlier, a.active, a.polls = true, "usual", 3
	p := placeEnv(t, map[string]*engineHost{"a": a}, "usual", freeModel("usual", 9000), freeModel("careful", 9000))
	code, body := p.call(t, "careful")
	if code != 200 || !strings.Contains(body, `"model":"careful"`) {
		t.Fatalf("load on a host of the earlier program: %d %s", code, body)
	}
	loads, _, chats := a.seen()
	if len(loads) != 1 || loads[0].Model != "careful" || deref(loads[0].HoldSeconds) != 1200 || chats["careful"] != 1 || a.polls != 0 {
		t.Fatalf("loads %+v, chats %v, %d polls left", loads, chats, a.polls)
	}
}

// The placer reads the earlier status: a later load that changes the
// engine ends the wait with its reason, and a host with one engine (no
// loadable) serves each model name.
func TestPlacerOnAHostOfTheEarlierProgram(t *testing.T) {
	a := newEngineHost(24000, eng("usual", "ready", 9000), eng("careful", "off", 9000))
	a.earlier, a.active, a.polls, a.later = true, "usual", 2, "usual"
	p := placeEnv(t, map[string]*engineHost{"a": a}, "usual", freeModel("usual", 9000), freeModel("careful", 9000))
	pl := &placer{Hold: time.Minute, Wait: 5 * time.Second, Poll: 5 * time.Millisecond}
	careful := placedModel{Name: "careful", Model: "careful", Wait: time.Minute}
	if err := pl.load(context.Background(), p.ih, "a", careful, time.Now().Add(5*time.Second)); err == nil ||
		err.Error() != "load on a: the host changed to usual: a later load" {
		t.Fatalf("a later load: %v", err)
	}
	a.mu.Lock()
	a.single = true
	a.mu.Unlock()
	if err := pl.load(context.Background(), p.ih, "a", careful, time.Now().Add(5*time.Second)); err != nil {
		t.Fatalf("a host with one engine: %v", err)
	}
	loads, _, _ := a.seen()
	if len(loads) != 2 || loads[1].Model != "careful" || a.active != "careful" || a.polls != 0 {
		t.Fatalf("loads = %+v, active %q, %d polls left", loads, a.active, a.polls)
	}
}

// A model that no engine of an earlier host has, and an earlier host that
// became busy, end the wait with their reasons.
func TestPlacerReadsTheEarlierStatus(t *testing.T) {
	st, err := hostStatusOf(cborOf([]kv{{"state", "busy"}, {"reason", "process vrserver"}, {"model", "usual"}, {"in_flight", uint64(0)},
		{"gpus", []any{[]kv{{"name", "GPU"}, {"total_mib", uint64(8192)}}}}, {"models", []any{"careful"}}, {"loadable", []any{"usual", "careful"}}}))
	if err != nil {
		t.Fatal(err)
	}
	if !st.earlier || !st.hasLoad || fmt.Sprint(st.loadable) != "[usual careful]" {
		t.Fatalf("status %+v", st)
	}
	if done, err := st.loaded("careful"); done || err == nil || err.Error() != "the host is busy: process vrserver" {
		t.Fatalf("busy: %v %v", done, err)
	}
	st.State = "ready"
	if done, err := st.loaded("other"); done || err == nil || err.Error() != "the host has no engine for it" {
		t.Fatalf("no engine: %v %v", done, err)
	}
	if done, err := st.loaded("careful"); !done || err != nil {
		t.Fatalf("ready: %v %v", done, err)
	}
	st.State = "starting"
	if done, err := st.loaded("careful"); done || err != nil {
		t.Fatalf("starting: %v %v", done, err)
	}
}

// The admin view shows each model of the inference hosts with the hosts
// that have it loaded or that can load it.
func TestAdminInferenceHostsModels(t *testing.T) {
	a := newEngineHost(24000, eng("gemma-4-12b", "ready", 9000), eng("qwen3.6-35b-a3b", "off", 22000))
	// The requests in flight are those of gemma: its engine is not idle,
	// so qwen3.6 has no room.
	a.inFlight, a.engines[0].InFlight = 2, 2
	a.agents = []string{"claude-opus-5-5"}
	b := newEngineHost(24000, eng("gemma-4-12b", "off", 9000))
	c := newEngineHost(24000, eng("gemma-4-12b", "off", 9000))
	c.busy = "process vrserver"
	agent := modelsapi.Model{Name: "claude-opus-5-5-cli", Endpoint: modelsapi.Endpoint{Model: "claude-opus-5-5", KeyRef: ptr("inference")},
		Inference: &modelsapi.Inference{Host: ptr("a")}, Enabled: true}
	provider := modelsapi.Model{Name: "glm-5.3", Endpoint: modelsapi.Endpoint{BaseUrl: ptr("https://zen.example.local/v1"), Model: "glm-5.3"}, Enabled: true}
	p := placeEnv(t, map[string]*engineHost{"a": a, "b": b, "c": c}, "", agent, freeModel("gemma-4-12b", 9000), freeModel("qwen3.6-35b-a3b", 22000), provider)
	sys, mc, as := adminEnv(t, Config{Admins: []string{"user:admin@example.local"}}, nil)
	sys.InferenceHosts, sys.Router = p.ih, p.router
	r, err := mc.AdminInferenceHosts(as("user:admin@example.local"), magiapi.AdminInferenceHostsRequest{})
	if err != nil || len(r.Hosts) != 3 {
		t.Fatalf("report %+v, %v", r, err)
	}
	text := func(m magiapi.AdminPlacedModel) string {
		var hs []string
		for _, h := range m.Hosts {
			hs = append(hs, fmt.Sprintf("%s %s %d %d", h.Name, h.State, h.InFlight, deref(h.FreeMib)))
		}
		return fmt.Sprintf("%s (%s, pin %q, need %d): %s", m.Name, m.Model, deref(m.Pin), deref(m.NeedMib), strings.Join(hs, "; "))
	}
	var got []string
	for _, m := range r.Models {
		got = append(got, text(m))
	}
	want := []string{
		`claude-opus-5-5-cli (claude-opus-5-5, pin "a", need 0): a ready 2 15000`,
		`gemma-4-12b (gemma-4-12b, pin "", need 9000): a ready 2 15000; b room 0 24000; c busy 0 24000`,
		`qwen3.6-35b-a3b (qwen3.6-35b-a3b, pin "", need 22000): a no_room 2 15000`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("models:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func getLimits(t *testing.T, url, tok string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("GET", url, nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// The limits of a run come from the attributes of the catalog model.
func TestRunnerModelLimits(t *testing.T) {
	usual, careful := freeModel("usual", 9000), freeModel("careful", 9000)
	usual.Attributes = map[string]string{"context": "65536"}
	careful.Attributes = map[string]string{"context": "131072", "work_seconds": "7200"}
	p := placeEnv(t, map[string]*engineHost{"a": newEngineHost(24000, eng("usual", "ready", 9000))}, "usual", usual, careful)
	code, out := getLimits(t, p.url+"/models/coder", p.runner)
	if code != 200 || out["context"] != float64(65536) || out["work_seconds"] != nil || fmt.Sprint(out["models"]) != "[usual careful]" {
		t.Fatalf("limits of the task model: %d %v", code, out)
	}
	code, out = getLimits(t, p.url+"/models/careful", p.runner)
	if code != 200 || out["context"] != float64(131072) || out["work_seconds"] != float64(7200) || fmt.Sprint(out["models"]) != "[careful]" {
		t.Fatalf("limits of a named model: %d %v", code, out)
	}
	if code, _ := getLimits(t, p.url+"/models/nope", p.runner); code != 400 {
		t.Fatalf("unknown model: %d", code)
	}
	if code, out := getLimits(t, p.url+"/models/usual", p.runner); code != 200 || out["cost"] != nil {
		t.Fatalf("a free model tells a cost: %d %v", code, out)
	}
}

// A paid model tells its cost and the cost limit of a run; the apprentice
// counts the dollars of its calls with them.
func TestRunnerModelLimitsOfAPaidModel(t *testing.T) {
	neon, hydrogen := freeModel("neon", 9000), freeModel("hydrogen", 9000)
	neon.Cost = modelsapi.Cost{InputPerMtok: 3000000, OutputPerMtok: 15000000, CachedInputPerMtok: ptr(uint64(300000)), MaxRunUsd: ptr(2.0)}
	hydrogen.Cost = modelsapi.Cost{InputPerMtok: 500000, OutputPerMtok: 3000000}
	p := placeEnv(t, map[string]*engineHost{"a": newEngineHost(24000, eng("neon", "ready", 9000))}, "neon", neon, hydrogen)
	code, out := getLimits(t, p.url+"/models/neon", p.runner)
	want := map[string]any{"input_per_mtok": float64(3000000), "output_per_mtok": float64(15000000),
		"cached_input_per_mtok": float64(300000), "max_run_usd": float64(2)}
	if code != 200 || fmt.Sprint(out["cost"]) != fmt.Sprint(want) {
		t.Fatalf("cost of a paid model: %d %v, want %v", code, out["cost"], want)
	}
	// With no limit in the catalog, the answer has none.
	code, out = getLimits(t, p.url+"/models/hydrogen", p.runner)
	if code != 200 || fmt.Sprint(out["cost"]) != fmt.Sprint(map[string]any{"input_per_mtok": float64(500000), "output_per_mtok": float64(3000000)}) {
		t.Fatalf("cost of a paid model with no limit: %d %v", code, out["cost"])
	}
	if code, _ := getLimits(t, p.url+"/models/coder", ""); code != 401 {
		t.Fatalf("no token: %d", code)
	}
}

// With no catalog default for the task, the fixed model has no limits.
func TestRunnerModelLimitsOfTheFixedModel(t *testing.T) {
	p := placeEnv(t, map[string]*engineHost{"a": newEngineHost(24000, eng("usual", "ready", 9000))}, "")
	code, out := getLimits(t, p.url+"/models/coder", p.runner)
	if code != 200 || out["id"] != "coder" || len(out) != 1 {
		t.Fatalf("fixed model: %d %v", code, out)
	}
}
