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
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	modelsapi "github.com/catalystcommunity/magi/primitives/models/api"
	modelsserver "github.com/catalystcommunity/magi/primitives/models/server"
	modelsstore "github.com/catalystcommunity/magi/primitives/models/store"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// choiceStore keeps model choices as the conversation service does: a
// person reads and changes their own choice, a service with act-as acts
// for a person, and the choice for all users needs the admin scope.
type choiceStore struct {
	mu   sync.Mutex
	rows map[string]conversationapi.PersonaModel // persona + "\x00" + person ("*": all users)
}

func (c *choiceStore) who(ctx context.Context, person *string, all bool) (string, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return "", err
	}
	if all {
		if !p.Has("conversation:admin") {
			return "", rpc.Denied("needs conversation:admin")
		}
		return "*", nil
	}
	if deref(person) != "" && deref(person) != p.Subject {
		if !p.Has("conversation:act-as") {
			return "", rpc.Denied("acting for %s needs conversation:act-as", *person)
		}
		return *person, nil
	}
	return p.Subject, nil
}

func (c *choiceStore) answer(persona, who string) conversationapi.PersonaModels {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out conversationapi.PersonaModels
	if r, ok := c.rows[persona+"\x00*"]; ok {
		out.All = &r
	}
	if r, ok := c.rows[persona+"\x00"+who]; ok && who != "*" {
		out.Mine = &r
	}
	return out
}

func (c *choiceStore) put(persona, who, model, thinking, by string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rows == nil {
		c.rows = map[string]conversationapi.PersonaModel{}
	}
	r := conversationapi.PersonaModel{Persona: persona, Person: who, Model: model, By: by, UpdatedMs: uint64(time.Now().UnixMilli())}
	if thinking != "" {
		r.Thinking = &thinking
	}
	c.rows[persona+"\x00"+who] = r
}

func (c *choiceStore) GetPersonaModel(ctx context.Context, r conversationapi.GetPersonaModelRequest) (conversationapi.PersonaModels, error) {
	who, err := c.who(ctx, r.Person, false)
	if err != nil {
		return conversationapi.PersonaModels{}, err
	}
	return c.answer(r.Persona, who), nil
}

func (c *choiceStore) SetPersonaModel(ctx context.Context, r conversationapi.SetPersonaModelRequest) (conversationapi.PersonaModels, error) {
	who, err := c.who(ctx, r.Person, deref(r.All))
	if err != nil {
		return conversationapi.PersonaModels{}, err
	}
	p, _ := rpc.Caller(ctx)
	by := p.Subject
	if deref(r.By) != "" {
		by = *r.By
	}
	c.put(r.Persona, who, r.Model, deref(r.Thinking), by)
	return c.answer(r.Persona, who), nil
}

func (c *choiceStore) ClearPersonaModel(ctx context.Context, r conversationapi.ClearPersonaModelRequest) (conversationapi.PersonaModels, error) {
	who, err := c.who(ctx, r.Person, deref(r.All))
	if err != nil {
		return conversationapi.PersonaModels{}, err
	}
	c.mu.Lock()
	delete(c.rows, r.Persona+"\x00"+who)
	c.mu.Unlock()
	return c.answer(r.Persona, who), nil
}

// choiceConversation is a conversation service with only the choices.
type choiceConversation struct {
	conversationapi.ConversationService
	*choiceStore
}

func (c choiceConversation) GetPersonaModel(ctx context.Context, r conversationapi.GetPersonaModelRequest) (conversationapi.PersonaModels, error) {
	return c.choiceStore.GetPersonaModel(ctx, r)
}

func (c choiceConversation) SetPersonaModel(ctx context.Context, r conversationapi.SetPersonaModelRequest) (conversationapi.PersonaModels, error) {
	return c.choiceStore.SetPersonaModel(ctx, r)
}

func (c choiceConversation) ClearPersonaModel(ctx context.Context, r conversationapi.ClearPersonaModelRequest) (conversationapi.PersonaModels, error) {
	return c.choiceStore.ClearPersonaModel(ctx, r)
}

// choiceCatalog is a model catalog with models by name, and the default
// "default-persona-turn" for the task persona-turn.
type choiceCatalog struct {
	modelsapi.ModelService
	mu     sync.Mutex
	base   string
	models map[string]modelsapi.Model
	// real: Select is the selection of the models server on the models,
	// with the default of GetTask.
	real bool
}

