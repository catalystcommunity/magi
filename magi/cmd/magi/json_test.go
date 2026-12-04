package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
)

func (f *fakePages) Say(context.Context, magiapi.SayRequest) (magiapi.SayResponse, error) {
	return f.said, nil
}

func (f *fakePages) Read(_ context.Context, r magiapi.ReadRequest) (magiapi.ReadResponse, error) {
	out := magiapi.ReadResponse{Messages: []magiapi.Message{}}
	for _, m := range f.msgs {
		if r.AfterSeq == nil || m.Seq > *r.AfterSeq {
			out.Messages = append(out.Messages, m)
			out.LastSeq = m.Seq
		}
	}
	return out, nil
}

func (f *fakePages) ListTasks(context.Context, magiapi.ListTasksRequest) (magiapi.ListTasksResponse, error) {
	return magiapi.ListTasksResponse{Tasks: f.tasks}, nil
}

func (f *fakePages) QueryKnowledge(context.Context, magiapi.QueryKnowledgeRequest) (magiapi.QueryKnowledgeResponse, error) {
	return f.know, nil
}

func message(id string, seq uint64, author, kind, text string, links ...magiapi.MessageLink) magiapi.Message {
	return magiapi.Message{Id: id, Seq: seq, Author: author, AuthorKind: kind, Text: text, Persona: "engineering",
		Refs: []magiapi.Ref{}, Links: append([]magiapi.MessageLink{}, links...)}
}

func jsonCLI(t *testing.T, f *fakePages) *cli {
	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))
	return c
}

// lines decodes each line of out as one JSON value of type T.
func lines[T any](t *testing.T, out string) []T {
	t.Helper()
	var vs []T
	for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
		var v T
		if err := json.Unmarshal([]byte(l), &v); err != nil {
			t.Fatalf("line is not JSON: %q: %v", l, err)
		}
		vs = append(vs, v)
	}
	return vs
}

// A script reads the reply of a persona from "say -json" with no text to parse.
func TestSayJSON(t *testing.T) {
	sent := message("utt_1", 1, "user:a@example.local", "user", "Is the build green?")
	f := &fakePages{
		said: magiapi.SayResponse{Message: sent},
		msgs: []magiapi.Message{
			sent,
			message("utt_2", 2, "persona:engineering", "persona", "Yes, it is green.",
				magiapi.MessageLink{Id: "lnk_1", Kind: "reply-to", Target: magiapi.Ref{Kind: "utterance", Ref: "utt_1"}}),
		},
	}
	c := jsonCLI(t, f)
	out := capture(t, func() error { return c.run("say", []string{"-json", "-persona", "engineering", "Is the build green?"}) })
	ms := lines[magiapi.Message](t, out)
	if len(ms) != 2 || ms[0].Id != "utt_1" || ms[1].Id != "utt_2" || ms[1].Text != "Yes, it is green." {
		t.Fatalf("say -json gave %+v", ms)
	}

	// A message that is not for Magi gives the answer of say, as JSON.
	f.said = magiapi.SayResponse{Message: sent, Ignored: ptr(true)}
	out = capture(t, func() error { return c.run("say", []string{"-json", "-wake", "hello"}) })
	if r := lines[magiapi.SayResponse](t, out); len(r) != 1 || !deref(r[0].Ignored) {
		t.Fatalf("ignored say -json gave %q", out)
	}
}

func TestReadJSON(t *testing.T) {
	f := &fakePages{msgs: []magiapi.Message{message("utt_1", 1, "user:a@example.local", "user", "hi")}}
	c := jsonCLI(t, f)
	out := capture(t, func() error { return c.run("read", []string{"-json"}) })
	if ms := lines[magiapi.Message](t, out); len(ms) != 1 || ms[0].Text != "hi" {
		t.Fatalf("read -json gave %q", out)
	}
}

func TestTaskJSON(t *testing.T) {
	task := magiapi.Task{Id: "run_1", Kind: "code-change", Title: "Add the list", Status: "published",
		Steps: []magiapi.TaskStep{}, Refs: []magiapi.Ref{}, Decisions: []string{}}
	f := &fakePages{task: task, tasks: []magiapi.Task{task}}
	c := jsonCLI(t, f)
	out := capture(t, func() error { return c.run("task", []string{"-json", "run_1"}) })
	if ts := lines[magiapi.Task](t, out); len(ts) != 1 || ts[0].Status != "published" {
		t.Fatalf("task -json gave %q", out)
	}
	out = capture(t, func() error { return c.run("tasks", []string{"-json"}) })
	if ts := lines[[]magiapi.Task](t, out); len(ts) != 1 || len(ts[0]) != 1 || ts[0][0].Id != "run_1" {
		t.Fatalf("tasks -json gave %q", out)
	}
	// The text form is unchanged.
	out = capture(t, func() error { return c.run("task", []string{"run_1"}) })
	if !strings.HasPrefix(out, "run_1  Add the list\n") {
		t.Fatalf("task text gave %q", out)
	}
}

func TestKnowJSON(t *testing.T) {
	f := &fakePages{know: magiapi.QueryKnowledgeResponse{
		Items:   []magiapi.KnowledgeItem{{Id: "ent_1", Kind: "project", Label: "Miticase", Aliases: []string{}, Properties: map[string]string{}}},
		Records: []magiapi.KnowledgeRecord{},
	}}
	c := jsonCLI(t, f)
	out := capture(t, func() error { return c.run("know", []string{"-json", "Miticase"}) })
	if r := lines[magiapi.QueryKnowledgeResponse](t, out); len(r) != 1 || len(r[0].Items) != 1 || r[0].Items[0].Label != "Miticase" {
		t.Fatalf("know -json gave %q", out)
	}
}
