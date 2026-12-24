package compose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	"github.com/catalystcommunity/magi/magi/model"
	modelsapi "github.com/catalystcommunity/magi/primitives/models/api"
)

// Model calls by task (docs/models.md). Each call of Magi names its task in
// the context, from the most specific to the most general, for example
// "persona:persona:archimedes" then "persona-turn". The first task with a
// default in the model catalog gives the selector. A selector in the
// context (a request that names a model or a class of models) refines it.
// The catalog orders the models; Magi tries them in that order.
//
// With no catalog, no default, and no selector, the call uses the static
// chain of the environment (MAGI_PERSONA_MODELS, MAGI_LIBRARIAN_MODELS).

type modelTasksKey struct{}
type modelSelectorKey struct{}

type modelOverride struct {
	sel    modelsapi.Selector
	strict bool
}

// WithModelTask names the task of the model calls in ctx, from the most
// specific to the most general. The names go before the names that ctx
// has already.
func WithModelTask(ctx context.Context, tasks ...string) context.Context {
	old, _ := ctx.Value(modelTasksKey{}).([]string)
	return context.WithValue(ctx, modelTasksKey{}, append(append([]string{}, tasks...), old...))
}

// backgroundModel names the task of background work in a turn (the note
// taker, a search judge). The tasks and the model of the turn do not apply:
// only task, then the task of the model (for example "librarian").
func backgroundModel(ctx context.Context, task string) context.Context {
	ctx = context.WithValue(ctx, modelSelectorKey{}, nil)
	ctx = context.WithValue(ctx, modelChoiceKey{}, nil)
	return context.WithValue(ctx, modelTasksKey{}, []string{task})
}

// WithModelSelector refines the model selection of the calls in ctx.
// strict: a named model must also agree with the default (a request of a
// person).
func WithModelSelector(ctx context.Context, s *modelsapi.Selector, strict bool) context.Context {
	if s == nil {
		return ctx
	}
	return context.WithValue(ctx, modelSelectorKey{}, modelOverride{sel: *s, strict: strict})
}

// modelVars puts the model of a run (the variables "model" and
// "model_strict" of a persona turn) in ctx.
func modelVars(ctx context.Context, vars map[string]string) context.Context {
	v := vars["model"]
	if v == "" {
		return ctx
	}
	var sel modelsapi.Selector
	if err := json.Unmarshal([]byte(v), &sel); err != nil {
		return ctx
	}
	return WithModelSelector(ctx, &sel, vars["model_strict"] == "true")
}

// personaTask is the task name of the turns of one persona:
// "persona:engineering" -> "persona.engineering".
func personaTask(persona string) string {
	return "persona." + strings.TrimPrefix(persona, "persona:")
}

// ModelRouter builds model chains from the catalog.
type ModelRouter struct {
	Catalog *modelsapi.ModelClient
	// Token authenticates the catalog calls (Magi's service token). The
	// router asks it at each call; nil: no token.
	Token tokens.Source
	// Keys maps the key_ref of an endpoint to the key ("provider", and
	// the named keys of MAGI_MODEL_KEY_<REF>, for example "gemini"). A
	// model whose key_ref is not here is skipped. The key_ref
	// InferenceKeyRef has no key here: its key is Token.
	Keys      map[string]string
	Transport http.RoundTripper
	// Hosts place the models of the inference hosts (placement.go). A
	// model with inference is skipped without them.
	Hosts *InferenceHosts
	Log   *slog.Logger
	// TTL is how long a selection stays in the cache (default 30 s).
	TTL time.Duration
	// Started is when Magi started; zero: a call never waits for a host.
	// After a restart, the inference hosts connect again some seconds
	// later. Until StartWait after Started, a call that finds no host
	// connected waits for the first host (default 90 s).
	Started   time.Time
	StartWait time.Duration

	mu     sync.Mutex
	chains map[string]routedEntry
	tasks  map[string]taskEntry
	models map[string]modelEntry
}

type modelEntry struct {
	at time.Time
	m  *modelsapi.Model // nil: not in the catalog
}

type routedEntry struct {
	at    time.Time
	chain model.Chain
}

type taskEntry struct {
	at  time.Time
	sel *modelsapi.Selector // nil: no default
}

// For returns a model for task that falls back to static. A nil static
// stays nil: the part that uses it is off.
func (r *ModelRouter) For(task string, static model.Chatter) model.Chatter {
	if static == nil {
		return nil
	}
	return &Routed{r: r, task: task, static: static}
}

