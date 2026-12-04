package compose

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/magi/model"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
)

const projectMessage = "Corndogs is our task-state service. It is a Go server with a CLI, and it speaks RPC on port 5080. Reactorcide and TallyOwl use Corndogs. The current version is 0.8.1."

// The cheap test before the model call: a message about a person or a
// short message does not start the thing notes, and a message that names
// projects does.
func TestThingsLikely(t *testing.T) {
	for text, want := range map[string]bool{
		projectMessage:                         true,
		"My dentist is Dr. Rivera now.":        false,
		"What time is the meeting on Tuesday?": false,
		"I went to the store and then I cooked dinner for the kids and we watched a movie together after that":      false,
		"The test deployment of the calendar is at cal.test.example.local and production runs at cal.example.local": true,
	} {
		if got := thingsLikely(text); got != want {
			t.Errorf("thingsLikely(%q) = %v", text, got)
		}
	}
}

// The model call sends the prompt of the thing notes and the schema, with
// the message in a data fence, and reads the items.
func TestTakeThingNotes(t *testing.T) {
	f := &schemaFake{answers: map[string]string{"You keep the notes of one person. Read the newest message of the person and give the facts": `{"items":[
		{"subject":"Corndogs","subject_kind":"system","relation":"is-a","object":"","object_kind":"","value":"task-state service"},
		{"subject":"Reactorcide","subject_kind":"system","relation":"uses","object":"Corndogs","object_kind":"system","value":""}]}`}}
	items, _, err := takeThingNotesWith(context.Background(), f, projectMessage, nil)
	if err != nil || len(items) != 2 || items[1].Subject != "Reactorcide" || items[1].Object != "Corndogs" {
		t.Fatalf("items %+v, err %v", items, err)
	}
	if len(f.got) != 1 || !strings.Contains(f.got[0], projectMessage) || !strings.Contains(f.got[0], "<<data ") {
		t.Fatalf("the request: %v", f.got)
	}
	var _ model.SchemaChatter = f
}

