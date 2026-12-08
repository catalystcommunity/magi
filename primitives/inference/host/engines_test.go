package host

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/inference/api"
)

// twoEngines is a host with the engine "local" and a second engine
// "careful" with the adapter name "careful-notes".
func twoEngines(t *testing.T, opts ...func(*Config)) (*env, *api.InferenceClient) {
	t.Helper()
	second := freePort(t)
	e := setup(t, 20*time.Second, append([]func(*Config){func(c *Config) {
		c.Engines = []Engine{{Command: []string{os.Args[0], "fake-engine", fmt.Sprint(second), "careful"}, Port: second,
			Model: "careful", Models: map[string]Variant{"careful-notes": {}}}}
	}}, opts...)...)
	rs := &rpc.Server{Verifier: e.h.ver}
	rs.Register("InferenceService", api.InferenceServiceOps(e.h))
	hs := httptest.NewServer(rpc.Mux(rs, nil))
	t.Cleanup(hs.Close)
	return e, api.NewInferenceClient(rpc.NewClient(hs.URL, rpc.StaticToken(e.tok(Scope))))
}

// ask sends a chat request for model and gives the status, the error type,
// and the model name of the answer.
func (e *env) ask(t *testing.T, model, extra string) (int, string, string) {
	t.Helper()
	key, done := e.releaseSignal(t)
	req, _ := http.NewRequest("POST", e.srv.URL+"/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"note":%q}`, model, extra)))
	req.Header.Set("Authorization", "Bearer "+e.tok(Scope))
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
		// Errorf, not Fatal: TestTwoEnginesAtOnce calls ask from
		// a second goroutine, which must still give its answer.
		t.Errorf("ask: the handler did not end its request within 2 seconds")
	}
	var out struct {
		Model string
		Error struct{ Type string }
	}
	json.Unmarshal(b, &out)
	return resp.StatusCode, out.Error.Type, out.Model
}

// engine gives the status of the engine of model.
func (e *env) engine(model string) api.EngineStatus {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	for _, es := range e.h.statusLocked().Engines {
		if es.Model == model {
			return es
		}
	}
	return api.EngineStatus{}
}

// waitEngine waits until the engine of model has the state want.
func waitEngine(t *testing.T, e *env, model, want string) {
	t.Helper()
	for i := 0; i < 600; i++ { // 30 s, as waitState
		if e.engine(model).State == want {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("engine %s: %+v, want %s", model, e.engine(model), want)
}

// engineList gives the model and the state of each engine.
func engineList(st api.Status) string {
	var out []string
	for _, es := range st.Engines {
		out = append(out, es.Model+":"+es.State)
	}
	return strings.Join(out, ",")
}

func TestLoadChangesTheEngine(t *testing.T) {
	e, c := twoEngines(t)
	ctx := context.Background()
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first engine: %d %s", code, model)
	}
	// The second engine is not loaded: the host refuses, and it does not
	// change its engine for a chat request.
	if code, kind, _ := e.ask(t, "careful", ""); code != 503 || kind != "not_loaded" {
		t.Fatalf("model of the second engine before a load: %d %s", code, kind)
	}
	if code, kind, _ := e.ask(t, "careful-notes", ""); code != 503 || kind != "not_loaded" {
		t.Fatalf("adapter name of the second engine before a load: %d %s", code, kind)
	}
	if e.engine("careful").State != "off" {
		t.Fatalf("a chat request started the second engine: %+v", e.engine("careful"))
	}
	// The engines have no need_mib: each one runs alone, so the load stops
	// the first engine.
	st, err := c.Load(ctx, api.LoadRequest{Model: "careful"})
	if err != nil || st.Model != "local" || st.Engines[0].State == "ready" || st.Engines[1].State != "starting" || st.Engines[1].HoldUntilMs == nil {
		t.Fatalf("load = %+v, %v", st, err)
	}
	if r := deref(st.Engines[0].Reason); r != "stopped to make room for careful" {
		t.Fatalf("reason of the first engine = %q", r)
	}
	if strings.Join(st.Models, ",") != "local,careful,careful-notes" {
		t.Fatalf("models after the load = %v", st.Models)
	}
	waitEngine(t, e, "careful", "ready")
	if code, _, model := e.ask(t, "careful", ""); code != 200 || model != "careful" {
		t.Fatalf("second engine after the load: %d %s", code, model)
	}
	if code, kind, _ := e.ask(t, "local", ""); code != 503 || kind != "not_loaded" {
		t.Fatalf("model of the first engine while the second is loaded: %d %s", code, kind)
	}
	// A load of the first engine stops the second one to make room, and
	// that ends its hold.
	st, err = c.Load(ctx, api.LoadRequest{Model: "local"})
	if err != nil || st.Model != "local" || st.Engines[1].HoldUntilMs != nil || st.Engines[0].State != "starting" || st.Engines[1].State == "ready" {
		t.Fatalf("load of the first engine = %+v, %v", st, err)
	}
	waitEngine(t, e, "local", "ready")
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first engine again: %d %s", code, model)
	}
}

