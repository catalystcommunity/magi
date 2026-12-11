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
	"os/exec"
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
	// The first engine starts with the next request.
	waitState(t, e, "off")
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first engine after the hold: %d %s", code, model)
	}
}

// A load holds the first engine as it holds the other engines: the engine
// does not stop for IdleStop, and it stops when the hold ends. After that,
// an engine that a request started with no load stops for IdleStop.
func TestHoldKeepsTheFirstEngine(t *testing.T) {
	e, c := twoEngines(t)
	ctx := context.Background()
	st, err := c.Load(ctx, api.LoadRequest{Model: "local", HoldSeconds: ptr(uint64(3600))})
	if err != nil {
		t.Fatal(err)
	}
	start := e.h.now()
	if got, want := deref64(st.Engines[0].HoldUntilMs), uint64(start.Add(time.Hour).UnixMilli()); got != want {
		t.Fatalf("hold of the first engine = %d, want %d", got, want)
	}
	waitEngine(t, e, "local", "ready")
	// IdleStop of the test host is 10 minutes.
	e.advance(10 * time.Minute)
	e.h.check(ctx)
	if es := e.engine("local"); es.State != "ready" || es.HoldUntilMs == nil {
		t.Fatalf("the first engine with a hold stopped at the idle time: %+v", es)
	}
	e.advance(50*time.Minute - time.Second)
	e.h.check(ctx)
	if es := e.engine("local"); es.State != "ready" {
		t.Fatalf("the first engine stopped 1 s before the end of its hold: %+v", es)
	}
	e.advance(time.Second)
	e.h.check(ctx)
	if es := e.engine("local"); es.State == "ready" || es.HoldUntilMs != nil || deref(es.Reason) != "the hold ended" {
		t.Fatalf("the first engine at the end of its hold: %+v", es)
	}
	waitEngine(t, e, "local", "off")
	// A request starts the engine with no load: no hold, and IdleStop
	// applies.
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first engine after the hold: %d %s", code, model)
	}
	if es := e.engine("local"); es.HoldUntilMs != nil {
		t.Fatalf("a request gave the first engine a hold: %+v", es)
	}
	e.advance(10*time.Minute - time.Second)
	e.h.check(ctx)
	if es := e.engine("local"); es.State != "ready" {
		t.Fatalf("the first engine stopped 1 s before the idle time: %+v", es)
	}
	e.advance(time.Second)
	e.h.check(ctx)
	if es := e.engine("local"); es.State == "ready" || deref(es.Reason) != "idle" {
		t.Fatalf("the first engine with no hold at the idle time: %+v", es)
	}
}

// A new load of the first engine moves the end of its hold, as the
// controller renews its holds.
func TestRenewedHoldMovesTheEndOfTheFirstEngine(t *testing.T) {
	e, c := twoEngines(t)
	ctx := context.Background()
	if _, err := c.Load(ctx, api.LoadRequest{Model: "local", HoldSeconds: ptr(uint64(3600))}); err != nil {
		t.Fatal(err)
	}
	waitEngine(t, e, "local", "ready")
	e.advance(30 * time.Minute)
	st, err := c.Load(ctx, api.LoadRequest{Model: "local", HoldSeconds: ptr(uint64(3600))})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := deref64(st.Engines[0].HoldUntilMs), uint64(e.h.now().Add(time.Hour).UnixMilli()); got != want {
		t.Fatalf("renewed hold of the first engine = %d, want %d", got, want)
	}
	// The end of the first hold passed.
	e.advance(31 * time.Minute)
	e.h.check(ctx)
	if es := e.engine("local"); es.State != "ready" {
		t.Fatalf("the first engine stopped at the end of the first hold: %+v", es)
	}
	e.advance(29 * time.Minute)
	e.h.check(ctx)
	if es := e.engine("local"); es.State == "ready" || deref(es.Reason) != "the hold ended" {
		t.Fatalf("the first engine at the end of the renewed hold: %+v", es)
	}
}

// With room, the first engine stays while a load holds a second engine
// next to it. When the hold ends, the second engine stops, and the first
// engine still answers.
func TestFirstEngineStaysThroughAHold(t *testing.T) {
	e, c := twoEngines(t, fits)
	ctx := context.Background()
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first engine: %d %s", code, model)
	}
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

