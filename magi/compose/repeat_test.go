package compose

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/catalystcommunity/magi/magi/model"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
)

// The messages of Archimedes on 2026-12-29: the reply to the message
// about tinku came again, word for word, for the messages about ichoi.
const (
	tinkuAsk   = "tinku api env config for the db"
	tinkuReply = "I wanted to investigate the tinku repository for the API database environment variables, but the call is held. You can confirm or reject it in the Magi app."
	ichoiAsk   = "ichoi transcoding codec config"
	ichoiReply = "The ichoi notes say that the transcoder uses the codec settings in transcode.yaml."
)

// repeatHistory makes the messages of a stream before the newest one:
// the person, then the persona, in turns.
func repeatHistory(texts ...string) []conversationapi.Utterance {
	var out []conversationapi.Utterance
	for i, text := range texts {
		author, kind := turnOwner, "human"
		if i%2 == 1 {
			author, kind = Assistant, "persona"
		}
		out = append(out, conversationapi.Utterance{Id: fmt.Sprintf("utt_e%d", i+1), Stream: "str_1", Seq: uint64(i + 1), Author: author,
			AuthorKind: kind, Modality: "text", Text: text, Attachments: []conversationapi.Ref{}})
	}
	return out
}

// repeatTurn runs the turn of the newest message after the earlier
// messages. The model gives the replies in order, and the last one for
// each later call. It gives the model and the reply of the turn.
func repeatTurn(t *testing.T, newest string, earlier []conversationapi.Utterance, replies ...string) (*scriptModel, *turnWorld, string) {
	t.Helper()
	m := &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		return model.Message{Role: "assistant", Content: replies[min(n, len(replies))-1]}, nil
	}
	sys, w, a := turnEnv(t, newest, m)
	w.utts[0].Seq = uint64(len(earlier) + 1)
	w.utts = append(earlier, w.utts[0])
	if res, err := run(sys, context.Background(), a); err != nil || res.Outcome != "done" {
		t.Fatalf("%+v, %v", res, err)
	}
	got := w.replies()
	if len(got) != personaReplies(earlier)+1 {
		t.Fatalf("replies = %q, want one new reply", got)
	}
	return m, w, got[len(got)-1]
}

// personaReplies counts the persona messages of us.
func personaReplies(us []conversationapi.Utterance) int {
	n := 0
	for _, u := range us {
		if u.AuthorKind == "persona" {
			n++
		}
	}
	return n
}

// The reply copies the earlier reply to a different message: the model
// gets the note with the newest message, and the person gets the new
// reply.
func TestRepeatedReplyGetsOneCorrection(t *testing.T) {
	m, w, reply := repeatTurn(t, ichoiAsk, repeatHistory(tinkuAsk, tinkuReply), tinkuReply, ichoiReply)
	if reply != ichoiReply || m.calls != 2 {
		t.Fatalf("%d model calls, reply %q, want 2 calls and %q", m.calls, reply, ichoiReply)
	}
	second := m.seen[1]
	if len(second) < 2 {
		t.Fatalf("the second call has %d messages", len(second))
	}
	want := repeatNote + ichoiAsk + "."
	if note := second[len(second)-1]; note.Role != "user" || note.Content != want {
		t.Fatalf("the second call ends with %+v, want the note %q", note, want)
	}
	if copied := second[len(second)-2]; copied.Role != "assistant" || copied.Content != tinkuReply {
		t.Fatalf("the copy is not in the messages of the second call: %+v", copied)
	}
	if m.tools[1] == 0 || m.tools[1] != m.tools[0] {
		t.Fatalf("tools of each call = %v, want the tools of the turn", m.tools)
	}
	log := turnLogOf(t, w)
	if len(log.Models) != 2 || log.Models[1].Error != "" || log.Reply != ichoiReply {
		t.Fatalf("log: %d model calls %+v, reply %q", len(log.Models), log.Models, log.Reply)
	}
}