// The checks keep an item that is complete, about a thing that the message
// names, in the words of the person. They drop an item about the person
// (the note taker has it), a sentence as the object, a subject or a value
// that the message does not have, and a copy.
func TestGuardThingNotes(t *testing.T) {
	in := []noteItem{
		{Subject: "Corndogs", Relation: "is-a", Value: "task-state service"},
		{Subject: "Corndogs", Relation: "Written In", Object: "Go", Value: "Go"},
		{Subject: "Corndogs", Relation: "port", Value: "5080"},
		{Subject: "Reactorcide", Relation: "uses", Object: "Corndogs"},
		{Subject: "TallyOwl", Relation: "uses", Object: "Corndogs"},
		{Subject: "TallyOwl", Relation: "uses", Object: "corndogs"},                                                    // a copy
		{Subject: "me", Relation: "project", Object: "Corndogs"},                                                       // about the person
		{Subject: "Tod", Relation: "works-on", Object: "Corndogs"},                                                     // the person by name
		{Subject: "Corndogs", Relation: "uses", Object: ""},                                                            // not complete
		{Subject: "Kubernetes", Relation: "runs", Object: "Corndogs"},                                                  // a subject that the message does not name
		{Subject: "Corndogs", Relation: "written-in", Object: "Haskell"},                                               // an object that the message does not name
		{Subject: "Corndogs", Relation: "uses", Object: "Corndogs"},                                                    // itself
		{Subject: "Corndogs", Relation: "uses", Object: "not Reactorcide"},                                             // what is not the case
		{Subject: "Corndogs", Relation: "described-as", Object: "Go server with a CLI and it speaks RPC on port 5080"}, // a sentence
	}
	out := guardThingNotes(in, projectMessage, "Tod")
	var got []string
	for _, it := range out {
		if it.Op != "remember" || !it.thing {
			t.Fatalf("op %q, thing %v", it.Op, it.thing)
		}
		got = append(got, it.Subject+" "+it.Relation+" "+it.Object+it.Value)
	}
	want := "Corndogs is-a task-state service; Corndogs written-in Go; Corndogs port 5080; Reactorcide uses Corndogs; TallyOwl uses Corndogs"
	if strings.Join(got, "; ") != want {
		t.Fatalf("kept:\n%s\nwant:\n%s", strings.Join(got, "; "), want)
	}
	// The other side of a fact is a thing when it is a short name, also when
	// the model gave it as the value, and a text after is-a, for a number,
	// and for a date. The kinds of the model go: one thing for one name.
	shaped := guardThingNotes([]noteItem{
		{Subject: "Reactorcide", SubjectKind: "system", Relation: "uses", Value: "Corndogs"},
		{Subject: "Corndogs", SubjectKind: "project", Relation: "written-in", Object: "Go", ObjectKind: "thing"},
		{Subject: "Corndogs", Relation: "is-a", Object: "task-state service"},
		{Subject: "Corndogs", Relation: "listens-on", Object: "5080"},
		{Subject: "Corndogs", Relation: "current-release", Object: "0.8.1"},
	}, projectMessage)
	var sides []string
	for _, it := range shaped {
		if it.SubjectKind != "" || it.ObjectKind != "" {
			t.Fatalf("kind stays: %+v", it)
		}
		sides = append(sides, it.Relation+" object="+it.Object+" value="+it.Value)
	}
	if got, want := strings.Join(sides, "; "), "uses object=Corndogs value=; written-in object=Go value=; is-a object= value=task-state service; listens-on object= value=5080; current-release object= value=0.8.1"; got != want {
		t.Fatalf("object or value:\n%s\nwant:\n%s", got, want)
	}
	// One version, one port, one is-a: no second value. More than one use.
	also := map[string]bool{}
	for _, it := range out {
		also[it.Relation] = it.Also
	}
	if also["is-a"] || also["port"] || !also["uses"] || !also["written-in"] {
		t.Fatalf("also: %v", also)
	}
	// The is-a value is also the summary of a thing with none.
	if tool, args := out[0].toolCall(""); tool != "remember" || args["summary"] != "task-state service" || args["value"] != "task-state service" {
		t.Fatalf("is-a call: %s %v", tool, args)
	}
}

// The model gave parts as subjects (the items of a live message about
// Miticase): the fact is of the thing that the message names. What a part
// is does not say what the thing is.
func TestGuardThingNotesPartAsSubject(t *testing.T) {
	text := "The first is Miticase. Miticase is a risk register product for organizations. The API is defined in CSIL and the API is the authority. The tenant API and the dashboard API are written in Go, and the web apps are TypeScript with Zest."
	out := guardThingNotes([]noteItem{
		{Subject: "Miticase", Relation: "is-a", Value: "risk register product for organizations"},
		{Subject: "Miticase API", Relation: "defined-in", Value: "CSIL"},
		{Subject: "Miticase API", Relation: "is-a", Value: "authority"},
		{Subject: "Miticase tenant API", Relation: "written-in", Value: "Go"},
		{Subject: "Miticase dashboard API", Relation: "written-in", Value: "Go"},
		{Subject: "Miticase web apps", Relation: "written-in", Value: "TypeScript"},
		{Subject: "Miticase web apps", Relation: "built-with", Value: "Zest"},
		{Subject: "frontend apps", Relation: "uses", Value: "Zest"}, // not in the message, no name at the start
	}, text)
	var got []string
	for _, it := range out {
		got = append(got, it.Subject+" "+it.Relation+" "+it.Object+it.Value)
	}
	want := "Miticase is-a risk register product for organizations; Miticase defined-in CSIL; Miticase written-in Go; Miticase written-in TypeScript; Miticase built-with Zest"
	if strings.Join(got, "; ") != want {
		t.Fatalf("kept:\n%s\nwant:\n%s", strings.Join(got, "; "), want)
	}
}

// seqFake gives its answers in order.
type seqFake struct {
	answers []string
	got     [][]model.Message
}