func TestLoadOfAnUnknownModel(t *testing.T) {
	e, c := twoEngines(t)
	if _, err := c.Load(context.Background(), api.LoadRequest{Model: "nope"}); rpc.CodeOf(err) != 404 {
		t.Fatalf("load of an unknown model: %v", err)
	}
	// With more than one engine, a wrong name has no engine.
	if code, kind, _ := e.ask(t, "nope", ""); code != 503 || kind != "not_loaded" {
		t.Fatalf("unknown model on a host with two engines: %d %s", code, kind)
	}
	if e.state() != "off" {
		t.Fatalf("a refused request started the engine: %s", e.state())
	}
}

func TestOneEngineTakesEachName(t *testing.T) {
	e := setup(t, 20*time.Second)
	if code, _, model := e.ask(t, "some-other-name", ""); code != 200 || model != "local" {
		t.Fatalf("a host with one engine: %d %s", code, model)
	}
}

func TestHoldKeepsTheEngineUntilItEnds(t *testing.T) {
	e, c := twoEngines(t)
	ctx := context.Background()
	if _, err := c.Load(ctx, api.LoadRequest{Model: "careful", HoldSeconds: ptr(uint64(60))}); err != nil {
		t.Fatal(err)
	}
	waitState(t, e, "ready")
	e.advance(50 * time.Second)
	// A request moves the end of the hold to 60 s after it.
	if code, _, _ := e.ask(t, "careful", ""); code != 200 {
		t.Fatalf("request in the hold: %d", code)
	}
	e.advance(50 * time.Second)
	e.h.check(ctx)
	if e.engine("careful").State != "ready" {
		t.Fatal("the hold ended 50 s after a request, with a hold of 60 s")
	}
	e.advance(11 * time.Second)
	e.h.check(ctx)
	if es := e.engine("careful"); es.State == "ready" || es.HoldUntilMs != nil || deref(es.Reason) != "the hold ended" {
		t.Fatalf("the hold did not end 61 s after the last request: %+v", es)
	}
	// No keep_warm: the first engine starts with the next request.
	waitState(t, e, "off")
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first engine after the hold: %d %s", code, model)
	}
}

// With keep_warm, the first engine stays while a load holds a second
// engine next to it. When the hold ends, the second engine stops, and the
// first engine still runs.
func TestKeepWarmFirstEngineStaysThroughAHold(t *testing.T) {
	e, c := twoEngines(t, fits, func(c *Config) { c.KeepWarm = true })
	ctx := context.Background()
	waitEngine(t, e, "local", "ready")
	if _, err := c.Load(ctx, api.LoadRequest{Model: "careful", HoldSeconds: ptr(uint64(60))}); err != nil {
		t.Fatal(err)
	}
	waitEngine(t, e, "careful", "ready")
	if code, _, model := e.ask(t, "careful", ""); code != 200 || model != "careful" {
		t.Fatalf("second engine: %d %s", code, model)
	}
	if e.engine("local").State != "ready" {
		t.Fatalf("the load stopped the first engine: %+v", e.engine("local"))
	}
	e.advance(61 * time.Second)
	e.h.check(ctx)
	if es := e.engine("careful"); es.State == "ready" || deref(es.Reason) != "the hold ended" {
		t.Fatalf("second engine after the hold: %+v", es)
	}
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first engine after the hold: %d %s", code, model)
	}
}

