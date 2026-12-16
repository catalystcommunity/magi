package compose

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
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

// fakeCatalog has task defaults and gives one candidate for each select:
// the model with the name of the selector, or "default-<task>".
type fakeCatalog struct {
	modelsapi.ModelService
	base     string
	bases    []string // more candidates after the first (decision)
	cal      map[string]float64
	attrs    map[string]string // of the first candidate
	tasks    map[string]modelsapi.Selector
	down     bool
	mu       sync.Mutex
	selects  []modelsapi.SelectRequest
	getTasks int
}

func (f *fakeCatalog) GetTask(_ context.Context, r modelsapi.GetTaskRequest) (modelsapi.TaskDefault, error) {
	f.mu.Lock()
	f.getTasks++
	f.mu.Unlock()
	if f.down {
		return modelsapi.TaskDefault{}, rpc.Unavailable("down")
	}
	s, ok := f.tasks[r.Task]
	if !ok {
		return modelsapi.TaskDefault{}, rpc.NotFound("task %s", r.Task)
	}
	return modelsapi.TaskDefault{Task: r.Task, Selector: s}, nil
}

func (f *fakeCatalog) ListModels(context.Context, modelsapi.ListModelsRequest) (modelsapi.ListModelsResponse, error) {
	return modelsapi.ListModelsResponse{Models: []modelsapi.Model{
		{Name: "coder-big", Enabled: true, Description: "A coding model.", Inference: &modelsapi.Inference{}},
		{Name: "agent-cli", Enabled: true, Description: "An agent.", Inference: &modelsapi.Inference{Host: ptr("host-a")}},
		{Name: "hosted-1", Enabled: true, Description: "A hosted model."},
		{Name: "old-1", Inference: &modelsapi.Inference{Host: ptr("host-b")}},
	}}, nil
}

func (f *fakeCatalog) ListTasks(context.Context, modelsapi.ListTasksRequest) (modelsapi.ListTasksResponse, error) {
	return modelsapi.ListTasksResponse{Tasks: []modelsapi.TaskDefault{
		{Task: "step.code-change.work", Selector: modelsapi.Selector{Name: ptr("coder-big")}, Description: ptr("The apprentice.")},
		{Task: "note-taker", Selector: modelsapi.Selector{Any: []string{"schema"}}},
	}}, nil
}

func (f *fakeCatalog) Select(_ context.Context, r modelsapi.SelectRequest) (modelsapi.SelectResponse, error) {
	f.mu.Lock()
	f.selects = append(f.selects, r)
	f.mu.Unlock()
	name := "default-" + deref(r.Task)
	if r.Selector != nil && r.Selector.Name != nil {
		name = *r.Selector.Name
	}
	m := modelsapi.Model{Name: name, Endpoint: modelsapi.Endpoint{BaseUrl: ptr(f.base), Model: name, KeyRef: ptr("inference")}, Enabled: true, Calibration: f.cal, Attributes: f.attrs}
	out := []modelsapi.Candidate{{Model: m, Reason: "test"}}
	for i, b := range f.bases {
		out = append(out, modelsapi.Candidate{Model: modelsapi.Model{Name: fmt.Sprintf("more-%d", i), Endpoint: modelsapi.Endpoint{BaseUrl: ptr(b), Model: "m", KeyRef: ptr("inference")}, Enabled: true, Calibration: f.cal}})
	}
	return modelsapi.SelectResponse{Candidates: out}, nil
}