func (r *ModelRouter) ttl() time.Duration {
	if r.TTL > 0 {
		return r.TTL
	}
	return 30 * time.Second
}

func (r *ModelRouter) ctx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(rpc.WithToken(context.WithoutCancel(ctx), sourceToken(ctx, r.Token, r.Log)), 5*time.Second)
}

// taskDefault returns the default selector of task, or nil.
func (r *ModelRouter) taskDefault(ctx context.Context, task string) (*modelsapi.Selector, error) {
	r.mu.Lock()
	e, ok := r.tasks[task]
	r.mu.Unlock()
	if ok && time.Since(e.at) < r.ttl() {
		return e.sel, nil
	}
	cctx, cancel := r.ctx(ctx)
	defer cancel()
	t, err := r.Catalog.GetTask(cctx, modelsapi.GetTaskRequest{Task: task})
	var sel *modelsapi.Selector
	switch {
	case err == nil:
		sel = &t.Selector
	case rpc.CodeOf(err) == 404:
	default:
		return nil, err
	}
	r.mu.Lock()
	if r.tasks == nil {
		r.tasks = map[string]taskEntry{}
	}
	r.tasks[task] = taskEntry{at: time.Now(), sel: sel}
	r.mu.Unlock()
	return sel, nil
}

// chain returns the chain for the tasks and the selector of ctx, or nil
// when the static chain applies.
func (r *ModelRouter) chain(ctx context.Context, task string) model.Chain {
	if r == nil || r.Catalog == nil {
		return nil
	}
	tasks, _ := ctx.Value(modelTasksKey{}).([]string)
	tasks = append(append([]string{}, tasks...), task)
	ov, hasOver := ctx.Value(modelSelectorKey{}).(modelOverride)
	over := ov.sel
	var use string
	var def *modelsapi.Selector
	for _, t := range tasks {
		s, err := r.taskDefault(ctx, t)
		if err != nil {
			r.log().Warn("model catalog", "task", t, "err", err)
			return nil
		}
		if s != nil {
			use, def = t, s
			break
		}
	}
	if def == nil && !hasOver {
		return nil
	}
	ob, _ := json.Marshal(over)
	key := use + "\x00" + string(ob) + fmt.Sprint(ov.strict)
	if !hasOver {
		key = use
	}
	r.mu.Lock()
	e, ok := r.chains[key]
	r.mu.Unlock()
	if ok && time.Since(e.at) < r.ttl() {
		return e.chain
	}
	req := modelsapi.SelectRequest{}
	if use != "" {
		req.Task = &use
	}
	if hasOver {
		req.Selector = &over
		req.Strict = &ov.strict
	}
	cctx, cancel := r.ctx(ctx)
	defer cancel()
	res, err := r.Catalog.Select(cctx, req)
	if err != nil {
		r.log().Warn("model catalog", "task", use, "err", err)
		return nil
	}
	var ch model.Chain
	var names []string
	for _, c := range res.Candidates {
		cl, ok := r.client(c.Model)
		if !ok {
			continue
		}
		ch = append(ch, cl)
		names = append(names, c.Model.Name+" ("+c.Reason+")")
	}
	r.log().Info("model selection", "task", use, "override", hasOver, "models", strings.Join(names, "; "))
	r.mu.Lock()
	if r.chains == nil {
		r.chains = map[string]routedEntry{}
	}
	r.chains[key] = routedEntry{at: time.Now(), chain: ch}
	r.mu.Unlock()
	return ch
}

// InferenceKeyRef is the key_ref of the models of the inference hosts.
// Its key is the own linkchain token of Magi (ModelRouter.Token): an
// inference host accepts the token of service:magi with the scope
// inference:use (primitives/inference/README.md).
const InferenceKeyRef = "inference"

// keyOf gives the key of the key_ref ref for one call: "" for no key_ref,
// the current token of Magi for InferenceKeyRef, else the key of Keys.
func (r *ModelRouter) keyOf(ctx context.Context, ref string) (string, error) {
	switch {
	case ref == "":
		return "", nil
	case ref == InferenceKeyRef && r.Token != nil:
		return r.Token.Token(ctx)
	}
	k, ok := r.Keys[ref]
	if !ok || ref == InferenceKeyRef {
		return "", fmt.Errorf("no key %s", ref)
	}
	return k, nil
}