// choiceCatalogStore is the storage of the models server on the models of
// a choiceCatalog.
type choiceCatalogStore struct {
	modelsserver.Catalog
	c *choiceCatalog
}

func (s choiceCatalogStore) Models(context.Context) ([]modelsapi.Model, error) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	var out []modelsapi.Model
	for _, n := range slices.Sorted(maps.Keys(s.c.models)) {
		out = append(out, s.c.models[n])
	}
	return out, nil
}

func (s choiceCatalogStore) GetTask(ctx context.Context, task string) (modelsapi.TaskDefault, error) {
	t, err := s.c.GetTask(ctx, modelsapi.GetTaskRequest{Task: task})
	if rpc.CodeOf(err) == http.StatusNotFound {
		return t, modelsstore.ErrNotFound
	}
	return t, err
}

func (f *choiceCatalog) add(name string, enabled bool, base string, tags ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.models == nil {
		f.models = map[string]modelsapi.Model{}
	}
	m := modelsapi.Model{Name: name, Description: "The model " + name + ".", Enabled: enabled, Tags: tags,
		Endpoint: modelsapi.Endpoint{Model: name, KeyRef: ptr("inference"), Attempts: ptr(uint64(1))}}
	if base != "" {
		m.Endpoint.BaseUrl = &base
	}
	f.models[name] = m
}

func (f *choiceCatalog) enable(name string, on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m := f.models[name]
	m.Enabled = on
	f.models[name] = m
}

func (f *choiceCatalog) GetModel(_ context.Context, r modelsapi.GetModelRequest) (modelsapi.Model, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, ok := f.models[r.Name]
	if !ok {
		return modelsapi.Model{}, rpc.NotFound("model %s", r.Name)
	}
	return m, nil
}

func (f *choiceCatalog) ListModels(context.Context, modelsapi.ListModelsRequest) (modelsapi.ListModelsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := modelsapi.ListModelsResponse{Models: []modelsapi.Model{}}
	for _, m := range f.models {
		out.Models = append(out.Models, m)
	}
	return out, nil
}

func (f *choiceCatalog) GetTask(_ context.Context, r modelsapi.GetTaskRequest) (modelsapi.TaskDefault, error) {
	if r.Task != "persona-turn" {
		return modelsapi.TaskDefault{}, rpc.NotFound("task %s", r.Task)
	}
	return modelsapi.TaskDefault{Task: r.Task, Selector: modelsapi.Selector{All: []string{"local"}}}, nil
}

func (f *choiceCatalog) Select(ctx context.Context, r modelsapi.SelectRequest) (modelsapi.SelectResponse, error) {
	if f.real {
		return (&modelsserver.Service{DB: choiceCatalogStore{c: f}}).Select(ctx, r)
	}
	name := "default-" + deref(r.Task)
	m := modelsapi.Model{Name: name, Enabled: true, Endpoint: modelsapi.Endpoint{BaseUrl: ptr(f.base), Model: name, KeyRef: ptr("inference"), Attempts: ptr(uint64(1))}}
	return modelsapi.SelectResponse{Candidates: []modelsapi.Candidate{{Model: m, Reason: "test"}}}, nil
}

// choiceModels is a model endpoint that answers with the model name of
// the request, records the model and the reasoning_effort of each call,
// and fails for the models in down.
type choiceModels struct {
	mu    sync.Mutex
	calls []string // "model/effort"
	down  map[string]bool
}

func (m *choiceModels) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Model     string `json:"model"`
		Reasoning string `json:"reasoning_effort"`
	}
	json.NewDecoder(r.Body).Decode(&in)
	m.mu.Lock()
	m.calls = append(m.calls, in.Model+"/"+in.Reasoning)
	down := m.down[in.Model]
	m.mu.Unlock()
	if down {
		http.Error(w, `{"error":{"message":"overloaded at 10.0.0.9"}}`, 503)
		return
	}
	fmt.Fprintf(w, `{"model":%q,"choices":[{"message":{"role":"assistant","content":"Hello from %s."}}]}`, in.Model, in.Model)
}

func (m *choiceModels) since(n int) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.calls[n:])
}

func (m *choiceModels) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func (m *choiceModels) setDown(name string, down bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.down == nil {
		m.down = map[string]bool{}
	}
	m.down[name] = down
}