// A near copy is a copy too: the same text with other white space, and an
// earlier reply with a check note and a mark.
func TestNearCopyGetsTheCorrection(t *testing.T) {
	spaced := strings.ReplaceAll(tinkuReply, ". ", ".\n\n  ")
	earlier := tinkuReply + "\n\n(Magi check: that is not done yet. Ask again, please.)"
	for _, tc := range []struct{ earlier, reply string }{
		{tinkuReply, spaced},
		{earlier, tinkuReply},
		{noticeMark + tinkuReply, "  " + tinkuReply + "\n"},
	} {
		m, _, reply := repeatTurn(t, ichoiAsk, repeatHistory(tinkuAsk, tc.earlier), tc.reply, ichoiReply)
		if reply != ichoiReply || m.calls != 2 {
			t.Errorf("earlier %q, reply %q: %d model calls, reply %q", tc.earlier, tc.reply, m.calls, reply)
		}
	}
}

// The reply is a copy again after the note: the person gets the true
// text, not the copy.
func TestRepeatedReplyTwiceGetsTheTrueText(t *testing.T) {
	m, w, reply := repeatTurn(t, ichoiAsk, repeatHistory(tinkuAsk, tinkuReply), tinkuReply)
	if reply != repeatFailed || m.calls != 2 {
		t.Fatalf("%d model calls, reply %q, want 2 calls and %q", m.calls, reply, repeatFailed)
	}
	if log := turnLogOf(t, w); len(log.Models) != 2 || log.Reply != repeatFailed {
		t.Fatalf("log: %d model calls, reply %q", len(log.Models), log.Reply)
	}
	// The second message about ichoi of the day: the copy of the reply to
	// tinku, after an other reply.
	m, _, reply = repeatTurn(t, "ichoi install node token?", repeatHistory(tinkuAsk, tinkuReply, ichoiAsk, ichoiReply), tinkuReply)
	if reply != repeatFailed || m.calls != 2 {
		t.Fatalf("%d model calls, reply %q", m.calls, reply)
	}
}

// The model call after the note fails: the reply that the turn had before
// it is a copy, so the person gets the failure of the model service.
func TestRepeatCorrectionFails(t *testing.T) {
	m := &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		if n == 1 {
			return model.Message{Role: "assistant", Content: tinkuReply}, nil
		}
		return model.Message{}, errors.New("model service down")
	}
	sys, w, a := turnEnv(t, ichoiAsk, m)
	w.utts[0].Seq = 3
	w.utts = append(repeatHistory(tinkuAsk, tinkuReply), w.utts[0])
	if _, err := run(sys, context.Background(), a); err != nil {
		t.Fatal(err)
	}
	want := "I could not answer because the model service failed. Please try again."
	if got := w.replies(); len(got) != 2 || got[1] != want {
		t.Fatalf("replies = %q, want %q", got, want)
	}
	if log := turnLogOf(t, w); len(log.Models) != 2 || log.Models[1].Error != "model service down" {
		t.Fatalf("model calls = %+v", log.Models)
	}
}

// A short reply is the same by nature, and the same question asked again
// can get the same answer: no correction.
func TestRepeatNotCorrected(t *testing.T) {
	short := "OK, I keep that in mind for the future."
	if utf8.RuneCountInString(short) != repeatMin-1 {
		t.Fatalf("the short reply has %d characters, want %d", utf8.RuneCountInString(short), repeatMin-1)
	}
	cases := []struct {
		name, newest string
		earlier      []conversationapi.Utterance
		reply        string
	}{
		{"short", ichoiAsk, repeatHistory(tinkuAsk, short), short},
		{"done", ichoiAsk, repeatHistory(tinkuAsk, "Done."), "Done."},
		{"asked again", tinkuAsk, repeatHistory(tinkuAsk, tinkuReply), tinkuReply},
		{"asked again with other case and spaces", " Tinku API env config  for the DB", repeatHistory(tinkuAsk, tinkuReply), tinkuReply},
		// The same answer to the same question before, and to an other one
		// after it: the question was asked before.
		{"asked before", tinkuAsk, repeatHistory(tinkuAsk, tinkuReply, ichoiAsk, tinkuReply), tinkuReply},
		{"a new reply", ichoiAsk, repeatHistory(tinkuAsk, tinkuReply), ichoiReply},
	}
	for _, tc := range cases {
		m, _, reply := repeatTurn(t, tc.newest, tc.earlier, tc.reply, "the second reply")
		if reply != tc.reply || m.calls != 1 {
			t.Errorf("%s: %d model calls, reply %q, want %q", tc.name, m.calls, reply, tc.reply)
		}
	}
}

