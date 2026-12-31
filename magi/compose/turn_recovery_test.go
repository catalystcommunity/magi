package compose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	cal "github.com/catalystcommunity/catalystcal/clients/go"
	csilrpc "github.com/catalystcommunity/csilgen/transports/go"
	lh "github.com/catalystcommunity/longhouse/clients/go"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/model"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// turnWorld is a conversation service and a workflow service in memory,
// for tests that run a whole persona turn. Operations that it does not
// have give an error, as a service that is down.
type turnWorld struct {
	conversationapi.ConversationService
	mu          sync.Mutex
	utts        []conversationapi.Utterance
	keys        map[string]string // post key -> utterance id
	annotations []conversationapi.Annotation
	starts      []workflowapi.StartRequest
	runs        map[string]workflowapi.Run // by key
	decides     int
	failHistory bool
	// failIntent makes the record of an intent fail.
	failIntent bool
	// notices, when set, makes the world accept notify and keeps the
	// urgency of each notice. Without it the world has no notify, as a
	// conversation service that is away.
	notices   *[]string
	attention *conversationapi.PutAttentionRequest
	// sent are the notices, for ListNotices.
	sent []conversationapi.Notice
	// lose, when set for an operation, runs after the change of the
	// operation and before its answer: a test stops Magi there.
	lose map[string]func(context.Context)
}

// lost runs the hook of op, one time.
func (w *turnWorld) lost(ctx context.Context, op string) {
	w.mu.Lock()
	f := w.lose[op]
	delete(w.lose, op)
	w.mu.Unlock()
	if f != nil {
		f(ctx)
	}
}

func (w *turnWorld) Notify(ctx context.Context, r conversationapi.NotifyRequest) (conversationapi.Notice, error) {
	n, err := w.notify(r)
	w.lost(ctx, "notify")
	return n, err
}

func (w *turnWorld) notify(r conversationapi.NotifyRequest) (conversationapi.Notice, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.notices == nil {
		panic("the test world has no notify")
	}
	*w.notices = append(*w.notices, deref(r.Urgency))
	n := conversationapi.Notice{Id: fmt.Sprintf("ntc_%d", len(*w.notices)), Utterance: r.Utterance, Title: r.Title, Urgency: deref(r.Urgency), Deliveries: []conversationapi.NoticeDelivery{}}
	w.sent = append(w.sent, n)
	return n, nil
}

// ListNotices gives the notices, the newest first. It answers only with
// notices on, as Notify.
func (w *turnWorld) ListNotices(_ context.Context, _ conversationapi.ListNoticesRequest) (conversationapi.ListNoticesResponse, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.notices == nil {
		panic("the test world has no list-notices")
	}
	out := conversationapi.ListNoticesResponse{Notices: []conversationapi.Notice{}}
	for i := len(w.sent) - 1; i >= 0; i-- {
		out.Notices = append(out.Notices, w.sent[i])
	}
	return out, nil
}

// OpenStream: the world has one stream. It answers only with notices on,
// as Notify.
func (w *turnWorld) OpenStream(_ context.Context, r conversationapi.OpenStreamRequest) (conversationapi.Stream, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.notices == nil {
		panic("the test world has no open-stream")
	}
	return conversationapi.Stream{Id: "str_1", Persona: r.Persona, Person: deref(r.Person)}, nil
}

// PutAttention keeps the last request, for the quiet mode tool.
func (w *turnWorld) PutAttention(_ context.Context, r conversationapi.PutAttentionRequest) (conversationapi.Attention, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.attention = &r
	return conversationapi.Attention{Person: deref(r.Person), QuietUntilMs: r.QuietUntilMs, Zone: "UTC", Hours: []conversationapi.AttentionHours{}}, nil
}

func (w *turnWorld) noticeUrgencies() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(*w.notices)
}

func (w *turnWorld) GetUtterance(_ context.Context, r conversationapi.GetUtteranceRequest) (conversationapi.Utterance, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, u := range w.utts {
		if u.Id == r.Id {
			return u, nil
		}
	}
	return conversationapi.Utterance{}, rpc.NotFound("no utterance %s", r.Id)
}

func (w *turnWorld) ListUtterances(_ context.Context, r conversationapi.ListUtterancesRequest) (conversationapi.ListUtterancesResponse, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failHistory {
		return conversationapi.ListUtterancesResponse{}, rpc.Unavailable("the history is not there")
	}
	out := conversationapi.ListUtterancesResponse{Utterances: []conversationapi.Utterance{}}
	for _, u := range w.utts {
		if r.BeforeSeq == nil || u.Seq < *r.BeforeSeq {
			out.Utterances = append(out.Utterances, u)
		}
	}
	return out, nil
}

func (w *turnWorld) Post(ctx context.Context, r conversationapi.PostRequest) (conversationapi.Utterance, error) {
	u, err := w.post(r)
	if deref(r.Modality) == "notice" {
		w.lost(ctx, "post-notice")
	}
	return u, err
}

func (w *turnWorld) post(r conversationapi.PostRequest) (conversationapi.Utterance, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r.Key != nil {
		if id, ok := w.keys[*r.Key]; ok {
			for _, u := range w.utts {
				if u.Id == id {
					return u, nil
				}
			}
		}
	}
	u := conversationapi.Utterance{Id: fmt.Sprintf("utt_%d", len(w.utts)+1), Stream: r.Stream, Seq: uint64(len(w.utts) + 1),
		Author: deref(r.Author), AuthorKind: deref(r.AuthorKind), Modality: deref(r.Modality), Text: r.Text, Attachments: append([]conversationapi.Ref{}, r.Attachments...),
		CreatedMs: uint64(time.Now().UnixMilli())}
	w.utts = append(w.utts, u)
	if r.Key != nil {
		w.keys[*r.Key] = u.Id
	}
	return u, nil
}

func (w *turnWorld) Annotate(ctx context.Context, r conversationapi.AnnotateRequest) (conversationapi.Annotation, error) {
	w.mu.Lock()
	if w.failIntent && r.Kind == annIntent {
		w.mu.Unlock()
		return conversationapi.Annotation{}, rpc.Unavailable("the annotations are read-only")
	}
	a := conversationapi.Annotation{Id: fmt.Sprintf("ann_%d", len(w.annotations)+1), Utterance: r.Utterance, Kind: r.Kind, Body: r.Body}
	w.annotations = append(w.annotations, a)
	w.mu.Unlock()
	w.lost(ctx, "annotate-"+r.Kind)
	return a, nil
}