const (
	choiceAdminSubject = "user:root@example.local"
	choiceBob          = "user:bob@example.local"
)

// choiceEnv is a Magi with a model catalog and the given conversation
// service, served through the HTTP transport. The model router sends each
// call to llm.
func choiceEnv(t *testing.T, conv map[string]func(context.Context, []byte) ([]byte, error), llm *choiceModels) (*System, *magiapi.MagiClient, func(string, ...string) context.Context, *choiceCatalog) {
	t.Helper()
	h := httptest.NewServer(llm)
	t.Cleanup(h.Close)
	cat := &choiceCatalog{base: h.URL}
	cat.add("glm-5.3", true, h.URL, "hosted", "tools")
	// A provider in the test, so that a turn needs no inference host.
	cat.add("qwen-local", true, h.URL, "local", "tools")
	cat.add("old-1", false, h.URL, "local")
	cat.add("gemma-4-12b", true, "", "local", "tools")
	g := cat.models["gemma-4-12b"]
	g.Inference = &modelsapi.Inference{}
	cat.models["gemma-4-12b"] = g
	sys, client, as := adminEnv(t, Config{Admins: []string{choiceAdminSubject}}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ConversationService": conv,
		"ModelService":        safeOps(modelsapi.ModelServiceOps(cat)),
	})
	sys.Router = &ModelRouter{Catalog: sys.Models, Token: sys.Cfg.ServiceToken, Keys: map[string]string{"inference": "inference-key"},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), TTL: time.Nanosecond}
	sys.Model = sys.Router.For("persona-turn", model.Chain{{BaseURL: h.URL, Model: "static", HTTP: &http.Client{}}})
	return sys, client, as, cat
}

// Get, set, and clear the choice through the HTTP transport with the
// generated client: for the caller, and for all users only by an admin.
func TestPersonaModelOperations(t *testing.T) {
	store := &choiceStore{}
	_, client, as, _ := choiceEnv(t, safeOps(conversationapi.ConversationServiceOps(choiceConversation{choiceStore: store})), &choiceModels{})
	alice, bob, admin := as(turnOwner), as(choiceBob), as(choiceAdminSubject)
	const p = "persona:butler"

	got, err := client.GetPersonaModel(alice, magiapi.GetPersonaModelRequest{Persona: p})
	if err != nil {
		t.Fatal(err)
	}
	if got.Persona != p || got.Mine != nil || got.All != nil || got.Admin {
		t.Fatalf("at the start: %+v", got)
	}
	// The models that a choice can name: the enabled models, by name, with
	// their provider.
	var names []string
	for _, m := range got.Models {
		names = append(names, m.Name+"@"+m.Provider)
	}
	if strings.Join(names, ",") != "gemma-4-12b@inference hosts,glm-5.3@127.0.0.1,qwen-local@127.0.0.1" {
		t.Fatalf("models = %v", names)
	}

	got, err = client.SetPersonaModel(alice, magiapi.SetPersonaModelRequest{Persona: p, Model: "glm-5.3", Thinking: ptr("high")})
	if err != nil {
		t.Fatal(err)
	}
	if got.Mine == nil || got.Mine.Model != "glm-5.3" || deref(got.Mine.Thinking) != "high" || got.Mine.By != turnOwner || got.All != nil {
		t.Fatalf("alice after set: %+v", got)
	}
	// Bob shares the persona: his choice stays empty.
	if got, err := client.GetPersonaModel(bob, magiapi.GetPersonaModelRequest{Persona: p}); err != nil || got.Mine != nil || got.All != nil {
		t.Fatalf("bob after the choice of alice: %+v, %v", got, err)
	}

	// Only an admin chooses for all users.
	_, err = client.SetPersonaModel(alice, magiapi.SetPersonaModelRequest{Persona: p, Model: "qwen-local", All: ptr(true)})
	if rpc.CodeOf(err) != http.StatusForbidden || !strings.Contains(err.Error(), "only an admin") {
		t.Fatalf("set for all by a person: %v", err)
	}
	_, err = client.ClearPersonaModel(alice, magiapi.ClearPersonaModelRequest{Persona: p, All: ptr(true)})
	if rpc.CodeOf(err) != http.StatusForbidden || !strings.Contains(err.Error(), "only an admin") {
		t.Fatalf("clear for all by a person: %v", err)
	}
	// A choice names only an enabled model of the catalog.
	_, err = client.SetPersonaModel(alice, magiapi.SetPersonaModelRequest{Persona: p, Model: "old-1"})
	if rpc.CodeOf(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("a disabled model: %v", err)
	}
	_, err = client.SetPersonaModel(alice, magiapi.SetPersonaModelRequest{Persona: p, Model: "gpt-nothing"})
	if rpc.CodeOf(err) != http.StatusBadRequest || !strings.Contains(err.Error(), `has no model "gpt-nothing"`) {
		t.Fatalf("a model that is not in the catalog: %v", err)
	}
	if got, _ := client.GetPersonaModel(alice, magiapi.GetPersonaModelRequest{Persona: p}); got.Mine == nil || got.Mine.Model != "glm-5.3" || got.All != nil {
		t.Fatalf("alice after the refused calls: %+v", got)
	}

	got, err = client.SetPersonaModel(admin, magiapi.SetPersonaModelRequest{Persona: p, Model: "qwen-local", All: ptr(true)})
	if err != nil {
		t.Fatal(err)
	}
	if got.All == nil || got.All.Model != "qwen-local" || got.All.By != choiceAdminSubject || got.Mine != nil || !got.Admin {
		t.Fatalf("admin after set for all: %+v", got)
	}
	if got, _ := client.GetPersonaModel(bob, magiapi.GetPersonaModelRequest{Persona: p}); got.Mine != nil || got.All == nil || got.All.Model != "qwen-local" {
		t.Fatalf("bob after the choice for all: %+v", got)
	}

	got, err = client.ClearPersonaModel(alice, magiapi.ClearPersonaModelRequest{Persona: p})
	if err != nil {
		t.Fatal(err)
	}
	if got.Mine != nil || got.All == nil || got.All.Model != "qwen-local" {
		t.Fatalf("alice after clear: %+v", got)
	}
	got, err = client.ClearPersonaModel(admin, magiapi.ClearPersonaModelRequest{Persona: p, All: ptr(true)})
	if err != nil {
		t.Fatal(err)
	}
	if got.All != nil || got.Mine != nil {
		t.Fatalf("after the admin clear: %+v", got)
	}
}