// A reply at the length of repeatMin is read, and one character less is
// not.
func TestRepeatMin(t *testing.T) {
	at := "OK, I keep that in mind for the futures."
	if utf8.RuneCountInString(at) != repeatMin {
		t.Fatalf("the reply has %d characters, want %d", utf8.RuneCountInString(at), repeatMin)
	}
	m, _, reply := repeatTurn(t, ichoiAsk, repeatHistory(tinkuAsk, at), at, ichoiReply)
	if reply != ichoiReply || m.calls != 2 {
		t.Fatalf("%d model calls, reply %q", m.calls, reply)
	}
	hist := repeatHistory(tinkuAsk, at[:repeatMin-1], ichoiAsk)
	if repeatedReply(at[:repeatMin-1], hist, hist[2]) {
		t.Fatalf("a reply of %d characters is read", repeatMin-1)
	}
	if !repeatedReply(at, repeatHistory(tinkuAsk, at, ichoiAsk), hist[2]) {
		t.Fatalf("a reply of %d characters is not read", repeatMin)
	}
}

// A turn from an event is not checked: the newest message is not of the
// person.
func TestRepeatNotForAnEvent(t *testing.T) {
	hist := repeatHistory(tinkuAsk, tinkuReply)
	event := conversationapi.Utterance{Id: "utt_ev", Stream: "str_1", Seq: 3, AuthorKind: "system", Text: "The task run_1 is ready for review."}
	if repeatedReply(tinkuReply, append(hist, event), event) {
		t.Fatal("an event turn is checked")
	}
	person := event
	person.AuthorKind = "human"
	if !repeatedReply(tinkuReply, append(hist, person), person) {
		t.Fatal("the same text from the person is not checked")
	}
}

// The copy comes in the last call, which has no tools: one more call with
// the note and no tools, and the person gets its reply.
func TestRepeatInTheLastCall(t *testing.T) {
	for _, tc := range []struct {
		name  string
		third func() (model.Message, error)
		want  string
		fail  string
	}{
		{"new reply", func() (model.Message, error) { return model.Message{Role: "assistant", Content: ichoiReply}, nil }, ichoiReply, ""},
		{"copy again", func() (model.Message, error) { return model.Message{Role: "assistant", Content: tinkuReply}, nil }, repeatFailed, ""},
		{"failed call", func() (model.Message, error) { return model.Message{}, errors.New("model service down") }, repeatFailed, "model service down"},
	} {
		m := &scriptModel{}
		m.reply = func(n int, _ []model.Message) (model.Message, error) {
			switch {
			case n <= 8:
				return toolCall("list_todos", "{}"), nil
			case n == 9:
				return model.Message{Role: "assistant", Content: tinkuReply}, nil
			}
			return tc.third()
		}
		sys, w, a := turnEnv(t, ichoiAsk, m)
		w.utts[0].Seq = 3
		w.utts = append(repeatHistory(tinkuAsk, tinkuReply), w.utts[0])
		if _, err := run(sys, context.Background(), a); err != nil {
			t.Fatal(err)
		}
		if m.calls != 10 || m.tools[8] != 0 || m.tools[9] != 0 {
			t.Fatalf("%s: %d model calls, tools %v; want 10, the last two with no tools", tc.name, m.calls, m.tools)
		}
		last := m.seen[9]
		if n := len(last); n < 3 || last[n-3].Content != lastRoundNote || last[n-2].Content != tinkuReply || last[n-1].Content != repeatNote+ichoiAsk+"." {
			t.Fatalf("%s: the last call ends with %+v", tc.name, last[max(0, len(last)-3):])
		}
		if got := w.replies(); len(got) != 2 || got[1] != tc.want {
			t.Fatalf("%s: replies = %q, want %q", tc.name, got, tc.want)
		}
		log := turnLogOf(t, w)
		if len(log.Models) != 10 || log.Models[9].Error != tc.fail || log.Reply != tc.want {
			t.Fatalf("%s: log: %d model calls, last %+v, reply %q", tc.name, len(log.Models), log.Models[len(log.Models)-1], log.Reply)
		}
	}
}