func (w *turnWorld) ListAnnotations(_ context.Context, r conversationapi.ListAnnotationsRequest) (conversationapi.ListAnnotationsResponse, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := conversationapi.ListAnnotationsResponse{Annotations: []conversationapi.Annotation{}}
	for _, a := range w.annotations {
		if a.Utterance == r.Utterance {
			out.Annotations = append(out.Annotations, a)
		}
	}
	return out, nil
}

// turnWorkflow is the workflow side of turnWorld.
type turnWorkflow struct {
	workflowapi.WorkflowService
	w *turnWorld
}

func (f turnWorkflow) Start(_ context.Context, r workflowapi.StartRequest) (workflowapi.Run, error) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	f.w.starts = append(f.w.starts, r)
	key := deref(r.Key)
	if run, ok := f.w.runs[key]; ok && key != "" {
		return run, nil
	}
	run := workflowapi.Run{Id: fmt.Sprintf("run_%d", len(f.w.runs)+1), Definition: r.Definition, Owner: deref(r.Owner), Status: "running", Vars: r.Vars}
	f.w.runs[key] = run
	return run, nil
}

// GetRun and Decide serve the to-dos of a test: runs with the key
// "todo/...".
func (f turnWorkflow) GetRun(_ context.Context, r workflowapi.GetRunRequest) (workflowapi.Run, error) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	for _, run := range f.w.runs {
		if run.Id == r.Id {
			return run, nil
		}
	}
	return workflowapi.Run{}, rpc.NotFound("no run %s", r.Id)
}

func (f turnWorkflow) Decide(ctx context.Context, r workflowapi.DecideRequest) (workflowapi.Run, error) {
	f.w.mu.Lock()
	var run workflowapi.Run
	for key, x := range f.w.runs {
		if x.Id == r.Run && x.Status == "waiting" && x.CurrentStep == r.Step {
			end := nowMs()
			x.Status, x.CurrentStep = "succeeded", ""
			x.History = append(x.History, workflowapi.StepState{Step: r.Step, Attempt: 1, Status: "done", Outcome: ptr(r.Outcome), StartedMs: end, EndedMs: &end, Progress: []workflowapi.Progress{}})
			f.w.runs[key], run = x, x
			f.w.decides++
		}
	}
	f.w.mu.Unlock()
	if run.Id == "" {
		return run, rpc.Conflict("run %s does not wait at %s", r.Run, r.Step)
	}
	f.w.lost(ctx, "decide")
	return run, nil
}

func (f turnWorkflow) ListRuns(context.Context, workflowapi.ListRunsRequest) (workflowapi.ListRunsResponse, error) {
	return workflowapi.ListRunsResponse{Runs: []workflowapi.Run{}}, nil
}

// safeOps makes an operation that the fake does not have an error, not a
// crash of the test server.
func safeOps(ops map[string]func(context.Context, []byte) ([]byte, error)) map[string]func(context.Context, []byte) ([]byte, error) {
	for name, op := range ops {
		ops[name] = func(ctx context.Context, b []byte) (out []byte, err error) {
			defer func() {
				if recover() != nil {
					out, err = nil, rpc.Unavailable("the test service has no %s", name)
				}
			}()
			return op(ctx, b)
		}
	}
	return ops
}

// scriptModel answers from a function of the round and the messages.
// tools has the number of tools of each call.
type scriptModel struct {
	mu    sync.Mutex
	calls int
	seen  [][]model.Message
	tools []int
	reply func(n int, msgs []model.Message) (model.Message, error)
}

func (m *scriptModel) Chat(_ context.Context, msgs []model.Message, tools []model.Tool, _ int) (model.Message, error) {
	m.mu.Lock()
	m.calls++
	n := m.calls
	m.seen = append(m.seen, msgs)
	m.tools = append(m.tools, len(tools))
	m.mu.Unlock()
	return m.reply(n, msgs)
}

func toolCall(name, args string) model.Message {
	var tc model.ToolCall
	tc.ID, tc.Type = "call_1", "function"
	tc.Function.Name, tc.Function.Arguments = name, args
	return model.Message{Role: "assistant", ToolCalls: []model.ToolCall{tc}}
}

const turnOwner = "user:a@example.local"

// turnEnv gives a system on a turnWorld with one message of the person,
// and the assignment of its turn.
func turnEnv(t *testing.T, text string, m model.Chatter) (*System, *turnWorld, workflowapi.Assignment) {
	t.Helper()
	return turnEnvWith(t, text, m, nil)
}

// turnEnvWith is turnEnv with more fake services.
func turnEnvWith(t *testing.T, text string, m model.Chatter, more map[string]map[string]func(context.Context, []byte) ([]byte, error)) (*System, *turnWorld, workflowapi.Assignment) {
	t.Helper()
	sys, w, a, _, _ := turnEnvAPI(t, text, m, more)
	return sys, w, a
}

// turnEnvAPI is turnEnvWith with the Magi API of the system on the real
// HTTP transport: a generated client, and a context with the user token of
// a subject.
func turnEnvAPI(t *testing.T, text string, m model.Chatter, more map[string]map[string]func(context.Context, []byte) ([]byte, error)) (*System, *turnWorld, workflowapi.Assignment, *magiapi.MagiClient, func(subject string, scopes ...string) context.Context) {
	t.Helper()
	w := &turnWorld{keys: map[string]string{}, runs: map[string]workflowapi.Run{}}
	w.utts = []conversationapi.Utterance{{Id: "utt_1", Stream: "str_1", Seq: 1, Author: turnOwner, AuthorKind: "human", Modality: "text",
		Text: text, Attachments: []conversationapi.Ref{}}}
	services := map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ConversationService": safeOps(conversationapi.ConversationServiceOps(w)),
		"WorkflowService":     safeOps(workflowapi.WorkflowServiceOps(turnWorkflow{w: w})),
	}
	for name, ops := range more {
		services[name] = safeOps(ops)
	}
	sys, mc, as := adminEnv(t, Config{}, services)
	sys.Model = m
	a := workflowapi.Assignment{Run: "run_turn", Step: "reply", Attempt: 1, Owner: turnOwner,
		Vars: map[string]string{"stream": "str_1", "utterance": "utt_1", "persona": Assistant, dispatchVar: testDispatch(turnOwner, Assistant)}}
	return sys, w, a, mc, as
}

func (w *turnWorld) replies() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, u := range w.utts {
		if u.AuthorKind == "persona" {
			out = append(out, u.Text)
		}
	}
	return out
}