// The defect of 2026-12-11 in dev: a repair load held an engine for one
// hour after its role went home, and the first engine had no room. release
// ends the hold: the host stops the engine at once with no request in
// flight, else when the request in flight ends. Then the first engine
// starts for a request.
func TestReleaseStopsTheEngine(t *testing.T) {
	e, c := twoEngines(t)
	ctx := context.Background()
	if _, err := c.Load(ctx, api.LoadRequest{Model: "careful", HoldSeconds: ptr(uint64(3600))}); err != nil {
		t.Fatal(err)
	}
	waitEngine(t, e, "careful", "ready")
	if code, kind, _ := e.ask(t, "local", ""); code != 503 || kind != "not_loaded" {
		t.Fatalf("first engine while the load holds careful: %d %s", code, kind)
	}
	st, err := c.Release(ctx, api.ReleaseRequest{Model: "careful"})
	if err != nil || st.Engines[1].State == "ready" || st.Engines[1].HoldUntilMs != nil || deref(st.Engines[1].Reason) != "released" {
		t.Fatalf("release = %+v, %v", st, err)
	}
	if strings.Join(st.Models, ",") != "local" {
		t.Fatalf("models after the release = %v", st.Models)
	}
	waitEngine(t, e, "careful", "off")
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first engine after the release: %d %s", code, model)
	}

	// A request in flight finishes first.
	if _, err := c.Load(ctx, api.LoadRequest{Model: "careful", HoldSeconds: ptr(uint64(3600))}); err != nil {
		t.Fatal(err)
	}
	waitEngine(t, e, "careful", "ready")
	done := make(chan int, 1)
	go func() {
		code, _, _ := e.ask(t, "careful", "slow")
		done <- code
	}()
	for i := 0; i < 200 && e.inFlight() == 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if e.inFlight() != 1 {
		t.Fatal("the slow request is not in flight")
	}
	if st, err = c.Release(ctx, api.ReleaseRequest{Model: "careful-notes"}); err != nil || st.Engines[1].State != "ready" || st.Engines[1].InFlight != 1 {
		t.Fatalf("release with a request in flight = %+v, %v", st, err)
	}
	if code := <-done; code != 200 {
		t.Fatalf("request in flight: %d", code)
	}
	if es := e.engine("careful"); es.State == "ready" || es.HoldUntilMs != nil || deref(es.Reason) != "released" {
		t.Fatalf("engine after the request in flight: %+v", es)
	}
	waitEngine(t, e, "careful", "off")
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first engine after the second release: %d %s", code, model)
	}
	// An engine with no hold does not change.
	if st, err = c.Release(ctx, api.ReleaseRequest{Model: "local"}); err != nil || st.Engines[0].State != "ready" {
		t.Fatalf("release of the first engine with no hold = %+v, %v", st, err)
	}
	if _, err := c.Release(ctx, api.ReleaseRequest{Model: "nope"}); rpc.CodeOf(err) != 404 || !strings.Contains(err.Error(), `no model "nope" on this host`) {
		t.Fatalf("release of an unknown model: %v", err)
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

// The index of an engine gives it no protection: a load stops an idle
// first engine that was used least recently, and the more recent engine
// stays.
func TestLoadStopsAnIdleFirstEngine(t *testing.T) {
	e, c := twoEngines(t, thirdEngine(t), fits)
	ctx := context.Background()
	if code, _, _ := e.ask(t, "local", ""); code != 200 {
		t.Fatal("first engine did not answer")
	}
	e.advance(time.Minute)
	if _, err := c.Load(ctx, api.LoadRequest{Model: "careful"}); err != nil {
		t.Fatal(err)
	}
	waitEngine(t, e, "careful", "ready")
	e.advance(time.Minute)
	st, err := c.Load(ctx, api.LoadRequest{Model: "fast"})
	if err != nil || st.Engines[0].State == "ready" || st.Engines[1].State != "ready" || st.Engines[2].State != "starting" {
		t.Fatalf("load of a third engine = %+v, %v", engineList(st), err)
	}
	if r := deref(st.Engines[0].Reason); r != "stopped to make room for fast" {
		t.Fatalf("reason of the first engine = %q", r)
	}
	waitEngine(t, e, "fast", "ready")
	if code, _, model := e.ask(t, "fast", ""); code != 200 || model != "fast" {
		t.Fatalf("third engine after the load: %d %s", code, model)
	}
}

// When the host cannot make room, load fails with the type no_room, and
// the status tells why.
func TestLoadWithNoRoom(t *testing.T) {
	e, c := twoEngines(t, fits, func(c *Config) {
		c.Engines[0].NeedMiB = 9000
	})
	ctx := context.Background()
	if code, _, _ := e.ask(t, "local", ""); code != 200 {
		t.Fatal("first engine did not answer")
	}
	// A request in flight keeps the first engine.
	done := make(chan int, 1)
	go func() {
		code, _, _ := e.ask(t, "local", "slow")
		done <- code
	}()
	for i := 0; i < 200 && e.inFlight() == 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	_, err := c.Load(ctx, api.LoadRequest{Model: "careful"})
	want := "no_room: careful needs 9000 MiB of GPU memory, and 8000 MiB are free (margin 1000 MiB); local has 1 requests in flight"
	if rpc.CodeOf(err) != 503 || !strings.Contains(err.Error(), want) {
		t.Fatalf("load with no room: %v", err)
	}
	st, err := c.Status(ctx, api.StatusRequest{})
	if err != nil || st.Engines[1].State != "off" || deref(st.Engines[1].Reason) != want || st.Engines[1].HoldUntilMs != nil {
		t.Fatalf("status after no_room = %+v, %v", st, err)
	}
	if code := <-done; code != 200 {
		t.Fatalf("request in flight: %d", code)
	}
	if e.engine("local").State != "ready" {
		t.Fatalf("first engine after no_room: %+v", e.engine("local"))
	}
	if code, kind, _ := e.ask(t, "careful", ""); code != 503 || kind != "not_loaded" {
		t.Fatalf("a request for the engine with no room: %d %s", code, kind)
	}
}

// fullGPU gives a test host the GPU of ht0-vr1 (an RTX 3090 with 24576
// MiB) with 23483 MiB free after the margin of 1024 MiB. measured sets the
// GPU memory that the host measured for the engine careful.
func fullGPU(t *testing.T, e *env) (measured func(int)) {
	t.Helper()
	e.s.set(Sample{GPUUtil: 0, GPUUsedMiB: 69, GPUTotalMiB: 24576, GPUs: []GPU{{Name: "RTX 3090", TotalMiB: 24576, UsedMiB: 69, Util: 0}}})
	e.h.check(context.Background())
	return func(mib int) {
		e.h.mu.Lock()
		e.h.slots[1].usedMiB, e.h.slots[1].usedMeasure = mib, "gpu_used"
		e.h.mu.Unlock()
	}
}

// An engine with no engine next to it needs only the total memory of the
// GPU, with no margin and no check of the free memory: a model that fills
// the GPU loads again after its first measure. A need above the total
// memory never loads.
func TestLoadAloneNeedsOnlyTheMemoryOfTheGPU(t *testing.T) {
	e, c := twoEngines(t, func(c *Config) { c.GPUMarginMiB = 1024 })
	ctx := context.Background()
	measured := fullGPU(t, e)
	measured(24577)
	_, err := c.Load(ctx, api.LoadRequest{Model: "careful"})
	want := "no_room: careful needs 24577 MiB of GPU memory, more than the 24576 MiB of the GPU"
	if rpc.CodeOf(err) != 503 || !strings.Contains(err.Error(), want) {
		t.Fatalf("load of a need above the GPU: %v", err)
	}
	if es := e.engine("careful"); es.State != "off" || deref(es.Reason) != want {
		t.Fatalf("status of the engine with a need above the GPU: %+v", es)
	}
	// A need of all the memory of the GPU fits.
	measured(24576)
	e.h.mu.Lock()
	stops, err := e.h.roomLocked(1, true)
	e.h.mu.Unlock()
	if err != nil || len(stops) != 0 {
		t.Fatalf("room for a need of all the GPU: %v %v", stops, err)
	}
	// The case of ht0-vr1: 23851 MiB of need, 23483 MiB free.
	measured(23851)
	st, err := c.Load(ctx, api.LoadRequest{Model: "careful"})
	if err != nil || engineList(st) != "local:off,careful:starting" {
		t.Fatalf("load of an engine that fills the GPU = %+v, %v", st, err)
	}
	waitEngine(t, e, "careful", "ready")
}

// Next to an engine that runs, the margin and the free memory apply. When
// that engine stops for the load, the engine that fills the GPU runs alone.
func TestLoadOfAnEngineThatFillsTheGPUNextToAnEngine(t *testing.T) {
	e, c := twoEngines(t, func(c *Config) { c.GPUMarginMiB = 1024 })
	ctx := context.Background()
	measured := fullGPU(t, e)
	measured(23851)
	if code, _, _ := e.ask(t, "local", ""); code != 200 {
		t.Fatal("first engine did not answer")
	}
	done := make(chan int, 1)
	go func() {
		code, _, _ := e.ask(t, "local", "slow")
		done <- code
	}()
	for i := 0; i < 200 && e.inFlight() == 0; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	_, err := c.Load(ctx, api.LoadRequest{Model: "careful"})
	want := "no_room: careful needs 23851 MiB of GPU memory, and 23483 MiB are free (margin 1024 MiB); local has 1 requests in flight"
	if rpc.CodeOf(err) != 503 || !strings.Contains(err.Error(), want) {
		t.Fatalf("load next to an engine with a request in flight: %v", err)
	}
	if code := <-done; code != 200 {
		t.Fatalf("request in flight: %d", code)
	}
	st, err := c.Load(ctx, api.LoadRequest{Model: "careful"})
	if err != nil || st.Engines[0].State == "ready" || st.Engines[1].State != "starting" {
		t.Fatalf("load after the request ended = %+v, %v", engineList(st), err)
	}
	if r := deref(st.Engines[0].Reason); r != "stopped to make room for careful" {
		t.Fatalf("reason of the first engine = %q", r)
	}
	waitEngine(t, e, "careful", "ready")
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

// Under steady traffic an engine always has a request in flight. When the
// busy rule starts, the host refuses new requests at once, also to the
// running engine, and its status says busy, so that Magi skips it. The
// request in flight finishes, and the engine then stops.
func TestBusyRuleRefusesNewRequestsWhileAnEngineHasARequestInFlight(t *testing.T) {
	e, c := twoEngines(t)
	ctx := context.Background()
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
	for i := 0; e.inFlight() == 0; i++ {
		if i == 200 {
			t.Fatal("the slow request is not in flight")
		}
		time.Sleep(5 * time.Millisecond)
	}
	e.s.set(Sample{GPUUtil: 0, GPUUsedMiB: 9000, GPUTotalMiB: 16000, Processes: []string{"rustc"}})
	e.h.check(ctx)
	st, err := c.Status(ctx, api.StatusRequest{})
	if err != nil || st.State != "busy" || deref(st.Reason) != "process rustc is running" {
		t.Fatalf("status while the busy rule holds: %+v, %v", st, err)
	}
	if len(st.Engines) == 0 || st.Engines[0].State != "ready" || st.Engines[0].InFlight != 1 {
		t.Fatalf("the engine with a request in flight: %+v", st.Engines)
	}
	if code, kind, _ := e.ask(t, "local", ""); code != 503 || kind != "host_busy" {
		t.Fatalf("a new request while the busy rule holds: %d %s, want 503 host_busy", code, kind)
	}
	if a := <-done; a.code != 200 || a.model != "local" {
		t.Fatalf("the request in flight: %+v", a)
	}
	e.h.check(ctx)
	if es := e.engine("local"); es.State == "ready" || deref(es.Reason) != "machine busy: process rustc is running" {
		t.Fatalf("engine after its last request on a busy machine: %+v", es)
	}
	waitEngine(t, e, "local", "off")
}

// Magi skips a host with an engine that stopped for the owner. When the
// owner's work ends, that reason goes, and a load starts the engine again.
func TestQuietHostClearsTheBusyReason(t *testing.T) {
	e, c := twoEngines(t, fits)
	ctx := context.Background()
	if _, err := c.Load(ctx, api.LoadRequest{Model: "careful"}); err != nil {
		t.Fatal(err)
	}
	waitEngine(t, e, "careful", "ready")
	e.s.set(Sample{GPUUtil: 0, GPUUsedMiB: 13000, GPUTotalMiB: 16000, Processes: []string{"rustc"}})
	e.h.check(ctx)
	waitState(t, e, "busy")
	e.s.set(Sample{GPUUtil: 0, GPUUsedMiB: 1000, GPUTotalMiB: 16000})
	e.h.check(ctx)
	e.advance(10 * time.Second)
	e.h.check(ctx)
	if es := e.engine("careful"); !strings.HasPrefix(deref(es.Reason), "machine busy") {
		t.Fatalf("the machine is not quiet for long enough yet, but the reason went: %+v", es)
	}
	e.advance(25 * time.Second)
	e.h.check(ctx)
	waitEngine(t, e, "careful", "off")
	if st := e.state(); st == "busy" {
		t.Fatalf("host state after quiet: %s", st)
	}
	for _, m := range []string{"local", "careful"} {
		if es := e.engine(m); es.Reason != nil {
			t.Fatalf("engine %s keeps a reason after quiet: %+v", m, es)
		}
	}
	if _, err := c.Load(ctx, api.LoadRequest{Model: "careful"}); err != nil {
		t.Fatalf("load after quiet: %v", err)
	}
	waitEngine(t, e, "careful", "ready")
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
	// Engine b runs next to the start of c: the room check applies.
	runs(h, 1, 102, 1)
	h.sample, h.sampleSeq = Sample{GPUTotalMiB: 16000, GPUUsedMiB: 13000, EngineMiB: map[int]int{101: 6000, 102: 6000}}, 2
	if _, err := h.roomLocked(2, false); err == nil || !strings.Contains(err.Error(), "c needs 6000 MiB of GPU memory, and 2000 MiB are free") {
		t.Fatalf("room with the memory of a different process: %v", err)
	}
	// Engine a used 6000 MiB of the sample, and it ended since.
	h.slots[0].stopPid = 101
	if stops, err := h.roomLocked(2, false); err != nil || len(stops) != 0 {
		t.Fatalf("room after the end of an engine: %v %v", stops, err)
	}
}

// runs gives engine i of h a ready process with pid that became ready at
// the sample number seq. The process is not started: roomLocked only reads
// the slot.
func runs(h *Host, i, pid int, seq uint64) {
	sl := h.slots[i]
	sl.cmd, sl.pid, sl.ready, sl.readySeq = &exec.Cmd{}, pid, true, seq
}

// nvidia-smi on Windows WDDM (ht0-vr1, ht0-gamelt1) reports no memory for
// each process: the sample has GPUUsedMiB only. GPUUsedMiB holds the memory
// of an engine that was ready when the sample began: the room check does
// not count its need again. It still counts the need of an engine that was
// not ready then.
func TestRoomWithoutMemoryOfEachProcess(t *testing.T) {
	cfg := Config{Engine: Engine{Port: 1, Model: "a", NeedMiB: 6000}, GPUMarginMiB: 1000,
		Engines: []Engine{{Port: 2, Model: "b", NeedMiB: 6000}, {Port: 3, Model: "c", NeedMiB: 6000}}}
	h := New(cfg, &fakeSampler{}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	// Engine a (6000 MiB) and 1000 MiB of other work are in the sample: 14000
	// less 7000 less the margin leaves 6000 MiB for b.
	runs(h, 0, 101, 1)
	h.sample, h.sampleSeq = Sample{GPUTotalMiB: 14000, GPUUsedMiB: 7000}, 2
	if stops, err := h.roomLocked(1, false); err != nil || len(stops) != 0 {
		t.Fatalf("room next to an engine in the sample: %v %v", stops, err)
	}
	// The sample began before a was ready: it has only a part of a.
	h.sampleSeq = 1
	if _, err := h.roomLocked(1, false); err == nil || !strings.Contains(err.Error(), "no_room: b needs 6000 MiB of GPU memory, and 0 MiB are free (margin 1000 MiB); a runs") {
		t.Fatalf("room next to an engine that was not ready in the sample: %v", err)
	}
	// Engine b starts after the sample: c has no room next to a and b, and a
	// load stops a (the least recently used) for c.
	h.sampleSeq = 2
	h.slots[1].pending = true
	h.slots[1].lastUsed = time.Now()
	if _, err := h.roomLocked(2, false); err == nil || !strings.Contains(err.Error(), "no_room: c needs 6000 MiB of GPU memory, and 0 MiB are free") {
		t.Fatalf("room next to an engine that starts: %v", err)
	}
	if stops, err := h.roomLocked(2, true); err != nil || len(stops) != 1 || stops[0] != 0 {
		t.Fatalf("stops for c: %v %v", stops, err)
	}
}

// Without memory for each process, a stopped process gives back its memory
// when the sample counts it: the process was ready when the sample began,
// and it ended after that.
func TestRoomWithoutMemoryOfEachProcessAfterAStop(t *testing.T) {
	cfg := Config{Engine: Engine{Port: 1, Model: "a", NeedMiB: 6000}, GPUMarginMiB: 1000,
		Engines: []Engine{{Port: 2, Model: "b", NeedMiB: 6000}, {Port: 3, Model: "c", NeedMiB: 6000}}}
	h := New(cfg, &fakeSampler{}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	runs(h, 0, 101, 1)
	runs(h, 1, 102, 1)
	h.sample, h.sampleSeq = Sample{GPUTotalMiB: 14000, GPUUsedMiB: 13000}, 2
	if _, err := h.roomLocked(2, false); err == nil || !strings.Contains(err.Error(), "no_room: c needs 6000 MiB of GPU memory, and 0 MiB are free") {
		t.Fatalf("room next to two engines: %v", err)
	}
	// The stop of a, as stopLocked does it for a real process.
	h.markStopLocked(0)
	h.slots[0].cmd, h.slots[0].ready = nil, false
	if got := h.stoppedMiBLocked(h.slots[0]); got != 6000 {
		t.Fatalf("memory of a process that stops = %d, want 6000", got)
	}
	if stops, err := h.roomLocked(2, false); err != nil || len(stops) != 0 {
		t.Fatalf("room after the stop of a: %v %v", stops, err)
	}
	// a ended while sample 2 ran: sample 2 holds it, sample 3 does not.
	h.slots[0].stopEnded, h.slots[0].stopEndSeq = true, 2
	if got := h.stoppedMiBLocked(h.slots[0]); got != 6000 {
		t.Fatalf("memory of a process that ended during the sample = %d, want 6000", got)
	}
	h.sample, h.sampleSeq = Sample{GPUTotalMiB: 14000, GPUUsedMiB: 7000}, 3
	if got := h.stoppedMiBLocked(h.slots[0]); got != 0 {
		t.Fatalf("memory of a process that ended before the sample = %d, want 0", got)
	}
}

// Two engines at once on a host whose GPU report has no memory for each
// process (Windows): the first engine is in GPUUsedMiB, and the load does
// not count it twice.
func TestTwoEnginesWithoutMemoryOfEachProcess(t *testing.T) {
	e, c := twoEngines(t, thirdEngine(t), fits)
	ctx := context.Background()
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first engine: %d %s", code, model)
	}
	// local (6000 MiB) and 1000 MiB of other work: 14000 less 7000 less the
	// margin leaves 6000 MiB.
	e.s.set(Sample{GPUUsedMiB: 7000, GPUTotalMiB: 14000})
	e.h.check(ctx)
	e.advance(time.Minute)
	st, err := c.Load(ctx, api.LoadRequest{Model: "careful"})
	if err != nil || engineList(st) != "local:ready,careful:starting,fast:off" {
		t.Fatalf("load next to the first engine = %+v, %v", st, err)
	}
	waitEngine(t, e, "careful", "ready")
	// careful started after the sample: fast has no room next to both, and
	// local is the least recently used.
	st, err = c.Load(ctx, api.LoadRequest{Model: "fast"})
	if err != nil || st.Engines[0].State == "ready" || st.Engines[1].State != "ready" || st.Engines[2].State != "starting" {
		t.Fatalf("load of a third engine = %+v, %v", engineList(st), err)
	}
	if r := deref(st.Engines[0].Reason); r != "stopped to make room for fast" {
		t.Fatalf("reason of the first engine = %q", r)
	}
	waitEngine(t, e, "fast", "ready")
}

// measureOf gives the measured memory of an engine and how the host
// measured it, or "none".
func measureOf(es api.EngineStatus) string {
	if es.UsedMib == nil {
		return "none"
	}
	return fmt.Sprintf("%d %s", *es.UsedMib, deref(es.UsedMeasure))
}

func deref64(p *uint64) uint64 {
	if p == nil {
		return 0
	}
	return *p
}

// gpuSample is a sample of one GPU with no memory for each process
// (nvidia-smi on Windows).
func gpuSample(used, total int) Sample {
	return Sample{GPUUsedMiB: used, GPUTotalMiB: total, GPUs: []GPU{{TotalMiB: total, UsedMiB: used}}}
}

// waitFirstSample waits for the first sample of Run, so that the samples
// of the test come after it.
func waitFirstSample(t *testing.T, e *env) {
	t.Helper()
	for i := 0; i < 600; i++ {
		e.h.mu.Lock()
		seq := e.h.sampleSeq
		e.h.mu.Unlock()
		if seq > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("Run took no sample")
}

// Without memory for each process (Windows), the host measures an engine
// one time: the used GPU memory of the first sample after the engine was
// ready, less that of the last sample before its start. GPU memory that
// other work takes later (a VR app while the engine runs) does not go
// into the measure. The next start of the engine takes a new measure. A
// per-process value replaces it, and stays live.
func TestGPUUsedMeasureIsTakenOnce(t *testing.T) {
	e := setup(t, 20*time.Second)
	ctx := context.Background()
	waitFirstSample(t, e)
	e.s.set(gpuSample(1000, 16000)) // other work
	e.h.check(ctx)
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first request: %d %s", code, model)
	}
	if got := measureOf(e.engine("local")); got != "none" {
		t.Fatalf("measure before a sample after ready: %s", got)
	}
	e.s.set(gpuSample(7000, 16000))
	e.h.check(ctx)
	if got := measureOf(e.engine("local")); got != "6000 gpu_used" {
		t.Fatalf("measure of the first sample after ready: %s, want 6000 gpu_used", got)
	}
	// A VR app takes 5000 MiB, and the memory of other work goes down
	// again: the measure stays.
	for _, used := range []int{12000, 13000, 4000} {
		e.s.set(gpuSample(used, 16000))
		e.h.check(ctx)
		if es := e.engine("local"); measureOf(es) != "6000 gpu_used" || es.NeedMib == nil || *es.NeedMib != 6000 || es.State != "ready" {
			t.Fatalf("engine after a sample with %d MiB used: %s, need %d, %s; want the measure 6000 gpu_used", used, measureOf(es), deref64(es.NeedMib), es.State)
		}
	}
	e.advance(11 * time.Minute)
	e.h.check(ctx)
	waitEngine(t, e, "local", "off")
	// The engine kept its measure as its need.
	if got := measureOf(e.engine("local")); got != "6000 gpu_used" {
		t.Fatalf("measure after the stop: %s", got)
	}
	// The base of the next start is a sample after the end of the engine.
	// Two samples: the end of the process can come just after the first.
	e.s.set(gpuSample(2000, 16000))
	e.h.check(ctx)
	e.h.check(ctx)
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("request after the stop: %d %s", code, model)
	}
	e.s.set(gpuSample(8500, 16000))
	e.h.check(ctx)
	if got := measureOf(e.engine("local")); got != "6500 gpu_used" {
		t.Fatalf("measure after the second start: %s, want 6500 gpu_used", got)
	}
	// The GPU report has the memory of the process: each sample changes it.
	e.h.mu.Lock()
	pid := e.h.slots[0].pid
	e.h.mu.Unlock()
	for _, mib := range []int{6200, 6400} {
		e.s.set(Sample{GPUUsedMiB: 9000, GPUTotalMiB: 16000, EngineMiB: map[int]int{pid: mib}})
		e.h.check(ctx)
		if got, want := measureOf(e.engine("local")), fmt.Sprintf("%d process", mib); got != want {
			t.Fatalf("per-process measure: %s, want %s", got, want)
		}
	}
}

// The host keeps a gpu_used measure after a stop as the need of the next
// start. Until the next start takes its own measure, measured_ms is before
// started_ms: Magi tells the measure of the earlier start by it.
func TestGPUUsedMeasureTimeAfterARestart(t *testing.T) {
	e := setup(t, 20*time.Second)
	ctx := context.Background()
	waitFirstSample(t, e)
	e.s.set(gpuSample(1000, 16000)) // other work
	e.h.check(ctx)
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first request: %d %s", code, model)
	}
	e.advance(time.Second)
	measuredAt := uint64(e.h.now().UnixMilli())
	e.s.set(gpuSample(21000, 24000))
	e.h.check(ctx)
	es := e.engine("local")
	if measureOf(es) != "20000 gpu_used" || deref64(es.MeasuredMs) != measuredAt || deref64(es.MeasuredMs) <= deref64(es.StartedMs) {
		t.Fatalf("first start: %s, measured_ms %d, started_ms %d; want 20000 gpu_used measured at %d", measureOf(es), deref64(es.MeasuredMs), deref64(es.StartedMs), measuredAt)
	}
	e.advance(11 * time.Minute)
	e.h.check(ctx)
	waitEngine(t, e, "local", "off")
	e.s.set(gpuSample(1000, 24000))
	e.h.check(ctx)
	e.h.check(ctx)
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("request after the stop: %d %s", code, model)
	}
	es = e.engine("local")
	if es.State != "ready" || measureOf(es) != "20000 gpu_used" || deref64(es.MeasuredMs) != measuredAt || deref64(es.StartedMs) <= measuredAt {
		t.Fatalf("second start before a sample: %s %s, measured_ms %d, started_ms %d; want the old measure with a measured_ms before started_ms", es.State, measureOf(es), deref64(es.MeasuredMs), deref64(es.StartedMs))
	}
	e.advance(time.Second)
	e.s.set(gpuSample(9000, 24000))
	e.h.check(ctx)
	if es = e.engine("local"); measureOf(es) != "8000 gpu_used" || deref64(es.MeasuredMs) <= deref64(es.StartedMs) {
		t.Fatalf("second start after a sample: %s, measured_ms %d, started_ms %d; want 8000 gpu_used after the start", measureOf(es), deref64(es.MeasuredMs), deref64(es.StartedMs))
	}
}

