package compose

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/catalystcommunity/magi/magi/model"
)

// roundsModel calls a tool in each call that has tools, as the local
// model of the knowledge experiment did (2026-12-28). In a call with no
// tools it gives answer, or fail.
type roundsModel struct {
	mu     sync.Mutex
	tools  []int
	seen   [][]model.Message
	answer string
	fail   error
}

func (m *roundsModel) Chat(_ context.Context, msgs []model.Message, tools []model.Tool, _ int) (model.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tools = append(m.tools, len(tools))
	m.seen = append(m.seen, msgs)
	if len(tools) > 0 {
		return toolCall("list_todos", "{}"), nil
	}
	if m.fail != nil {
		return model.Message{}, m.fail
	}
	return model.Message{Role: "assistant", Content: m.answer}, nil
}

const lastAnswer = "The records do not say how to add LinkKeys login to a web app. Their notes name only the LinkKeys server."

// turnLogOf gives the log of the turn of utt_1.
func turnLogOf(t *testing.T, w *turnWorld) turnLog {
	t.Helper()
	var log turnLog
	if err := json.Unmarshal([]byte(w.interpretation(t, "utt_1")), &log); err != nil {
		t.Fatal(err)
	}
	return log
}

// The model calls a tool in each of the 8 rounds and would call more: the
// turn makes one last call with no tools, and its text is the reply.
func TestLastCallWithNoTools(t *testing.T) {
	m := &roundsModel{answer: lastAnswer}
	sys, w, a := turnEnv(t, "how do i add linkkeys login to a web app", m)
	if res, err := run(sys, context.Background(), a); err != nil || res.Outcome != "done" {
		t.Fatalf("%+v, %v", res, err)
	}
	if len(m.tools) != 9 || m.tools[8] != 0 {
		t.Fatalf("tools of each call = %v, want 8 calls with tools and a last one with none", m.tools)
	}
	for i, n := range m.tools[:8] {
		if n == 0 {
			t.Fatalf("call %d had no tools", i+1)
		}
	}
	last := m.seen[8]
	if got := last[len(last)-1]; got.Role != "user" || got.Content != lastRoundNote {
		t.Fatalf("the last call ends with %+v, want the note with no offer of an investigation", got)
	}
	if got := w.replies(); len(got) != 1 || got[0] != lastAnswer {
		t.Fatalf("replies = %q, want %q", got, lastAnswer)
	}
	log := turnLogOf(t, w)
	if len(log.Models) != 9 || len(log.Calls) != 8 || log.Models[8].Error != "" || log.Reply != lastAnswer {
		t.Fatalf("log: %d model calls, %d tool calls, last %+v, reply %q", len(log.Models), len(log.Calls), log.Models[8], log.Reply)
	}
}

// A failed last call keeps the reply that the turn had before it.
func TestLastCallFails(t *testing.T) {
	m := &roundsModel{fail: errors.New("model service down")}
	sys, w, a := turnEnv(t, "how do i add linkkeys login to a web app", m)
	if res, err := run(sys, context.Background(), a); err != nil || res.Outcome != "done" {
		t.Fatalf("%+v, %v", res, err)
	}
	if got := w.replies(); len(got) != 1 || got[0] != "I could not finish my answer. Please ask again." {
		t.Fatalf("replies = %q", got)
	}
	log := turnLogOf(t, w)
	if len(log.Models) != 9 || log.Models[8].Error != "model service down" {
		t.Fatalf("model calls = %+v", log.Models)
	}
}

// A reply in the 8th round is the reply: no last call.
func TestReplyInLastRound(t *testing.T) {
	m := &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		if n < 8 {
			return toolCall("list_todos", "{}"), nil
		}
		return model.Message{Role: "assistant", Content: lastAnswer}, nil
	}
	sys, w, a := turnEnv(t, "how do i add linkkeys login to a web app", m)
	if _, err := run(sys, context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if got := w.replies(); m.calls != 8 || len(got) != 1 || got[0] != lastAnswer {
		t.Fatalf("%d model calls, replies %q", m.calls, got)
	}
}

// The last call can make no correction: a claim in its reply gets the
// note of the check at once.
func TestLastCallClaim(t *testing.T) {
	claimed := "I sent you a notice about it."
	if falseClaim(claimed, nil, profiles[Assistant].tools) != "send_notice" {
		t.Fatalf("%q is no claim of a notice", claimed)
	}
	m := &roundsModel{answer: claimed}
	sys, w, a := turnEnv(t, "how do i add linkkeys login to a web app", m)
	if _, err := run(sys, context.Background(), a); err != nil {
		t.Fatal(err)
	}
	want := claimed + "\n\n(Magi check: " + claimNote["send_notice"] + " Ask again, please.)"
	if got := w.replies(); len(m.tools) != 9 || len(got) != 1 || got[0] != want {
		t.Fatalf("%d model calls, replies %q, want %q", len(m.tools), got, want)
	}
}

// The last call through the real HTTP transport of a model and of the
// services: the request has no tools, and the persona that can start an
// investigation is told to offer one.
func TestLastCallTransport(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if _, ok := body["tools"]; ok {
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"","tool_calls":[{"id":"call_1","type":"function","function":{"name":"list_todos","arguments":"{}"}}]}}]}`)
			return
		}
		b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": lastAnswer}}}})
		w.Write(b)
	}))
	defer provider.Close()
	sys, w, a := turnEnv(t, "how do i add linkkeys login to a web app", &model.Client{BaseURL: provider.URL, Model: "local-model", HTTP: provider.Client()})
	a.Vars["persona"], a.Vars[dispatchVar] = Engineering, testDispatch(turnOwner, Engineering)
	if res, err := run(sys, context.Background(), a); err != nil || res.Outcome != "done" {
		t.Fatalf("%+v, %v", res, err)
	}
	if len(bodies) != 9 {
		t.Fatalf("%d model requests, want 9", len(bodies))
	}
	for i, b := range bodies[:8] {
		if _, ok := b["tools"]; !ok {
			t.Fatalf("request %d has no tools", i+1)
		}
	}
	msgs, _ := bodies[8]["messages"].([]any)
	if len(msgs) == 0 {
		t.Fatal("the last request has no messages")
	}
	end, _ := msgs[len(msgs)-1].(map[string]any)
	if end["role"] != "user" || end["content"] != lastRoundNote+" "+lastRoundOffer {
		t.Fatalf("the last request ends with %v", end)
	}
	if got := w.replies(); len(got) != 1 || got[0] != lastAnswer {
		t.Fatalf("replies = %q, want %q", got, lastAnswer)
	}
	if log := turnLogOf(t, w); len(log.Models) != 9 || log.Models[8].Served != "local-model" {
		t.Fatalf("model calls = %+v", log.Models)
	}
}