// A load never stops an engine with a request in flight. With no room
// next to it, the load fails with no_room and tells why; after the request
// ended, the same load stops that engine.
func TestLoadDoesNotStopAnEngineWithARequestInFlight(t *testing.T) {
	e, c := twoEngines(t)
	if code, _, _ := e.ask(t, "local", ""); code != 200 {
		t.Fatal("first engine did not answer")
	}
	type answer struct {
		code  int
		model string
	}
	done := make(chan answer, 1)
	go func() {
		code, _, model := e.ask(t, "local", "slow")
		done <- answer{code, model}
	}()
	for i := 0; i < 200 && e.inFlight() == 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	_, err := c.Load(context.Background(), api.LoadRequest{Model: "careful"})
	if rpc.CodeOf(err) != 503 || !strings.Contains(err.Error(), "no_room: careful runs alone") || !strings.Contains(err.Error(), "local has 1 requests in flight") {
		t.Fatalf("load with a request in flight: %v", err)
	}
	if es := e.engine("careful"); es.State != "off" || !strings.HasPrefix(deref(es.Reason), "no_room: ") {
		t.Fatalf("status of the engine with no room: %+v", es)
	}
	if a := <-done; a.code != 200 || a.model != "local" {
		t.Fatalf("request in flight: %+v", a)
	}
	if e.engine("local").State != "ready" {
		t.Fatalf("first engine after the failed load: %+v", e.engine("local"))
	}
	if _, err := c.Load(context.Background(), api.LoadRequest{Model: "careful"}); err != nil {
		t.Fatalf("load after the request ended: %v", err)
	}
	waitEngine(t, e, "careful", "ready")
	if code, _, model := e.ask(t, "careful", ""); code != 200 || model != "careful" {
		t.Fatalf("second engine after the request ended: %d %s", code, model)
	}
}

// fits gives each engine of a test host 6000 MiB of need. The GPU of the
// fake sampler has 16000 MiB with 1000 MiB used, and the margin is 1000
// MiB: two engines fit, three do not.
func fits(c *Config) {
	c.GPUMarginMiB = 1000
	c.Engine.NeedMiB = 6000
	for i := range c.Engines {
		c.Engines[i].NeedMiB = 6000
	}
}

// thirdEngine adds the engine "fast".
func thirdEngine(t *testing.T) func(*Config) {
	port := freePort(t)
	return func(c *Config) {
		c.Engines = append(c.Engines, Engine{Command: []string{os.Args[0], "fake-engine", fmt.Sprint(port), "fast"}, Port: port, Model: "fast"})
	}
}

// Two engines run at the same time when the GPU memory permits, and a
// request for each runs at the same time. The host records the GPU memory
// that each ready engine uses.
func TestTwoEnginesAtOnce(t *testing.T) {
	e, c := twoEngines(t, fits)
	ctx := context.Background()
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first engine: %d %s", code, model)
	}
	st, err := c.Load(ctx, api.LoadRequest{Model: "careful"})
	if err != nil || engineList(st) != "local:ready,careful:starting" {
		t.Fatalf("load next to the first engine = %+v, %v", st, err)
	}
	waitEngine(t, e, "careful", "ready")
	// Both engines answer at the same time.
	type answer struct {
		code  int
		model string
	}
	done := make(chan answer, 2)
	for _, m := range []string{"local", "careful-notes"} {
		go func() {
			code, _, model := e.ask(t, m, "slow")
			done <- answer{code, model}
		}()
	}
	both := false
	for i := 0; i < 400 && !both; i++ {
		e.h.mu.Lock()
		both = e.h.slots[0].inFlight == 1 && e.h.slots[1].inFlight == 1
		e.h.mu.Unlock()
		time.Sleep(time.Millisecond)
	}
	if !both {
		t.Fatal("the requests to the two engines did not run at the same time")
	}
	got := map[string]int{}
	for range 2 {
		a := <-done
		got[a.model] = a.code
	}
	if got["local"] != 200 || got["careful-notes"] != 200 {
		t.Fatalf("answers %v", got)
	}
	// The GPU report has the memory of each engine process.
	e.h.mu.Lock()
	pids := map[int]int{e.h.slots[0].pid: 5100, e.h.slots[1].pid: 6300}
	e.h.mu.Unlock()
	e.s.set(Sample{GPUUtil: 0, GPUUsedMiB: 12400, GPUTotalMiB: 16000, EngineMiB: pids})
	e.h.check(ctx)
	st, err = c.Status(ctx, api.StatusRequest{})
	if err != nil || len(st.Engines) != 2 {
		t.Fatalf("status = %+v, %v", st, err)
	}
	for i, want := range []uint64{5100, 6300} {
		es := st.Engines[i]
		if es.UsedMib == nil || *es.UsedMib != want || es.NeedMib == nil || *es.NeedMib != want || es.State != "ready" || es.Port == 0 || es.LastUsedMs == nil {
			t.Fatalf("engine %d = %+v, want %d MiB", i, es, want)
		}
	}
	if st.State != "ready" || st.Model != "local" {
		t.Fatalf("status of the host = %+v", st)
	}
}

