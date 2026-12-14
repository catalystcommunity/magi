package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/models/api"
	"github.com/catalystcommunity/magi/primitives/models/internal/testenv"
	"github.com/catalystcommunity/magi/primitives/models/server"
	"github.com/catalystcommunity/magi/primitives/models/store"
)

func ptr[T any](v T) *T { return &v }

func TestCatalog(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, testenv.Database(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	keys := testenv.NewKeys(t)
	s := &rpc.Server{Verifier: keys.Verifier(t)}
	server.Register(s, &server.Service{DB: db})
	hs := httptest.NewServer(rpc.Mux(s, nil))
	t.Cleanup(hs.Close)
	client := func(sub string, scopes ...string) *api.ModelClient {
		return api.NewModelClient(rpc.NewClient(hs.URL, rpc.StaticToken(keys.Token(t, sub, scopes...))))
	}
	adm := client("service:magi", server.ScopeAdmin)
	user := client("user:alice@example.local")

	m := api.Model{Name: "gemma-4-12b-notetaker", Description: "Tuned for the note taker.",
		Endpoint: api.Endpoint{Model: "gemma-4-12b-notetaker", KeyRef: ptr("inference")}, Inference: &api.Inference{},
		Tags: []string{"local", "schema", "notetaker"}, Enabled: true}
	if _, err := user.PutModel(ctx, api.PutModelRequest{Model: m}); rpc.CodeOf(err) != 403 {
		t.Fatalf("put without admin: %v", err)
	}
	if _, err := adm.PutModel(ctx, api.PutModelRequest{Model: api.Model{Name: "Bad Name", Endpoint: m.Endpoint}}); rpc.CodeOf(err) != 400 {
		t.Fatalf("bad name: %v", err)
	}
	got, err := adm.PutModel(ctx, api.PutModelRequest{Model: m})
	if err != nil || got.UpdatedMs == 0 || got.Scores == nil {
		t.Fatalf("put: %+v %v", got, err)
	}
	if _, err := adm.PutModel(ctx, api.PutModelRequest{Model: api.Model{Name: "glm-5.3", Endpoint: api.Endpoint{BaseUrl: ptr("https://zen.example.local/v1"), Model: "glm-5.3", KeyRef: ptr("zen")},
		Tags: []string{"hosted", "schema", "tools"}, Cost: api.Cost{InputPerMtok: 600000, OutputPerMtok: 2200000}, Enabled: true}}); err != nil {
		t.Fatal(err)
	}
	sc, err := adm.Score(ctx, api.ScoreRequest{Name: m.Name, Scores: map[string]float64{"notetaker/data5-test": 0.93}, Calibration: map[string]float64{"record": 1.57}})
	if err != nil || sc.Scores["notetaker/data5-test"] != 0.93 || sc.Calibration["record"] != 1.57 {
		t.Fatalf("score: %+v %v", sc, err)
	}
	if g, err := user.GetModel(ctx, api.GetModelRequest{Name: m.Name}); err != nil || g.Endpoint.Model != "gemma-4-12b-notetaker" || g.Inference == nil || g.Endpoint.BaseUrl != nil {
		t.Fatalf("get: %+v %v", g, err)
	}
	if _, err := user.GetModel(ctx, api.GetModelRequest{Name: "nope"}); rpc.CodeOf(err) != 404 {
		t.Fatalf("get missing: %v", err)
	}
	if l, err := user.ListModels(ctx, api.ListModelsRequest{Tag: ptr("hosted")}); err != nil || len(l.Models) != 1 || l.Models[0].Name != "glm-5.3" {
		t.Fatalf("list: %+v %v", l, err)
	}
	if _, err := adm.PutTask(ctx, api.PutTaskRequest{Task: api.TaskDefault{Task: "note-taker",
		Selector: api.Selector{All: []string{"schema"}, RankBy: ptr("notetaker/data5-test")}}}); err != nil {
		t.Fatal(err)
	}
	if ts, err := user.ListTasks(ctx, api.ListTasksRequest{}); err != nil || len(ts.Tasks) != 1 {
		t.Fatalf("tasks: %+v %v", ts, err)
	}
	if tk, err := user.GetTask(ctx, api.GetTaskRequest{Task: "note-taker"}); err != nil || tk.Selector.All[0] != "schema" {
		t.Fatalf("get task: %+v %v", tk, err)
	}
	sel, err := user.Select(ctx, api.SelectRequest{Task: ptr("note-taker")})
	if err != nil || len(sel.Candidates) != 2 || sel.Candidates[0].Model.Name != m.Name {
		t.Fatalf("select: %+v %v", sel, err)
	}
	// A persona that asks for a hosted model by name, with no fallback.
	sel, err = user.Select(ctx, api.SelectRequest{Task: ptr("note-taker"), Selector: &api.Selector{Name: ptr("glm-5.3"), OnlyName: ptr(true)}})
	if err != nil || len(sel.Candidates) != 1 || sel.Candidates[0].Model.Name != "glm-5.3" || sel.Candidates[0].Reason != "named; cost date unknown" {
		t.Fatalf("select by name: %+v %v", sel, err)
	}
	// A task with no default: only the selector.
	sel, err = user.Select(ctx, api.SelectRequest{Task: ptr("decide"), Selector: &api.Selector{None: []string{"hosted"}}})
	if err != nil || len(sel.Candidates) != 1 {
		t.Fatalf("select no default: %+v %v", sel, err)
	}
	if d, err := adm.DeleteModel(ctx, api.DeleteModelRequest{Name: "glm-5.3"}); err != nil || !d.Deleted {
		t.Fatalf("delete: %+v %v", d, err)
	}
}

// memCatalog keeps the models in memory: the checks of put_model need no
// database.
type memCatalog struct {
	server.Catalog
	mu     sync.Mutex
	models map[string]api.Model
	tasks  map[string]api.TaskDefault
}

func (c *memCatalog) Models(context.Context) ([]api.Model, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []api.Model
	for _, n := range slices.Sorted(maps.Keys(c.models)) {
		out = append(out, c.models[n])
	}
	return out, nil
}

func (c *memCatalog) PutTask(_ context.Context, t api.TaskDefault) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tasks == nil {
		c.tasks = map[string]api.TaskDefault{}
	}
	c.tasks[t.Task] = t
	return nil
}