// choiceWorld is a turn world with model choices.
type choiceWorld struct {
	*turnWorld
	*choiceStore
}

func (w choiceWorld) GetPersonaModel(ctx context.Context, r conversationapi.GetPersonaModelRequest) (conversationapi.PersonaModels, error) {
	return w.choiceStore.GetPersonaModel(ctx, r)
}

// say adds a message of person in their own stream, and gives the
// assignment of its turn.
func (w *turnWorld) say(person, text string) workflowapi.Assignment {
	w.mu.Lock()
	defer w.mu.Unlock()
	id := fmt.Sprintf("utt_%d", len(w.utts)+1)
	stream := "str_" + person
	w.utts = append(w.utts, conversationapi.Utterance{Id: id, Stream: stream, Seq: uint64(len(w.utts) + 1), Author: person, AuthorKind: "human",
		Modality: "text", Text: text, Attachments: []conversationapi.Ref{}, CreatedMs: uint64(time.Now().UnixMilli())})
	return workflowapi.Assignment{Run: "run_" + id, Step: "reply", Attempt: 1, Owner: person,
		Vars: map[string]string{"stream": stream, "utterance": id, "persona": Assistant, dispatchVar: testDispatch(person, Assistant)}}
}

// The choice of a person changes only the turns of that person; then the
// choice of an admin; then the selection of the task. A chosen model that
// does not answer gives its turn to the next selection, and the person
// learns it once.
func TestPersonaModelTurn(t *testing.T) {
	w := &turnWorld{keys: map[string]string{}, runs: map[string]workflowapi.Run{}}
	store := &choiceStore{}
	llm := &choiceModels{}
	sys, _, _, cat := choiceEnv(t, safeOps(conversationapi.ConversationServiceOps(choiceWorld{turnWorld: w, choiceStore: store})), llm)
	ctx := context.Background()
	turn := func(person, text string) (calls []string, served, reply string) {
		t.Helper()
		a := w.say(person, text)
		n := llm.count()
		res, err := run(sys, ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		r := w.replies()
		if len(r) == 0 {
			t.Fatal("no reply")
		}
		return llm.since(n), res.Outputs["reply.model"], r[len(r)-1]
	}

	// No choice: both people get the selection of the task.
	if calls, served, _ := turn(turnOwner, "Hello."); served != "default-persona-turn" || !slices.Equal(calls, []string{"default-persona-turn/"}) {
		t.Fatalf("alice with no choice: %s %v", served, calls)
	}

	// Alice chooses a model and a thinking level. Her turn uses it; the
	// turn of Bob with the same persona does not.
	store.put(Assistant, turnOwner, "glm-5.3", "high", turnOwner)
	calls, served, reply := turn(turnOwner, "Hello again.")
	if served != "glm-5.3" || !slices.Equal(calls, []string{"glm-5.3/high"}) || strings.Contains(reply, "(Magi:") {
		t.Fatalf("alice with her choice: %s %v %q", served, calls, reply)
	}
	if calls, served, _ := turn(choiceBob, "Hello."); served != "default-persona-turn" || !slices.Equal(calls, []string{"default-persona-turn/"}) {
		t.Fatalf("bob after the choice of alice: %s %v", served, calls)
	}

	// An admin chooses for all users: Bob gets it, Alice keeps her own.
	store.put(Assistant, "*", "qwen-local", "", choiceAdminSubject)
	if calls, served, _ := turn(choiceBob, "And now?"); served != "qwen-local" || !slices.Equal(calls, []string{"qwen-local/"}) {
		t.Fatalf("bob with the choice for all: %s %v", served, calls)
	}
	if calls, served, _ := turn(turnOwner, "And now?"); served != "glm-5.3" || !slices.Equal(calls, []string{"glm-5.3/high"}) {
		t.Fatalf("alice with both choices: %s %v", served, calls)
	}

	// Her model fails: the choice for all users answers, and the reply
	// says it once, with no address or error text of the provider.
	llm.setDown("glm-5.3", true)
	calls, served, reply = turn(turnOwner, "Are you there?")
	want := "(Magi: The model that you chose, glm-5.3, did not answer: its call failed. qwen-local answered.)"
	if served != "qwen-local" || !slices.Equal(calls, []string{"glm-5.3/high", "qwen-local/"}) || !strings.HasSuffix(reply, want) {
		t.Fatalf("alice with a failed choice: %s %v %q", served, calls, reply)
	}
	if strings.Contains(reply, "10.0.0.9") {
		t.Fatalf("the note has the error of the provider: %q", reply)
	}
	calls, served, reply = turn(turnOwner, "Still there?")
	if served != "qwen-local" || !slices.Equal(calls, []string{"glm-5.3/high", "qwen-local/"}) || strings.Contains(reply, "(Magi:") {
		t.Fatalf("the second turn with a failed choice: %s %v %q", served, calls, reply)
	}
	// Bob did not get a note about the model of Alice.
	if calls, served, reply := turn(choiceBob, "Hi."); served != "qwen-local" || !slices.Equal(calls, []string{"qwen-local/"}) || strings.Contains(reply, "(Magi:") {
		t.Fatalf("bob while the choice of alice fails: %s %v %q", served, calls, reply)
	}

	// The model answers again, then an operator disables it: the next
	// failure gets its note.
	llm.setDown("glm-5.3", false)
	if _, served, reply := turn(turnOwner, "Back?"); served != "glm-5.3" || strings.Contains(reply, "(Magi:") {
		t.Fatalf("alice when her model is back: %s %q", served, reply)
	}
	cat.enable("glm-5.3", false)
	calls, served, reply = turn(turnOwner, "And now?")
	want = "(Magi: The model that you chose, glm-5.3, did not answer: it is disabled in the model catalog. qwen-local answered.)"
	if served != "qwen-local" || !slices.Equal(calls, []string{"qwen-local/"}) || !strings.HasSuffix(reply, want) {
		t.Fatalf("alice with a disabled choice: %s %v %q", served, calls, reply)
	}

	// The choice for all users fails too, for Bob: the selection of the
	// task answers, and the note names the choice of the admin.
	llm.setDown("qwen-local", true)
	calls, served, reply = turn(choiceBob, "Hello?")
	want = "(Magi: The model that an admin chose for this persona, qwen-local, did not answer: its call failed. default-persona-turn answered.)"
	if served != "default-persona-turn" || !slices.Equal(calls, []string{"qwen-local/", "default-persona-turn/"}) || !strings.HasSuffix(reply, want) {
		t.Fatalf("bob with a failed choice for all: %s %v %q", served, calls, reply)
	}

	// A request that names its own model keeps it: the choice does not
	// apply.
	llm.setDown("qwen-local", false)
	cat.enable("glm-5.3", true)
	a := w.say(turnOwner, "Use the other one.")
	a.Vars["model"] = `{"name":"default-persona-turn"}`
	n := llm.count()
	if _, err := run(sys, ctx, a); err != nil {
		t.Fatal(err)
	}
	if calls := llm.since(n); !slices.Equal(calls, []string{"default-persona-turn/"}) {
		t.Fatalf("a request with its own model: %v", calls)
	}
}

// A paid model with the tag choice-only answers the turns of a person who
// chose it, and of each user after the choice of an admin. With no choice,
// the selection of the task (the models server) never gives it, also when
// it matches the default and sorts first.
func TestChoiceOnlyModelTurn(t *testing.T) {
	w := &turnWorld{keys: map[string]string{}, runs: map[string]workflowapi.Run{}}
	store := &choiceStore{}
	llm := &choiceModels{}
	sys, _, _, cat := choiceEnv(t, safeOps(conversationapi.ConversationServiceOps(choiceWorld{turnWorld: w, choiceStore: store})), llm)
	sys.Router.Keys["gemini"] = "gemini-key"
	cat.real = true
	// Free, and its name sorts before the other models of the default
	// {"all":["local"]}.
	cat.add("gemini-4-neon", true, cat.base, "local", "tools", "choice-only")
	g := cat.models["gemini-4-neon"]
	g.Endpoint.KeyRef = ptr("gemini")
	cat.models["gemini-4-neon"] = g
	ctx := context.Background()
	turn := func(person string) (calls []string, served string) {
		t.Helper()
		a := w.say(person, "Hello.")
		n := llm.count()
		res, err := run(sys, ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		if len(w.replies()) == 0 {
			t.Fatal("no reply")
		}
		return llm.since(n), res.Outputs["reply.model"]
	}

	if calls, served := turn(turnOwner); served != "qwen-local" || !slices.Equal(calls, []string{"qwen-local/"}) {
		t.Fatalf("alice with no choice: %q %v", served, calls)
	}
	store.put(Assistant, turnOwner, "gemini-4-neon", "", turnOwner)
	if calls, served := turn(turnOwner); served != "gemini-4-neon" || !slices.Equal(calls, []string{"gemini-4-neon/"}) {
		t.Fatalf("alice with her choice: %q %v", served, calls)
	}
	if calls, served := turn(choiceBob); served != "qwen-local" || !slices.Equal(calls, []string{"qwen-local/"}) {
		t.Fatalf("bob with no choice: %q %v", served, calls)
	}
	store.put(Assistant, "*", "gemini-4-neon", "", choiceAdminSubject)
	if calls, served := turn(choiceBob); served != "gemini-4-neon" || !slices.Equal(calls, []string{"gemini-4-neon/"}) {
		t.Fatalf("bob with the choice for all: %q %v", served, calls)
	}
}

// The choice applies only to the model of persona turns: the background
// calls of a turn keep their own model, and so does a model of a different
// task with the context of a turn.
func TestModelChoiceOnlyForPersonaTurns(t *testing.T) {
	llm := &choiceModels{}
	h := httptest.NewServer(llm)
	t.Cleanup(h.Close)
	cat := &choiceCatalog{base: h.URL}
	cat.add("glm-5.3", true, h.URL)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService}, time.Hour)
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv.Register("ModelService", modelsapi.ModelServiceOps(cat))
	cs := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(cs.Close)
	r := &ModelRouter{Catalog: modelsapi.NewModelClient(rpc.NewClient(cs.URL, nil)), Token: tokens.Static(tok), Keys: map[string]string{"inference": "k"},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	static := model.Chain{{BaseURL: h.URL, Model: "static", HTTP: &http.Client{}}}
	ctx, _ := withModelChoices(context.Background(), modelChoice{Model: "glm-5.3", Thinking: "medium"})
	msgs := []model.Message{{Role: "user", Content: "hi"}}
	for _, tc := range []struct {
		name string
		m    model.Chatter
		ctx  context.Context
		want string
	}{
		{"persona turn", r.For("persona-turn", static), ctx, "glm-5.3/medium"},
		// The note taker has no default here: the task of the model.
		{"background call", r.For("persona-turn", static), backgroundModel(ctx, "note-taker"), "default-persona-turn/"},
		{"another task", r.For("librarian", static), ctx, "static/"},
	} {
		n := llm.count()
		if _, err := tc.m.Chat(tc.ctx, msgs, nil, 10); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got := llm.since(n); !slices.Equal(got, []string{tc.want}) {
			t.Errorf("%s: calls %v, want %s", tc.name, got, tc.want)
		}
	}
}

// A choice with no thinking level keeps the reasoning_effort of the catalog
// endpoint (the default of the model). A choice with a level wins over it.
func TestModelChoiceThinkingOverEndpoint(t *testing.T) {
	llm := &choiceModels{}
	h := httptest.NewServer(llm)
	t.Cleanup(h.Close)
	cat := &choiceCatalog{base: h.URL}
	cat.add("gemini-4-neon", true, h.URL)
	cat.mu.Lock()
	m := cat.models["gemini-4-neon"]
	m.Endpoint.ReasoningEffort = ptr("low")
	cat.models["gemini-4-neon"] = m
	cat.mu.Unlock()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService}, time.Hour)
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv.Register("ModelService", modelsapi.ModelServiceOps(cat))
	cs := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(cs.Close)
	r := &ModelRouter{Catalog: modelsapi.NewModelClient(rpc.NewClient(cs.URL, nil)), Token: tokens.Static(tok), Keys: map[string]string{"inference": "k"},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	msgs := []model.Message{{Role: "user", Content: "hi"}}
	for _, tc := range []struct {
		thinking, want string
	}{
		{"", "gemini-4-neon/low"},
		{"high", "gemini-4-neon/high"},
	} {
		ctx, _ := withModelChoices(context.Background(), modelChoice{Model: "gemini-4-neon", Thinking: tc.thinking})
		n := llm.count()
		static := model.Chain{{BaseURL: h.URL, Model: "static", HTTP: &http.Client{}}}
		if _, err := r.For("persona-turn", static).Chat(ctx, msgs, nil, 10); err != nil {
			t.Fatalf("thinking %q: %v", tc.thinking, err)
		}
		if got := llm.since(n); !slices.Equal(got, []string{tc.want}) {
			t.Errorf("thinking %q: calls %v, want %s", tc.thinking, got, tc.want)
		}
	}
}

