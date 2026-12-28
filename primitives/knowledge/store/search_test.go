package store

import (
	"fmt"
	"math"
	"slices"
	"testing"

	api "github.com/catalystcommunity/magi/primitives/knowledge/api"
)

// kept checks the columns links and describe of each entity against the
// claims: the triggers must keep them after each change.
func kept(t *testing.T, st *Store, step string) {
	t.Helper()
	rows, err := st.DB.Query(ctx, `SELECT e.id, e.label, e.links, (SELECT count(*) FROM claims c WHERE (c.subject = e.id OR c.object = e.id)
			AND c.status = 'current' AND c.object IS NOT NULL AND c.object <> c.subject),
		e.describe = knowledge_describe(e.id, e.summary) FROM entities e`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, label string
		var links *int
		var want int
		var same *bool
		if err := rows.Scan(&id, &label, &links, &want, &same); err != nil {
			t.Fatal(err)
		}
		if links == nil || *links != want {
			t.Errorf("%s: %s links %v, want %d", step, label, links, want)
		}
		if same == nil || !*same {
			t.Errorf("%s: %s describe is not the description", step, label)
		}
	}
}

// describes reports whether the describe column of entity id matches the
// word.
func describes(t *testing.T, st *Store, id, word string) bool {
	t.Helper()
	var ok bool
	if err := st.DB.QueryRow(ctx, `SELECT describe @@ to_tsquery('english', $2) FROM entities WHERE id = $1`, id, word).Scan(&ok); err != nil {
		t.Fatal(err)
	}
	return ok
}