func (r *ModelRouter) client(m modelsapi.Model) (*model.Client, bool) {
	key := ""
	var token func(context.Context) (string, error)
	switch ref := deref(m.Endpoint.KeyRef); {
	case ref == InferenceKeyRef && r.Token != nil:
		token = r.Token.Token
	case ref != "":
		k, ok := r.Keys[ref]
		if !ok || ref == InferenceKeyRef {
			r.log().Warn("model catalog: no key", "model", m.Name, "key_ref", ref)
			return nil, false
		}
		key = k
	}
	t := 10 * time.Minute
	if m.Endpoint.TimeoutS != nil && *m.Endpoint.TimeoutS > 0 {
		t = time.Duration(*m.Endpoint.TimeoutS) * time.Second
	}
	att := 0
	if m.Endpoint.Attempts != nil {
		att = int(*m.Endpoint.Attempts)
	}
	// The sampling of the model card is in the attributes of the catalog
	// entry. A bad value skips the model: a wrong sampling makes a worse
	// model, with no error to see.
	sampling, keep, err := model.FromAttributes(m.Attributes)
	if err != nil {
		r.log().Warn("model catalog: sampling", "model", m.Name, "err", err)
		return nil, false
	}
	c := &model.Client{BaseURL: strings.TrimRight(deref(m.Endpoint.BaseUrl), "/"), Model: m.Endpoint.Model, APIKey: key, Token: token,
		Attempts: att, HTTP: &http.Client{Timeout: t, Transport: r.Transport}, Sampling: sampling, KeepReasoning: keep,
		ReasoningEffort: deref(m.Endpoint.ReasoningEffort)}
	if pm := placedOf(m); pm != nil {
		if r.Hosts == nil || r.Hosts.Pool == nil {
			r.log().Warn("model catalog: no inference hosts", "model", m.Name)
			return nil, false
		}
		// Each attempt goes to the host that the placement selects. A
		// model of a persona turn or of background work makes no room on
		// a host: it loads only where the GPU memory is free.
		c.Place = func(ctx context.Context) (string, func(int), error) {
			root, done, err := r.Hosts.route(ctx, *pm, false)
			if err != nil && r.waitForHost(ctx, pm.Name) {
				root, done, err = r.Hosts.route(ctx, *pm, false)
			}
			return root + "/v1", done, err
		}
	}
	return c, true
}

// hostPoll is the time between two looks at the pool while a call waits
// for a host: the pool tells no connection.
const hostPoll = 100 * time.Millisecond

// waitForHost waits for the first inference host to connect when no host
// is connected and Magi started less than StartWait ago. It tells if a
// host connected. A busy host or a host with no room is connected: then
// the call does not wait.
func (r *ModelRouter) waitForHost(ctx context.Context, name string) bool {
	if r.Started.IsZero() || r.Hosts.anyConnected() {
		return false
	}
	limit := r.StartWait
	if limit <= 0 {
		limit = 90 * time.Second
	}
	end := r.Started.Add(limit)
	if !time.Now().Before(end) {
		return false
	}
	start := time.Now()
	r.log().Info("model call waits for an inference host to connect", "model", name, "for", time.Until(end).Round(time.Millisecond))
	until := time.NewTimer(time.Until(end))
	defer until.Stop()
	tick := time.NewTicker(hostPoll)
	defer tick.Stop()
	connected, why := false, ""
	for why == "" {
		select {
		case <-ctx.Done():
			why = "the call ended"
		case <-until.C:
			why = "no host connected after the start"
		case <-tick.C:
			if connected = r.Hosts.anyConnected(); connected {
				why = "a host connected"
			}
		}
	}
	r.log().Info("model call goes on", "model", name, "waited", time.Since(start).Round(time.Millisecond), "reason", why)
	return connected
}

func (r *ModelRouter) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

// Routed is the model of one task: the catalog chain, or the static chain.
type Routed struct {
	r      *ModelRouter
	task   string
	static model.Chatter
}

func (m *Routed) pick(ctx context.Context) model.Chatter {
	if ch := m.r.chain(ctx, m.task); len(ch) > 0 {
		return ch
	}
	return m.static
}

func (m *Routed) Chat(ctx context.Context, msgs []model.Message, tools []model.Tool, maxTokens int) (model.Message, error) {
	return m.call(ctx, func(c model.Chatter) (model.Message, error) { return c.Chat(ctx, msgs, tools, maxTokens) })
}