// With no room for a third engine, a load stops the engine that was used
// least recently and that has no request in flight.
func TestLoadStopsTheLeastRecentlyUsedEngine(t *testing.T) {
	e, c := twoEngines(t, thirdEngine(t), fits)
	ctx := context.Background()
	if code, _, _ := e.ask(t, "local", ""); code != 200 {
		t.Fatal("first engine did not answer")
	}
	if _, err := c.Load(ctx, api.LoadRequest{Model: "careful"}); err != nil {
		t.Fatal(err)
	}
	waitEngine(t, e, "careful", "ready")
	e.advance(time.Minute)
	if code, _, _ := e.ask(t, "careful", ""); code != 200 {
		t.Fatal("second engine did not answer")
	}
	e.advance(time.Minute)
	if code, _, _ := e.ask(t, "local", ""); code != 200 {
		t.Fatal("first engine did not answer")
	}
	// careful was used before local: it stops for fast.
	st, err := c.Load(ctx, api.LoadRequest{Model: "fast"})
	if err != nil || st.Engines[0].State != "ready" || st.Engines[1].State == "ready" || st.Engines[2].State != "starting" {
		t.Fatalf("load of a third engine = %+v, %v", engineList(st), err)
	}
	if r := deref(st.Engines[1].Reason); r != "stopped to make room for fast" || st.Engines[1].HoldUntilMs != nil {
		t.Fatalf("stopped engine = %+v", st.Engines[1])
	}
	waitEngine(t, e, "fast", "ready")
	if code, kind, _ := e.ask(t, "careful", ""); code != 503 || kind != "not_loaded" {
		t.Fatalf("a request for the stopped engine: %d %s", code, kind)
	}
	// Now local was used before fast: local stops for careful.
	e.advance(time.Minute)
	if code, _, _ := e.ask(t, "fast", ""); code != 200 {
		t.Fatal("third engine did not answer")
	}
	if st, err = c.Load(ctx, api.LoadRequest{Model: "careful"}); err != nil || st.Engines[0].State == "ready" || st.Engines[2].State != "ready" {
		t.Fatalf("second load = %+v, %v", engineList(st), err)
	}
}

// keep_warm holds the first engine: a load does not stop it, also when it
// is the least recently used one.
func TestLoadKeepsTheFirstEngineOfKeepWarm(t *testing.T) {
	e, c := twoEngines(t, thirdEngine(t), fits, func(c *Config) { c.KeepWarm = true })
	ctx := context.Background()
	waitEngine(t, e, "local", "ready")
	e.advance(time.Minute)
	if _, err := c.Load(ctx, api.LoadRequest{Model: "careful"}); err != nil {
		t.Fatal(err)
	}
	waitEngine(t, e, "careful", "ready")
	e.advance(time.Minute)
	st, err := c.Load(ctx, api.LoadRequest{Model: "fast"})
	if err != nil || st.Engines[0].State != "ready" || st.Engines[1].State == "ready" || st.Engines[2].State != "starting" {
		t.Fatalf("load of a third engine = %+v, %v", engineList(st), err)
	}
	waitEngine(t, e, "fast", "ready")
	if e.engine("local").State != "ready" {
		t.Fatalf("the load stopped the first engine of keep_warm: %+v", e.engine("local"))
	}
}

// When the host cannot make room, load fails with the type no_room, and
// the status tells why.
func TestLoadWithNoRoom(t *testing.T) {
	e, c := twoEngines(t, fits, func(c *Config) {
		c.KeepWarm = true
		c.Engines[0].NeedMiB = 9000
	})
	ctx := context.Background()
	waitEngine(t, e, "local", "ready")
	_, err := c.Load(ctx, api.LoadRequest{Model: "careful"})
	want := "no_room: careful needs 9000 MiB of GPU memory, and 8000 MiB are free (margin 1000 MiB); local is the first engine and keep_warm holds it"
	if rpc.CodeOf(err) != 503 || !strings.Contains(err.Error(), want) {
		t.Fatalf("load with no room: %v", err)
	}
	st, err := c.Status(ctx, api.StatusRequest{})
	if err != nil || st.Engines[1].State != "off" || deref(st.Engines[1].Reason) != want || st.Engines[1].HoldUntilMs != nil {
		t.Fatalf("status after no_room = %+v, %v", st, err)
	}
	if e.engine("local").State != "ready" {
		t.Fatalf("first engine after no_room: %+v", e.engine("local"))
	}
	if code, kind, _ := e.ask(t, "careful", ""); code != 503 || kind != "not_loaded" {
		t.Fatalf("a request for the engine with no room: %d %s", code, kind)
	}
}