func (c *memCatalog) GetTask(_ context.Context, task string) (api.TaskDefault, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.tasks[task]
	if !ok {
		return api.TaskDefault{}, store.ErrNotFound
	}
	return t, nil
}

func (c *memCatalog) PutModel(_ context.Context, m api.Model) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.models[m.Name] = m
	return nil
}

func (c *memCatalog) GetModel(_ context.Context, name string) (api.Model, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m, ok := c.models[name]
	if !ok {
		return api.Model{}, store.ErrNotFound
	}
	// A copy, as from the database: a change of the answer is not stored
	// until a put.
	b, _ := json.Marshal(m)
	var out api.Model
	return out, json.Unmarshal(b, &out)
}

// A model of the inference hosts has no host in its endpoint: put_model
// refuses a base_url of an inference host, and a model with both a
// base_url and inference. A pinned model keeps its host in inference.
func TestPutModelEndpoint(t *testing.T) {
	ctx := context.Background()
	keys := testenv.NewKeys(t)
	s := &rpc.Server{Verifier: keys.Verifier(t)}
	server.Register(s, &server.Service{DB: &memCatalog{models: map[string]api.Model{}}})
	hs := httptest.NewServer(rpc.Mux(s, nil))
	t.Cleanup(hs.Close)
	adm := api.NewModelClient(rpc.NewClient(hs.URL, rpc.StaticToken(keys.Token(t, "service:magi", server.ScopeAdmin))))
	sha := strings.Repeat("ab", 32)
	free := api.Model{Name: "gemma-4-12b", Endpoint: api.Endpoint{Model: "gemma-4-12b", KeyRef: ptr("inference")}, Enabled: true,
		Inference: &api.Inference{NeedMib: ptr(uint64(9000)), File: &api.FileRef{Artifact: "sha256:" + sha, Sha256: sha, Size: 7 << 30},
			Adapters: []string{"gemma-4-12b-notetaker"}}}
	if _, err := adm.PutModel(ctx, api.PutModelRequest{Model: free}); err != nil {
		t.Fatalf("a model with no host: %v", err)
	}
	pinned := api.Model{Name: "claude-opus-5-5-cli", Endpoint: api.Endpoint{Model: "claude-opus-5-5", KeyRef: ptr("inference")}, Enabled: true,
		Inference: &api.Inference{Host: ptr("studio")}}
	if _, err := adm.PutModel(ctx, api.PutModelRequest{Model: pinned}); err != nil {
		t.Fatalf("a pinned model: %v", err)
	}
	if g, err := adm.GetModel(ctx, api.GetModelRequest{Name: "gemma-4-12b"}); err != nil || g.Inference == nil || g.Inference.File == nil ||
		g.Inference.File.Size != 7<<30 || len(g.Inference.Adapters) != 1 || g.Endpoint.BaseUrl != nil {
		t.Fatalf("get: %+v %v", g, err)
	}
	if g, err := adm.GetModel(ctx, api.GetModelRequest{Name: "claude-opus-5-5-cli"}); err != nil || g.Inference == nil || deref(g.Inference.Host) != "studio" {
		t.Fatalf("get pinned: %+v %v", g, err)
	}
	// A hosted model with a thinking level keeps it.
	hosted := api.Model{Name: "gemini-4-neon", Endpoint: api.Endpoint{BaseUrl: ptr("https://gemini.example.local/v1beta/openai/"), Model: "gemini-4-neon",
		KeyRef: ptr("gemini"), ReasoningEffort: ptr("high")}}
	if _, err := adm.PutModel(ctx, api.PutModelRequest{Model: hosted}); err != nil {
		t.Fatalf("a model with a reasoning effort: %v", err)
	}
	if g, err := adm.GetModel(ctx, api.GetModelRequest{Name: "gemini-4-neon"}); err != nil || deref(g.Endpoint.ReasoningEffort) != "high" {
		t.Fatalf("get reasoning effort: %+v %v", g, err)
	}
	// A paid model keeps the cost limit of a run.
	hosted.Cost = api.Cost{InputPerMtok: 3000000, OutputPerMtok: 15000000, MaxRunUsd: ptr(2.5)}
	if _, err := adm.PutModel(ctx, api.PutModelRequest{Model: hosted}); err != nil {
		t.Fatalf("a model with a cost limit: %v", err)
	}
	if g, err := adm.GetModel(ctx, api.GetModelRequest{Name: "gemini-4-neon"}); err != nil || g.Cost.MaxRunUsd == nil || *g.Cost.MaxRunUsd != 2.5 {
		t.Fatalf("get cost limit: %+v %v", g.Cost, err)
	}
	paid := func(limit float64) api.Model {
		return api.Model{Name: "x", Endpoint: api.Endpoint{BaseUrl: ptr("https://zen.example.local/v1"), Model: "x"},
			Cost: api.Cost{InputPerMtok: 1, OutputPerMtok: 1, MaxRunUsd: ptr(limit)}}
	}
	bad := []struct {
		name string
		m    api.Model
		want string
	}{
		{"host in the base_url", api.Model{Name: "gemma-4-12b-studio", Endpoint: api.Endpoint{BaseUrl: ptr("http://studio.revconn/v1"), Model: "gemma-4-12b"}},
			"names an inference host"},
		{"base_url and inference", api.Model{Name: "x", Endpoint: api.Endpoint{BaseUrl: ptr("https://zen.example.local/v1"), Model: "x"}, Inference: &api.Inference{}},
			"has no endpoint base_url"},
		{"neither", api.Model{Name: "x", Endpoint: api.Endpoint{Model: "x"}}, "base_url or inference is required"},
		{"no engine model", api.Model{Name: "x", Inference: &api.Inference{}}, "endpoint model is required"},
		{"bad file", api.Model{Name: "x", Endpoint: api.Endpoint{Model: "x"}, Inference: &api.Inference{File: &api.FileRef{Artifact: "a", Sha256: "AB", Size: 1}}},
			"sha256 (64 lowercase hex digits)"},
		{"bad pin", api.Model{Name: "x", Endpoint: api.Endpoint{Model: "x"}, Inference: &api.Inference{Host: ptr("a b")}}, "inference host"},
		{"bad reasoning effort", api.Model{Name: "x", Endpoint: api.Endpoint{BaseUrl: ptr("https://zen.example.local/v1"), Model: "x", ReasoningEffort: ptr("max")}},
			"reasoning_effort"},
		{"cost limit 0", paid(0), "max_run_usd must be a number of dollars above 0"},
		{"negative cost limit", paid(-2), "max_run_usd must be a number of dollars above 0"},
	}
	for _, c := range bad {
		_, err := adm.PutModel(ctx, api.PutModelRequest{Model: c.m})
		if rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want 400 with %q", c.name, err, c.want)
		}
	}
}

