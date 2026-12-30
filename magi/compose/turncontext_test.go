package compose

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/catalystcommunity/magi/magi/model"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
)

// contextKnowledge is a knowledge service with fixed records: a search
// gives the hits, in order. A write of a fact adds the hit more.
type contextKnowledge struct {
	knowledgeapi.KnowledgeService
	mu    sync.Mutex
	hits  []knowledgeapi.Hit
	ents  map[string]knowledgeapi.Entity
	facts map[string][]knowledgeapi.Claim
	// docFacts are the facts of a document that about gives with a text.
	docFacts map[string][]knowledgeapi.Claim
	// matched are the ids of the facts of a thing that about gives with a
	// text that names the thing.
	matched map[string][]string
	more    *knowledgeapi.Hit
	// disputes are the open disputes that open-disputes gives, for the
	// records of the request. asked has the records of each call.
	disputes []knowledgeapi.Dispute
	asked    [][]string
}

func (k *contextKnowledge) OpenDisputes(_ context.Context, r knowledgeapi.OpenDisputesRequest) (knowledgeapi.ListDisputesResponse, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.asked = append(k.asked, r.Records)
	out := knowledgeapi.ListDisputesResponse{Disputes: []knowledgeapi.Dispute{}}
	for _, d := range k.disputes {
		if slices.Contains(r.Records, d.Record) && deref(r.ActFor) == turnOwner {
			out.Disputes = append(out.Disputes, d)
		}
	}
	return out, nil
}

func (k *contextKnowledge) Search(context.Context, knowledgeapi.SearchRequest) (knowledgeapi.SearchResponse, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := knowledgeapi.SearchResponse{Hits: slices.Clone(k.hits), Entities: []knowledgeapi.Entity{}, Claims: []knowledgeapi.Claim{},
		Episodes: []knowledgeapi.Episode{}, Procedures: []knowledgeapi.Procedure{}}
	for _, h := range k.hits {
		out.Entities = append(out.Entities, k.ents[h.Id])
	}
	return out, nil
}

func (k *contextKnowledge) About(_ context.Context, r knowledgeapi.AboutRequest) (knowledgeapi.AboutResponse, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	e, ok := k.ents[r.Id]
	if !ok {
		e = knowledgeapi.Entity{Id: r.Id, Kind: "person", Label: r.Id, Owners: []string{turnOwner}}
	}
	out := knowledgeapi.AboutResponse{Entity: e, Claims: slices.Clone(k.facts[r.Id])}
	if r.Text != nil {
		out.Facts = slices.Clone(k.docFacts[r.Id])
		out.Matched = slices.Clone(k.matched[r.Id])
	}
	return out, nil
}

func (k *contextKnowledge) Self(context.Context, knowledgeapi.SelfRequest) (knowledgeapi.Entity, error) {
	return knowledgeapi.Entity{Id: "ent_me", Kind: "person", Label: "Kim", Aliases: []string{"me"}, Owners: []string{turnOwner}}, nil
}

func (k *contextKnowledge) AssertClaim(_ context.Context, r knowledgeapi.AssertClaimRequest) (knowledgeapi.Claim, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.more != nil {
		k.hits = append(k.hits, *k.more)
		k.more = nil
	}
	return knowledgeapi.Claim{Id: "clm_new", Subject: r.Subject, Relation: r.Relation, Value: r.Value, Object: r.Object, Status: "current",
		Owners: []string{turnOwner}}, nil
}

// otherPhone is the text of a fact of another person that the turn reads.
const otherPhone = "555-0199 ask for Lee"

// vetKnowledge has two entities that a search finds: Dr. Okafor, and the
// clinic, which has a fact of another person.
func vetKnowledge() *contextKnowledge {
	return &contextKnowledge{
		hits: []knowledgeapi.Hit{{Type: "entity", Id: "ent_okafor", Score: 0.92}, {Type: "entity", Id: "ent_clinic", Score: 0.41}},
		ents: map[string]knowledgeapi.Entity{
			"ent_okafor": {Id: "ent_okafor", Kind: "person", Label: "Dr. Okafor", Owners: []string{turnOwner}},
			"ent_clinic": {Id: "ent_clinic", Kind: "organization", Label: "Oak Hill Café Clinic", Owners: []string{turnOwner}},
			"ent_home":   {Id: "ent_home", Kind: "place", Label: "Lisbon", Owners: []string{turnOwner}},
		},
		facts: map[string][]knowledgeapi.Claim{
			"ent_okafor": {{Id: "clm_works", Subject: "ent_okafor", Relation: "works-at", Object: ptr("ent_clinic"), Status: "current", Owners: []string{turnOwner}}},
			"ent_clinic": {{Id: "clm_phone", Subject: "ent_clinic", Relation: "phone", Value: ptr(otherPhone), Status: "current",
				Owners: []string{"user:lee@example.local"}, Readers: []string{turnOwner}}},
		},
	}
}