func (w *turnWorld) todoStarts() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, s := range w.starts {
		if s.Definition == Todo {
			n++
		}
	}
	return n
}

func run(sys *System, ctx context.Context, a workflowapi.Assignment) (Result, error) {
	return sys.personaTurn(sys.AsService(ctx), a, nil)
}

const addMilk = `{"title":"Buy milk"}`

// Magi stops after an effect of a turn. The turn starts again: the effect
// is not made a second time, the model learns of it, and one reply goes
// to the person (docs/decisions/0004).
func TestTurnThatStartsAgainDoesNotRepeatAnEffect(t *testing.T) {
	ctx1, stop := context.WithCancel(context.Background())
	m := &scriptModel{}
	m.reply = func(n int, msgs []model.Message) (model.Message, error) {
		switch n {
		case 1:
			return toolCall("add_todo", addMilk), nil
		case 2: // Magi stops here, after the to-do and before the reply.
			stop()
			return model.Message{}, context.Canceled
		case 3: // The second start. The model gives the same call again.
			return toolCall("add_todo", addMilk), nil
		}
		return model.Message{Role: "assistant", Content: "Buy milk is on your list."}, nil
	}
	sys, w, a := turnEnv(t, "Put milk on my list.", m)
	if _, err := run(sys, ctx1, a); err == nil {
		t.Fatal("the first start did not fail")
	}
	if got := w.replies(); len(got) != 0 {
		t.Fatalf("the stopped start posted %q", got)
	}
	if n := w.todoStarts(); n != 1 {
		t.Fatalf("the first start made %d to-dos, want 1", n)
	}
	a.Attempt = 2
	res, err := run(sys, context.Background(), a)
	if err != nil || res.Outcome != "done" {
		t.Fatalf("second start: %+v, %v", res, err)
	}
	if n := w.todoStarts(); n != 1 {
		t.Fatalf("after the second start there are %d to-do starts, want 1", n)
	}
	if got := w.replies(); len(got) != 1 || got[0] != "Buy milk is on your list." {
		t.Fatalf("replies = %q", got)
	}
	// The second start told the model of the action of the first start,
	// and the repeated call got the first result.
	second := m.seen[2]
	told, repeated := false, false
	for _, msg := range second {
		if msg.Role == "user" && strings.Contains(msg.Content, "Magi already did this") && strings.Contains(msg.Content, "add_todo") {
			told = true
		}
	}
	for _, msg := range m.seen[3] {
		if msg.Role == "tool" && strings.Contains(msg.Content, repeatMark) {
			repeated = true
		}
	}
	if !told || !repeated {
		t.Fatalf("told=%v repeated=%v", told, repeated)
	}
}

// Magi stops after the reply and before the report to the workflow. The
// turn starts again: no model call, no second reply.
func TestTurnThatStartsAgainAfterTheReplyDoesNothing(t *testing.T) {
	m := &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		if n == 1 {
			return toolCall("add_todo", addMilk), nil
		}
		return model.Message{Role: "assistant", Content: fmt.Sprintf("Answer %d.", n)}, nil
	}
	sys, w, a := turnEnv(t, "Put milk on my list.", m)
	if _, err := run(sys, context.Background(), a); err != nil {
		t.Fatal(err)
	}
	calls := m.calls
	a.Attempt = 2
	res, err := run(sys, context.Background(), a)
	if err != nil || res.Outcome != "done" {
		t.Fatalf("second start: %+v, %v", res, err)
	}
	if m.calls != calls {
		t.Fatalf("the second start called the model %d times", m.calls-calls)
	}
	if got := w.replies(); len(got) != 1 || got[0] != "Answer 2." {
		t.Fatalf("replies = %q", got)
	}
	if n := w.todoStarts(); n != 1 {
		t.Fatalf("%d to-do starts, want 1", n)
	}
}