// A catalog or a decision model that cannot be reached: the answer says
// what failed, and the log has the error of the call.
func TestModelCallErrorsStayInTheLog(t *testing.T) {
	store := &choiceStore{}
	sys, client, as, _ := choiceEnv(t, safeOps(conversationapi.ConversationServiceOps(choiceConversation{choiceStore: store})), &choiceModels{})
	logs := &logBuffer{}
	sys.Log = slog.New(slog.NewTextHandler(logs, nil))
	alice := as(turnOwner)
	check := func(what string, err error, want string) {
		t.Helper()
		var e *rpc.Error
		if !errors.As(err, &e) || e.Code != 503 || e.Message != want {
			t.Fatalf("%s: got %v, want 503 %q", what, err, want)
		}
		hiddenUpstream(t, what, e.Message, logs)
	}

	// The decision model does not answer; the catalog answers.
	sys.Router.Transport = upstreamDown{}
	_, err := client.Decision(alice, magiapi.DecisionRequest{State: "s", Model: &magiapi.ModelSelector{Name: ptr("any")},
		Questions: []magiapi.DecisionQuestion{{Id: "q", Type: "noul", Question: "Yes?"}}})
	// The catalog has no task "decide": its model for the selector alone is
	// "default-".
	check("decision", err, "no decision model answered (default-)")

	// The catalog does not answer.
	cat := rpc.NewClient("http://"+upstreamAddr, rpc.StaticToken("t"))
	cat.HTTP.Transport = upstreamDown{}
	sys.Router.Catalog = modelsapi.NewModelClient(cat)
	_, err = client.GetPersonaModel(alice, magiapi.GetPersonaModelRequest{Persona: "persona:butler"})
	check("get-persona-model", err, "the model catalog did not answer")
	_, err = client.SetPersonaModel(alice, magiapi.SetPersonaModelRequest{Persona: "persona:butler", Model: "glm-5.3"})
	check("set-persona-model", err, "the model catalog did not answer")
}