// contextTurn runs a persona turn with the knowledge service k, and gives
// the turn log, its text, and the messages of the first model call.
func contextTurn(t *testing.T, text string, k *contextKnowledge, setup func(*System, map[string]string)) (turnLog, string, []model.Message) {
	t.Helper()
	m := &scriptModel{}
	m.reply = func(int, []model.Message) (model.Message, error) {
		return model.Message{Role: "assistant", Content: "Dr. Okafor works at the clinic."}, nil
	}
	sys, w, a := turnEnvWith(t, text, m, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"KnowledgeService": knowledgeapi.KnowledgeServiceOps(k),
	})
	if setup != nil {
		setup(sys, a.Vars)
	}
	if _, err := run(sys, context.Background(), a); err != nil {
		t.Fatal(err)
	}
	raw := w.interpretation(t, "utt_1")
	var l turnLog
	if err := json.Unmarshal([]byte(raw), &l); err != nil {
		t.Fatalf("turn log %q: %v", raw, err)
	}
	if len(m.seen) == 0 {
		t.Fatal("the model got no call")
	}
	return l, raw, m.seen[0]
}

// promptRecords gives the text of the records in the prompt (between the
// fence markers of the message "Records that Magi keeps").
func promptRecords(t *testing.T, msgs []model.Message) string {
	t.Helper()
	for _, msg := range msgs {
		if !strings.HasPrefix(msg.Content, "Records that Magi keeps") {
			continue
		}
		_, rest, _ := strings.Cut(msg.Content, ">>\n")
		body, _, ok := strings.Cut(rest, "\n<</data ")
		if !ok {
			t.Fatalf("no fence in %q", msg.Content)
		}
		return body
	}
	t.Fatal("the prompt has no records")
	return ""
}

// The turn log names the two entities of the prompt, in the order of the
// prompt, with their scores, the query, and the length of the context. It
// has no text of the fact of the other person.
func TestTurnLogHasTheKnowledgeContext(t *testing.T) {
	const q = "Where does Dr. Okafor work?"
	l, raw, msgs := contextTurn(t, q, vetKnowledge(), nil)
	kc := promptRecords(t, msgs)
	if !strings.Contains(kc, otherPhone) || strings.Index(kc, "[ent_okafor]") > strings.Index(kc, "[ent_clinic]") {
		t.Fatalf("the prompt records: %q", kc)
	}
	want := []knowledgeUse{{Query: q, Chars: utf8.RuneCountInString(kc), Records: []usedRecord{
		{Id: "ent_okafor", Type: "entity", Kind: "person", Label: "Dr. Okafor", Score: ptr(0.92)},
		{Id: "ent_clinic", Type: "entity", Kind: "organization", Label: "Oak Hill Café Clinic", Score: ptr(0.41)},
	}}}
	if !reflect.DeepEqual(l.Context, want) {
		t.Fatalf("context = %s, want %s", js(l.Context), js(want))
	}
	if utf8.RuneCountInString(kc) == len(kc) {
		t.Fatal("the test needs a context with a character of more than one byte")
	}
	if strings.Contains(raw, otherPhone) {
		t.Fatalf("the turn log has the text of a fact of another person: %s", raw)
	}
}

// A search that finds nothing gives an entry with the query and an empty
// list of records.
func TestTurnLogHasAnEmptyKnowledgeContext(t *testing.T) {
	const q = "Where does Dr. Okafor work?"
	l, raw, _ := contextTurn(t, q, &contextKnowledge{}, nil)
	want := []knowledgeUse{{Query: q, Records: []usedRecord{}}}
	if !reflect.DeepEqual(l.Context, want) {
		t.Fatalf("context = %s, want %s", js(l.Context), js(want))
	}
	if !strings.Contains(raw, `"context":[{"query":"Where does Dr. Okafor work?","records":[],"chars":0}]`) {
		t.Fatalf("the turn log: %s", raw)
	}
}