// The record that the reply was posted is lost (Magi stopped between the
// post and the record). The key of the post keeps the reply single.
func TestReplyKeyKeepsOneReply(t *testing.T) {
	m := &scriptModel{reply: func(n int, _ []model.Message) (model.Message, error) {
		return model.Message{Role: "assistant", Content: fmt.Sprintf("Answer %d.", n)}, nil
	}}
	sys, w, a := turnEnv(t, "Hello.", m)
	if _, err := run(sys, context.Background(), a); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	kept := w.annotations[:0]
	for _, an := range w.annotations {
		if an.Kind != annReplied {
			kept = append(kept, an)
		}
	}
	w.annotations = kept
	w.mu.Unlock()
	a.Attempt = 2
	if _, err := run(sys, context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if got := w.replies(); len(got) != 1 || got[0] != "Answer 1." {
		t.Fatalf("replies = %q", got)
	}
}

// A turn that fails two times tells the person one time. The first
// failure tells nothing: the turn starts again.
func TestTurnThatFailsTwoTimesTellsThePerson(t *testing.T) {
	m := &scriptModel{reply: func(int, []model.Message) (model.Message, error) {
		return model.Message{}, errors.New("not used")
	}}
	sys, w, a := turnEnv(t, "Hello.", m)
	w.failHistory = true
	if _, err := run(sys, context.Background(), a); err == nil {
		t.Fatal("no error")
	}
	if got := w.replies(); len(got) != 0 {
		t.Fatalf("the first failure posted %q", got)
	}
	a.Attempt = 2
	for range 2 {
		if _, err := run(sys, context.Background(), a); err == nil {
			t.Fatal("no error")
		}
	}
	got := w.replies()
	if len(got) != 1 || !strings.Contains(got[0], "could not complete") {
		t.Fatalf("replies = %q", got)
	}
}

// The same call two times in one start runs one time.
func TestSameEffectTwoTimesInOneTurnRunsOneTime(t *testing.T) {
	m := &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		if n <= 2 {
			return toolCall("add_todo", addMilk), nil
		}
		return model.Message{Role: "assistant", Content: "Done."}, nil
	}
	sys, w, a := turnEnv(t, "Put milk on my list.", m)
	if _, err := run(sys, context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if n := w.todoStarts(); n != 1 {
		t.Fatalf("%d to-do starts, want 1", n)
	}
}

func TestEffectKey(t *testing.T) {
	a := effectKey("add_todo", map[string]string{"title": "x", "due": "y"})
	b := effectKey("add_todo", map[string]string{"due": "y", "title": "x"})
	if a != b {
		t.Fatal("the order of the arguments changed the key")
	}
	for _, other := range []string{
		effectKey("add_todo", map[string]string{"title": "x"}),
		effectKey("set_reminder", map[string]string{"title": "x", "due": "y"}),
		effectKey("add_todo", map[string]string{"title": "xdue", "": "y"}),
	} {
		if other == a {
			t.Fatal("two different calls have one key")
		}
	}
}

// A turn acts for one principal: the author of the message. A run with a
// different owner does not act for that owner with the words of the
// author: no model call, no tool call (docs/decisions/0008).
func TestTurnForADifferentOwnerDoesNotAct(t *testing.T) {
	m := &scriptModel{reply: func(int, []model.Message) (model.Message, error) {
		return toolCall("add_todo", addMilk), nil
	}}
	sys, w, a := turnEnv(t, "Put milk on my list.", m)
	a.Owner = "user:b@example.local"
	if _, err := run(sys, context.Background(), a); err == nil || !strings.Contains(err.Error(), "one principal") {
		t.Fatalf("err = %v", err)
	}
	if m.calls != 0 || w.todoStarts() != 0 || len(w.replies()) != 0 {
		t.Fatalf("the turn acted: %d model calls, %d to-dos, replies %q", m.calls, w.todoStarts(), w.replies())
	}
}

// A turn with no person (a device with no identity) runs, and code
// refuses each tool that acts for a person.
func TestTurnWithNoPersonGetsNoPersonTools(t *testing.T) {
	m := &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		if n == 1 {
			return toolCall("add_todo", addMilk), nil
		}
		return model.Message{Role: "assistant", Content: "Sign in first, please."}, nil
	}
	sys, w, a := turnEnv(t, "Put milk on my list.", m)
	a.Owner = "device:kitchen"
	a.Vars[dispatchVar] = testDispatch("device:kitchen", Assistant)
	w.utts[0].Author = "device:kitchen"
	if _, err := run(sys, context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if w.todoStarts() != 0 {
		t.Fatal("a turn with no person made a to-do")
	}
	refused := false
	for _, msg := range m.seen[1] {
		if msg.Role == "tool" && strings.Contains(msg.Content, "no verified person") {
			refused = true
		}
	}
	if got := w.replies(); !refused || len(got) != 1 {
		t.Fatalf("refused=%v replies=%q", refused, got)
	}
}

// loseAnswer stops the first start of a turn (stop cancels its context)
// after the change of an operation and before its answer: the change is
// committed and the answer is lost. It waits until the client is gone.
func loseAnswer(stop func()) func(context.Context) {
	return func(ctx context.Context) {
		stop()
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
}

// restartModel gives call in the first start, stops (the context of the
// first start is gone), gives the same call again in the second start, and
// then answers.
func restartModel(call, args string) *scriptModel {
	m := &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		switch n {
		case 1, 3:
			return toolCall(call, args), nil
		case 2:
			return model.Message{}, context.Canceled
		}
		return model.Message{Role: "assistant", Content: "Done."}, nil
	}
	return m
}

// twoStarts runs the first start of the turn on ctx1, which the test
// stops, and then the second start (Attempt 2).
func twoStarts(t *testing.T, sys *System, w *turnWorld, a workflowapi.Assignment, ctx1 context.Context) {
	t.Helper()
	if _, err := run(sys, ctx1, a); err == nil {
		t.Fatal("the first start did not fail")
	}
	if got := w.answers(); len(got) != 0 {
		t.Fatalf("the stopped start posted %q", got)
	}
	a.Attempt = 2
	res, err := run(sys, context.Background(), a)
	if err != nil || res.Outcome != "done" {
		t.Fatalf("second start: %+v, %v", res, err)
	}
	if got := w.answers(); len(got) != 1 {
		t.Fatalf("replies = %q, want one", got)
	}
}

// answers are the replies of the persona, with no notices.
func (w *turnWorld) answers() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, u := range w.utts {
		if u.AuthorKind == "persona" && u.Modality != "notice" {
			out = append(out, u.Text)
		}
	}
	return out
}

// effectsOf gives the effects that the world keeps for the message.
func (w *turnWorld) effectsOf(tool string) []effect {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []effect
	for _, an := range w.annotations {
		var e effect
		if an.Kind == annEffect && json.Unmarshal([]byte(an.Body), &e) == nil && e.Tool == tool {
			out = append(out, e)
		}
	}
	return out
}

func (w *turnWorld) kinds(kind string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, an := range w.annotations {
		if an.Kind == kind {
			n++
		}
	}
	return n
}

// settled checks that the second start found the effect of tool: it is an
// effect with a result that starts with want, the model learned of it, and
// the same call got the first result and did not run.
func settled(t *testing.T, w *turnWorld, m *scriptModel, tool, want string) {
	t.Helper()
	es := w.effectsOf(tool)
	if len(es) != 1 || !strings.HasPrefix(es[0].Result, want) {
		t.Fatalf("effects of %s: %+v, want one with %q", tool, es, want)
	}
	told, repeated := false, false
	for _, msg := range m.seen[2] {
		told = told || (msg.Role == "user" && strings.Contains(msg.Content, "Magi already did this") && strings.Contains(msg.Content, tool))
	}
	for _, msg := range m.seen[3] {
		repeated = repeated || (msg.Role == "tool" && strings.Contains(msg.Content, repeatMark+want))
	}
	if !told || !repeated {
		t.Fatalf("told=%v repeated=%v", told, repeated)
	}
}

// lhWorld is a Longhouse server for the tests, behind httptest, in the
// CSIL-RPC envelope of Longhouse. lose runs after the change of an
// operation and before its answer.
type lhWorld struct {
	mu           sync.Mutex
	tasks        []lh.Task
	projects     []lh.Project
	projectTasks map[lh.ProjectID][]lh.TaskID
	comments     []lh.Comment
	// members are the members of the house. With nil, the person is the
	// only member.
	members lh.MemberItems
	lose    map[string]func(context.Context)
	// down makes each look-up fail, as a Longhouse that does not answer.
	down bool
}

const (
	lhTestHouse  = lh.HouseID("hse_1")
	lhTestMember = lh.MemberID("mem_1")
)

