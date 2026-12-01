package compose

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/magi/model"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
)

// awayModel is a note model that does not answer for its first calls.
type awayModel struct {
	mu    sync.Mutex
	away  int // the number of calls that fail
	calls int
}

func (m *awayModel) Chat(context.Context, []model.Message, []model.Tool, int) (model.Message, error) {
	return model.Message{}, nil
}

func (m *awayModel) ChatSchema(context.Context, []model.Message, map[string]any, int) (model.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if m.calls <= m.away {
		return model.Message{}, io.ErrUnexpectedEOF
	}
	return model.Message{Role: "assistant", Content: `{"items":[]}`}, nil
}

func (m *awayModel) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

func shortNoteRetries(t *testing.T, waits ...time.Duration) {
	t.Helper()
	old := noteRetryWaits
	noteRetryWaits = waits
	t.Cleanup(func() { noteRetryWaits = old })
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("%s did not occur", what)
}

// The note model did not answer: the persona learns that the facts are
// not recorded, and Magi reads the message again after the turn.
func TestNoteTakerThatDidNotAnswerIsToldAndTriedAgain(t *testing.T) {
	shortNoteRetries(t, 10*time.Millisecond, 10*time.Millisecond)
	m := &scriptModel{}
	m.reply = func(int, []model.Message) (model.Message, error) {
		return model.Message{Role: "assistant", Content: "I could not record that now. Magi tries again."}, nil
	}
	sys, w, a := turnEnv(t, "My sister Ana moved to Lisbon in March.", m)
	notes := &awayModel{away: 1}
	sys.Cfg.NoteTaker, sys.LibrarianModel = true, notes
	if res, err := run(sys, context.Background(), a); err != nil || res.Outcome != "done" {
		t.Fatalf("turn: %+v, %v", res, err)
	}
	told := false
	for _, msg := range m.seen[0] {
		if msg.Role == "user" && msg.Content == notesMissed {
			told = true
		}
	}
	if !told {
		t.Fatal("the persona did not learn that the note taker did not answer")
	}
	// The second reading gets an answer: no third reading, and no notice.
	eventually(t, "the second reading", func() bool { return notes.count() == 2 })
	eventually(t, "the end of the retry", func() bool {
		_, busy := sys.noteRetries.Load("utt_1")
		return !busy
	})
	if n := notes.count(); n != 2 {
		t.Fatalf("%d readings, want 2", n)
	}
	for _, r := range w.systemTexts() {
		if strings.Contains(r, "could not record") {
			t.Fatalf("a notice after a reading that succeeded: %q", r)
		}
	}
}

// No reading succeeds: the person gets one notice that names the message.
func TestNoteTakerThatNeverAnswersGivesANotice(t *testing.T) {
	shortNoteRetries(t, 5*time.Millisecond, 5*time.Millisecond)
	m := &scriptModel{}
	m.reply = func(int, []model.Message) (model.Message, error) {
		return model.Message{Role: "assistant", Content: "I could not record that now."}, nil
	}
	sys, w, a := turnEnv(t, "My sister Ana moved to Lisbon in March.", m)
	notes := &awayModel{away: 100}
	sys.Cfg.NoteTaker, sys.LibrarianModel = true, notes
	if _, err := run(sys, context.Background(), a); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the notice", func() bool {
		for _, r := range w.systemTexts() {
			if strings.Contains(r, "could not record the facts of your message") && strings.Contains(r, "My sister Ana") {
				return true
			}
		}
		return false
	})
	if n := notes.count(); n != 3 {
		t.Fatalf("%d readings, want 3 (the turn and two retries)", n)
	}
}

// A note model that answers gives the persona no such line.
func TestNoteTakerThatAnswersIsNotMissed(t *testing.T) {
	m := &scriptModel{}
	m.reply = func(int, []model.Message) (model.Message, error) {
		return model.Message{Role: "assistant", Content: "Fine."}, nil
	}
	sys, _, a := turnEnv(t, "My sister Ana moved to Lisbon in March.", m)
	notes := &awayModel{}
	sys.Cfg.NoteTaker, sys.LibrarianModel = true, notes
	if _, err := run(sys, context.Background(), a); err != nil {
		t.Fatal(err)
	}
	for _, msg := range m.seen[0] {
		if strings.Contains(msg.Content, "could not read the newest message") {
			t.Fatal("the persona got the line of a note taker that did not answer")
		}
	}
	if _, busy := sys.noteRetries.Load("utt_1"); busy || notes.count() != 1 {
		t.Fatalf("a retry started: %d readings", notes.count())
	}
}

// systemTexts gives the texts that the Magi system posted.
func (w *turnWorld) systemTexts() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, u := range w.utts {
		if u.AuthorKind == "system" {
			out = append(out, u.Text)
		}
	}
	return out
}

// Each operation of the note taker becomes a tool that the gate lets the
// note taker call. The gate refused record_event, so no event of a
// conversation was recorded.
func TestTheGateKnowsEachToolOfTheNoteTaker(t *testing.T) {
	for _, op := range []string{"remember", "event", "update", "fix", "retract", "end"} {
		tool, _ := noteItem{Op: op, Id: "clm_1", Subject: "me", Relation: "lives-in", Value: "Lisbon"}.toolCall("the reason")
		if tool == "" {
			t.Fatalf("%s gives no tool", op)
		}
		if _, ok := toolRules[tool]; !ok || !slices.Contains(noteTakerTools, tool) {
			t.Errorf("%s: the gate refuses the tool %s of the note taker", op, tool)
		}
	}
}

// eventModel is a note model that gives one event.
type eventModel struct{ awayModel }

func (m *eventModel) ChatSchema(context.Context, []model.Message, map[string]any, int) (model.Message, error) {
	return model.Message{Role: "assistant", Content: `{"items":[{"op":"event","subject":"me","value":"hurt my shoulder climbing"}]}`}, nil
}

// An event of the note taker goes through the gate in a turn.
func TestNoteTakerEventIsNotRefused(t *testing.T) {
	m := &scriptModel{}
	m.reply = func(int, []model.Message) (model.Message, error) {
		return model.Message{Role: "assistant", Content: "Get well soon."}, nil
	}
	sys, w, a := turnEnv(t, "I hurt my shoulder climbing on Saturday.", m)
	sys.Cfg.NoteTaker, sys.LibrarianModel = true, &eventModel{}
	if _, err := run(sys, context.Background(), a); err != nil {
		t.Fatal(err)
	}
	log := w.interpretation(t, "utt_1")
	if !strings.Contains(log, `"tool":"record_event"`) {
		t.Fatalf("the turn log has no record_event call: %s", log)
	}
	if strings.Contains(log, "did not run") {
		t.Fatalf("the gate refused the event: %s", log)
	}
}

// interpretation gives the turn log of an utterance.
func (w *turnWorld) interpretation(t *testing.T, utt string) string {
	t.Helper()
	res, err := w.ListAnnotations(context.Background(), conversationapi.ListAnnotationsRequest{Utterance: utt})
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, an := range res.Annotations {
		if an.Kind == "interpretation" {
			b.WriteString(an.Body)
		}
	}
	return b.String()
}
