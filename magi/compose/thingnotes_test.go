package compose

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/model"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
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
// (the note taker has it), a subject or a value that the message does not
// have, and a copy. A sentence as the object stays as the value.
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
		{Subject: "Corndogs", Relation: "described-as", Object: "Go server with a CLI and it speaks RPC on port 5080"}, // a sentence: a value
	}
	out := guardThingNotes(in, projectMessage, "Tod")
	var got []string
	for _, it := range out {
		if it.Op != "remember" || !it.thing {
			t.Fatalf("op %q, thing %v", it.Op, it.thing)
		}
		got = append(got, it.Subject+" "+it.Relation+" "+it.Object+it.Value)
	}
	want := "Corndogs is-a task-state service; Corndogs written-in Go; Corndogs port 5080; Reactorcide uses Corndogs; TallyOwl uses Corndogs; Corndogs described-as Go server with a CLI and it speaks RPC on port 5080"
	if strings.Join(got, "; ") != want {
		t.Fatalf("kept:\n%s\nwant:\n%s", strings.Join(got, "; "), want)
	}
	if last := out[len(out)-1]; last.Object != "" || last.Value != "Go server with a CLI and it speaks RPC on port 5080" {
		t.Fatalf("a sentence is not the value: %+v", last)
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

// cutAnswer is an answer that the model cut before its end.
const cutAnswer = `{"items":[{"subject":"Potting","subject_kind":"","rela`

// cutModel gives bad answers for the section with the name section: a cut
// answer, or err when it is set. The first bad calls of the section get
// them. The other calls get the answers of sectionModel.
type cutModel struct {
	*sectionModel
	section string
	bad     int
	err     error
	cmu     sync.Mutex
	calls   int
}

func (m *cutModel) ChatSchema(ctx context.Context, msgs []model.Message, schema map[string]any, maxTokens int) (model.Message, error) {
	if strings.Contains(msgs[len(msgs)-1].Content, "section "+strconv.Quote(m.section)) {
		m.cmu.Lock()
		m.calls++
		bad := m.bad > 0
		if bad {
			m.bad--
		}
		m.cmu.Unlock()
		if bad && m.err != nil {
			return model.Message{}, m.err
		}
		if bad {
			return model.Message{Role: "assistant", Content: cutAnswer}, nil
		}
	}
	return m.sectionModel.ChatSchema(ctx, msgs, schema, maxTokens)
}

// A section of an import (a document, a study) calls the model one more
// time after a cut answer or a model error that a second call can pass.
// Two bad answers fail the section as before, and a refused request gets
// no second call. The conversation path does not call again.
func TestImportThingNotesCallsAgain(t *testing.T) {
	ctx := context.Background()
	parts := []string{"Potting keeps the seed list in SQLite.", "Potting uses Trowel for its mail."}
	const notJSON = "thing notes answer is not JSON: unexpected end of JSON input"
	facts := func(items []noteItem) string {
		var got []string
		for _, it := range items {
			got = append(got, it.Subject+" "+it.Relation+" "+it.Object+it.Value)
		}
		return strings.Join(got, "; ")
	}
	document := func(bad int, err error) (*cutModel, []noteItem, error) {
		m := &cutModel{sectionModel: &sectionModel{answers: shedAnswers, sections: shedSections}, section: "Parts", bad: bad, err: err}
		s := &System{LibrarianModel: m, Log: slog.New(slog.DiscardHandler)}
		items, ferr := s.documentFacts(ctx, "Shed notes", "Parts", parts)
		return m, items, ferr
	}
	study := func(bad int) (*cutModel, []noteItem, error) {
		m := &cutModel{sectionModel: &sectionModel{answers: map[string]string{"stack": thingItem("Potting", "written-in", "Go", "")}}, section: "stack", bad: bad}
		s := &System{LibrarianModel: m, Log: slog.New(slog.DiscardHandler)}
		items, ferr := s.studyFacts(ctx, "Potting", "stack", []string{"Potting is written in Go."})
		return m, items, ferr
	}

	m, items, err := document(1, nil)
	if err != nil || facts(items) != "Potting uses SQLite; Potting uses Trowel" || m.calls != 2 {
		t.Fatalf("document, one cut answer: %q, %d calls, %v", facts(items), m.calls, err)
	}
	m, items, err = study(1)
	if err != nil || facts(items) != "Potting written-in Go" || m.calls != 2 {
		t.Fatalf("study, one cut answer: %q, %d calls, %v", facts(items), m.calls, err)
	}
	m, items, err = document(1, errors.New("model: status 503: the host is busy"))
	if err != nil || facts(items) != "Potting uses SQLite; Potting uses Trowel" || m.calls != 2 {
		t.Fatalf("document, one busy host: %q, %d calls, %v", facts(items), m.calls, err)
	}
	m, items, err = document(2, nil)
	if err == nil || err.Error() != notJSON || items != nil || m.calls != 2 {
		t.Fatalf("document, two cut answers: %+v, %d calls, %v", items, m.calls, err)
	}
	m, items, err = study(2)
	if err == nil || err.Error() != notJSON || items != nil || m.calls != 2 {
		t.Fatalf("study, two cut answers: %+v, %d calls, %v", items, m.calls, err)
	}
	m, _, err = document(1, errors.New("model: status 400: bad request"))
	if err == nil || err.Error() != "model: status 400: bad request" || m.calls != 1 {
		t.Fatalf("document, a refused request: %d calls, %v", m.calls, err)
	}
	m, _, err = document(2, errors.New("model: status 503: the host is busy"))
	if err == nil || err.Error() != "model: status 503: the host is busy" || m.calls != 2 {
		t.Fatalf("document, two busy hosts: %d calls, %v", m.calls, err)
	}
	// The note taker of a conversation: one call, and the error.
	f := &seqFake{answers: []string{cutAnswer, `{"items":[]}`}}
	s := &System{LibrarianModel: f, Log: slog.New(slog.DiscardHandler)}
	if _, _, err := s.takeThingNotes(ctx, projectMessage, nil); err == nil || err.Error() != notJSON || len(f.got) != 1 {
		t.Fatalf("conversation: %d calls, %v", len(f.got), err)
	}
}

// noiseText is a section of the kind that gave the entity noise of the
// seeding of 2026-12-28.
const noiseText = "LinkKeys signs act-as grants. crates/linkkeys/src/services/act_as.rs defines SignedActAsScopeSet. SignedActAsScopeSet keeps the key in a static Mutex. ACT_AS_GRANT_MAX_LIFETIME_SECONDS limits a grant to about 31 days after consent. The settings of catalystcal start with CATALYSTCAL_ and catalystcal stores its data in Postgres. Run ./tools.sh test before a release. Grant D ends after 31 days or two weeks. LinkKeys has a UI and an API written in Go."

// A value is the value of the fact, not a thing: an amount, a duration, a
// number with a unit, a date, a phrase that starts with an article or
// "about", a fragment, a sentence. A label of one or two characters (but
// "Go"), and a label that ends with "_" or "-", is dropped. Code symbols,
// file paths, commands, and product names stay. The merge of a cut name
// is a step of the import (TestMergeCutLabels).
func TestGuardThingNotesNoise(t *testing.T) {
	cases := []struct {
		name  string
		text  string
		items []noteItem
		want  string
	}{
		{"a file path and a symbol", "", []noteItem{{Subject: "crates/linkkeys/src/services/act_as.rs", Relation: "defines", Object: "SignedActAsScopeSet"}},
			"crates/linkkeys/src/services/act_as.rs defines object=SignedActAsScopeSet"},
		{"a constant", "", []noteItem{{Subject: "ACT_AS_GRANT_MAX_LIFETIME_SECONDS", Relation: "limits", Value: "SignedActAsScopeSet"}},
			"ACT_AS_GRANT_MAX_LIFETIME_SECONDS limits object=SignedActAsScopeSet"},
		{"a command", "", []noteItem{{Subject: "LinkKeys", Relation: "tested-with", Object: "./tools.sh test"}}, "LinkKeys tested-with object=./tools.sh test"},
		{"a product", "", []noteItem{{Subject: "catalystcal", Relation: "stores-in", Object: "Postgres"}}, "catalystcal stores-in object=Postgres"},
		{"a name of two characters", "", []noteItem{{Subject: "LinkKeys", Relation: "written-in", Object: "Go"}}, "LinkKeys written-in object=Go"},
		{"a label of three characters", "", []noteItem{{Subject: "LinkKeys", Relation: "has-part", Object: "API"}}, "LinkKeys has-part object=API"},
		{"a label of two characters", "", []noteItem{{Subject: "LinkKeys", Relation: "has-part", Object: "UI"}}, ""},
		{"a subject of one character", "", []noteItem{{Subject: "D", Relation: "ends-after", Value: "31 days"}}, ""},
		{"an object of one character", "", []noteItem{{Subject: "Grant", Relation: "ends-after", Object: "D"}}, ""},
		{"an object that ends with _", "", []noteItem{{Subject: "catalystcal", Relation: "settings-prefix", Object: "CATALYSTCAL_"}}, ""},
		{"a subject that ends with _", "", []noteItem{{Subject: "CATALYSTCAL_", Relation: "prefix-of", Object: "catalystcal"}}, ""},
		{"an object that ends with -", "LinkKeys names its keys with lk- at the start.", []noteItem{{Subject: "LinkKeys", Relation: "key-prefix", Object: "lk-"}}, ""},
		{"about", "", []noteItem{{Subject: "ACT_AS_GRANT_MAX_LIFETIME_SECONDS", Relation: "limits", Object: "about 31 days after consent"}},
			"ACT_AS_GRANT_MAX_LIFETIME_SECONDS limits value=about 31 days after consent"},
		{"a subject with about", "", []noteItem{{Subject: "about 31 days after consent", Relation: "limits", Object: "Grant"}}, ""},
		{"an article", "", []noteItem{{Subject: "SignedActAsScopeSet", Relation: "keeps-key-in", Object: "a static Mutex"}},
			"SignedActAsScopeSet keeps-key-in value=a static Mutex"},
		{"a fragment", "", []noteItem{{Subject: "SignedActAsScopeSet", Relation: "keeps-key-in", Object: "static Mutex"}},
			"SignedActAsScopeSet keeps-key-in value=static Mutex"},
		{"a fragment as the subject", "", []noteItem{{Subject: "static Mutex", Relation: "holds", Object: "SignedActAsScopeSet"}}, ""},
		{"a number with a unit", "", []noteItem{{Subject: "Grant", Relation: "ends-after", Object: "31 days"}}, "Grant ends-after value=31 days"},
		{"a duration in words", "", []noteItem{{Subject: "Grant", Relation: "ends-after", Object: "two weeks"}}, "Grant ends-after value=two weeks"},
		{"a date", "LinkKeys got its first grant on 2026-12-28.", []noteItem{{Subject: "LinkKeys", Relation: "first-grant", Object: "2026-12-28"}},
			"LinkKeys first-grant value=2026-12-28"},
		{"a sentence", "", []noteItem{{Subject: "catalystcal", Relation: "settings", Object: "The settings of catalystcal start with CATALYSTCAL_"}},
			"catalystcal settings value=The settings of catalystcal start with CATALYSTCAL_"},
		{"a cut name stays for the import", "", []noteItem{{Subject: "Catalyst", Relation: "uses", Object: "Postgres"}}, "Catalyst uses object=Postgres"},
	}
	for _, c := range cases {
		text := firstNonEmpty(c.text, noiseText)
		var got []string
		for _, it := range guardThingNotes(c.items, text) {
			side := "object=" + it.Object
			if it.Object == "" {
				side = "value=" + it.Value
			}
			got = append(got, it.Subject+" "+it.Relation+" "+side)
		}
		if strings.Join(got, "; ") != c.want {
			t.Errorf("%s:\n%s\nwant:\n%s", c.name, strings.Join(got, "; "), c.want)
		}
	}
}

// A cut name becomes the longer label of the same import when the text of
// the import never has it alone. The longer label can be in another
// section. keep decides after the merge, and a section has no copy.
func TestMergeCutLabels(t *testing.T) {
	const settings = "each setting starts with catalystcal_ and postgres keeps the data."
	const calendar = "catalystcal stores its data in postgres."
	item := func(subject, relation, object string) noteItem {
		return noteItem{Subject: subject, Relation: relation, Object: object}
	}
	cases := []struct {
		name string
		text string
		read [][]noteItem
		keep string
		want []string
	}{
		{"a cut name in one section, the long name in another", settings + " " + calendar,
			[][]noteItem{{item("Catalyst", "uses", "Postgres")}, {item("catalystcal", "stores-in", "Postgres")}}, "",
			[]string{"catalystcal uses Postgres", "catalystcal stores-in Postgres"}},
		{"a cut name as the object", settings + " " + calendar,
			[][]noteItem{{item("Postgres", "stores-data-of", "Catalyst")}, {item("catalystcal", "stores-in", "Postgres")}}, "",
			[]string{"Postgres stores-data-of catalystcal", "catalystcal stores-in Postgres"}},
		{"a cut name of itself", settings + " " + calendar,
			[][]noteItem{{item("Catalyst", "has-part", "catalystcal")}, {item("catalystcal", "stores-in", "Postgres")}}, "",
			[]string{"", "catalystcal stores-in Postgres"}},
		{"another section has the short name alone", settings + " " + calendar + " catalyst runs catalystcal.",
			[][]noteItem{{item("Catalyst", "uses", "Postgres")}, {item("catalystcal", "stores-in", "Postgres")}}, "",
			[]string{"Catalyst uses Postgres", "catalystcal stores-in Postgres"}},
		{"two longer labels", settings + " " + calendar + " catalystmail sends mail.",
			[][]noteItem{{item("Catalyst", "uses", "Postgres")}, {item("catalystcal", "stores-in", "Postgres"), item("catalystmail", "uses", "Postgres")}}, "",
			[]string{"Catalyst uses Postgres", "catalystcal stores-in Postgres; catalystmail uses Postgres"}},
		{"a longer label that is no name", settings,
			[][]noteItem{{item("Catalyst", "uses", "Postgres")}, {item("Postgres", "reads", "CATALYSTCAL_")}}, "",
			[]string{"Catalyst uses Postgres", "Postgres reads CATALYSTCAL_"}},
		{"a copy in a section after the merge", settings + " " + calendar,
			[][]noteItem{{item("Catalyst", "uses", "Postgres"), item("catalystcal", "uses", "Postgres")}, {item("catalystcal", "uses", "Postgres")}}, "",
			[]string{"catalystcal uses Postgres", "catalystcal uses Postgres"}},
		{"keep after the merge", settings + " " + calendar + " postgres runs on linux.",
			[][]noteItem{{item("Catalyst", "uses", "Postgres"), item("Postgres", "runs-on", "Linux")}, {item("catalystcal", "stores-in", "Postgres")}}, "catalystcal",
			[]string{"catalystcal uses Postgres", "catalystcal stores-in Postgres"}},
		{"a section with no items", settings + " " + calendar,
			[][]noteItem{nil, {item("catalystcal", "stores-in", "Postgres")}, {item("Catalyst", "uses", "Postgres")}}, "",
			[]string{"", "catalystcal stores-in Postgres", "catalystcal uses Postgres"}},
	}
	for _, c := range cases {
		keep := func(it noteItem) bool { return c.keep == "" || it.Subject == c.keep || it.Object == c.keep }
		mergeCutLabels(c.read, c.text, keep)
		var got []string
		for _, items := range c.read {
			var facts []string
			for _, it := range items {
				facts = append(facts, it.Subject+" "+it.Relation+" "+it.Object+it.Value)
			}
			got = append(got, strings.Join(facts, "; "))
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s:\n%q\nwant:\n%q", c.name, got, c.want)
		}
	}
}

// noiseDocument is a fixed sample document of the kind that gave the
// entity noise of the seeding of 2026-12-28. The long name "catalystcal"
// is only in its second section.
const noiseDocument = `# LinkKeys act-as

## Signing Over Opaque Bytes
- LinkKeys signs act-as grants.
- crates/linkkeys/src/services/act_as.rs defines SignedActAsScopeSet.
- SignedActAsScopeSet keeps the key in a static Mutex.
- ACT_AS_GRANT_MAX_LIFETIME_SECONDS limits a grant to about 31 days after consent.
- Each setting starts with CATALYSTCAL_ and Postgres keeps the data.
- Run ./tools.sh test before a release.
- Grant D ends after 31 days or two weeks.

## Calendar
- catalystcal stores its data in Postgres.
`

// The entities of the fixed sample document through learn-document, with
// the answers of a model that gives the noise of the seeding of
// 2026-12-28. Before this change: 15 entities (the document and 14
// things, with "D", "Grant", "Catalyst", "CATALYSTCAL_", "static Mutex",
// "about 31 days after consent"). After: the document and the 8 things
// below. "Catalyst" of the first section is "catalystcal", a label of
// the second section only.
func TestThingNotesNoiseSample(t *testing.T) {
	s := turnSystem(t)
	const first, second = "Signing Over Opaque Bytes", "Calendar"
	m := &sectionModel{sections: []string{first, second}, answers: map[string]string{
		first: strings.Join([]string{
			thingItem("crates/linkkeys/src/services/act_as.rs", "defines", "SignedActAsScopeSet", ""),
			thingItem("SignedActAsScopeSet", "keeps-key-in", "static Mutex", ""),
			thingItem("ACT_AS_GRANT_MAX_LIFETIME_SECONDS", "limits", "about 31 days after consent", ""),
			thingItem("ACT_AS_GRANT_MAX_LIFETIME_SECONDS", "limits", "SignedActAsScopeSet", ""),
			thingItem("Catalyst", "settings-prefix", "CATALYSTCAL_", ""),
			thingItem("Catalyst", "uses", "Postgres", ""),
			thingItem("LinkKeys", "tested-with", "./tools.sh test", ""),
			thingItem("D", "ends-after", "31 days", ""),
			thingItem("Grant", "ends-after", "D", ""),
			thingItem("LinkKeys", "signs", "act-as grants", ""),
		}, ","),
		second: thingItem("catalystcal", "stores-in", "Postgres", "") + "," + thingItem("Catalyst", "has-part", "catalystcal", ""),
	}}
	s.LibrarianModel = m
	ctx := s.AsService(context.Background())
	source := fmt.Sprintf("notes/act-as-%d.md", time.Now().UnixNano())
	res, err := s.learnDocument(ctx, "user:op@example.local", magiapi.LearnDocumentRequest{Title: "LinkKeys act-as", Text: noiseDocument, Source: source})
	if err != nil {
		t.Fatal(err)
	}
	if res.Entities != 9 || res.Facts != 8 {
		t.Fatalf("result = %+v", res)
	}
	about, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: res.Document})
	if err != nil || len(about.Episodes) != 1 {
		t.Fatalf("about = %+v, %v", about.Episodes, err)
	}
	var got []string
	ids := map[string]string{}
	for _, id := range about.Episodes[0].Entities {
		e, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: id})
		if err != nil || e.Entity == nil {
			t.Fatalf("get %s: %+v, %v", id, e, err)
		}
		got = append(got, e.Entity.Label)
		ids[e.Entity.Label] = id
	}
	slices.Sort(got)
	want := []string{"./tools.sh test", "ACT_AS_GRANT_MAX_LIFETIME_SECONDS", "LinkKeys", "LinkKeys act-as", "Postgres", "SignedActAsScopeSet", "act-as grants", "catalystcal", "crates/linkkeys/src/services/act_as.rs"}
	if !slices.Equal(got, want) {
		t.Fatalf("entities %d: %q\nwant %d: %q", len(got), got, len(want), want)
	}
	// The values stay as the values of their facts, and the fact of the
	// cut name of the first section is a fact of catalystcal.
	if got := relations(t, s, ids["SignedActAsScopeSet"]); !slices.Contains(got, "SignedActAsScopeSet keeps-key-in static Mutex") {
		t.Fatalf("facts of SignedActAsScopeSet = %q", got)
	}
	if got := relations(t, s, ids["ACT_AS_GRANT_MAX_LIFETIME_SECONDS"]); !slices.Contains(got, "ACT_AS_GRANT_MAX_LIFETIME_SECONDS limits about 31 days after consent") {
		t.Fatalf("facts of ACT_AS_GRANT_MAX_LIFETIME_SECONDS = %q", got)
	}
	if got := relations(t, s, ids["catalystcal"]); !slices.Equal(got, []string{"catalystcal stores-in Postgres", "catalystcal uses Postgres"}) {
		t.Fatalf("facts of catalystcal = %q", got)
	}
}