func (l *lhWorld) serve(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		req, err := csilrpc.DecodeRpcRequest(body)
		if err != nil {
			t.Error(err)
			return
		}
		variant, payload, err := l.answer(req.Op, req.Payload)
		resp := csilrpc.NewRpcResponseOk(variant, payload)
		if err != nil {
			resp = csilrpc.NewRpcResponseTransportError(csilrpc.StatusUnavailable, err.Error())
		}
		l.mu.Lock()
		f := l.lose[req.Op]
		delete(l.lose, req.Op)
		l.mu.Unlock()
		if f != nil {
			f(r.Context())
			return
		}
		b, _ := resp.Encode()
		rw.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (l *lhWorld) answer(op string, in []byte) (string, []byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if l.down && op != "me" && op != "list-members" {
		return "", nil, errors.New("Longhouse is away")
	}
	switch op {
	case "me":
		b, err := lh.EncodeMeResponse(lh.MeResponse{Domain: "example.local", UserId: "a", ExpiresAt: now.Add(time.Hour), Houses: []lh.HouseSummary{{HouseId: lhTestHouse, Name: "Home", MemberId: lhTestMember, Roles: []string{}}}})
		return "MeResponse", b, err
	case "list-members":
		ms := lh.MemberItems{{MemberId: lhTestMember, HouseId: lhTestHouse, LinkkeysDomain: "example.local", LinkkeysUserId: "a", DisplayName: ptr("A")}}
		if l.members != nil {
			ms = l.members
		}
		b, err := lh.EncodeMemberListMembersResponse(ms)
		return "MemberItems", b, err
	case "list-tasks":
		req, err := lh.DecodeTaskListRequest(in)
		if err != nil {
			return "", nil, err
		}
		b, err := lh.EncodeTaskList(lh.TaskList{Tasks: lhLimit(l.tasks, req.Limit)})
		return "TaskList", b, err
	case "get-task":
		id, err := lh.DecodeTaskGetTaskRequest(in)
		if err != nil {
			return "", nil, err
		}
		for _, task := range l.tasks {
			if task.TaskId == id {
				b, err := lh.EncodeTask(task)
				return "Task", b, err
			}
		}
		return "", nil, fmt.Errorf("no task %s", id)
	case "create-task":
		task, err := lh.DecodeTask(in)
		if err != nil {
			return "", nil, err
		}
		task.TaskId, task.CreatedAt, task.UpdatedAt = lh.TaskID(fmt.Sprintf("tsk_%d", len(l.tasks)+1)), now, now
		l.tasks = append(l.tasks, task)
		b, err := lh.EncodeTask(task)
		return "Task", b, err
	case "list-projects":
		b, err := lh.EncodeProjectList(lh.ProjectList{Projects: slices.Clone(l.projects)})
		return "ProjectList", b, err
	case "create-project":
		p, err := lh.DecodeProject(in)
		if err != nil {
			return "", nil, err
		}
		p.ProjectId, p.CreatedByMemberId, p.CreatedAt, p.UpdatedAt = lh.ProjectID(fmt.Sprintf("prj_%d", len(l.projects)+1)), ptr(lhTestMember), now, now
		l.projects = append(l.projects, p)
		b, err := lh.EncodeProject(p)
		return "Project", b, err
	case "list-project-tasks":
		req, err := lh.DecodeProjectScopedListRequest(in)
		if err != nil {
			return "", nil, err
		}
		var tasks []lh.Task
		for _, task := range l.tasks {
			if slices.Contains(l.projectTasks[req.ProjectId], task.TaskId) {
				tasks = append(tasks, task)
			}
		}
		b, err := lh.EncodeTaskList(lh.TaskList{Tasks: lhLimit(tasks, req.Limit)})
		return "TaskList", b, err
	case "add-project-task":
		req, err := lh.DecodeProjectTaskOrderRequest(in)
		if err != nil {
			return "", nil, err
		}
		if l.projectTasks == nil {
			l.projectTasks = map[lh.ProjectID][]lh.TaskID{}
		}
		l.projectTasks[req.ProjectId] = append(l.projectTasks[req.ProjectId], req.TaskId)
		b, err := lh.EncodeEmptyResponse(lh.EmptyResponse{})
		return "EmptyResponse", b, err
	case "create-comment":
		c, err := lh.DecodeComment(in)
		if err != nil {
			return "", nil, err
		}
		c.CommentId, c.MemberId, c.CreatedAt, c.UpdatedAt = lh.CommentID(fmt.Sprintf("cmt_%d", len(l.comments)+1)), lhTestMember, now, now
		l.comments = append(l.comments, c)
		b, err := lh.EncodeComment(c)
		return "Comment", b, err
	case "list-comments":
		req, err := lh.DecodeCommentListRequest(in)
		if err != nil {
			return "", nil, err
		}
		var cs lh.CommentItems
		for _, c := range l.comments {
			if c.TargetId == req.TargetId {
				cs = append(cs, c)
			}
		}
		b, err := lh.EncodeCommentListCommentsResponse(lhLimit(cs, req.Limit))
		return "CommentItems", b, err
	}
	return "", nil, fmt.Errorf("the test Longhouse has no %s", op)
}

// lhLimit gives the first page of xs, as Longhouse does: the oldest first.
func lhLimit[T any](xs []T, lim *uint64) []T {
	if lim != nil && uint64(len(xs)) > *lim {
		xs = xs[:*lim]
	}
	return slices.Clone(xs)
}

func (l *lhWorld) count() (tasks, projects, comments int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.tasks), len(l.projects), len(l.comments)
}

// lhEnv gives a turn of the person with a Longhouse server. The person has
// a Longhouse session.
func lhEnv(t *testing.T, text string, m *scriptModel) (*System, *turnWorld, workflowapi.Assignment, *lhWorld) {
	sys, w, a := turnEnv(t, text, m)
	l := &lhWorld{}
	srv := l.serve(t)
	sys.Longhouse = &Longhouse{URL: srv.URL, HTTP: srv.Client(), s: sys}
	sys.Longhouse.tokens = map[string]*lhTokens{turnOwner: {l: sys.Longhouse, owner: turnOwner, token: "tok", exp: time.Now().Add(time.Hour)}}
	return sys, w, a, l
}

// Magi stops after Longhouse saved the task and before its answer came
// back. The second start finds the one task, records it as complete, and
// posts one reply (docs/decisions/0004).
func TestRestartAfterALonghouseTaskFindsIt(t *testing.T) {
	ctx1, stop := context.WithCancel(context.Background())
	m := restartModel("add_longhouse_task", `{"title":"Fix the gate","project":"Garden"}`)
	sys, w, a, l := lhEnv(t, "Add a task to fix the gate.", m)
	l.projects = []lh.Project{{ProjectId: "prj_garden", HouseId: lhTestHouse, Name: "Garden"}}
	l.lose = map[string]func(context.Context){"create-task": loseAnswer(stop)}
	twoStarts(t, sys, w, a, ctx1)
	if tasks, _, _ := l.count(); tasks != 1 {
		t.Fatalf("%d tasks in Longhouse, want 1", tasks)
	}
	settled(t, w, m, "add_longhouse_task", "Created: Fix the gate")
	// Magi stopped between the task and its project: the settle adds it.
	if got := l.projectTasks["prj_garden"]; len(got) != 1 || got[0] != "tsk_1" {
		t.Fatalf("the project has %v", got)
	}
}