// A turn with no recall tool does not search: the list is empty, not
// absent.
func TestTurnLogWithNoRecallHasNoKnowledgeContext(t *testing.T) {
	k := vetKnowledge()
	l, raw, _ := contextTurn(t, "Where does Dr. Okafor work?", k, func(sys *System, vars map[string]string) {
		d := sys.newDispatch(turnOwner, Assistant, "str_1", "")
		if !slices.Contains(d.Tools, "recall") {
			t.Fatal("the persona has no recall tool to take away")
		}
		d.Tools = slices.DeleteFunc(d.Tools, func(tool string) bool { return tool == "recall" })
		vars[dispatchVar] = d.encode()
	})
	if l.Context == nil || len(l.Context) != 0 || !strings.Contains(raw, `"context":[]`) {
		t.Fatalf("the turn log: %s", raw)
	}
}

// After a write of the note taker the turn searches again: the second
// entry has the record that the write added, and it is the one in the
// prompt.
func TestTurnLogHasTheSecondKnowledgeContext(t *testing.T) {
	const q = "I live in Lisbon now. Where does my vet Dr. Okafor work?"
	k := vetKnowledge()
	k.more = &knowledgeapi.Hit{Type: "entity", Id: "ent_home", Score: 0.3}
	l, raw, msgs := contextTurn(t, q, k, func(sys *System, _ map[string]string) {
		sys.Cfg.NoteTaker, sys.LibrarianModel = true, &homeModel{}
	})
	if len(l.Context) != 2 {
		t.Fatalf("context has %d entries, want 2: %s", len(l.Context), raw)
	}
	ids := func(u knowledgeUse) []string {
		var out []string
		for _, r := range u.Records {
			out = append(out, r.Id)
		}
		return out
	}
	if got := ids(l.Context[0]); !slices.Equal(got, []string{"ent_okafor", "ent_clinic"}) {
		t.Fatalf("first entry: %v", got)
	}
	if got := ids(l.Context[1]); !slices.Equal(got, []string{"ent_okafor", "ent_clinic", "ent_home"}) {
		t.Fatalf("second entry: %v", got)
	}
	if l.Context[1].Query != q || l.Context[1].Chars != utf8.RuneCountInString(promptRecords(t, msgs)) {
		t.Fatalf("second entry: %s", js(l.Context[1]))
	}
}

// homeModel is a note model that records where the person lives.
type homeModel struct{ awayModel }

func (m *homeModel) ChatSchema(context.Context, []model.Message, map[string]any, int) (model.Message, error) {
	return model.Message{Role: "assistant", Content: `{"items":[{"op":"remember","subject":"me","relation":"lives-in","value":"Lisbon"}]}`}, nil
}

// The prompt has at most 30 lines of records: an entity whose line is cut
// is not in the log. Each entity has 20 facts, so the third one starts at
// line 43.
func TestKnowledgeContextNamesOnlyTheRecordsInThePrompt(t *testing.T) {
	k := &contextKnowledge{ents: map[string]knowledgeapi.Entity{}, facts: map[string][]knowledgeapi.Claim{}}
	for i, id := range []string{"ent_a", "ent_b", "ent_c"} {
		k.hits = append(k.hits, knowledgeapi.Hit{Type: "entity", Id: id, Score: float64(3 - i)})
		k.ents[id] = knowledgeapi.Entity{Id: id, Kind: "thing", Label: "thing " + id, Owners: []string{turnOwner}}
		for j := 0; j < 20; j++ {
			k.facts[id] = append(k.facts[id], knowledgeapi.Claim{Id: fmt.Sprintf("clm_%s_%d", id, j), Subject: id, Relation: fmt.Sprintf("part-%d", j),
				Value: ptr("x"), Status: "current", Owners: []string{turnOwner}})
		}
	}
	var buf strings.Builder
	sys := lessonRepoSystem(t, k, &buf)
	kc, use := sys.knowledgeContext(context.Background(), turnOwner, "things")
	if n := len(strings.Split(kc, "\n")); n != 30 || strings.Contains(kc, "[ent_c]") || !strings.Contains(kc, "[ent_b]") {
		t.Fatalf("the context has %d lines: %q", n, kc)
	}
	want := []usedRecord{{Id: "ent_a", Type: "entity", Kind: "thing", Label: "thing ent_a", Score: ptr(3.0)},
		{Id: "ent_b", Type: "entity", Kind: "thing", Label: "thing ent_b", Score: ptr(2.0)}}
	if !reflect.DeepEqual(use.Records, want) || use.Query != "things" || use.Chars != utf8.RuneCountInString(kc) {
		t.Fatalf("use = %s, want the records %s", js(use), js(want))
	}
}