// The rules of the owner come first: a busy host refuses a load, and the
// busy rule stops all engines with no request in flight.
func TestBusyHostRefusesALoadAndStopsTheEngines(t *testing.T) {
	e, c := twoEngines(t, fits)
	ctx := context.Background()
	if code, _, _ := e.ask(t, "local", ""); code != 200 {
		t.Fatal("first engine did not answer")
	}
	if _, err := c.Load(ctx, api.LoadRequest{Model: "careful"}); err != nil {
		t.Fatal(err)
	}
	waitEngine(t, e, "careful", "ready")
	e.s.set(Sample{GPUUtil: 0, GPUUsedMiB: 13000, GPUTotalMiB: 16000, Processes: []string{"rustc"}})
	e.h.check(ctx)
	waitState(t, e, "busy")
	for _, m := range []string{"local", "careful"} {
		if es := e.engine(m); es.State == "ready" || deref(es.Reason) != "machine busy: process rustc is running" {
			t.Fatalf("engine %s on a busy machine: %+v", m, es)
		}
	}
	_, err := c.Load(ctx, api.LoadRequest{Model: "careful"})
	if rpc.CodeOf(err) != 503 || !strings.Contains(err.Error(), "host_busy: the host is busy: process rustc is running") {
		t.Fatalf("load on a busy host: %v", err)
	}
}

func TestCheckEngines(t *testing.T) {
	first := Engine{Command: []string{"x"}, Port: 1, Model: "a", Models: map[string]Variant{"a-notes": {}}}
	if err := CheckEngines(Engine{Command: []string{"x"}, Port: 1}, nil); err != nil {
		t.Fatalf("one engine with no model name: %v", err)
	}
	if err := CheckEngines(first, []Engine{{Command: []string{"y"}, Port: 2, Model: "b"}}); err != nil {
		t.Fatalf("two engines: %v", err)
	}
	if err := CheckEngines(first, []Engine{{Command: []string{"y"}, Port: 2, Model: "a-notes"}}); err == nil {
		t.Fatal("a model name in two engines must be an error")
	}
	if err := CheckEngines(first, []Engine{{Command: []string{"y"}, Port: 2}}); err == nil {
		t.Fatal("a second engine with no model name must be an error")
	}
	// Engines run at the same time: each one needs its own port.
	if err := CheckEngines(first, []Engine{{Command: []string{"y"}, Port: 1, Model: "b"}}); err == nil || !strings.Contains(err.Error(), "port 1 is the port of a different engine") {
		t.Fatalf("two engines with one port: %v", err)
	}
}

// The memory of an engine that ended after the last sample is free: the
// sample still counts it as used.
func TestRoomCountsTheMemoryOfAnEngineThatEnded(t *testing.T) {
	cfg := Config{Engine: Engine{Port: 1, Model: "a", NeedMiB: 6000}, GPUMarginMiB: 1000,
		Engines: []Engine{{Port: 2, Model: "b", NeedMiB: 6000}, {Port: 3, Model: "c", NeedMiB: 6000}}}
	h := New(cfg, &fakeSampler{}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.sample = Sample{GPUTotalMiB: 16000, GPUUsedMiB: 13000, EngineMiB: map[int]int{101: 6000}}
	if _, err := h.roomLocked(2, false); err == nil || !strings.Contains(err.Error(), "c needs 6000 MiB of GPU memory, and 2000 MiB are free") {
		t.Fatalf("room with the memory of a different process: %v", err)
	}
	// Engine a used 6000 MiB of the sample, and it ended since.
	h.slots[0].stopPid = 101
	if stops, err := h.roomLocked(2, false); err != nil || len(stops) != 0 {
		t.Fatalf("room after the end of an engine: %v %v", stops, err)
	}
}
