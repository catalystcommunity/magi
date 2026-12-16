package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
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
	modelsapi "github.com/catalystcommunity/magi/primitives/models/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

func TestRunnerName(t *testing.T) {
	for _, c := range []struct {
		p    authn.Principal
		want string
	}{
		{authn.Principal{Subject: "runner:ht0", Kind: authn.KindService, Scopes: []string{ScopeRunner}}, "ht0"},
		{authn.Principal{Subject: "runner:ht0", Kind: authn.KindService}, ""},                                  // no scope
		{authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{ScopeRunner}}, ""}, // not a runner
		{authn.Principal{Subject: "runner:ht0", Kind: authn.KindUser, Scopes: []string{ScopeRunner}}, ""},      // a user
	} {
		got, err := runnerName(authn.With(context.Background(), c.p))
		if got != c.want || (c.want == "") != (err != nil) {
			t.Errorf("%+v: %q %v", c.p, got, err)
		}
	}
}

// The proxy needs a runner token, uses Magi's provider key and model, and
// never passes the runner token to the provider.
func TestModelProxy(t *testing.T) {
	var seen struct{ auth, model string }
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		seen.auth, seen.model = r.Header.Get("Authorization"), body["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer provider.Close()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	proxy := httptest.NewServer(ModelProxy(ver, &model.Client{BaseURL: provider.URL, Model: "coder-model", APIKey: "provider-key"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer proxy.Close()
	call := func(tok string) int {
		req, _ := http.NewRequest("POST", proxy.URL, strings.NewReader(`{"model":"anything","messages":[]}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	user, _ := iss.Issue(authn.Principal{Subject: "user:a@example.local", Kind: authn.KindUser, Scopes: []string{ScopeRunner}}, time.Hour)
	runner, _ := iss.Issue(authn.Principal{Subject: "runner:ht0", Kind: authn.KindService, Scopes: []string{ScopeRunner}}, time.Hour)
	if code := call(""); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code := call(user); code != 401 {
		t.Fatalf("user token: %d", code)
	}
	if code := call(runner); code != 200 || seen.auth != "Bearer provider-key" || seen.model != "coder-model" {
		t.Fatalf("runner: %d %+v", code, seen)
	}
}

// TestModelProxyStreams: the runner gets each chunk of a streamed answer
// when the provider sends it, not at the end. Else the idle limit of the
// apprentice cannot tell a slow answer from a provider that stopped.
func TestModelProxyStreams(t *testing.T) {
	release := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
		w.(http.Flusher).Flush()
		<-release
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer provider.Close()
	defer close(release)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	proxy := httptest.NewServer(ModelProxy(ver, &model.Client{BaseURL: provider.URL, Model: "m"}, nil, slog.New(slog.NewTextHandler(io.Discard, nil))))
	defer proxy.Close()
	runner, _ := iss.Issue(authn.Principal{Subject: "runner:ht0", Kind: authn.KindService, Scopes: []string{ScopeRunner}}, time.Hour)
	req, _ := http.NewRequest("POST", proxy.URL, strings.NewReader(`{"stream":true,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer "+runner)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got := make(chan string, 1)
	go func() {
		b := make([]byte, 100)
		n, _ := resp.Body.Read(b)
		got <- string(b[:n])
	}()
	select {
	case s := <-got:
		if !strings.Contains(s, `"content":"a"`) {
			t.Fatalf("first chunk: %q", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the first chunk did not come before the end of the answer")
	}
}

// proxyCatalog is a model catalog for the proxy tests. tasks has the
// default of the coding task (nil: no default). chain are the models that
// a select returns, in order; each name answers on the server of that
// name. A select that names a model returns only that model. down makes
// every call fail.
type proxyCatalog struct {
	modelsapi.ModelService
	mu    sync.Mutex
	tasks map[string]modelsapi.Selector
	chain []string
	bases map[string]string
	sel   []modelsapi.SelectRequest
	down  bool
	// attrs are the attributes of a model, by name.
	attrs map[string]map[string]string
	// byTask are the models of a select for a task, when the task is here.
	byTask map[string][]string
	// models are the models of the inference hosts, by name: a select
	// gives such a model as it is.
	models map[string]modelsapi.Model
}

func (f *proxyCatalog) ListModels(context.Context, modelsapi.ListModelsRequest) (modelsapi.ListModelsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := modelsapi.ListModelsResponse{Models: []modelsapi.Model{}}
	for _, n := range slices.Sorted(maps.Keys(f.models)) {
		out.Models = append(out.Models, f.models[n])
	}
	return out, nil
}

// ListTasks gives the tasks with a default, for the placement controller.
func (f *proxyCatalog) ListTasks(context.Context, modelsapi.ListTasksRequest) (modelsapi.ListTasksResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := modelsapi.ListTasksResponse{Tasks: []modelsapi.TaskDefault{}}
	for _, n := range slices.Sorted(maps.Keys(f.tasks)) {
		out.Tasks = append(out.Tasks, modelsapi.TaskDefault{Task: n, Selector: f.tasks[n]})
	}
	return out, nil
}

func (f *proxyCatalog) GetTask(_ context.Context, r modelsapi.GetTaskRequest) (modelsapi.TaskDefault, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return modelsapi.TaskDefault{}, rpc.Unavailable("down")
	}
	s, ok := f.tasks[r.Task]
	if !ok {
		return modelsapi.TaskDefault{}, rpc.NotFound("task %s", r.Task)
	}
	return modelsapi.TaskDefault{Task: r.Task, Selector: s}, nil
}

func (f *proxyCatalog) Select(_ context.Context, r modelsapi.SelectRequest) (modelsapi.SelectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return modelsapi.SelectResponse{}, rpc.Unavailable("down")
	}
	f.sel = append(f.sel, r)
	names := f.chain
	if ns, ok := f.byTask[deref(r.Task)]; ok {
		names = ns
	}
	if r.Selector != nil && r.Selector.Name != nil {
		names = []string{*r.Selector.Name}
	}
	out := modelsapi.SelectResponse{}
	for _, n := range names {
		if m, ok := f.models[n]; ok {
			out.Candidates = append(out.Candidates, modelsapi.Candidate{Model: m, Reason: "test"})
			continue
		}
		if _, ok := f.bases[n]; !ok {
			continue
		}
		out.Candidates = append(out.Candidates, modelsapi.Candidate{Model: modelsapi.Model{Name: n,
			Endpoint: modelsapi.Endpoint{BaseUrl: ptr(f.bases[n]), Model: n, KeyRef: ptr("inference")}, Attributes: f.attrs[n], Enabled: true}, Reason: "test"})
	}
	return out, nil
}

// proxyTest starts a model proxy with a catalog. def is the task default
// (nil: no default). chain are the models of a select, in order; each name
// gets a model endpoint that answers with the model name of the request,
// or 503 when the name is "busy".
func proxyTest(t *testing.T, def *modelsapi.Selector, chain ...string) (string, string, *proxyCatalog) {
	t.Helper()
	bases := map[string]string{}
	for _, n := range chain {
		n := n
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer inference-key" {
				http.Error(w, `{"error":{"message":"no key"}}`, 401)
				return
			}
			if n == "busy" {
				w.Header().Set("Retry-After", "1")
				http.Error(w, `{"error":{"message":"busy"}}`, 503)
				return
			}
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			w.Header().Set("Content-Type", "application/json")
			// The answer tells the reasoning effort of the request.
			content := "ok"
			if e, ok := body["reasoning_effort"].(string); ok {
				content += " effort=" + e
			}
			fmt.Fprintf(w, `{"model":%q,"choices":[{"message":{"role":"assistant","content":%q}}]}`, body["model"], content)
		}))
		t.Cleanup(srv.Close)
		bases[n] = srv.URL
	}
	// The fixed model: a local endpoint, so that the fallback of the proxy
	// is reachable from a test.
	fixed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer provider-key" {
			http.Error(w, `{"error":{"message":"no key"}}`, 401)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"model":%q,"choices":[{"message":{"role":"assistant","content":"ok"}}]}`, body["model"])
	}))
	t.Cleanup(fixed.Close)
	cat := &proxyCatalog{bases: bases, chain: chain}
	if def != nil {
		cat.tasks = map[string]modelsapi.Selector{"step." + CodeChange + ".work": *def}
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService}, time.Hour)
	srv := &rpc.Server{Verifier: ver, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv.Register("ModelService", modelsapi.ModelServiceOps(cat))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	router := &ModelRouter{Catalog: modelsapi.NewModelClient(rpc.NewClient(h.URL, rpc.StaticToken(tok))), Token: tokens.Static(tok),
		Keys: map[string]string{"inference": "inference-key"}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	proxy := httptest.NewServer(ModelProxy(ver, &model.Client{BaseURL: fixed.URL, Model: "fixed-model", APIKey: "provider-key"},
		router, slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(proxy.Close)
	runner, _ := iss.Issue(authn.Principal{Subject: "runner:ht0", Kind: authn.KindService, Scopes: []string{ScopeRunner}}, time.Hour)
	return proxy.URL, runner, cat
}

// callProxy calls the proxy and gives the answer body.
func callProxy(t *testing.T, url, tok, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// With no catalog default for the task, the proxy uses the fixed model.
func TestModelProxyNoCatalogDefault(t *testing.T) {
	url, runner, _ := proxyTest(t, nil, "local-coder")
	code, body := callProxy(t, url, runner, `{"model":"coder","messages":[]}`)
	if code != 200 || !strings.Contains(body, `"model":"fixed-model"`) {
		t.Fatalf("no default: %d %s", code, body)
	}
}

// With a task default, the proxy uses the catalog model and its key.
func TestModelProxyCatalogDefault(t *testing.T) {
	url, runner, cat := proxyTest(t, &modelsapi.Selector{Name: ptr("local-coder")}, "local-coder")
	code, body := callProxy(t, url, runner, `{"model":"coder","messages":[]}`)
	if code != 200 || !strings.Contains(body, `"model":"local-coder"`) {
		t.Fatalf("task default: %d %s", code, body)
	}
	cat.mu.Lock()
	last := cat.sel[len(cat.sel)-1]
	cat.mu.Unlock()
	if deref(last.Task) != "step."+CodeChange+".work" {
		t.Fatalf("select task: %s", deref(last.Task))
	}
}

// The reasoning_effort of a catalog endpoint goes to the model in place of
// the effort of the runner. A model with none gets the effort of the
// runner as it is.
func TestModelProxyReasoningEffort(t *testing.T) {
	url, runner, cat := proxyTest(t, &modelsapi.Selector{Name: ptr("gemini-4-neon")}, "gemini-4-neon", "local-coder")
	cat.mu.Lock()
	cat.models = map[string]modelsapi.Model{"gemini-4-neon": {Name: "gemini-4-neon", Endpoint: modelsapi.Endpoint{BaseUrl: ptr(cat.bases["gemini-4-neon"]),
		Model: "gemini-4-neon", KeyRef: ptr("inference"), ReasoningEffort: ptr("high")}, Enabled: true}}
	cat.mu.Unlock()
	code, body := callProxy(t, url, runner, `{"model":"coder","reasoning_effort":"low","messages":[]}`)
	if code != 200 || !strings.Contains(body, `"content":"ok effort=high"`) {
		t.Fatalf("catalog effort: %d %s", code, body)
	}
	code, body = callProxy(t, url, runner, `{"model":"local-coder","reasoning_effort":"low","messages":[]}`)
	if code != 200 || !strings.Contains(body, `"content":"ok effort=low"`) {
		t.Fatalf("runner effort: %d %s", code, body)
	}
}

// A named model: only that model, and only by name.
func TestModelProxyNamedModel(t *testing.T) {
	url, runner, cat := proxyTest(t, &modelsapi.Selector{Name: ptr("local-coder")}, "local-coder", "glm-5.3-coder")
	code, body := callProxy(t, url, runner, `{"model":"glm-5.3-coder","messages":[]}`)
	if code != 200 || !strings.Contains(body, `"model":"glm-5.3-coder"`) {
		t.Fatalf("named model: %d %s", code, body)
	}
	cat.mu.Lock()
	last := cat.sel[len(cat.sel)-1]
	cat.mu.Unlock()
	if last.Selector == nil || deref(last.Selector.Name) != "glm-5.3-coder" ||
		last.Selector.OnlyName == nil || !*last.Selector.OnlyName {
		t.Fatalf("select request: %+v", last)
	}
}

// A busy inference host answers 503; the next model of the chain answers.
func TestModelProxyBusyHost(t *testing.T) {
	url, runner, _ := proxyTest(t, &modelsapi.Selector{Name: ptr("busy")}, "busy", "local-coder")
	code, body := callProxy(t, url, runner, `{"model":"coder","messages":[]}`)
	if code != 200 || !strings.Contains(body, `"model":"local-coder"`) {
		t.Fatalf("busy host: %d %s", code, body)
	}
}

// A name that the catalog does not have: 400.
func TestModelProxyUnknownName(t *testing.T) {
	url, runner, _ := proxyTest(t, &modelsapi.Selector{Name: ptr("local-coder")}, "local-coder")
	code, body := callProxy(t, url, runner, `{"model":"no-such-model","messages":[]}`)
	if code != 400 || !strings.Contains(body, "no-such-model") {
		t.Fatalf("unknown name: %d %s", code, body)
	}
}

// A catalog that does not answer and a named model: 502, not the fixed
// model. The name is the choice of an operator, so the proxy must not
// send the call to an other model.
func TestModelProxyCatalogDownNamedModel(t *testing.T) {
	url, runner, cat := proxyTest(t, &modelsapi.Selector{Name: ptr("local-coder")}, "local-coder")
	cat.mu.Lock()
	cat.down = true
	cat.mu.Unlock()
	code, body := callProxy(t, url, runner, `{"model":"local-coder","messages":[]}`)
	if code != 502 || !strings.Contains(body, "local-coder") {
		t.Fatalf("catalog down: %d %s", code, body)
	}
}

// The proxy sends a catalog model through the transport of the router:
// that transport reaches the providers through the egress proxy and the
// inference hosts that connect out, which the client of the proxy cannot.
// (The models of the inference hosts have their own test: placement_test.go.)
func TestModelProxyRouterTransport(t *testing.T) {
	var seen []string
	hosts := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.URL.Host)
		if r.URL.Host != "models.example.local" {
			return nil, errors.New("no such host: " + r.URL.Host)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`))}, nil
	})
	// Only the transport of the router reaches the endpoint of the catalog.
	cat := &proxyCatalog{bases: map[string]string{"local-coder": "http://models.example.local/v1"}, chain: []string{"local-coder"},
		tasks: map[string]modelsapi.Selector{"step." + CodeChange + ".work": {Name: ptr("local-coder")}}}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService}, time.Hour)
	srv := &rpc.Server{Verifier: ver, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv.Register("ModelService", modelsapi.ModelServiceOps(cat))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	router := &ModelRouter{Catalog: modelsapi.NewModelClient(rpc.NewClient(h.URL, rpc.StaticToken(tok))), Token: tokens.Static(tok),
		Keys: map[string]string{"inference": "inference-key"}, Transport: hosts, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	proxy := httptest.NewServer(ModelProxy(ver, &model.Client{BaseURL: "http://fixed.invalid", Model: "fixed-model", APIKey: "provider-key"},
		router, slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(proxy.Close)
	runner, _ := iss.Issue(authn.Principal{Subject: "runner:ht0", Kind: authn.KindService, Scopes: []string{ScopeRunner}}, time.Hour)
	code, body := callProxy(t, proxy.URL, runner, `{"model":"coder","messages":[]}`)
	if code != 200 || !strings.Contains(body, "ok") {
		t.Fatalf("router transport: %d %s", code, body)
	}
	if len(seen) != 1 || seen[0] != "models.example.local" {
		t.Fatalf("the call did not go through the transport of the router: %v", seen)
	}
}

// A streamed answer of a catalog model still goes to the runner chunk by
// chunk, and a busy host does not stop the stream of the next model.
func TestModelProxyStreamsCatalog(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	bases := map[string]string{}
	for _, n := range []string{"busy", "local-coder"} {
		n := n
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if n == "busy" {
				w.Header().Set("Retry-After", "1")
				http.Error(w, `{"error":{"message":"busy"}}`, 503)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
			w.(http.Flusher).Flush()
			<-release
			io.WriteString(w, "data: [DONE]\n\n")
		}))
		t.Cleanup(srv.Close)
		mu.Lock()
		bases[n] = srv.URL
		mu.Unlock()
	}
	cat := &proxyCatalog{bases: bases, chain: []string{"busy", "local-coder"},
		tasks: map[string]modelsapi.Selector{"step." + CodeChange + ".work": {Name: ptr("busy")}}}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService}, time.Hour)
	srv := &rpc.Server{Verifier: ver, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv.Register("ModelService", modelsapi.ModelServiceOps(cat))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	router := &ModelRouter{Catalog: modelsapi.NewModelClient(rpc.NewClient(h.URL, rpc.StaticToken(tok))), Token: tokens.Static(tok),
		Keys: map[string]string{"inference": "inference-key"}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	proxy := httptest.NewServer(ModelProxy(ver, &model.Client{BaseURL: "http://fixed.invalid", Model: "fixed-model", APIKey: "provider-key"},
		router, slog.New(slog.NewTextHandler(io.Discard, nil))))
	t.Cleanup(proxy.Close)
	runner, _ := iss.Issue(authn.Principal{Subject: "runner:ht0", Kind: authn.KindService, Scopes: []string{ScopeRunner}}, time.Hour)
	req, _ := http.NewRequest("POST", proxy.URL, strings.NewReader(`{"model":"coder","stream":true,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer "+runner)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got := make(chan string, 1)
	go func() {
		b := make([]byte, 100)
		n, _ := resp.Body.Read(b)
		got <- string(b[:n])
	}()
	select {
	case s := <-got:
		if !strings.Contains(s, `"content":"a"`) {
			t.Fatalf("first chunk: %q", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the first chunk did not come before the end of the answer")
	}
	close(release)
}

// roundTripperFunc is a RoundTripper that one function makes.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The proxy sends the sampling of the model card (catalog attributes) in
// place of the sampling of the runner, to each model of the chain with its
// own values. A model with no sampling attributes gets the body as it is.
func TestModelProxySampling(t *testing.T) {
	var got []map[string]any
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		got = append(got, body)
		io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
	}))
	defer provider.Close()
	body := map[string]any{"model": "m", "temperature": 0.2, "messages": []any{}}
	card := &runnerModel{BaseURL: provider.URL, Model: "qwen4", Attributes: map[string]string{
		"sampling.temperature": "1.0", "sampling.top_p": "0.95", "sampling.top_k": "20", "sampling.min_p": "0", "base": "qwen4"}}
	plain := &runnerModel{BaseURL: provider.URL, Model: "other", Attributes: map[string]string{"base": "other"}}
	bad := &runnerModel{BaseURL: provider.URL, Model: "bad", Attributes: map[string]string{"sampling.top_k": "many"}}
	for _, m := range []*runnerModel{card, plain, bad} {
		resp, err := postModel(context.Background(), provider.Client(), m, m.BaseURL, body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	if g := got[0]; g["temperature"] != 1.0 || g["top_p"] != 0.95 || g["top_k"] != 20.0 || g["min_p"] != 0.0 || g["presence_penalty"] != nil {
		t.Fatalf("card model got %v", g)
	}
	for _, g := range got[1:] {
		if g["temperature"] != 0.2 || g["top_p"] != nil || g["top_k"] != nil {
			t.Fatalf("model without card sampling got %v", g)
		}
	}
	if body["temperature"] != 0.2 || body["top_k"] != nil {
		t.Fatalf("the body of the runner changed: %v", body)
	}
}

// upstreamAddr is a private address in the error of an outside system: an
// answer must not have it, and the log must have it.
const upstreamAddr = "db.example.local:5432"

var errUpstream = errors.New("dial tcp " + upstreamAddr + ": connect: connection refused")

// upstreamDown is a transport whose dial fails.
type upstreamDown struct{}

func (upstreamDown) RoundTrip(*http.Request) (*http.Response, error) { return nil, errUpstream }

// logBuffer is the log of a test system; servers write from other
// goroutines.
type logBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// take returns the log and empties it.
func (l *logBuffer) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.b.String()
	l.b.Reset()
	return s
}

// hiddenUpstream checks that the answer text has no upstream address and
// that the log has it.
func hiddenUpstream(t *testing.T, what, answer string, logs *logBuffer) {
	t.Helper()
	if strings.Contains(answer, upstreamAddr) {
		t.Fatalf("%s: the answer has the upstream address: %s", what, answer)
	}
	if l := logs.take(); !strings.Contains(l, upstreamAddr) {
		t.Fatalf("%s: the log does not have the upstream error:\n%s", what, l)
	}
}

// A catalog that does not answer is a bad gateway for the runner. The
// error of the call goes to the log, not into the answer.
func TestRunnerModelsHideTheCatalogError(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	logs := &logBuffer{}
	cat := rpc.NewClient("http://"+upstreamAddr, rpc.StaticToken("t"))
	cat.HTTP.Transport = upstreamDown{}
	router := &ModelRouter{Catalog: modelsapi.NewModelClient(cat), Log: slog.New(slog.NewTextHandler(logs, nil))}
	fixed := &model.Client{BaseURL: "http://fixed.invalid", Model: "fixed-model"}
	pm := http.NewServeMux()
	pm.Handle("/runner/v1/models/", RunnerModelLimits(ver, fixed, router))
	proxy := httptest.NewServer(pm)
	t.Cleanup(proxy.Close)
	runner, _ := iss.Issue(authn.Principal{Subject: "runner:ht0", Kind: authn.KindService, Scopes: []string{ScopeRunner}}, time.Hour)
	req, _ := http.NewRequest("GET", proxy.URL+"/runner/v1/models/careful", nil)
	req.Header.Set("Authorization", "Bearer "+runner)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct{ Error struct{ Message string } }
	json.NewDecoder(resp.Body).Decode(&out)
	if want := `the model catalog did not answer for model "careful"`; resp.StatusCode != 502 || out.Error.Message != "rpc 502: "+want {
		t.Fatalf("got %d %q, want 502 %q", resp.StatusCode, out.Error.Message, want)
	}
	hiddenUpstream(t, "runner models", out.Error.Message, logs)
}

// costWorkflow holds one code-change run whose work step a runner claims
// again and again: each claim is a new attempt in the history. Progress
// keeps its cost in the attempt, as the workflow service does.
type costWorkflow struct {
	workflowapi.WorkflowService
	mu       sync.Mutex
	model    string
	run      workflowapi.Run
	progress []workflowapi.ProgressRequest
	complete []workflowapi.CompleteRequest
}

func (w *costWorkflow) Claim(context.Context, workflowapi.ClaimRequest) (workflowapi.ClaimResponse, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := uint64(len(w.run.History) + 1)
	w.run.History = append(w.run.History, workflowapi.StepState{Step: "work", Attempt: n, Status: "claimed", Progress: []workflowapi.Progress{}})
	return workflowapi.ClaimResponse{Assignment: &workflowapi.Assignment{Run: w.run.Id, Step: "work", Attempt: n, Claim: fmt.Sprint("c", n),
		Owner: w.run.Owner, Vars: map[string]string{"model": w.model, "persona": Engineering, dispatchVar: testDispatch(w.run.Owner, Engineering)}}}, nil
}

func (w *costWorkflow) Heartbeat(context.Context, workflowapi.HeartbeatRequest) (workflowapi.Ack, error) {
	return workflowapi.Ack{Ok: true}, nil
}

func (w *costWorkflow) GetRun(context.Context, workflowapi.GetRunRequest) (workflowapi.Run, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	r := w.run
	r.History = slices.Clone(w.run.History)
	return r, nil
}

func (w *costWorkflow) Progress(_ context.Context, r workflowapi.ProgressRequest) (workflowapi.Ack, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.progress = append(w.progress, r)
	st := &w.run.History[len(w.run.History)-1]
	st.Progress = append(st.Progress, workflowapi.Progress{Note: r.Note, CostUsd: r.CostUsd})
	return workflowapi.Ack{Ok: true}, nil
}

func (w *costWorkflow) Complete(_ context.Context, r workflowapi.CompleteRequest) (workflowapi.Run, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.complete = append(w.complete, r)
	st := &w.run.History[len(w.run.History)-1]
	st.Status, st.Outcome = "done", ptr(r.Outcome)
	if r.Outcome == "lost" {
		st.Status = "failed"
	}
	return w.run, nil
}

// costEnv serves Magi with the runner service through the HTTP transport,
// a workflow with a code-change run of the model var model, and a catalog
// with the paid model "neon" (cost limit 1 dollar) and the free model
// "local". It gives the generated runner client.
func costEnv(t *testing.T, model string) (*magiapi.RunnerClient, *costWorkflow) {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	wf := &costWorkflow{model: model, run: workflowapi.Run{Id: "run_c", Definition: CodeChange, Owner: "user:a@example.local", Status: "running"}}
	wsrv := &rpc.Server{Verifier: ver, Log: log}
	wsrv.Register("WorkflowService", workflowapi.WorkflowServiceOps(wf))
	wh := httptest.NewServer(rpc.Mux(wsrv, nil))
	t.Cleanup(wh.Close)
	svcTok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService}, time.Hour)
	sys := New(Config{Workflow: wh.URL, ServiceToken: tokens.Static(svcTok), Runner: "pi"}, nil, log)
	endpoint := func(n string) modelsapi.Endpoint {
		return modelsapi.Endpoint{BaseUrl: ptr("http://" + n + ".invalid/v1"), Model: n, KeyRef: ptr("inference")}
	}
	sys.Router = catalogRouter(t, &proxyCatalog{
		tasks:  map[string]modelsapi.Selector{"step." + CodeChange + ".work": {Name: ptr("neon")}},
		byTask: map[string][]string{"step." + CodeChange + ".work": {"neon"}},
		models: map[string]modelsapi.Model{
			"neon":  {Name: "neon", Endpoint: endpoint("neon"), Enabled: true, Cost: modelsapi.Cost{InputPerMtok: 3000000, OutputPerMtok: 15000000, MaxRunUsd: ptr(1.0)}},
			"local": {Name: "local", Endpoint: endpoint("local"), Enabled: true},
		}})
	srv := &rpc.Server{Verifier: ver, Log: log}
	srv.Register("RunnerService", magiapi.RunnerServiceOps(&Runners{S: sys}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	tok, _ := iss.Issue(authn.Principal{Subject: "runner:pi", Kind: authn.KindService, Scopes: []string{ScopeRunner}}, time.Hour)
	return magiapi.NewRunnerClient(rpc.NewClient(h.URL, rpc.StaticToken(tok))), wf
}

// claimWork claims the work step, and gives the model var of the round
// (nil when the round did not start) and its step.
func claimWork(t *testing.T, c *magiapi.RunnerClient) (map[string]any, magiapi.RunnerStep) {
	t.Helper()
	res, err := c.Claim(context.Background(), magiapi.RunnerClaimRequest{Queue: "runner.pi.work", WaitMs: ptr(uint64(0))})
	if err != nil {
		t.Fatal(err)
	}
	if res.Assignment == nil {
		return nil, magiapi.RunnerStep{}
	}
	a := res.Assignment
	m := map[string]any{}
	if err := json.Unmarshal([]byte(a.Vars["model"]), &m); err != nil {
		t.Fatalf("model var %q: %v", a.Vars["model"], err)
	}
	return m, magiapi.RunnerStep{Run: a.Run, Step: a.Step, Claim: a.Claim}
}

// The cost limit is for the task: each work round gets the rest of the
// limit. The spend of a round comes with the progress notes of the runner
// (through the HTTP transport and the generated client), also from a round
// that the runner lost. With nothing left, no round starts: the step ends
// with the reason, and the checks and the review decide, as after the step
// limit.
func TestCostLimitIsForTheTask(t *testing.T) {
	ctx := context.Background()
	c, wf := costEnv(t, `{"name": "neon", "max_cost_usd": 1, "review_model": "neon"}`)
	m, st := claimWork(t, c)
	if m["max_cost_usd"] != 1.0 || m["name"] != "neon" || m["review_model"] != "neon" {
		t.Fatalf("model var of round 1: %v", m)
	}
	for _, cost := range []float64{0.25, 0.7} {
		if _, err := c.Progress(ctx, magiapi.RunnerProgressRequest{Step: st, Note: "step", CostUsd: ptr(cost)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Complete(ctx, magiapi.RunnerCompleteRequest{Step: st, Outcome: "done"}); err != nil {
		t.Fatal(err)
	}
	if p := wf.progress[1]; p.CostUsd == nil || *p.CostUsd != 0.7 || p.Claim != st.Claim {
		t.Fatalf("the workflow did not get the cost: %+v", p)
	}
	// Round 2 (a revise): 0.3 dollars are left. The runner loses it after
	// it reported 0.5 dollars, so the spend goes over the limit.
	m, st = claimWork(t, c)
	if v, _ := m["max_cost_usd"].(float64); v != 0.3 || m["name"] != "neon" {
		t.Fatalf("model var of round 2: %v", m)
	}
	if _, err := c.Progress(ctx, magiapi.RunnerProgressRequest{Step: st, Note: "step", CostUsd: ptr(0.5)}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Complete(ctx, magiapi.RunnerCompleteRequest{Step: st, Outcome: "lost"}); err != nil {
		t.Fatal(err)
	}
	// Round 3 does not start.
	if m, _ := claimWork(t, c); m != nil {
		t.Fatalf("a round started with nothing left: %v", m)
	}
	done := wf.complete[len(wf.complete)-1]
	want := map[string]string{"apprentice.status": "cost_limit", "apprentice.summary": "Stopped: cost limit: 1.20 of 1.00 dollars spent.",
		"apprentice.steps": "0", "apprentice.tool_calls": "0", "apprentice.error": "", "apprentice.blocked": "",
		"apprentice.guard_stop": "true", "apprentice.cost_usd": ""}
	if done.Outcome != "done" || done.Claim != "c3" || !maps.Equal(done.Outputs, want) {
		t.Fatalf("end of round 3: %+v", done)
	}
	if n := wf.progress[len(wf.progress)-1]; n.Note != "The work round does not start: cost limit: 1.20 of 1.00 dollars spent." || n.CostUsd != nil {
		t.Fatalf("note of round 3: %+v", n)
	}
	// The task record shows the spend of each round, the lost round, and
	// the total.
	run, _ := wf.GetRun(ctx, workflowapi.GetRunRequest{})
	tk := task(run)
	if tk.CostUsd == nil || *tk.CostUsd != 1.2 || len(tk.Steps) != 3 {
		t.Fatalf("task: %+v", tk)
	}
	if s := tk.Steps[0]; s.CostUsd == nil || *s.CostUsd != 0.7 || slices.ContainsFunc(s.Notes, func(n string) bool { return strings.HasPrefix(n, "lost") }) {
		t.Fatalf("round 1: %+v", s)
	}
	if s := tk.Steps[1]; s.CostUsd == nil || *s.CostUsd != 0.5 || s.Notes[len(s.Notes)-1] != "lost, cost $0.500" {
		t.Fatalf("lost round 2: %+v", s)
	}
	if s := tk.Steps[2]; s.CostUsd != nil {
		t.Fatalf("round 3 spent nothing: %+v", s)
	}
}

// The catalog limit of the model (cost.max_run_usd) is for the task too,
// also with no model var. A model with no cost is not limited, also with
// a max_cost_usd, and its var stays as it is.
func TestCostLimitOfTheCatalogAndOfAFreeModel(t *testing.T) {
	ctx := context.Background()
	c, _ := costEnv(t, "")
	_, st := claimWork(t, c)
	if _, err := c.Progress(ctx, magiapi.RunnerProgressRequest{Step: st, Note: "step", CostUsd: ptr(0.75)}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Complete(ctx, magiapi.RunnerCompleteRequest{Step: st, Outcome: "done"}); err != nil {
		t.Fatal(err)
	}
	if m, _ := claimWork(t, c); len(m) != 1 || m["max_cost_usd"] != 0.25 {
		t.Fatalf("model var of round 2 of the catalog model: %v", m)
	}

	c, wf := costEnv(t, `{"name": "local", "max_cost_usd": 1}`)
	for i := range 3 {
		res, err := c.Claim(ctx, magiapi.RunnerClaimRequest{Queue: "runner.pi.work", WaitMs: ptr(uint64(0))})
		if err != nil || res.Assignment == nil || res.Assignment.Vars["model"] != `{"name": "local", "max_cost_usd": 1}` {
			t.Fatalf("round %d of a free model: %+v, %v", i+1, res, err)
		}
		st := magiapi.RunnerStep{Run: res.Assignment.Run, Step: "work", Claim: res.Assignment.Claim}
		if _, err := c.Progress(ctx, magiapi.RunnerProgressRequest{Step: st, Note: "step", CostUsd: ptr(2.0)}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.Complete(ctx, magiapi.RunnerCompleteRequest{Step: st, Outcome: "done"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range wf.complete {
		if d.Outputs["apprentice.status"] == "cost_limit" {
			t.Fatalf("a free model was limited: %+v", d)
		}
	}
}