func links(t *testing.T, st *Store, id string) int {
	t.Helper()
	var n int
	if err := st.DB.QueryRow(ctx, `SELECT links FROM entities WHERE id = $1`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestSearchColumnsKept: each kind of change keeps links and describe in
// the same transaction.
func TestSearchColumnsKept(t *testing.T) {
	g := newGraph(t)
	st := g.st
	quarry := g.thing("Quarry", "code hosting")
	if !describes(t, st, quarry.Id, "host") || describes(t, st, quarry.Id, "forge") {
		t.Fatal("a new entity: describe is not its summary")
	}
	isa := func(subject, v string) api.Claim {
		t.Helper()
		c, err := st.Assert(ctx, g.w, ClaimInput{Subject: subject, Relation: "is-a", Value: &v, Owners: []string{alice}})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	forge := isa(quarry.Id, "git forge")
	if !describes(t, st, quarry.Id, "forge") {
		t.Fatal("assert is-a: describe has no value of the claim")
	}
	parts := g.link(quarry, 3)
	if links(t, st, quarry.Id) != 3 {
		t.Fatalf("three links: %d", links(t, st, quarry.Id))
	}
	kept(t, st, "assert")

	change := func(id, op string, set map[string]string, erase bool) {
		t.Helper()
		if _, err := st.Change(ctx, g.w, ChangeInput{ID: id, Operation: op, Set: set, Erase: erase}); err != nil {
			t.Fatal(err)
		}
	}
	change(forge.Id, "fix", map[string]string{"value": "code forge/mirror"}, false)
	if describes(t, st, quarry.Id, "git") || !describes(t, st, quarry.Id, "mirror") {
		t.Fatal("fix of an is-a value: describe has the old value, or not the slash part")
	}
	change(quarry.Id, "fix", map[string]string{"summary": "server room"}, false)
	if describes(t, st, quarry.Id, "host") || !describes(t, st, quarry.Id, "room") || !describes(t, st, quarry.Id, "forge") {
		t.Fatal("fix of the summary: describe is not the new summary and the is-a value")
	}
	other := g.thing("Cedar", "")
	change(parts[0].Id, "fix", map[string]string{"object": other.Id}, false)
	if links(t, st, other.Id) != 1 || links(t, st, quarry.Id) != 3 {
		t.Fatalf("fix of an object: Cedar %d, Quarry %d", links(t, st, other.Id), links(t, st, quarry.Id))
	}
	change(parts[1].Id, "update", map[string]string{"value": "a value"}, false)
	if links(t, st, quarry.Id) != 2 {
		t.Fatalf("update to a value: Quarry %d links, want 2", links(t, st, quarry.Id))
	}
	change(parts[2].Id, "retract", nil, false)
	if links(t, st, quarry.Id) != 1 {
		t.Fatalf("retract: Quarry %d links, want 1", links(t, st, quarry.Id))
	}
	change(forge.Id, "retract", nil, false)
	if describes(t, st, quarry.Id, "forge") {
		t.Fatal("retract of an is-a claim: describe has its value")
	}
	kept(t, st, "changes")

	// Merge moves the claims; unmerge moves them back.
	twin := g.thing("Quarry Two", "")
	isa(twin.Id, "chat bridge")
	g.link(twin, 2)
	m, err := st.Merge(ctx, g.w, quarry.Id, twin.Id, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !describes(t, st, quarry.Id, "bridge") || links(t, st, quarry.Id) != 3 {
		t.Fatalf("merge: describe %v, links %d", describes(t, st, quarry.Id, "bridge"), links(t, st, quarry.Id))
	}
	kept(t, st, "merge")
	if _, err := st.Unmerge(ctx, g.w, m.Id); err != nil {
		t.Fatal(err)
	}
	if describes(t, st, quarry.Id, "bridge") || links(t, st, quarry.Id) != 1 || links(t, st, twin.Id) != 2 {
		t.Fatal("unmerge: the columns of the merged entity stay on the kept entity")
	}
	kept(t, st, "unmerge")

	// Retract and erase of an entity take its claims.
	change(twin.Id, "retract", nil, true)
	kept(t, st, "erase")
	change(other.Id, "retract", nil, false)
	if links(t, st, quarry.Id) != 0 {
		t.Fatalf("retract of the object entity: Quarry %d links, want 0", links(t, st, quarry.Id))
	}
	kept(t, st, "retract entity")
}

// TestMigrateSearchColumns makes a database of the schema before links and
// describe, with known rows, and starts the store on it two times.
func TestMigrateSearchColumns(t *testing.T) {
	g := newGraph(t)
	st := g.st
	// The schema before: no functions, triggers, columns, or indexes of the
	// search columns. Its search_text had the same values.
	if _, err := st.DB.Exec(ctx, `DROP TRIGGER claims_search ON claims; DROP TRIGGER entities_describe ON entities;
		DROP FUNCTION knowledge_claim_search(); DROP FUNCTION knowledge_entity_describe(); DROP FUNCTION knowledge_describe(text, text);
		DROP INDEX claims_isa_search, claims_isa, entities_name;
		ALTER TABLE entities DROP COLUMN links, DROP COLUMN describe`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(ctx, `INSERT INTO entities (id, kind, label, summary, owners, confidence, created_ms, updated_ms) VALUES
			('ent_old1', 'thing', 'Quarry', 'code hosting', ARRAY[$1], 1, 1, 1), ('ent_old2', 'thing', 'Cedar', '', ARRAY[$1], 1, 1, 1)`, alice); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(ctx, `INSERT INTO claims (id, subject, relation, object, value, confidence, owners, created_ms, updated_ms) VALUES
			('clm_old1', 'ent_old1', 'is-a', NULL, 'git forge', 1, ARRAY[$1], 1, 1),
			('clm_old2', 'ent_old1', 'uses', 'ent_old2', NULL, 1, ARRAY[$1], 1, 1),
			('clm_old3', 'ent_old2', 'uses', 'ent_old1', NULL, 1, ARRAY[$1], 1, 1)`, alice); err != nil {
		t.Fatal(err)
	}
	check := func(step string) (xmin string) {
		t.Helper()
		var n int
		if err := st.DB.QueryRow(ctx, `SELECT (SELECT count(*) FROM pg_trigger WHERE tgname IN ('claims_search', 'entities_describe'))
			+ (SELECT count(*) FROM pg_indexes WHERE indexname IN ('claims_isa_search', 'claims_isa', 'entities_name'))`).Scan(&n); err != nil || n != 5 {
			t.Fatalf("%s: %d of the 2 triggers and 3 indexes: %v", step, n, err)
		}
		if links(t, st, "ent_old1") != 2 || links(t, st, "ent_old2") != 2 || !describes(t, st, "ent_old1", "forge") || !describes(t, st, "ent_old1", "host") {
			t.Fatalf("%s: the known rows: links %d %d", step, links(t, st, "ent_old1"), links(t, st, "ent_old2"))
		}
		kept(t, st, step)
		hits := g.search("Which git forge?", 4)
		if hits[0].Id != "ent_old1" {
			t.Fatalf("%s: search: %+v", step, hits)
		}
		if err := st.DB.QueryRow(ctx, `SELECT string_agg(xmin::text, ',' ORDER BY id) FROM entities`).Scan(&xmin); err != nil {
			t.Fatal(err)
		}
		return xmin
	}
	if err := st.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	first := check("first start")
	if err := st.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if again := check("second start"); again != first {
		t.Fatal("the second start wrote the entities again")
	}
}

// TestSearchNamedPastCandidates: a named thing is first also when more
// entities than entityCandidates match the text with a higher prerank.
func TestSearchNamedPastCandidates(t *testing.T) {
	g := newGraph(t)
	limit := 4
	n := entityCandidates(limit)
	if n != 300 {
		t.Fatalf("candidates of limit %d: %d", limit, n)
	}
	for i := range n + 1 {
		g.thing(fmt.Sprintf("Bed %d", i), "garden bed")
	}
	// Longhouse has no word of the question in its summary: its prerank is
	// below each bed.
	longhouse := g.thing("Longhouse", "")
	hits := g.search("garden beds of the Longhouse", limit)
	if hits[0].Id != longhouse.Id || len(hits) != limit {
		t.Fatalf("want Longhouse first of %d, got %+v", limit, hits)
	}
}

// TestSearchSimilarLabel: a label that is similar to the text, and that has
// no word of it, matches (the similar label candidates).
func TestSearchSimilarLabel(t *testing.T) {
	g := newGraph(t)
	rivera := g.thing("Rivera", "dentist")
	g.thing("Chen", "doctor")
	hits := g.search("Riveria", 4)
	if len(hits) != 1 || hits[0].Id != rivera.Id {
		t.Fatalf("want only Rivera, got %+v", hits)
	}
}

// TestEntityCandidates: at least 300, and two times the limit past 150.
func TestEntityCandidates(t *testing.T) {
	for limit, want := range map[int]int{1: 300, 150: 300, 151: 302, 500: 1000} {
		if got := entityCandidates(limit); got != want {
			t.Errorf("limit %d: %d candidates, want %d", limit, got, want)
		}
	}
}

// TestNeighborsLimit: neighbors gives at most limit entities, the entity
// itself first and the nearest next, at the limit and past it.
func TestNeighborsLimit(t *testing.T) {
	g := newGraph(t)
	hub := g.thing("Hub", "")
	near := g.link(hub, 99)
	far := g.link(g.thing("part 1", ""), 1) // a thing of depth 2
	ids := func(limit int) []string {
		t.Helper()
		r, err := g.st.Neighbors(ctx, g.w, hub.Id, "", 3, limit)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range r.Entities {
			out = append(out, e.Id)
		}
		return out
	}
	// The limit 100 is the hub and its 99 links: the thing of depth 2 is
	// past the limit.
	got := ids(100)
	if len(got) != 100 || !slices.Contains(got, hub.Id) || slices.Contains(got, *far[0].Object) {
		t.Fatalf("limit 100: %d entities, depth 2 in it: %v", len(got), slices.Contains(got, *far[0].Object))
	}
	for _, c := range near {
		if !slices.Contains(got, *c.Object) {
			t.Fatalf("limit 100: a thing of depth 1 is not in it")
		}
	}
	if got := ids(101); len(got) != 101 || !slices.Contains(got, *far[0].Object) {
		t.Fatalf("limit 101: %d entities, want the thing of depth 2 too", len(got))
	}
	if got := ids(50); len(got) != 50 || !slices.Contains(got, hub.Id) {
		t.Fatalf("limit 50: %d entities", len(got))
	}
}

// TestSet: Set sorts, removes the empty and the same items, and keeps a
// large input fast enough for About.
func TestSet(t *testing.T) {
	if got := Set([]string{"b", " a", "", "b", "c ", "a"}); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("Set: %q", got)
	}
	if got := Set(nil); got == nil || len(got) != 0 {
		t.Fatalf("Set(nil): %#v", got)
	}
	var many []string
	for i := range 20000 {
		many = append(many, fmt.Sprint(i%10000))
	}
	if got := Set(many); len(got) != 10000 {
		t.Fatalf("Set of 20000: %d items", len(got))
	}
}

// document makes a document of alice as an import does: the document
// entity, an import episode that names it and its things, and the facts
// (subject, relation, value) with evidence that points to the episode.
func (g graph) document(title, summary string, facts ...[3]string) (api.Entity, []api.Claim) {
	g.t.Helper()
	doc, err := g.st.PutEntity(ctx, g.w, EntityInput{Kind: "document", Label: title, Summary: &summary, Owners: []string{alice}})
	if err != nil {
		g.t.Fatal(err)
	}
	ep, err := g.st.RecordEpisode(ctx, g.w, EpisodeInput{Kind: "import", Title: "Import of " + title, Owners: []string{alice}})
	if err != nil {
		g.t.Fatal(err)
	}
	entities := []string{doc.Id}
	var claims []api.Claim
	for _, f := range facts {
		subject := g.thing(f[0], "")
		entities = append(entities, subject.Id)
		c, err := g.st.Assert(ctx, g.w, ClaimInput{Subject: subject.Id, Relation: f[1], Value: &f[2], Owners: []string{alice},
			Evidence: []api.Ref{{Kind: "episode", Ref: ep.Id}}})
		if err != nil {
			g.t.Fatal(err)
		}
		claims = append(claims, c)
	}
	if _, err := g.st.RecordEpisode(ctx, g.w, EpisodeInput{ID: ep.Id, Kind: "import", Title: ep.Title, Entities: entities, Owners: []string{alice}}); err != nil {
		g.t.Fatal(err)
	}
	return doc, claims
}

// TestSearchCommonLabelWeight pins the weight of a label of one word:
// ln(1 + N / df) / ln(1 + N), with N the entities and df the entities with
// the word. For the text "list", the label "list" gets 2 (label part) and
// 3 + 1.5 (name part) times the weight. Alone it weighs 1. With 8 entities
// of which 4 have the word, it weighs ln 3 / ln 9 = 0.5.
func TestSearchCommonLabelWeight(t *testing.T) {
	g := newGraph(t)
	list := g.thing("list", "")
	alone, ok := score(g.search("list", 4), list.Id)
	if !ok {
		t.Fatal("list is not in the hits")
	}
	for i := range 3 {
		g.thing(fmt.Sprintf("shopping list %d", i), "")
		g.thing(fmt.Sprintf("Other %d", i), "")
	}
	g.thing("Other 3", "")
	got, ok := score(g.search("list", 8), list.Id)
	if !ok {
		t.Fatal("list is not in the hits")
	}
	if want := alone - 6.5*0.5; math.Abs(got-want) > 1e-9 {
		t.Fatalf("list with 4 of 8 entities: score %v, want %v (alone %v)", got, want, alone)
	}
}

// TestSearchWeightCounts: df counts at most wordCount entities and N at
// most entityCount. At the counts (1000 entities with "list" of 10000) the
// weight is ln 11 / ln 10001; one more entity with the word and one more
// without it do not change it.
func TestSearchWeightCounts(t *testing.T) {
	g := newGraph(t)
	list := g.thing("list", "")
	alone, ok := score(g.search("list", 4), list.Id)
	if !ok {
		t.Fatal("list is not in the hits")
	}
	add := func(label string, from, to int) {
		t.Helper()
		if _, err := g.st.DB.Exec(ctx, `INSERT INTO entities (id, kind, label, owners, confidence, created_ms, updated_ms, search_text)
			SELECT 'ent_' || $1 || i, 'thing', $1 || ' ' || i, ARRAY[$4], 1, 1, 1, 'thing ' || $1 || ' ' || i FROM generate_series($2::int, $3::int) i`,
			label, from, to, alice); err != nil {
			t.Fatal(err)
		}
	}
	add("list item", 1, wordCount-1)
	add("pad", 1, entityCount-wordCount)
	at, ok := score(g.search("list", 4), list.Id)
	if !ok {
		t.Fatal("list is not in the hits")
	}
	if want := alone - 6.5*(1-math.Log(11)/math.Log(10001)); math.Abs(at-want) > 1e-9 {
		t.Fatalf("at the counts: score %v, want %v", at, want)
	}
	add("list item", wordCount, wordCount)
	add("pad", entityCount-wordCount+1, entityCount-wordCount+1)
	if past, _ := score(g.search("list", 4), list.Id); math.Abs(past-at) > 1e-9 {
		t.Fatalf("past the counts: score %v, want %v", past, at)
	}
}

// TestSearchRareLabelFirst: two things that the question names, each with
// a label of one word. Catalyst is a word of many entities and has eight
// links; Contour is rare. The rare one is first. Without the weight both
// get the same name part, and the links put Catalyst first.
func TestSearchRareLabelFirst(t *testing.T) {
	g := newGraph(t)
	catalyst := g.thing("Catalyst", "")
	g.link(catalyst, 8)
	for i := range 10 {
		g.thing(fmt.Sprintf("Catalyst part %d", i), "a part of the Catalyst cluster")
	}
	contour := g.thing("Contour", "")
	hits := g.search("Why does Contour restart on Catalyst?", 4)
	if hits[0].Id != contour.Id {
		t.Fatalf("want Contour first, got %+v", hits)
	}
	if _, ok := score(hits, catalyst.Id); !ok {
		t.Fatalf("Catalyst is not in %+v", hits)
	}
}

// TestSearchDocumentByFacts: the words of the question are in the facts
// of a document, not in its label or summary. The document is a hit, and
// it is before the things whose label is one common word of the question.
// A document whose facts have one word of the question is after them.
func TestSearchDocumentByFacts(t *testing.T) {
	g := newGraph(t)
	for _, l := range []string{"solid()", "Solid", "list"} {
		x := g.thing(l, "")
		g.link(x, 3)
	}
	for i := range 8 {
		g.thing(fmt.Sprintf("Solid list %d", i), "a list of solid parts")
	}
	doc, _ := g.document("Notes of the admin app", "What broke in the admin app.",
		[3]string{"input element", "loses", "focus on each keystroke"},
		[3]string{"For component", "rebuilds", "the rows when the array is new"})
	other, _ := g.document("Notes of the garden", "Beds and pots.", [3]string{"seed list", "has", "beans"})
	hits := g.search("solid input loses focus each keystroke in a list", 30)
	if hits[0].Id != doc.Id {
		t.Fatalf("want the document first, got %+v", hits)
	}
	for _, l := range []string{"solid()", "Solid", "list"} {
		x := g.thing(l, "")
		if s, ok := score(hits, x.Id); !ok || s >= hits[0].Score {
			t.Fatalf("%s: score %v, in the hits %v, want it after the document %v", l, s, ok, hits[0].Score)
		}
	}
	so, ok := score(hits, other.Id)
	if !ok {
		t.Fatalf("the document with one word is not in %+v", hits)
	}
	if s, _ := score(hits, g.thing("list", "").Id); so >= s {
		t.Fatalf("the document with one word (%v) is not after list (%v)", so, s)
	}
}

// TestSearchProcedureBySteps: a procedure whose steps have several words
// of the question is before a thing whose label is one common word.
func TestSearchProcedureBySteps(t *testing.T) {
	g := newGraph(t)
	port := g.thing("port", "")
	g.link(port, 3)
	for i := range 8 {
		g.thing(fmt.Sprintf("port %d", i), "a port in use")
	}
	p, err := g.st.PutProcedure(ctx, g.w, ProcedureInput{Name: "Dev Postgres: Ports", Goal: "Ports", Status: "active",
		Steps: "- tools.sh up fails when host port 5432 is already in use.\n- Set the host port 5433.", Owners: []string{alice}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := g.st.Search(ctx, g.w, SearchInput{Text: "tools.sh up fails: port already in use", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Hits) == 0 || r.Hits[0].Type != "procedure" || r.Hits[0].Id != p.Id {
		t.Fatalf("want the procedure first, got %+v", r.Hits)
	}
	if s, ok := score(r.Hits, port.Id); !ok || s >= r.Hits[0].Score {
		t.Fatalf("port: score %v, in the hits %v", s, ok)
	}
}

// TestDocumentFacts: the facts of a document that match the text, the
// fact with the rare word first, at most the limit. A fact of an other
// import, and a fact that does not match, are not there.
func TestDocumentFacts(t *testing.T) {
	g := newGraph(t)
	var facts [][3]string
	for i := range 6 {
		facts = append(facts, [3]string{fmt.Sprintf("service %d", i), "listens-on", fmt.Sprintf("port %d", 8000+i)})
	}
	facts = append(facts, [3]string{"Postgres", "listens-on", "host port 5433"}, [3]string{"Postgres", "version", "18"})
	doc, claims := g.document("Dev Postgres", "Ports of the dev setup.", facts...)
	_, others := g.document("Prod Postgres", "Ports of prod.", [3]string{"Postgres", "listens-on", "port 5433 in prod"})
	got, err := g.st.DocumentFacts(ctx, g.w, doc.Id, "Which port is 5433?", nil, false, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 7 || got[0].Id != claims[6].Id {
		t.Fatalf("want 7 facts with the 5433 fact first, got %d: %+v", len(got), got)
	}
	for _, c := range got {
		if c.Id == claims[7].Id || c.Id == others[0].Id {
			t.Fatalf("a fact that does not match, or of an other import: %+v", c)
		}
	}
	if got, err := g.st.DocumentFacts(ctx, g.w, doc.Id, "Which port is 5433?", nil, false, 3); err != nil || len(got) != 3 || got[0].Id != claims[6].Id {
		t.Fatalf("limit 3: %v %+v", err, got)
	}
}