func (f *seqFake) Chat(context.Context, []model.Message, []model.Tool, int) (model.Message, error) {
	return model.Message{}, nil
}

func (f *seqFake) ChatSchema(_ context.Context, msgs []model.Message, _ map[string]any, _ int) (model.Message, error) {
	f.got = append(f.got, msgs)
	a := f.answers[0]
	f.answers = f.answers[1:]
	return model.Message{Role: "assistant", Content: a}, nil
}

// One item with most of the message in it is a failure of the model: one
// more call with a correction. A second such answer stays (the checks drop
// it), and a short message with one fact is no failure.
func TestThingNotesBlobGetsOneMoreCall(t *testing.T) {
	blobItem := func(v string) string {
		return `{"items":[{"subject":"Corndogs","subject_kind":"","relation":"is-a","object":"","object_kind":"","value":` + strconv.Quote(v) + `}]}`
	}
	good := `{"items":[{"subject":"Corndogs","subject_kind":"","relation":"port","object":"","object_kind":"","value":"5080"},{"subject":"Reactorcide","subject_kind":"","relation":"uses","object":"Corndogs","object_kind":"","value":""}]}`
	f := &seqFake{answers: []string{blobItem(projectMessage), good}}
	items, _, err := takeThingNotesWith(context.Background(), f, projectMessage, nil)
	if err != nil || len(items) != 2 || len(f.got) != 2 {
		t.Fatalf("items %+v, calls %d, err %v", items, len(f.got), err)
	}
	if second := f.got[1]; len(second) != 4 || second[2].Role != "assistant" || !strings.Contains(second[3].Content, "one item for each fact") {
		t.Fatalf("second call: %+v", second)
	}
	f = &seqFake{answers: []string{blobItem(projectMessage), blobItem(projectMessage)}}
	if items, _, _ := takeThingNotesWith(context.Background(), f, projectMessage, nil); len(items) != 1 || len(f.got) != 2 {
		t.Fatalf("two blobs: items %d, calls %d", len(items), len(f.got))
	}
	f = &seqFake{answers: []string{blobItem("task-state service")}}
	if _, _, _ = takeThingNotesWith(context.Background(), f, projectMessage, nil); len(f.got) != 1 {
		t.Fatalf("a short value got a second call")
	}
}

// A message with few thing items keeps the items of the note taker with no
// change. A message about things takes the thing items for its new facts:
// the note taker's sentence about the person and its relations in the
// wrong direction go, and its changes and a short fact of the person stay.
func TestMergeThingNotes(t *testing.T) {
	personal := []noteItem{
		{Op: "remember", Subject: "me", Relation: "project", Object: "Corndogs (task-state service, Go server with CLI, port 5080)"},
		{Op: "remember", Subject: "Corndogs", Relation: "uses", Object: "Reactorcide"},
		{Op: "remember", Subject: "TallyOwl", Relation: "me-favorite-toolkit", Object: "Zest"},
		{Op: "remember", Subject: "me", Relation: "me-system", Object: "Reactorcide"},
		{Op: "remember", Subject: "me", Relation: "works-at", Object: "Juniper Labs"},
		{Op: "update", Id: "clm_1", Subject: "me", Relation: "dentist", Value: "Dr. Chen"},
	}
	few := []noteItem{{Op: "remember", Subject: "Corndogs", Relation: "port", Value: "5080", thing: true}}
	if got := mergeThingNotes(personal, few, projectMessage); len(got) != len(personal) {
		t.Fatalf("a message with one thing item changed the items of the note taker: %+v", got)
	}
	things := guardThingNotes([]noteItem{
		{Subject: "Corndogs", Relation: "is-a", Value: "task-state service"},
		{Subject: "Reactorcide", Relation: "uses", Object: "Corndogs"},
		{Subject: "TallyOwl", Relation: "uses", Object: "Corndogs"},
	}, projectMessage)
	merged := func(text string) string {
		var got []string
		for _, it := range mergeThingNotes(personal, things, text) {
			got = append(got, it.Op+" "+it.Subject+" "+it.Relation+" "+it.Object+it.Value)
		}
		return strings.Join(got, "; ")
	}
	// The message only tells facts: an update of the note taker is a guess
	// (it changed a fact of the notes with a near name).
	want := "remember me works-at Juniper Labs; remember Corndogs is-a task-state service; remember Reactorcide uses Corndogs; remember TallyOwl uses Corndogs"
	if got := merged(projectMessage); got != want {
		t.Fatalf("merged:\n%s\nwant:\n%s", got, want)
	}
	// Words of a change: the update of the note taker stays.
	want = "remember me works-at Juniper Labs; update me dentist Dr. Chen; remember Corndogs is-a task-state service; remember Reactorcide uses Corndogs; remember TallyOwl uses Corndogs"
	if got := merged(projectMessage + " We switched dentists, by the way."); got != want {
		t.Fatalf("merged with a change:\n%s\nwant:\n%s", got, want)
	}
}