func TestModelRouter(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: "service"}, time.Hour)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// The model endpoint answers with the model name of the request, and
	// needs the inference key.
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer inference-key" {
			http.Error(w, `{"error":{"message":"no key"}}`, 401)
			return
		}
		var in struct{ Model string }
		json.NewDecoder(r.Body).Decode(&in)
		fmt.Fprintf(w, `{"model":%q,"choices":[{"message":{"role":"assistant","content":"hi from %s"}}]}`, in.Model, in.Model)
	}))
	t.Cleanup(llm.Close)
	cat := &fakeCatalog{base: llm.URL, tasks: map[string]modelsapi.Selector{
		"persona-turn":       {All: []string{"chat"}},
		"persona.archimedes": {All: []string{"tools"}},
		"note-taker":         {All: []string{"notetaker"}},
	}}
	srv := &rpc.Server{Verifier: ver, Log: log}
	srv.Register("ModelService", modelsapi.ModelServiceOps(cat))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)

	static := model.Chain{{BaseURL: llm.URL, Model: "static", APIKey: "inference-key", HTTP: &http.Client{}}}
	r := &ModelRouter{Catalog: modelsapi.NewModelClient(rpc.NewClient(h.URL, nil)), Token: tokens.Static(tok),
		Keys: map[string]string{"inference": "inference-key"}, Log: log}
	persona := r.For("persona-turn", static)
	librarian := r.For("librarian", static)
	ctx := context.Background()
	served := func(c model.Chatter, ctx context.Context) string {
		t.Helper()
		m, err := c.Chat(ctx, []model.Message{{Role: "user", Content: "hi"}}, nil, 10)
		if err != nil {
			t.Fatal(err)
		}
		return m.Served
	}

	if got := served(persona, ctx); got != "default-persona-turn" {
		t.Errorf("task default: %s", got)
	}
	if got := served(librarian, ctx); got != "static" {
		t.Errorf("no default: %s", got)
	}
	pctx := WithModelTask(ctx, personaTask("persona:archimedes"))
	if got := served(persona, pctx); got != "default-persona.archimedes" {
		t.Errorf("persona default: %s", got)
	}
	// A person names a model for one request: strict.
	octx := modelVars(pctx, map[string]string{"model": `{"name":"glm-5.3"}`, "model_strict": "true"})
	if got := served(persona, octx); got != "glm-5.3" {
		t.Errorf("override: %s", got)
	}
	cat.mu.Lock()
	last := cat.selects[len(cat.selects)-1]
	cat.mu.Unlock()
	if deref(last.Task) != "persona.archimedes" || last.Strict == nil || !*last.Strict || *last.Selector.Name != "glm-5.3" {
		t.Errorf("select request: %+v", last)
	}
	// The note taker in the same turn: its own task, not the override.
	if got := served(librarian, backgroundModel(octx, "note-taker")); got != "default-note-taker" {
		t.Errorf("background: %s", got)
	}
	// A task with no default in the background falls to the task of the
	// model, then to the static chain; not to the persona.
	if got := served(librarian, backgroundModel(octx, "search-judge")); got != "static" {
		t.Errorf("background without default: %s", got)
	}
	// The cache: the same call does not ask the catalog again.
	cat.mu.Lock()
	n := cat.getTasks
	cat.mu.Unlock()
	served(persona, ctx)
	cat.mu.Lock()
	if cat.getTasks != n {
		t.Errorf("cache: %d task reads, want %d", cat.getTasks, n)
	}
	cat.mu.Unlock()
	// A catalog that is down: the static chain.
	r2 := &ModelRouter{Catalog: r.Catalog, Token: tokens.Static(tok), Keys: r.Keys, Log: log}
	cat.down = true
	if got := served(r2.For("persona-turn", static), ctx); got != "static" {
		t.Errorf("catalog down: %s", got)
	}
	// A nil static model stays nil (the part is off).
	if r.For("x", nil) != nil {
		t.Error("nil static")
	}
}

// fakeDecider is an inference host with decide.
type fakeDecider struct {
	inferenceapi.InferenceService
	down bool
	yes  float64 // 0 is 0.9
	got  inferenceapi.DecideRequest
}

func (f *fakeDecider) Decide(ctx context.Context, r inferenceapi.DecideRequest) (inferenceapi.DecideResponse, error) {
	if f.down {
		return inferenceapi.DecideResponse{}, rpc.Unavailable("host_busy")
	}
	if p, ok := authn.From(ctx); !ok || !slices.Contains(p.Scopes, "inference:use") {
		return inferenceapi.DecideResponse{}, rpc.Denied("inference:use is required")
	}
	f.got = r
	var out []inferenceapi.Answer
	yes := f.yes
	if yes == 0 {
		yes = 0.9
	}
	for _, q := range r.Questions {
		out = append(out, inferenceapi.Answer{Id: q.Id, Probs: []float64{yes, 1 - yes}, Answer: "yes", Confidence: max(yes, 1-yes)})
	}
	return inferenceapi.DecideResponse{Answers: out, Model: deref(r.Model), Ms: 3}, nil
}