func TestRestartAfterALonghouseProjectFindsIt(t *testing.T) {
	ctx1, stop := context.WithCancel(context.Background())
	m := restartModel("add_longhouse_project", `{"name":"Garden"}`)
	sys, w, a, l := lhEnv(t, "Make a project for the garden.", m)
	l.lose = map[string]func(context.Context){"create-project": loseAnswer(stop)}
	twoStarts(t, sys, w, a, ctx1)
	if _, projects, _ := l.count(); projects != 1 {
		t.Fatalf("%d projects, want 1", projects)
	}
	settled(t, w, m, "add_longhouse_project", "Created project Garden")
}

func TestRestartAfterALonghouseCommentFindsIt(t *testing.T) {
	ctx1, stop := context.WithCancel(context.Background())
	m := restartModel("update_longhouse_task", `{"task":"tsk_1","comment":"The paint is bought."}`)
	sys, w, a, l := lhEnv(t, "Note on the gate task that the paint is bought.", m)
	// The title has no word of the message: the Longhouse context would
	// mark the turn, and the gate would hold the comment.
	l.tasks = []lh.Task{{TaskId: "tsk_1", HouseId: lhTestHouse, OwnerMemberId: lhTestMember, Title: "Fix the fence", Assignees: []lh.MemberID{}}}
	l.lose = map[string]func(context.Context){"create-comment": loseAnswer(stop)}
	twoStarts(t, sys, w, a, ctx1)
	if _, _, comments := l.count(); comments != 1 {
		t.Fatalf("%d comments, want 1", comments)
	}
	settled(t, w, m, "update_longhouse_task", "Comment added.")
}

// Magi stops after the record of the intent and before the call to
// Longhouse. The second start finds no task, removes the intent, and the
// call of the model makes the task one time.
func TestRestartBeforeTheExternalCallMakesTheEffectOneTime(t *testing.T) {
	ctx1, stop := context.WithCancel(context.Background())
	m := restartModel("add_longhouse_task", `{"title":"Fix the gate"}`)
	sys, w, a, l := lhEnv(t, "Add a task to fix the gate.", m)
	w.lose = map[string]func(context.Context){"annotate-" + annIntent: loseAnswer(stop)}
	if _, err := run(sys, ctx1, a); err == nil {
		t.Fatal("the first start did not fail")
	}
	if tasks, _, _ := l.count(); tasks != 0 {
		t.Fatalf("the first start made %d tasks", tasks)
	}
	a.Attempt = 2
	if res, err := run(sys, context.Background(), a); err != nil || res.Outcome != "done" {
		t.Fatalf("second start: %+v, %v", res, err)
	}
	if tasks, _, _ := l.count(); tasks != 1 {
		t.Fatalf("%d tasks, want 1", tasks)
	}
	if n := w.kinds(annIntentGone); n != 1 {
		t.Fatalf("%d intents removed, want 1", n)
	}
	ran := false
	for _, msg := range m.seen[3] {
		ran = ran || (msg.Role == "tool" && strings.Contains(msg.Content, "Created: Fix the gate") && !strings.Contains(msg.Content, repeatMark))
	}
	if !ran || len(w.replies()) != 1 {
		t.Fatalf("the call of the second start did not run (%v), replies %q", ran, w.replies())
	}
}

// Longhouse does not answer at the restart: Magi does not know if the task
// is there. It does not run the call again in this turn, and the model
// tells the person.
func TestRestartWithNoLookUpKeepsTheActionInDoubt(t *testing.T) {
	ctx1, stop := context.WithCancel(context.Background())
	m := restartModel("add_longhouse_task", `{"title":"Fix the gate"}`)
	sys, w, a, l := lhEnv(t, "Add a task to fix the gate.", m)
	l.lose = map[string]func(context.Context){"create-task": func(ctx context.Context) {
		l.mu.Lock()
		l.down = true
		l.mu.Unlock()
		loseAnswer(stop)(ctx)
	}}
	twoStarts(t, sys, w, a, ctx1)
	if tasks, _, _ := l.count(); tasks != 1 {
		t.Fatalf("%d tasks, want 1", tasks)
	}
	told, refused := false, false
	for _, msg := range m.seen[2] {
		told = told || (msg.Role == "user" && strings.Contains(msg.Content, doubtText) && strings.Contains(msg.Content, "add_longhouse_task"))
	}
	for _, msg := range m.seen[3] {
		refused = refused || (msg.Role == "tool" && strings.Contains(msg.Content, refusalMark) && strings.Contains(msg.Content, doubtText))
	}
	if !told || !refused || len(w.effectsOf("add_longhouse_task")) != 0 {
		t.Fatalf("told=%v refused=%v effects %+v", told, refused, w.effectsOf("add_longhouse_task"))
	}
}

// The house has a full page of other tasks, and the new task is not on the
// first page of the look-up. The look-up cannot tell that the task is not
// there: the action is in doubt, and Magi does not make a second task.
func TestRestartWithAFullPageOfTasksKeepsTheActionInDoubt(t *testing.T) {
	ctx1, stop := context.WithCancel(context.Background())
	m := restartModel("add_longhouse_task", `{"title":"Fix the gate"}`)
	sys, w, a, l := lhEnv(t, "Add a task to fix the gate.", m)
	for i := range lhPage {
		// No word of the message: see TestRestartAfterALonghouseCommentFindsIt.
		l.tasks = append(l.tasks, lh.Task{TaskId: lh.TaskID(fmt.Sprintf("tsk_old_%d", i)), HouseId: lhTestHouse, OwnerMemberId: lhTestMember, Title: fmt.Sprintf("Old item %d", i), Assignees: []lh.MemberID{}})
	}
	l.lose = map[string]func(context.Context){"create-task": loseAnswer(stop)}
	twoStarts(t, sys, w, a, ctx1)
	if tasks, _, _ := l.count(); tasks != lhPage+1 {
		t.Fatalf("%d tasks, want %d", tasks, lhPage+1)
	}
	refused := false
	for _, msg := range m.seen[3] {
		refused = refused || (msg.Role == "tool" && strings.Contains(msg.Content, refusalMark) && strings.Contains(msg.Content, doubtText))
	}
	if !refused || len(w.effectsOf("add_longhouse_task")) != 0 || w.kinds(annIntentGone) != 0 {
		t.Fatalf("refused=%v effects %+v intents removed %d", refused, w.effectsOf("add_longhouse_task"), w.kinds(annIntentGone))
	}
}