func (m *Routed) ChatSchema(ctx context.Context, msgs []model.Message, schema map[string]any, maxTokens int) (model.Message, error) {
	return m.call(ctx, func(c model.Chatter) (model.Message, error) {
		if sc, ok := c.(model.SchemaChatter); ok {
			return sc.ChatSchema(ctx, msgs, schema, maxTokens)
		}
		return c.Chat(ctx, msgs, nil, maxTokens)
	})
}

// call tries the chosen models of ctx, then the selection of the task. The
// choices apply only to the model of persona turns: a librarian call with
// the context of a turn keeps its own model.
func (m *Routed) call(ctx context.Context, chat func(model.Chatter) (model.Message, error)) (model.Message, error) {
	use, _ := ctx.Value(modelChoiceKey{}).(*choiceUse)
	if use == nil || m.task != PersonaTurn {
		return chat(m.pick(ctx))
	}
	var skipped []string
	for _, c := range use.choices {
		if why, failed := use.failure(c.Model); failed {
			// A chosen model that failed in this turn is not tried again
			// in each round: its attempts already took their time.
			skipped = append(skipped, c.Model+": "+why)
			continue
		}
		cl, why, err := m.r.chosen(ctx, c)
		if err == nil {
			out, err := chat(cl)
			if err == nil || ctx.Err() != nil {
				use.answer(c.Model)
				out.Skipped = append(skipped, out.Skipped...)
				return out, err
			}
			m.r.log().Warn("chosen model", "model", c.Model, "err", err)
			why = "its call failed"
		}
		use.fail(c.Model, why)
		skipped = append(skipped, c.Model+": "+why)
	}
	out, err := chat(m.pick(ctx))
	if err == nil {
		use.answer("")
	}
	out.Skipped = append(skipped, out.Skipped...)
	return out, err
}

// Model choice for a persona (docs/models.md, "Model choice for a
// persona"). A person, or an admin for all users, names a catalog model
// and a thinking level for the turns of a persona. The persona turn puts
// the choices in its context, the choice of the person first. The model
// of persona turns tries each chosen model before the selection of the
// task, and records which one answered.

type modelChoiceKey struct{}

// modelChoice is a model that a person or an admin chose.
type modelChoice struct {
	Model    string
	Thinking string // reasoning_effort; "": the default of the model (endpoint.reasoning_effort)
	All      bool   // the choice of an admin for all users of the persona
}

// choiceUse is the record of the chosen models of one turn.
type choiceUse struct {
	choices []modelChoice
	mu      sync.Mutex
	// answered is the chosen model that gave the last answer; "": the
	// selection of the task gave it.
	answered string
	// failed has the reason of each chosen model that did not answer. The
	// reason is for the person: it has no address and no error text.
	failed map[string]string
}

// withModelChoices puts the choices in ctx, the first choice first.
func withModelChoices(ctx context.Context, choices ...modelChoice) (context.Context, *choiceUse) {
	use := &choiceUse{choices: choices, failed: map[string]string{}}
	return context.WithValue(ctx, modelChoiceKey{}, use), use
}

func (u *choiceUse) answer(name string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.answered = name
}

func (u *choiceUse) fail(name, why string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.failed[name] = why
}

func (u *choiceUse) failure(name string) (string, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	why, ok := u.failed[name]
	return why, ok
}

// result gives the chosen model that answered last ("": the selection of
// the task), and the reason why the first choice did not answer.
func (u *choiceUse) result() (answered, why string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.choices) > 0 {
		why = u.failed[u.choices[0].Model]
	}
	return u.answered, why
}

// catalogModel returns the catalog entry of name, or nil when the catalog
// does not have it. The cache is as for the selections.
func (r *ModelRouter) catalogModel(ctx context.Context, name string) (*modelsapi.Model, error) {
	r.mu.Lock()
	e, ok := r.models[name]
	r.mu.Unlock()
	if ok && time.Since(e.at) < r.ttl() {
		return e.m, nil
	}
	cctx, cancel := r.ctx(ctx)
	defer cancel()
	m, err := r.Catalog.GetModel(cctx, modelsapi.GetModelRequest{Name: name})
	var out *modelsapi.Model
	switch {
	case err == nil:
		out = &m
	case rpc.CodeOf(err) == 404:
	default:
		return nil, err
	}
	r.mu.Lock()
	if r.models == nil {
		r.models = map[string]modelEntry{}
	}
	r.models[name] = modelEntry{at: time.Now(), m: out}
	r.mu.Unlock()
	return out, nil
}