func js(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// docContext is a knowledge service with the things of things (each
// with 20 facts) and then a document with docFacts facts that match the
// question.
func docContext(things []string, docFacts int) *contextKnowledge {
	k := &contextKnowledge{ents: map[string]knowledgeapi.Entity{}, facts: map[string][]knowledgeapi.Claim{}, docFacts: map[string][]knowledgeapi.Claim{}}
	for i, id := range things {
		k.hits = append(k.hits, knowledgeapi.Hit{Type: "entity", Id: id, Score: float64(9 - i)})
		k.ents[id] = knowledgeapi.Entity{Id: id, Kind: "thing", Label: "thing " + id, Owners: []string{turnOwner}}
		for j := range 20 {
			k.facts[id] = append(k.facts[id], knowledgeapi.Claim{Id: fmt.Sprintf("clm_%s_%d", id, j), Subject: id, Relation: fmt.Sprintf("part-%d", j),
				Value: ptr("x"), Status: "current", Owners: []string{turnOwner}})
		}
	}
	k.hits = append(k.hits, knowledgeapi.Hit{Type: "entity", Id: "ent_doc", Score: 1})
	k.ents["ent_doc"] = knowledgeapi.Entity{Id: "ent_doc", Kind: "document", Label: "Dev Postgres", Summary: "Notes of the dev setup.", Owners: []string{turnOwner},
		External: &knowledgeapi.ExternalRef{System: "document", Locator: "dev-postgres.md"}}
	for j := range docFacts {
		k.docFacts["ent_doc"] = append(k.docFacts["ent_doc"], knowledgeapi.Claim{Id: fmt.Sprintf("clm_doc_%d", j), Subject: "ent_pg", Relation: "listens-on",
			Value: ptr(fmt.Sprintf("port %d", 5433+j)), Status: "current", Supported: true, Owners: []string{turnOwner}})
	}
	return k
}

// A document in the context keeps its line and its facts in the 30
// lines: the item with the most facts gives up its last facts, the later
// item of two first. At 30 lines nothing goes; at 31 one fact goes. Without
// a document, the cut at 30 lines stays (TestKnowledgeContextNamesOnlyTheRecordsInThePrompt).
func TestKnowledgeContextKeepsTheDocument(t *testing.T) {
	var buf strings.Builder
	for _, c := range []struct {
		name     string
		things   []string
		docFacts int
		// keep is the count of the facts of each thing in the context.
		keep []int
	}{
		{"30 lines", []string{"ent_a"}, 8, []int{20}},
		{"31 lines", []string{"ent_a"}, 9, []int{19}},
		{"48 lines", []string{"ent_a", "ent_b"}, 5, []int{11, 11}},
	} {
		sys := lessonRepoSystem(t, docContext(c.things, c.docFacts), &buf)
		kc, use := sys.knowledgeContext(context.Background(), turnOwner, "Which port does Postgres use?")
		if n := len(strings.Split(kc, "\n")); n != 30 {
			t.Errorf("%s: %d lines, want 30:\n%s", c.name, n, kc)
		}
		if !strings.Contains(kc, "- [ent_doc] Dev Postgres (document), source dev-postgres.md: Notes of the dev setup.\n") {
			t.Errorf("%s: no line of the document:\n%s", c.name, kc)
		}
		for j := range c.docFacts {
			if want := fmt.Sprintf("  - [clm_doc_%d] ent_pg listens-on port %d\n", j, 5433+j); !strings.Contains(kc+"\n", want) {
				t.Errorf("%s: no fact %q of the document:\n%s", c.name, want, kc)
			}
		}
		for i, id := range c.things {
			n := strings.Count(kc, fmt.Sprintf("] thing %s part-", id))
			if n != c.keep[i] || !strings.Contains(kc, fmt.Sprintf("[clm_%s_%d]", id, c.keep[i]-1)) {
				t.Errorf("%s: %s has %d facts, want the first %d:\n%s", c.name, id, n, c.keep[i], kc)
			}
		}
		if len(use.Records) != len(c.things)+1 || use.Records[len(c.things)].Kind != "document" {
			t.Errorf("%s: records %s", c.name, js(use))
		}
	}
}

// A thing that the question names comes first, and its facts that match
// the other words of the question (about gives them) come before its other
// facts. A generic thing with one word of the question in its label
// ("Search") ranks before it in the search, but must not take the lines of
// those facts. The matching facts are the last three of Pysocha: before,
// the cut left them out.
func TestKnowledgeContextPutsTheNamedThingFirst(t *testing.T) {
	var buf strings.Builder
	k := docContext([]string{"ent_search", "ent_pysocha"}, 3)
	k.matched = map[string][]string{"ent_pysocha": {"clm_ent_pysocha_19", "clm_ent_pysocha_17", "clm_ent_pysocha_18"}}
	sys := lessonRepoSystem(t, k, &buf)
	kc, _ := sys.knowledgeContext(context.Background(), turnOwner, "pysocha search?")
	lines := strings.Split(kc, "\n")
	if len(lines) != 30 {
		t.Fatalf("%d lines, want 30:\n%s", len(lines), kc)
	}
	want := []string{"- [ent_pysocha] thing ent_pysocha", "  - [clm_ent_pysocha_19] ", "  - [clm_ent_pysocha_17] ", "  - [clm_ent_pysocha_18] "}
	for i, w := range want {
		if !strings.HasPrefix(lines[i], w) {
			t.Fatalf("line %d is %q, want %q first:\n%s", i, lines[i], w, kc)
		}
	}
	if !strings.Contains(kc, "- [ent_search] thing ent_search") || !strings.Contains(kc, "- [ent_doc] Dev Postgres (document)") {
		t.Fatalf("the other items are not in the context:\n%s", kc)
	}
	// Without the ids of about, the order of the search stays.
	k.matched = nil
	kc, _ = sys.knowledgeContext(context.Background(), turnOwner, "pysocha search?")
	if !strings.HasPrefix(kc, "- [ent_search] ") || strings.Contains(kc, "[clm_ent_pysocha_19]") {
		t.Fatalf("no matched facts: want the order of the search:\n%s", kc)
	}
}

// Each claim line of the context shows its open disputes: a named line (a
// fact that about matched) and a document line. About gives no dispute
// here, so the notes come from the one call of open-disputes for all the
// lines. The reason of a dispute is quoted and cut at 80 characters: a
// reason of 80 stays whole, one of 81 loses its last character. The
// context keeps its 30 lines.
func TestKnowledgeContextShowsDisputes(t *testing.T) {
	var buf strings.Builder
	k := docContext([]string{"ent_search", "ent_pysocha"}, 3)
	k.matched = map[string][]string{"ent_pysocha": {"clm_ent_pysocha_19", "clm_ent_pysocha_17", "clm_ent_pysocha_18"}}
	at80, at81 := strings.Repeat("a", 79)+"b", strings.Repeat("c", 80)+"d"
	k.disputes = []knowledgeapi.Dispute{
		{Id: "dsp_1", Record: "clm_ent_pysocha_19", By: "user:lee@example.local", Reason: at81, State: "open"},
		{Id: "dsp_2", Record: "clm_doc_1", By: turnOwner, Reason: at80, State: "open"},
		{Id: "dsp_3", Record: "clm_doc_1", By: "user:lee@example.local", Reason: "no", State: "open"},
		{Id: "dsp_4", Record: "clm_doc_2", By: turnOwner, Reason: "one\ntwo", State: "open"},
		{Id: "dsp_5", Record: "clm_doc_2", By: turnOwner, Reason: "x", State: "open"},
		{Id: "dsp_6", Record: "clm_doc_2", By: turnOwner, Reason: "y", State: "open"},
	}
	sys := lessonRepoSystem(t, k, &buf)
	kc, use := sys.knowledgeContext(context.Background(), turnOwner, "pysocha search?")
	// The line of clm_ent_pysocha_19 has the reason of another reader.
	if !use.OthersDisputes {
		t.Error("the context shows a reason of another reader, and OthersDisputes is false")
	}
	lines := strings.Split(kc, "\n")
	if len(lines) != 30 {
		t.Fatalf("%d lines, want 30:\n%s", len(lines), kc)
	}
	for _, want := range []string{
		`  - [clm_ent_pysocha_19] thing ent_pysocha part-19 x (no evidence: ask before you rely on it; disputed by someone else: "` + at81[:80] + `…")`,
		`  - [clm_doc_1] ent_pg listens-on port 5434 (disputed by the person: "` + at80 + `", and 1 more open dispute)`,
		`  - [clm_doc_2] ent_pg listens-on port 5435 (disputed by the person: "one two", and 2 more open disputes)`,
		`  - [clm_doc_0] ent_pg listens-on port 5433`,
	} {
		if !slices.Contains(lines, want) {
			t.Errorf("no line %q:\n%s", want, kc)
		}
	}
	if n := strings.Count(kc, "disputed"); n != 3 {
		t.Errorf("%d notes of a dispute, want 3:\n%s", n, kc)
	}
	if len(k.asked) != 1 || !slices.Contains(k.asked[0], "clm_ent_pysocha_19") || !slices.Contains(k.asked[0], "clm_doc_2") || !slices.Contains(k.asked[0], "clm_ent_search_0") {
		t.Fatalf("open-disputes calls %v, want one call with the facts of all items", k.asked)
	}
}