// Magi stops between the task and its project, and the project has a full
// page of other tasks. The task can be on a later page of the project, so
// the action is in doubt: Magi does not add the task to the project a
// second time.
func TestRestartWithAFullPageOfProjectTasksKeepsTheActionInDoubt(t *testing.T) {
	ctx1, stop := context.WithCancel(context.Background())
	m := restartModel("add_longhouse_task", `{"title":"Fix the gate","project":"Garden"}`)
	sys, w, a, l := lhEnv(t, "Add a task to fix the gate.", m)
	l.projects = []lh.Project{{ProjectId: "prj_garden", HouseId: lhTestHouse, Name: "Garden"}}
	// The test Longhouse lists the oldest first. The other tasks come after
	// the new task, so the new task is on the first page of the house and
	// not on the first page of the project.
	l.lose = map[string]func(context.Context){"create-task": func(ctx context.Context) {
		l.mu.Lock()
		l.projectTasks = map[lh.ProjectID][]lh.TaskID{}
		for i := range lhPage {
			id := lh.TaskID(fmt.Sprintf("tsk_old_%d", i))
			l.tasks = append(l.tasks, lh.Task{TaskId: id, HouseId: lhTestHouse, OwnerMemberId: lhTestMember, Title: fmt.Sprintf("Old task %d", i), Assignees: []lh.MemberID{}})
			l.projectTasks["prj_garden"] = append(l.projectTasks["prj_garden"], id)
		}
		l.mu.Unlock()
		loseAnswer(stop)(ctx)
	}}
	twoStarts(t, sys, w, a, ctx1)
	if got := l.projectTasks["prj_garden"]; len(got) != lhPage || slices.Contains(got, "tsk_1") {
		t.Fatalf("the project has %d tasks (tsk_1 in it: %v), want %d others", len(got), slices.Contains(got, "tsk_1"), lhPage)
	}
	refused := false
	for _, msg := range m.seen[3] {
		refused = refused || (msg.Role == "tool" && strings.Contains(msg.Content, refusalMark) && strings.Contains(msg.Content, doubtText))
	}
	if tasks, _, _ := l.count(); tasks != lhPage+1 {
		t.Fatalf("%d tasks, want %d", tasks, lhPage+1)
	}
	if !refused || len(w.effectsOf("add_longhouse_task")) != 0 || w.kinds(annIntentGone) != 0 {
		t.Fatalf("refused=%v effects %+v intents removed %d", refused, w.effectsOf("add_longhouse_task"), w.kinds(annIntentGone))
	}
}

// The same for a comment: the task has a full page of other comments.
func TestRestartWithAFullPageOfCommentsKeepsTheActionInDoubt(t *testing.T) {
	ctx1, stop := context.WithCancel(context.Background())
	m := restartModel("update_longhouse_task", `{"task":"tsk_1","comment":"The paint is bought."}`)
	sys, w, a, l := lhEnv(t, "Note on the gate task that the paint is bought.", m)
	// The title has no word of the message: the Longhouse context would
	// mark the turn, and the gate would hold the comment.
	l.tasks = []lh.Task{{TaskId: "tsk_1", HouseId: lhTestHouse, OwnerMemberId: lhTestMember, Title: "Fix the fence", Assignees: []lh.MemberID{}}}
	for i := range lhPage {
		l.comments = append(l.comments, lh.Comment{CommentId: lh.CommentID(fmt.Sprintf("cmt_old_%d", i)), TargetType: "task", TargetId: "tsk_1", MemberId: lhTestMember, Body: fmt.Sprintf("Old comment %d", i)})
	}
	l.lose = map[string]func(context.Context){"create-comment": loseAnswer(stop)}
	twoStarts(t, sys, w, a, ctx1)
	if _, _, comments := l.count(); comments != lhPage+1 {
		t.Fatalf("%d comments, want %d", comments, lhPage+1)
	}
	if len(w.effectsOf("update_longhouse_task")) != 0 || w.kinds(annIntentGone) != 0 {
		t.Fatalf("effects %+v intents removed %d", w.effectsOf("update_longhouse_task"), w.kinds(annIntentGone))
	}
}

// A call whose intent cannot be recorded does not run (docs/decisions/0005).
func TestCallWithNoIntentRecordDoesNotRun(t *testing.T) {
	m := &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		if n == 1 {
			return toolCall("add_todo", addMilk), nil
		}
		return model.Message{Role: "assistant", Content: "I cannot add it now."}, nil
	}
	sys, w, a := turnEnv(t, "Put milk on my list.", m)
	w.failIntent = true
	if _, err := run(sys, context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if n := w.todoStarts(); n != 0 {
		t.Fatalf("%d to-do starts with no intent record", n)
	}
	refused := false
	for _, msg := range m.seen[1] {
		refused = refused || (msg.Role == "tool" && strings.Contains(msg.Content, refusalMark+`the tool "add_todo" did not run.`) && strings.Contains(msg.Content, "That record failed."))
	}
	if !refused {
		t.Fatalf("no refusal: %+v", m.seen[1])
	}
}

// calWorld is a catalystcal server for the tests. create-event-once
// applies the key, as catalystcal does. shared are the calendars that
// other people share with the person. list-events gives occ; with no occ
// the server does not have list-events.
type calWorld struct {
	mu     sync.Mutex
	events map[string]cal.Event // by key
	shared []cal.Calendar
	occ    []cal.Occurrence
	lose   map[string]func(context.Context)
}