// The tool remember refuses a sentence as the object or a long text as
// the value, and tells the model what to give. No record is made.
func TestRememberRefusesASentenceAsTheObject(t *testing.T) {
	sys, _, _ := eventEnv(t, nil)
	ctx := sys.AsService(context.Background())
	a := taskStep(sys, "run_r1", 0)
	said := conversationapi.Utterance{Id: "utt_1", Stream: "str_1", Author: turnOwner, AuthorKind: "human"}
	gate := &toolTurn{a: a, as: conversationLens{person: turnOwner, persona: Engineering}, utt: said, ts: &turnState{effects: map[string]effect{}}, tools: []string{"remember"}}
	out := sys.toolGate(ctx, gate, "remember", map[string]string{"subject": "semver-tags", "relation": "uses",
		"object": "semver-tags is a Go CLI that creates semantic version Git tags from conventional commits"})
	if !strings.HasPrefix(out.Out, "Not recorded: the object is the name of one thing") || out.Ref != nil {
		t.Fatalf("a sentence as the object: %q, ref %v", out.Out, out.Ref)
	}
	out = sys.toolGate(ctx, gate, "remember", map[string]string{"subject": "Corndogs", "relation": "description", "value": strings.Repeat("word ", longValue+1)})
	if !strings.HasPrefix(out.Out, "Not recorded:") {
		t.Fatalf("a long value: %q", out.Out)
	}
}

// "Miticase has no production environment yet" is a fact: the value
// "none", kept only when the message says no. The fact line tells the
// model that there is none. Another negative object still goes.
func TestThingNotesNone(t *testing.T) {
	text := "Miticase is a risk register product for organizations. Miticase has no production environment yet."
	out := guardThingNotes([]noteItem{
		{Subject: "Miticase", Relation: "deployed-at", Value: "none"},
		{Subject: "Miticase", Relation: "uses", Object: "not Reactorcide"},
	}, text)
	if len(out) != 1 || out[0].Value != "none" || out[0].Object != "" {
		t.Fatalf("kept %+v", out)
	}
	if out := guardThingNotes([]noteItem{{Subject: "Miticase", Relation: "deployed-at", Value: "none"}}, "Miticase is a risk register product for organizations."); len(out) != 0 {
		t.Fatalf("none with no word of no: %+v", out)
	}
	line := factLine(knowledgeapi.Claim{Subject: "ent_m", Relation: "deployed-at", Value: ptr("none"), Supported: true, Owners: []string{"me"}}, map[string]string{"ent_m": "Miticase"}, "me", time.Now())
	if !strings.Contains(line, "Miticase deployed-at none (there is no such thing: the person said so") {
		t.Fatalf("line %q", line)
	}
	if line := factLine(knowledgeapi.Claim{Subject: "ent_m", Relation: "deployed-at", Value: ptr("miticase.example.local"), Supported: true, Owners: []string{"me"}}, map[string]string{"ent_m": "Miticase"}, "me", time.Now()); strings.Contains(line, "no such thing") {
		t.Fatalf("line %q", line)
	}
}