func TestDecision(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	tok := func(sub string, scopes ...string) string {
		s, _ := iss.Issue(authn.Principal{Subject: sub, Kind: "service", Scopes: scopes}, time.Hour)
		return s
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	serve := func(name string, ops map[string]func(context.Context, []byte) ([]byte, error)) string {
		srv := &rpc.Server{Verifier: ver, Log: log}
		srv.Register(name, ops)
		h := httptest.NewServer(rpc.Mux(srv, nil))
		t.Cleanup(h.Close)
		return h.URL
	}
	busy, ok := &fakeDecider{down: true}, &fakeDecider{}
	busyURL := serve("InferenceService", inferenceapi.InferenceServiceOps(busy))
	okURL := serve("InferenceService", inferenceapi.InferenceServiceOps(ok))
	cat := &fakeCatalog{base: busyURL + "/v1", bases: []string{okURL + "/v1"}, cal: map[string]float64{"record": 1.5},
		tasks: map[string]modelsapi.Selector{"decide": {All: []string{"decide"}}}}
	catURL := serve("ModelService", modelsapi.ModelServiceOps(cat))
	sys := &System{Log: log}
	sys.Router = &ModelRouter{Catalog: modelsapi.NewModelClient(rpc.NewClient(catURL, nil)), Token: tokens.Static(tok("service:magi")),
		Keys: map[string]string{"inference": tok("service:magi", "inference:use")}, Log: log}
	qs := []magiapi.DecisionQuestion{{Id: "record", Type: "noul", Question: "Anything to keep?"}, {Id: "asks", Type: "noul", Question: "A question?"}}
	res, err := sys.Decide(context.Background(), DecisionTask, nil, false, "state", qs)
	if err != nil {
		t.Fatal(err)
	}
	if res.Model != "more-0" || len(res.Answers) != 2 || !res.Answers[0].Calibrated || res.Answers[1].Calibrated {
		t.Fatalf("decision: %+v", res)
	}
	if ok.got.Questions[0].Temperature == nil || *ok.got.Questions[0].Temperature != 1.5 || ok.got.Questions[1].Temperature != nil {
		t.Fatalf("temperatures: %+v", ok.got.Questions)
	}
	if _, err := sys.Decide(context.Background(), "no-such-task", nil, false, "state", qs); rpc.CodeOf(err) != 503 {
		t.Fatalf("no model: %v", err)
	}

	// The tool list_models: the models in use with where they run, and the
	// first model of each task. A model that is off is only counted.
	text := sys.describeModels(context.Background())
	for _, want := range []string{"- coder-big (an inference host that Magi selects): A coding model.", "- agent-cli (inference host host-a): An agent.",
		"- hosted-1 (a hosted provider)", "1 more models are in the catalog and not in use.",
		"- step.code-change.work: coder-big. The apprentice.", "- note-taker: the best model by score."} {
		if !strings.Contains(text, want) {
			t.Fatalf("list_models has no %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "old-1") || strings.Contains(text, "host-b") {
		t.Fatalf("a model that is off is in the list:\n%s", text)
	}

	// The host question: with no task "decide.host" in the catalog, the
	// models of "decide" answer, and they have no limit of their own.
	hq := magiapi.DecisionQuestion{Id: hostQuestionID, Type: "noul", Question: hostQuestion}
	yes, name, limit, err := sys.hostDecision(context.Background(), "state", hq)
	if err != nil || yes != 0.9 || name != "more-0" || limit != 0 {
		t.Fatalf("host decision with the task decide: %v %s %v %v", yes, name, limit, err)
	}
	// With the task, its first model answers, with the limit of the catalog.
	head := &fakeDecider{yes: 0.96}
	cat.mu.Lock()
	cat.base, cat.attrs = serve("InferenceService", inferenceapi.InferenceServiceOps(head))+"/v1", map[string]string{autoLimitAttribute: "0.95"}
	cat.tasks[HostDecisionTask] = modelsapi.Selector{Any: []string{"host-head", "decide"}}
	cat.mu.Unlock()
	// The router keeps the task of a catalog for some time.
	sys.Router.mu.Lock()
	sys.Router.tasks = nil
	sys.Router.mu.Unlock()
	yes, name, limit, err = sys.hostDecision(context.Background(), "state", hq)
	if err != nil || yes != 0.96 || name != "default-"+HostDecisionTask || limit != 0.95 {
		t.Fatalf("host decision with a head: %v %s %v %v", yes, name, limit, err)
	}
	if len(head.got.Questions) != 1 || head.got.Questions[0].Question != hostQuestion {
		t.Fatalf("the head got %+v", head.got.Questions)
	}
	// The head is down: the next model answers, with no limit of its own.
	head.down = true
	if yes, name, limit, err = sys.hostDecision(context.Background(), "state", hq); err != nil || yes != 0.9 || name != "more-0" || limit != 0 {
		t.Fatalf("fallback: %v %s %v %v", yes, name, limit, err)
	}
	for _, c := range []struct{ setting, model, want float64 }{{0, 0, autoLimit}, {0, 0.95, 0.95}, {0.9, 0.95, 0.9}, {0.9, 0, 0.9}} {
		if got := pickLimit(c.setting, c.model); got != c.want {
			t.Errorf("pickLimit(%v, %v) = %v, want %v", c.setting, c.model, got, c.want)
		}
	}

	// The note gate: off, yes, and no.
	if _, on := sys.noteGate(context.Background(), "Ana", "", "Hi"); on {
		t.Fatal("gate with NoteGate 0")
	}
	sys.Cfg.NoteGate = 0.15
	// A turn has the service token of Magi in its context; the host gets
	// the inference key.
	turn := rpc.WithToken(context.Background(), tok("service:magi"))
	if g, on := sys.noteGate(turn, "Ana", "", "My sister Bea moved to Oslo."); !on || g.Skip || g.Model != "more-0" {
		t.Fatalf("gate yes: %+v %v", g, on)
	}
	if !strings.Contains(ok.got.State, "Message from Ana to the assistant:\nMy sister Bea moved to Oslo.") || ok.got.Questions[0].Question != recordQuestion {
		t.Fatalf("gate request: %+v", ok.got)
	}
	ok.yes = 0.05
	if g, on := sys.noteGate(context.Background(), "Ana", "", "What time is it?"); !on || !g.Skip {
		t.Fatalf("gate no: %+v %v", g, on)
	}
}

// The sampling of a model card is in its catalog attributes; the client
// sends it. A value that is not a number skips the model. The
// reasoning_effort of the endpoint goes to the client.
func TestModelClientSampling(t *testing.T) {
	r := &ModelRouter{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	m := modelsapi.Model{Name: "qwen4", Endpoint: modelsapi.Endpoint{BaseUrl: ptr("http://m.example.local/v1/"), Model: "qwen4"},
		Attributes: map[string]string{"sampling.temperature": "1.0", "sampling.top_k": "20", "reasoning.keep": "true"}}
	c, ok := r.client(m)
	if !ok || c.Sampling.Temperature == nil || *c.Sampling.Temperature != 1.0 || c.Sampling.TopK == nil || *c.Sampling.TopK != 20 || !c.KeepReasoning {
		t.Fatalf("client %+v %v", c, ok)
	}
	if c.ReasoningEffort != "" {
		t.Fatalf("reasoning effort with none in the endpoint: %q", c.ReasoningEffort)
	}
	// The thinking level of the endpoint goes to the client.
	m.Endpoint.ReasoningEffort = ptr("medium")
	if c, ok := r.client(m); !ok || c.ReasoningEffort != "medium" {
		t.Fatalf("reasoning effort: %+v %v", c, ok)
	}
	m.Endpoint.ReasoningEffort = nil
	m.Attributes = map[string]string{"sampling.temperature": "warm"}
	if _, ok := r.client(m); ok {
		t.Fatal("a bad sampling value made a client")
	}
	m.Attributes = nil
	if c, ok := r.client(m); !ok || c.Sampling.Temperature != nil || c.KeepReasoning {
		t.Fatalf("no attributes: %+v", c)
	}
}

// startEnv is a model router that Magi started ago, with a start wait of
// limit, and a persona turn on the model gemma-4-12b of the inference
// hosts. No host is connected. log gets the log of the router.
func startEnv(t *testing.T, ago, limit time.Duration) (p *placeTest, log *bytes.Buffer, turn func(ctx context.Context) (model.Message, error)) {
	t.Helper()
	p = placeEnv(t, map[string]*engineHost{}, "gemma-4-12b", freeModel("gemma-4-12b", 9000))
	p.cat.tasks["persona-turn"] = modelsapi.Selector{Name: ptr("gemma-4-12b")}
	log = &bytes.Buffer{}
	p.router.Log = slog.New(slog.NewTextHandler(log, nil))
	p.router.Started, p.router.StartWait = time.Now().Add(-ago), limit
	static := model.Chain{{BaseURL: "http://static.invalid", Model: "static", HTTP: &http.Client{}}}
	turn = func(ctx context.Context) (model.Message, error) {
		return p.router.For("persona-turn", static).Chat(ctx, []model.Message{{Role: "user", Content: "hello"}}, nil, 10)
	}
	return p, log, turn
}

// noHostText is the error of a model of the inference hosts when no host
// is connected.
const noHostText = "gemma-4-12b: no host has it loaded or room to load it (no host is connected)"

// Right after a start of Magi, a call that finds no host connected waits
// for the first host, then selects again, and the host answers. The log
// has one line when the call waits and one when it goes on.
func TestModelRouterWaitsForAHostAfterTheStart(t *testing.T) {
	p, log, turn := startEnv(t, 0, 10*time.Second)
	go func() {
		time.Sleep(300 * time.Millisecond)
		p.connect("a", newEngineHost(24000, eng("gemma-4-12b", "ready", 9000)))
	}()
	start := time.Now()
	msg, err := turn(context.Background())
	if err != nil || msg.Served != "gemma-4-12b" || msg.Content != "ok" {
		t.Fatalf("turn: %+v %v", msg, err)
	}
	if waited := time.Since(start); waited < 300*time.Millisecond || waited > 5*time.Second {
		t.Fatalf("the call took %v", waited)
	}
	out := log.String()
	if strings.Count(out, "model call waits for an inference host to connect") != 1 ||
		strings.Count(out, "model call goes on") != 1 || !strings.Contains(out, `reason="a host connected"`) {
		t.Fatalf("log:\n%s", out)
	}
}

// With no host for the whole start wait, the call waits until the end of
// the limit and then fails as with no wait.
func TestModelRouterNoHostForTheWholeStartWait(t *testing.T) {
	_, log, turn := startEnv(t, 0, 500*time.Millisecond)
	start := time.Now()
	_, err := turn(context.Background())
	if err == nil || err.Error() != "no model answered: gemma-4-12b: "+noHostText {
		t.Fatalf("turn: %v", err)
	}
	if waited := time.Since(start); waited < 400*time.Millisecond || waited > 5*time.Second {
		t.Fatalf("the call took %v, want the end of the limit", waited)
	}
	if out := log.String(); strings.Count(out, "model call waits") != 1 || !strings.Contains(out, `reason="no host connected after the start"`) {
		t.Fatalf("log:\n%s", out)
	}
}

// At the end of the start wait and after it, a call does not wait: it
// fails at once, as before.
func TestModelRouterNoWaitAfterTheStartWait(t *testing.T) {
	for _, ago := range []time.Duration{10 * time.Second, 20 * time.Second} {
		_, log, turn := startEnv(t, ago, 10*time.Second)
		start := time.Now()
		_, err := turn(context.Background())
		if err == nil || err.Error() != "no model answered: gemma-4-12b: "+noHostText {
			t.Fatalf("started %v ago: %v", ago, err)
		}
		if waited := time.Since(start); waited > time.Second {
			t.Fatalf("started %v ago: the call took %v", ago, waited)
		}
		if out := log.String(); strings.Contains(out, "model call waits") {
			t.Fatalf("started %v ago: log:\n%s", ago, out)
		}
	}
}

// A context that ends ends the wait.
func TestModelRouterStartWaitEndsWithTheContext(t *testing.T) {
	_, log, turn := startEnv(t, 0, 30*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := turn(ctx)
	if err == nil || !strings.Contains(err.Error(), noHostText) {
		t.Fatalf("turn: %v", err)
	}
	if waited := time.Since(start); waited < 250*time.Millisecond || waited > 5*time.Second {
		t.Fatalf("the call took %v", waited)
	}
	if out := log.String(); !strings.Contains(out, `reason="the call ended"`) {
		t.Fatalf("log:\n%s", out)
	}
}

// With no start time, a call does not wait.
func TestModelRouterNoStartTimeNoWait(t *testing.T) {
	p, log, turn := startEnv(t, 0, 10*time.Second)
	p.router.Started = time.Time{}
	start := time.Now()
	if _, err := turn(context.Background()); err == nil || err.Error() != "no model answered: gemma-4-12b: "+noHostText {
		t.Fatalf("turn: %v", err)
	}
	if waited := time.Since(start); waited > time.Second || strings.Contains(log.String(), "model call waits") {
		t.Fatalf("the call took %v; log:\n%s", waited, log.String())
	}
}

// A connected host that is busy is not "no host": the call does not wait,
// also right after the start.
func TestModelRouterNoStartWaitWithABusyHost(t *testing.T) {
	p, log, turn := startEnv(t, 0, 10*time.Second)
	busy := newEngineHost(24000, eng("gemma-4-12b", "ready", 9000))
	busy.busy = "a game"
	p.connect("a", busy)
	for i := 0; !p.ih.anyConnected(); i++ {
		if i == 500 {
			t.Fatal("the host did not connect")
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	_, err := turn(context.Background())
	if err == nil || err.Error() != "no model answered: gemma-4-12b: gemma-4-12b: no host has it loaded or room to load it (a: busy)" {
		t.Fatalf("turn: %v", err)
	}
	if waited := time.Since(start); waited > time.Second || strings.Contains(log.String(), "model call waits") {
		t.Fatalf("the call took %v; log:\n%s", waited, log.String())
	}
}