func (c *calWorld) serve(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		req, err := csilrpc.DecodeRpcRequest(body)
		if err != nil {
			t.Error(err)
			return
		}
		resp := csilrpc.NewRpcResponseTransportError(csilrpc.StatusUnknownServiceOrOp, "the test calendar has no "+req.Op)
		c.mu.Lock()
		switch req.Op {
		case "list-calendars":
			resp = csilrpc.NewRpcResponseOk("CalendarList", cal.EncodeCalendarList(cal.CalendarList{Calendars: append([]cal.Calendar{
				{CalendarId: "cal_1", Name: "Home", IsDefault: true, Access: "owner", AccessPath: "owner", Kind: "local"}}, c.shared...)}))
		case "list-events":
			if c.occ != nil {
				resp = csilrpc.NewRpcResponseOk("OccurrenceList", cal.EncodeOccurrenceList(cal.OccurrenceList{Occurrences: c.occ}))
			}
		case "create-event-once":
			in, err := cal.DecodeCreateEventOnceRequest(req.Payload)
			if err != nil {
				t.Error(err)
			}
			e, ok := c.events[in.IdempotencyKey]
			if !ok {
				e = in.Event
				e.EventId = cal.EventID(fmt.Sprintf("evt_%d", len(c.events)+1))
				c.events[in.IdempotencyKey] = e
			}
			resp = csilrpc.NewRpcResponseOk("CreateEventReceipt", cal.EncodeCreateEventReceipt(cal.CreateEventReceipt{CalendarId: e.CalendarId,
				IdempotencyKey: in.IdempotencyKey, EventId: e.EventId, State: "live", Created: !ok, Event: &e}))
		case "get-event":
			id, err := cal.DecodeEventGetEventRequest(req.Payload)
			if err != nil {
				t.Error(err)
			}
			resp = csilrpc.NewRpcResponseTransportError(csilrpc.StatusUnknownServiceOrOp, "no event "+string(id))
			for _, e := range c.events {
				if e.EventId == id {
					resp = csilrpc.NewRpcResponseOk("Event", cal.EncodeEvent(e))
				}
			}
		case "search-events":
			in, err := cal.DecodeSearchEventsRequest(req.Payload)
			if err != nil {
				t.Error(err)
			}
			found := cal.EventList{Events: []cal.Event{}}
			for _, e := range c.events {
				if strings.Contains(strings.ToLower(e.Title), strings.ToLower(in.Query)) {
					found.Events = append(found.Events, e)
				}
			}
			// The order of a map changes: a test of the cut needs one order.
			slices.SortFunc(found.Events, func(x, y cal.Event) int { return strings.Compare(string(x.EventId), string(y.EventId)) })
			resp = csilrpc.NewRpcResponseOk("EventList", cal.EncodeEventList(found))
		}
		f := c.lose[req.Op]
		delete(c.lose, req.Op)
		c.mu.Unlock()
		if f != nil {
			f(r.Context())
			return
		}
		b, _ := resp.Encode()
		rw.Write(b)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// create_event: the key of the event is the key of the effect, so the
// second run of the handler is a look-up.
func TestRestartAfterACalendarEventFindsIt(t *testing.T) {
	ctx1, stop := context.WithCancel(context.Background())
	sys, w, a := turnEnv(t, "Put the dentist on my calendar tomorrow at 10.", nil)
	day := time.Now().In(sys.zone()).AddDate(0, 0, 1).Format("2006-01-02")
	m := restartModel("create_event", `{"title":"Dentist","start":"`+day+` 10:00"}`)
	sys.Model = m
	c := &calWorld{events: map[string]cal.Event{}, lose: map[string]func(context.Context){"create-event-once": loseAnswer(stop)}}
	srv := c.serve(t)
	sys.Calendar = &Calendar{URL: srv.URL, HTTP: srv.Client(), s: sys, audience: &cal.ApplicationRef{}}
	sys.Calendar.sessions = map[string]*calTokens{turnOwner: {c: sys.Calendar, owner: turnOwner, token: "tok", exp: time.Now().Add(time.Hour)}}
	twoStarts(t, sys, w, a, ctx1)
	c.mu.Lock()
	n := len(c.events)
	c.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d events, want 1", n)
	}
	settled(t, w, m, "create_event", "Created: ")
}

// send_notice: Magi stops after the post of the notice and before the
// notice, and after the notice and before its answer. Each time the person
// gets one notice.
func TestRestartDuringANoticeSendsOneNotice(t *testing.T) {
	for _, op := range []string{"post-notice", "notify"} {
		t.Run(op, func(t *testing.T) {
			ctx1, stop := context.WithCancel(context.Background())
			m := restartModel("send_notice", `{"title":"Weather","text":"Rain at 3."}`)
			sys, w, a := turnEnv(t, "Send the weather to my phone.", m)
			w.notices = &[]string{}
			w.lose = map[string]func(context.Context){op: loseAnswer(stop)}
			twoStarts(t, sys, w, a, ctx1)
			if got := w.noticeUrgencies(); len(got) != 1 {
				t.Fatalf("%d notices, want 1", len(got))
			}
			if n := w.count("persona", "notice"); n != 1 {
				t.Fatalf("%d notice messages, want 1", n)
			}
			settled(t, w, m, "send_notice", "Notice ")
		})
	}
}

// A state case: the to-do is done when the second start begins. A second
// finish_todo gets "complete", not an error.
func TestRestartAfterFinishTodoIsComplete(t *testing.T) {
	ctx1, stop := context.WithCancel(context.Background())
	m := restartModel("finish_todo", `{"id":"run_milk","outcome":"done"}`)
	sys, w, a := turnEnv(t, "I bought the milk.", m)
	w.runs["todo/milk"] = workflowapi.Run{Id: "run_milk", Definition: Todo, Owner: turnOwner, Status: "waiting", CurrentStep: "open",
		Vars: map[string]string{"title": "Buy milk"}, History: []workflowapi.StepState{}}
	w.lose = map[string]func(context.Context){"decide": loseAnswer(stop)}
	twoStarts(t, sys, w, a, ctx1)
	if w.decides != 1 {
		t.Fatalf("%d decisions, want 1", w.decides)
	}
	settled(t, w, m, "finish_todo", `Complete: the to-do run_milk "Buy milk" is done.`)
	for _, msg := range m.seen[3] {
		if msg.Role == "tool" && strings.Contains(msg.Content, "error") {
			t.Fatalf("the second finish_todo gave an error: %s", msg.Content)
		}
	}
}

// Each tool that changes something has a way to settle it after a
// restart, and a look-up when the handler does not run again.
func TestEachEffectToolHasASettle(t *testing.T) {
	for name, rule := range toolRules {
		st, ok := toolSettle[name]
		if rule.effect && !ok {
			t.Errorf("the tool %s changes something and has no entry in toolSettle", name)
		}
		if !rule.effect && ok {
			t.Errorf("the tool %s changes nothing and has an entry in toolSettle", name)
		}
		if ok && (st.kind == settleAgain) != (st.look == nil) {
			t.Errorf("the tool %s: kind %d, look %v", name, st.kind, st.look != nil)
		}
	}
	for name := range toolSettle {
		if _, ok := toolRules[name]; !ok {
			t.Errorf("toolSettle has %s, which is not a tool", name)
		}
	}
}
