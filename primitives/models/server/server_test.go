package server_test

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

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
	return m, nil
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
	}
	for _, c := range bad {
		_, err := adm.PutModel(ctx, api.PutModelRequest{Model: c.m})
		if rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want 400 with %q", c.name, err, c.want)
		}
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