// A second engine starts next to an engine with a gpu_used measure: the
// change of the used GPU memory since its start is its measure.
func TestGPUUsedMeasureNextToAnEngine(t *testing.T) {
	e, c := twoEngines(t, fits)
	ctx := context.Background()
	waitFirstSample(t, e)
	e.s.set(gpuSample(1000, 16000)) // other work
	e.h.check(ctx)
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first engine: %d %s", code, model)
	}
	e.s.set(gpuSample(6500, 16000))
	e.h.check(ctx)
	if _, err := c.Load(ctx, api.LoadRequest{Model: "careful"}); err != nil {
		t.Fatal(err)
	}
	waitEngine(t, e, "careful", "ready")
	e.s.set(gpuSample(11800, 16000))
	e.h.check(ctx)
	if a, b := measureOf(e.engine("local")), measureOf(e.engine("careful")); a != "5500 gpu_used" || b != "5300 gpu_used" {
		t.Fatalf("measures %s and %s, want 5500 gpu_used and 5300 gpu_used", a, b)
	}
}

// When two engines start before the first sample after ready, the change
// of the used GPU memory holds both: the host takes no gpu_used measure,
// and the need of the configuration stays.
func TestGPUUsedMeasureOfTwoStarts(t *testing.T) {
	e, c := twoEngines(t, fits)
	ctx := context.Background()
	waitFirstSample(t, e)
	e.s.set(gpuSample(1000, 16000)) // other work
	e.h.check(ctx)
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first engine: %d %s", code, model)
	}
	if _, err := c.Load(ctx, api.LoadRequest{Model: "careful"}); err != nil {
		t.Fatal(err)
	}
	waitEngine(t, e, "careful", "ready")
	e.s.set(gpuSample(11800, 16000))
	e.h.check(ctx)
	for _, m := range []string{"local", "careful"} {
		if es := e.engine(m); measureOf(es) != "none" || es.NeedMib == nil || *es.NeedMib != 6000 {
			t.Fatalf("%s after two starts before a sample: %s, need %d; want no measure and the need 6000", m, measureOf(es), deref64(es.NeedMib))
		}
	}
}