// A study merges a cut name of one section into the project that another
// section names. The fact then has the project on one side, and the
// study keeps it.
func TestLearnStudyCutLabel(t *testing.T) {
	s := turnSystem(t)
	n := time.Now().UnixNano()
	repo := fmt.Sprintf("catalystcal%d", n)
	s.LibrarianModel = &sectionModel{answers: map[string]string{
		"what it is": thingItem(repo, "is-a", "", "calendar service"),
		"stack":      thingItem("Catalyst", "uses", "Postgres", ""),
	}}
	ctx := s.AsService(context.Background())
	brief := "## What it is\n" + repo + " is a calendar service.\n\n## Stack\n- Each setting starts with CATALYSTCAL_ and Postgres keeps the data.\n"
	a := workflowapi.Assignment{Run: fmt.Sprintf("run_cut_%d", n), Step: "learn", Attempt: 1, Owner: "user:op@example.local", Vars: map[string]string{
		"title": "Study of " + repo, "repo": repo, "mode": QuestionMode, "readers": "user:op@example.local", "upstream": "https://git.example.local/team/" + repo + ".git",
		"base_commit": firstCommit, "apprentice.summary": brief, "apprentice.status": "finished"}}
	res, err := s.learn(ctx, a, func(string) {})
	if err != nil || res.Outputs["task.result"] != "learned" {
		t.Fatalf("study: %+v, %v", res, err)
	}
	if got, _ := facts(t, s, res.Outputs["study.entity"]); !slices.Equal(got, []string{"is-a calendar service", "uses Postgres"}) {
		t.Fatalf("facts = %q", got)
	}
}