// A model with the tag choice-only is not in a selection by tags, cost, or
// rank, also when it matches each field and is free. A selector that names
// it gets it first, and its fallback has no other choice-only model.
func TestSelectChoiceOnly(t *testing.T) {
	ctx := context.Background()
	keys := testenv.NewKeys(t)
	s := &rpc.Server{Verifier: keys.Verifier(t)}
	server.Register(s, &server.Service{DB: &memCatalog{models: map[string]api.Model{}}})
	hs := httptest.NewServer(rpc.Mux(s, nil))
	t.Cleanup(hs.Close)
	adm := api.NewModelClient(rpc.NewClient(hs.URL, rpc.StaticToken(keys.Token(t, "service:magi", server.ScopeAdmin))))
	user := api.NewModelClient(rpc.NewClient(hs.URL, rpc.StaticToken(keys.Token(t, "user:alice@example.local"))))
	paid := func(name string) api.Model {
		return api.Model{Name: name, Endpoint: api.Endpoint{BaseUrl: ptr("https://gemini.example.local/v1beta/openai/"), Model: name, KeyRef: ptr("gemini")},
			Tags: []string{"tools", "choice-only"}, Scores: map[string]float64{"persona/test": 0.99}, Enabled: true}
	}
	for _, m := range []api.Model{
		paid("gemini-4-neon"),
		paid("gemini-4-flash"),
		{Name: "qwen-local", Endpoint: api.Endpoint{Model: "qwen-local", KeyRef: ptr("inference")}, Inference: &api.Inference{},
			Tags: []string{"local", "tools"}, Enabled: true},
		{Name: "glm-5.3", Endpoint: api.Endpoint{BaseUrl: ptr("https://zen.example.local/v1"), Model: "glm-5.3", KeyRef: ptr("zen")},
			Tags: []string{"hosted", "tools"}, Enabled: true},
	} {
		if _, err := adm.PutModel(ctx, api.PutModelRequest{Model: m}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := adm.PutTask(ctx, api.PutTaskRequest{Task: api.TaskDefault{Task: "persona-turn",
		Selector: api.Selector{All: []string{"tools"}, None: []string{"hosted"}, RankBy: ptr("persona/test")}}}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		sel  *api.Selector
		want string
	}{
		{"the task default", nil, "qwen-local (matches; no persona/test score; free)"},
		{"tags only, no rank", &api.Selector{None: []string{}, RankBy: ptr("")}, "glm-5.3 (matches; free), qwen-local (matches; free)"},
		{"named, with fallback", &api.Selector{Name: ptr("gemini-4-neon")},
			"gemini-4-neon (named), qwen-local (matches; no persona/test score; free)"},
		{"named, no fallback", &api.Selector{Name: ptr("gemini-4-neon"), OnlyName: ptr(true)}, "gemini-4-neon (named)"},
	}
	for _, c := range cases {
		res, err := user.Select(ctx, api.SelectRequest{Task: ptr("persona-turn"), Selector: c.sel})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		var got []string
		for _, x := range res.Candidates {
			got = append(got, x.Model.Name+" ("+x.Reason+")")
		}
		if strings.Join(got, ", ") != c.want {
			t.Errorf("%s: %v, want %s", c.name, got, c.want)
		}
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// measure keeps the highest measure of the last 7 days and sets need_mib
// to it plus a margin. It does not change a need that an operator set by
// hand. A caller with no measure scope gets 403.
func TestMeasure(t *testing.T) {
	ctx := context.Background()
	keys := testenv.NewKeys(t)
	s := &rpc.Server{Verifier: keys.Verifier(t)}
	now := time.UnixMilli(1_800_000_000_000)
	db := &memCatalog{models: map[string]api.Model{}}
	server.Register(s, &server.Service{DB: db, Now: func() time.Time { return now }})
	hs := httptest.NewServer(rpc.Mux(s, nil))
	t.Cleanup(hs.Close)
	client := func(scopes ...string) *api.ModelClient {
		return api.NewModelClient(rpc.NewClient(hs.URL, rpc.StaticToken(keys.Token(t, "service:magi", scopes...))))
	}
	adm, magi, user := client(server.ScopeAdmin), client(server.ScopeMeasure), client()
	learn := api.Model{Name: "gemma-4-12b", Endpoint: api.Endpoint{Model: "gemma-4-12b", KeyRef: ptr("inference")}, Inference: &api.Inference{}, Enabled: true}
	hand := api.Model{Name: "qwen3.6-35b-a3b", Endpoint: api.Endpoint{Model: "qwen3.6-35b-a3b", KeyRef: ptr("inference")},
		Inference: &api.Inference{NeedMib: ptr(uint64(23000))}, Enabled: true}
	provider := api.Model{Name: "glm-5.3", Endpoint: api.Endpoint{BaseUrl: ptr("https://zen.example.local/v1"), Model: "glm-5.3"}, Enabled: true}
	for _, m := range []api.Model{learn, hand, provider} {
		if _, err := adm.PutModel(ctx, api.PutModelRequest{Model: m}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := user.Measure(ctx, api.MeasureRequest{Name: "gemma-4-12b", Mib: 9000}); rpc.CodeOf(err) != 403 || !strings.Contains(err.Error(), server.ScopeMeasure) {
		t.Fatalf("measure with no scope: %v, want 403", err)
	}
	need := func(m api.Model) string {
		if m.Inference == nil || m.Inference.NeedMib == nil {
			return "none"
		}
		if mm := m.Inference.NeedMeasured; mm != nil {
			return fmt.Sprintf("%d (measured %d at %d)", *m.Inference.NeedMib, mm.Mib, mm.AtMs)
		}
		return fmt.Sprintf("%d (by hand)", *m.Inference.NeedMib)
	}
	steps := []struct {
		after time.Duration
		mib   uint64
		want  string
	}{
		{0, 9000, "9512 (measured 9000 at 1800000000000)"},
		// A lower measure in the window does not lower the need.
		{time.Hour, 8000, "9512 (measured 9000 at 1800000000000)"},
		// A higher one raises it.
		{time.Hour, 9600, "10112 (measured 9600 at 1800007200000)"},
		// After 7 days, a lower measure replaces the old one.
		{7 * 24 * time.Hour, 8000, "8512 (measured 8000 at 1800612000000)"},
	}
	for i, st := range steps {
		now = now.Add(st.after)
		got, err := magi.Measure(ctx, api.MeasureRequest{Name: "gemma-4-12b", Mib: st.mib})
		if err != nil || need(got) != st.want {
			t.Fatalf("step %d: %s, %v; want %s", i, need(got), err, st.want)
		}
		if stored := db.models["gemma-4-12b"]; need(stored) != st.want {
			t.Fatalf("step %d: stored %s, want %s", i, need(stored), st.want)
		}
	}
	got, err := magi.Measure(ctx, api.MeasureRequest{Name: "qwen3.6-35b-a3b", Mib: 22800})
	if err != nil || need(got) != "23000 (by hand)" || need(db.models["qwen3.6-35b-a3b"]) != "23000 (by hand)" {
		t.Fatalf("a need set by hand: %s, %v", need(got), err)
	}
	if _, err := magi.Measure(ctx, api.MeasureRequest{Name: "glm-5.3", Mib: 9000}); rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), "not a model of the inference hosts") {
		t.Fatalf("measure of a provider model: %v, want 400", err)
	}
	if _, err := magi.Measure(ctx, api.MeasureRequest{Name: "nope", Mib: 9000}); rpc.CodeOf(err) != 404 {
		t.Fatalf("measure of a missing model: %v, want 404", err)
	}
	// The scope of measure does not permit a put.
	if _, err := magi.PutModel(ctx, api.PutModelRequest{Model: learn}); rpc.CodeOf(err) != 403 {
		t.Fatalf("put with the measure scope: %v, want 403", err)
	}
}

// reset_need removes a learned need at once, so that the next measure
// sets it again, also a lower one in the window. It does not change a
// need that an operator set by hand.
func TestResetNeed(t *testing.T) {
	ctx := context.Background()
	keys := testenv.NewKeys(t)
	s := &rpc.Server{Verifier: keys.Verifier(t)}
	now := time.UnixMilli(1_800_000_000_000)
	db := &memCatalog{models: map[string]api.Model{}}
	server.Register(s, &server.Service{DB: db, Now: func() time.Time { return now }})
	hs := httptest.NewServer(rpc.Mux(s, nil))
	t.Cleanup(hs.Close)
	client := func(scopes ...string) *api.ModelClient {
		return api.NewModelClient(rpc.NewClient(hs.URL, rpc.StaticToken(keys.Token(t, "service:magi", scopes...))))
	}
	adm, magi, user := client(server.ScopeAdmin), client(server.ScopeMeasure), client()
	learn := api.Model{Name: "gemma-4-12b", Endpoint: api.Endpoint{Model: "gemma-4-12b", KeyRef: ptr("inference")}, Inference: &api.Inference{}, Enabled: true}
	hand := api.Model{Name: "qwen3.6-35b-a3b", Endpoint: api.Endpoint{Model: "qwen3.6-35b-a3b", KeyRef: ptr("inference")},
		Inference: &api.Inference{NeedMib: ptr(uint64(23000))}, Enabled: true}
	provider := api.Model{Name: "glm-5.3", Endpoint: api.Endpoint{BaseUrl: ptr("https://zen.example.local/v1"), Model: "glm-5.3"}, Enabled: true}
	for _, m := range []api.Model{learn, hand, provider} {
		if _, err := adm.PutModel(ctx, api.PutModelRequest{Model: m}); err != nil {
			t.Fatal(err)
		}
	}
	// No learned need yet: nothing changes.
	res, err := magi.ResetNeed(ctx, api.ResetNeedRequest{Name: "gemma-4-12b"})
	if err != nil || res.Was != nil || res.Model.Inference.NeedMib != nil || res.Model.UpdatedMs != db.models["gemma-4-12b"].UpdatedMs {
		t.Fatalf("reset with no learned need: %+v, %v", res, err)
	}
	if _, err := magi.Measure(ctx, api.MeasureRequest{Name: "gemma-4-12b", Mib: 15000}); err != nil {
		t.Fatal(err)
	}
	if _, err := user.ResetNeed(ctx, api.ResetNeedRequest{Name: "gemma-4-12b"}); rpc.CodeOf(err) != 403 || !strings.Contains(err.Error(), "reset_need needs "+server.ScopeMeasure) {
		t.Fatalf("reset with no scope: %v, want 403", err)
	}
	now = now.Add(time.Hour)
	res, err = magi.ResetNeed(ctx, api.ResetNeedRequest{Name: "gemma-4-12b"})
	if err != nil || res.Was == nil || res.Was.Mib != 15000 || res.Was.AtMs != 1_800_000_000_000 {
		t.Fatalf("reset: %+v, %v", res, err)
	}
	if in := res.Model.Inference; in.NeedMib != nil || in.NeedMeasured != nil || res.Model.UpdatedMs != 1_800_003_600_000 {
		t.Fatalf("model after the reset: %+v", res.Model)
	}
	if in := db.models["gemma-4-12b"].Inference; in.NeedMib != nil || in.NeedMeasured != nil {
		t.Fatalf("stored need after the reset: %+v", in)
	}
	// A lower measure in the window of the old one sets the need again.
	got, err := magi.Measure(ctx, api.MeasureRequest{Name: "gemma-4-12b", Mib: 9000})
	if err != nil || deref64(got.Inference.NeedMib) != 9512 || got.Inference.NeedMeasured.Mib != 9000 {
		t.Fatalf("measure after the reset: %+v, %v", got.Inference, err)
	}
	// The scope models:admin also permits it.
	if res, err := adm.ResetNeed(ctx, api.ResetNeedRequest{Name: "gemma-4-12b"}); err != nil || res.Was == nil || res.Was.Mib != 9000 {
		t.Fatalf("reset with the admin scope: %+v, %v", res, err)
	}
	if _, err := magi.ResetNeed(ctx, api.ResetNeedRequest{Name: "qwen3.6-35b-a3b"}); rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), "an operator set the need of model qwen3.6-35b-a3b by hand (23000 MiB)") {
		t.Fatalf("reset of a need set by hand: %v, want 400", err)
	}
	if deref64(db.models["qwen3.6-35b-a3b"].Inference.NeedMib) != 23000 {
		t.Fatalf("need set by hand after a refused reset: %+v", db.models["qwen3.6-35b-a3b"].Inference)
	}
	if _, err := magi.ResetNeed(ctx, api.ResetNeedRequest{Name: "glm-5.3"}); rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), "not a model of the inference hosts") {
		t.Fatalf("reset of a provider model: %v, want 400", err)
	}
	if _, err := magi.ResetNeed(ctx, api.ResetNeedRequest{Name: "nope"}); rpc.CodeOf(err) != 404 {
		t.Fatalf("reset of a missing model: %v, want 404", err)
	}
}

func deref64(p *uint64) uint64 {
	if p == nil {
		return 0
	}
	return *p
}