// A host with one engine starts it again after an idle stop, also when
// the free memory less the margin is less than its need: the room check is
// for an engine that starts next to running engines. The busy rules of the
// owner decide on the memory of an engine alone.
func TestOneEngineStartsAgainAfterAnIdleStop(t *testing.T) {
	e := setup(t, 20*time.Second, func(c *Config) {
		c.GPUMarginMiB = 1000
		c.Engine.NeedMiB = 7500
	})
	ctx := context.Background()
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first request: %d %s", code, model)
	}
	e.s.set(Sample{GPUUsedMiB: 9000, GPUTotalMiB: 16000})
	e.h.check(ctx)
	e.advance(11 * time.Minute)
	e.h.check(ctx)
	if es := e.engine("local"); es.State == "ready" || deref(es.Reason) != "idle" {
		t.Fatalf("engine after the idle time: %+v", es)
	}
	waitEngine(t, e, "local", "off")
	// Other work uses 9000 MiB after the end of the engine: the owner rule
	// has 7000 MiB, but 16000 less 9000 less the margin is 6000 MiB, less
	// than the need.
	e.h.check(ctx)
	if st := e.state(); st != "off" {
		t.Fatalf("state before the request: %s", st)
	}
	if code, kind, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("request after the idle stop: %d %s", code, kind)
	}
	if es := e.engine("local"); es.State != "ready" || es.Reason != nil {
		t.Fatalf("engine after the request: %+v", es)
	}
}