// chosen returns the client of a chosen model, with its thinking level.
// When the model cannot answer, why tells the person the reason.
func (r *ModelRouter) chosen(ctx context.Context, c modelChoice) (cl *model.Client, why string, err error) {
	if r == nil || r.Catalog == nil {
		return nil, "this installation has no model catalog", errors.New("no catalog")
	}
	m, err := r.catalogModel(ctx, c.Model)
	switch {
	case err != nil:
		r.log().Warn("chosen model: catalog", "model", c.Model, "err", err)
		return nil, "the model catalog did not answer", err
	case m == nil:
		return nil, "it is not in the model catalog", errors.New("not in the catalog")
	case !m.Enabled:
		return nil, "it is disabled in the model catalog", errors.New("disabled")
	}
	cl, ok := r.client(*m)
	if !ok {
		return nil, "Magi cannot call it", errors.New("no client")
	}
	// The thinking level of the choice wins over the reasoning_effort of
	// the endpoint; with none, the default of the model stays.
	if c.Thinking != "" {
		cl.ReasoningEffort = c.Thinking
	}
	return cl, "", nil
}

// Models returns the catalog models for task (and the tasks in ctx),
// refined by sel, in order. strict: a named model must agree with the
// default. With no default and no sel, there are none.
func (r *ModelRouter) Models(ctx context.Context, task string, sel *modelsapi.Selector, strict bool) ([]modelsapi.Model, error) {
	if r == nil || r.Catalog == nil {
		return nil, nil
	}
	tasks, _ := ctx.Value(modelTasksKey{}).([]string)
	tasks = append(append([]string{}, tasks...), task)
	var use string
	var def *modelsapi.Selector
	for _, t := range tasks {
		s, err := r.taskDefault(ctx, t)
		if err != nil {
			return nil, err
		}
		if s != nil {
			use, def = t, s
			break
		}
	}
	if def == nil && sel == nil {
		return nil, nil
	}
	req := modelsapi.SelectRequest{Selector: sel, Strict: &strict}
	if use != "" {
		req.Task = &use
	}
	cctx, cancel := r.ctx(ctx)
	defer cancel()
	res, err := r.Catalog.Select(cctx, req)
	if err != nil {
		return nil, err
	}
	out := make([]modelsapi.Model, 0, len(res.Candidates))
	for _, c := range res.Candidates {
		out = append(out, c.Model)
	}
	return out, nil
}

// describeModels is the text of the tool list_models: the models that are
// on, each with where it runs, and the first model of each task.
func (s *System) describeModels(ctx context.Context) string {
	r := s.Router
	if r == nil || r.Catalog == nil {
		return "This installation has no model catalog."
	}
	cctx, cancel := r.ctx(ctx)
	defer cancel()
	ml, err := r.Catalog.ListModels(cctx, modelsapi.ListModelsRequest{})
	if err != nil {
		return "error: " + err.Error()
	}
	tl, err := r.Catalog.ListTasks(cctx, modelsapi.ListTasksRequest{})
	if err != nil {
		return "error: " + err.Error()
	}
	var b strings.Builder
	b.WriteString("Models in use:\n")
	off := 0
	for _, m := range ml.Models {
		if !m.Enabled {
			off++
			continue
		}
		where := "a hosted provider"
		switch {
		case m.Inference != nil && m.Inference.Host != nil:
			where = "inference host " + *m.Inference.Host
		case m.Inference != nil:
			where = "an inference host that Magi selects"
		}
		fmt.Fprintf(&b, "- %s (%s): %s\n", m.Name, where, clip(m.Description, 240))
	}
	if off > 0 {
		fmt.Fprintf(&b, "%d more models are in the catalog and not in use.\n", off)
	}
	b.WriteString("\nThe first model of each kind of work (the other models that fit are the fallback):\n")
	for _, t := range tl.Tasks {
		first := deref(t.Selector.Name)
		if first == "" {
			first = "the best model by score"
		}
		fmt.Fprintf(&b, "- %s: %s. %s\n", t.Task, first, clip(deref(t.Description), 200))
	}
	return b.String()
}