// A request starts the one engine of a host again after a busy stop, also
// when its measured use is more than the free memory less the margin. The
// busy rules of the owner decide on the memory then.
func TestOneEngineStartsAgainAfterABusyStop(t *testing.T) {
	e := setup(t, 20*time.Second, func(c *Config) {
		c.GPUMarginMiB = 1000
	})
	ctx := context.Background()
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first request: %d %s", code, model)
	}
	e.h.mu.Lock()
	pid := e.h.slots[0].pid
	e.h.mu.Unlock()
	e.s.set(Sample{GPUUsedMiB: 9000, GPUTotalMiB: 16000, EngineMiB: map[int]int{pid: 7500}})
	e.h.check(ctx)
	if es := e.engine("local"); es.UsedMib == nil || *es.UsedMib != 7500 {
		t.Fatalf("measured use of the engine: %+v", es)
	}
	e.s.set(Sample{GPUUsedMiB: 9000, GPUTotalMiB: 16000, Processes: []string{"rustc"}})
	e.h.check(ctx)
	waitState(t, e, "busy")
	if es := e.engine("local"); deref(es.Reason) != "machine busy: process rustc is running" {
		t.Fatalf("engine on a busy machine: %+v", es)
	}
	waitEngine(t, e, "local", "off")
	// Quiet for the owner rule (8000 MiB free, 7000 needed), but 16000 less
	// 8000 less the margin is 7000 MiB, less than the 7500 MiB of the engine.
	e.s.set(Sample{GPUUsedMiB: 8000, GPUTotalMiB: 16000})
	e.h.check(ctx)
	e.advance(31 * time.Second)
	e.h.check(ctx)
	// The engine starts with the next request, not before it.
	if st := e.state(); st != "off" {
		t.Fatalf("state after the busy time: %s", st)
	}
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("request after the busy time: %d %s", code, model)
	}
	if es := e.engine("local"); es.State != "ready" {
		t.Fatalf("engine after the request: %+v", es)
	}
}
