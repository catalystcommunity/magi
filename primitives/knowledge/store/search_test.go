package store

import (
	"fmt"
	"math"
	"slices"
	"strings"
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

// TestSearchLongDocument: the shape of the misses of a retrieval eval
// (2026-12-28). One long document has many facts with the common words of
// any question (go, fails, pod, after, list). The short documents answer
// the questions, and the rare words of the question are in their label or
// summary. The answer document is first for each question. Before the
// length norm, a document with many facts was first for each question.
func TestSearchLongDocument(t *testing.T) {
	g := newGraph(t)
	// Many things of the graph have the common words, so these words weigh
	// little. The repository studies of the graph also have things with the
	// words of the answers (helm, lib, authn).
	for _, w := range []string{"go", "pod", "list", "value", "fails", "set", "get", "string", "ready", "after", "unknown", "revision", "rollout", "loses", "helm", "lib"} {
		for i := range 6 {
			g.thing(fmt.Sprintf("%s %d", w, i), "")
		}
	}
	g.thing("authn middleware", "")
	g.thing("authn token", "")
	g.document("Go API + SolidJS Local Dev Flow", "Run the Go API and the SolidJS client on a laptop.",
		[3]string{"go run ./cmd/api", "starts", "the API after the database is ready"},
		[3]string{"go get", "fails", "with unknown revision when GOPROXY is off"},
		[3]string{"envoy", "is-not-used", "in local dev"},
		[3]string{"go test", "fails", "after a schema change until migrate runs"},
		[3]string{"dev pod", "is", "ready after the health check passes"},
		[3]string{"rollout of the dev pod", "takes", "about a minute"},
		[3]string{"vite", "serves", "the client on port 3000"},
		[3]string{"list view", "loses", "the scroll position after a reload"},
		[3]string{"env file", "sets", "the API URL as a string"},
		[3]string{"config values", "come-from", "a list of env files"},
		[3]string{"go mod tidy", "removes", "unused modules"},
		[3]string{"SolidJS store", "keeps", "the list of items"},
		[3]string{"air", "restarts", "the go server after each save"},
		[3]string{"docker compose", "starts", "postgres and the API pod"},
		[3]string{"API", "returns", "a 503 until the migrations finish"},
		[3]string{"make dev", "fails", "with an unknown target on old make"},
		[3]string{"git describe", "gives", "the revision of the build"},
		[3]string{"form input", "loses", "focus when the list changes"},
		[3]string{"cookie", "has", "the session string"},
		[3]string{"seed script", "inserts", "a list of test values"},
		[3]string{"proxy of vite", "sends", "/api to the go server"},
		[3]string{"lint", "fails", "on unused values"},
		[3]string{"build", "embeds", "the client after vite build"},
		[3]string{"go vet", "runs", "before each commit"},
		[3]string{"pod logs", "show", "the request list"},
		[3]string{"module path", "is", "the repository path"})
	g.document("LinkKeys device enrollment: server side", "The server side of device enrollment in Go.",
		[3]string{"enroll handler", "fails", "with an unknown device key"},
		[3]string{"go get of the private module", "fails", "with unknown revision"},
		[3]string{"device key", "has", "a revision number"},
		[3]string{"go server", "stores", "keys after the check"},
		[3]string{"enroll token", "is", "a random string"},
		[3]string{"key list", "gets", "new values after each enrollment"},
		[3]string{"enroll page", "shows", "a QR code"},
		[3]string{"QR code", "has", "the server URL and the token"},
		[3]string{"device", "sends", "its public key after the scan"},
		[3]string{"server", "checks", "the token age"},
		[3]string{"old token", "fails", "after ten minutes"},
		[3]string{"go test of enroll", "uses", "a fake clock"},
		[3]string{"enroll table", "has", "a unique key column"},
		[3]string{"second enroll", "gets", "a conflict error"})
	g.document("Ichoi SQLite database is locked", "SQLite gives database is locked under load.",
		[3]string{"go sqlite driver", "fails", "with database is locked"},
		[3]string{"busy timeout", "set-to", "5000 ms"},
		[3]string{"writer", "gets", "an unknown error after a long transaction"})
	g.document("LinkKeys CI layout", "The list of the CI jobs of LinkKeys, their values, and the Helm deploy.",
		[3]string{"CI job list", "has", "lint, test, and build"},
		[3]string{"build job", "sets", "a version string"},
		[3]string{"test job", "loses", "the cache after a rollout of runners"},
		[3]string{"matrix", "values", "go 1.24 and go 1.25"},
		[3]string{"release job", "gets", "the tag list"},
		[3]string{"deploy job", "runs", "helm upgrade with --set values"},
		[3]string{"lint job", "fails", "on a list of unused values"},
		[3]string{"runner labels", "are", "a comma list"},
		[3]string{"cache key", "is", "a string of the go.sum hash"},
		[3]string{"e2e job", "starts", "a kind cluster"},
		[3]string{"kind cluster", "gets", "the images after the build"},
		[3]string{"nightly job", "runs", "the long tests"},
		[3]string{"artifacts", "keep", "the test logs for a week"})
	contour, _ := g.document("Catalyst cluster: Contour OOM stops route updates", "Contour runs out of memory and Envoy keeps old routes.",
		[3]string{"Envoy", "returns", "503 for the new pods"},
		[3]string{"Contour", "was", "OOMKilled at 256Mi"},
		[3]string{"Contour", "stops", "route updates to Envoy"})
	module, _ := g.document("Magi rebuild (2026-10-27): Go module gotchas", "Gotchas of lib/authn and go.mod in the rebuild.",
		[3]string{"lib/authn", "needs", "a tag before other modules use it"},
		[3]string{"go.mod", "has", "replace lines for local modules"},
		[3]string{"pseudo-version v0.0.0", "is", "not a real tag"})
	helm, _ := g.document("Helm --set and --set-string split on commas", "Why a Helm value with commas breaks.",
		[3]string{"comma list", "needs", "escaped commas"},
		[3]string{"--set-json", "keeps", "a list as one value"})
	cases := []struct {
		question string
		answer   api.Entity
	}{
		{"503 from envoy after a rollout but the pod is ready", contour},
		{"go get fails unknown revision lib/authn v0.0.0", module},
		{"helm set-string with a comma list loses values?", helm},
	}
	for _, c := range cases {
		r, err := g.st.Search(ctx, g.w, SearchInput{Text: c.question, Types: []string{"entity"}, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Hits) == 0 {
			t.Fatalf("%q: no hits", c.question)
		}
		labels := map[string]string{}
		for _, e := range r.Entities {
			labels[e.Id] = e.Label
		}
		var top []string
		for _, h := range r.Hits[:min(4, len(r.Hits))] {
			top = append(top, fmt.Sprintf("%s (%.1f)", labels[h.Id], h.Score))
		}
		t.Logf("%q: %s", c.question, strings.Join(top, ", "))
		if r.Hits[0].Id != c.answer.Id {
			t.Errorf("%q: want %q first, got %s", c.question, c.answer.Label, strings.Join(top, ", "))
		}
	}
}

// birdFacts are n facts of 3 lexemes each ("owl eats seeds") without the
// word zebra, for the length of a document.
func birdFacts(n int) [][3]string {
	var out [][3]string
	for _, b := range []string{"owl", "jay", "emu", "auk", "ibis", "kea", "rail", "tern", "swan"}[:n] {
		out = append(out, [3]string{b, "eats", "seeds"})
	}
	return out
}

// TestSearchDocumentWordOnce: a word counts one time in each document. Two
// documents of the same length (4 + 3 x 3 lexemes) have zebra in one fact
// and in three facts. They get the same score.
func TestSearchDocumentWordOnce(t *testing.T) {
	g := newGraph(t)
	one, _ := g.document("Notes ash", "Birds.", append([][3]string{{"crow", "eats", "zebra"}}, birdFacts(2)...)...)
	three, _ := g.document("Notes elm", "Birds.", [3]string{"lark", "eats", "zebra"}, [3]string{"kite", "eats", "zebra"}, [3]string{"rook", "eats", "zebra"})
	hits := g.search("zebra", 10)
	so, ok1 := score(hits, one.Id)
	st, ok3 := score(hits, three.Id)
	if !ok1 || !ok3 || so <= 0 {
		t.Fatalf("want both documents with a score, got %+v", hits)
	}
	if math.Abs(so-st) > 1e-9 {
		t.Fatalf("zebra in one fact: %v, in three facts: %v, want the same score", so, st)
	}
}

// TestSearchDocumentFieldWeight: a word of the summary weighs more than
// the same word in one fact. Both documents have the length 5 + 3, the
// mean length, so g is 1 for the fact and 3 x 2.2 / (3 + 1.2) = 11/7 for
// the summary. The summary also adds the description part (1.5) and
// ts_rank.
func TestSearchDocumentFieldWeight(t *testing.T) {
	g := newGraph(t)
	inSummary, _ := g.document("Notes ash", "Zebra herds.", [3]string{"crow", "eats", "plum"})
	inFact, _ := g.document("Notes elm", "Lark herds.", [3]string{"mole", "eats", "zebra"})
	hits := g.search("zebra", 10)
	ss, ok1 := score(hits, inSummary.Id)
	sf, ok2 := score(hits, inFact.Id)
	if !ok1 || !ok2 || sf <= 0 {
		t.Fatalf("want both documents with a score, got %+v", hits)
	}
	var rank float64
	if err := g.st.DB.QueryRow(ctx, `SELECT ts_rank(search, to_tsquery('english', 'zebra:*')) FROM entities WHERE id = $1`, inSummary.Id).Scan(&rank); err != nil {
		t.Fatal(err)
	}
	if got := (ss - rank - 1.5) / sf; math.Abs(got-11.0/7) > 1e-9 {
		t.Fatalf("summary %v (rank %v), fact %v: document part ratio %v, want 11/7", ss, rank, sf, got)
	}
}

// TestSearchDocumentLengthNorm: two documents with zebra in one fact. The
// short one has the length 4 + 3 = 7, the long one 4 + 10 x 3 = 34, and
// the mean is 20.5. g = 2.2 / (1 + 1.2 (0.25 + 0.75 L / 20.5)), and the
// scores are only the document part, so their ratio is the ratio of g.
func TestSearchDocumentLengthNorm(t *testing.T) {
	g := newGraph(t)
	short, _ := g.document("Notes ash", "Birds.", [3]string{"crow", "eats", "zebra"})
	long, _ := g.document("Notes elm", "Birds.", append([][3]string{{"mole", "eats", "zebra"}}, birdFacts(9)...)...)
	hits := g.search("zebra", 10)
	ss, ok1 := score(hits, short.Id)
	sl, ok2 := score(hits, long.Id)
	if !ok1 || !ok2 || sl <= 0 {
		t.Fatalf("want both documents with a score, got %+v", hits)
	}
	gs := 2.2 / (1 + 1.2*(0.25+0.75*7/20.5))
	gl := 2.2 / (1 + 1.2*(0.25+0.75*34/20.5))
	if got := ss / sl; math.Abs(got-gs/gl) > 1e-9 {
		t.Fatalf("short %v, long %v: ratio %v, want %v", ss, sl, got, gs/gl)
	}
}

// TestSearchDocumentMeanVisible: the mean length counts only the documents
// that the caller can read. A long document of an other person does not
// change the score of a document of alice. The same long document of
// alice changes it.
func TestSearchDocumentMeanVisible(t *testing.T) {
	g := newGraph(t)
	doc, _ := g.document("Notes ash", "Birds.", [3]string{"crow", "eats", "zebra"})
	alone, ok := score(g.search("zebra", 10), doc.Id)
	if !ok {
		t.Fatal("the document is not in the hits")
	}
	other, facts := g.document("Notes elm", "Birds.", append([][3]string{{"mole", "eats", "zebra"}}, birdFacts(9)...)...)
	ids := []string{other.Id}
	var claims []string
	for _, c := range facts {
		ids = append(ids, c.Subject)
		claims = append(claims, c.Id)
	}
	const bob = "user:bob@example.local"
	if _, err := g.st.DB.Exec(ctx, `UPDATE entities SET owners = ARRAY[$2] WHERE id = ANY($1)`, ids, bob); err != nil {
		t.Fatal(err)
	}
	if _, err := g.st.DB.Exec(ctx, `UPDATE claims SET owners = ARRAY[$2] WHERE id = ANY($1)`, claims, bob); err != nil {
		t.Fatal(err)
	}
	hits := g.search("zebra", 10)
	if _, ok := score(hits, other.Id); ok {
		t.Fatalf("the document of bob is in the hits of alice: %+v", hits)
	}
	if got, _ := score(hits, doc.Id); math.Abs(got-alone) > 1e-9 {
		t.Fatalf("with the document of bob: score %v, want %v", got, alone)
	}
	if _, err := g.st.DB.Exec(ctx, `UPDATE entities SET owners = ARRAY[$2] WHERE id = ANY($1)`, ids, alice); err != nil {
		t.Fatal(err)
	}
	if _, err := g.st.DB.Exec(ctx, `UPDATE claims SET owners = ARRAY[$2] WHERE id = ANY($1)`, claims, alice); err != nil {
		t.Fatal(err)
	}
	if got, _ := score(g.search("zebra", 10), doc.Id); got <= alone {
		t.Fatalf("with a long document of alice: score %v, want more than %v", got, alone)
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

// TestSearchProcedureLengthNorm: two procedures have the words of the
// question once in their steps. The short one is first: the long one has
// many more steps. Before the length norm they got the same score.
func TestSearchProcedureLengthNorm(t *testing.T) {
	g := newGraph(t)
	put := func(name, steps string) api.Procedure {
		t.Helper()
		p, err := g.st.PutProcedure(ctx, g.w, ProcedureInput{Name: name, Goal: "Birds", Status: "active", Steps: steps, Owners: []string{alice}})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	short := put("Feed ash", "- Give the zebra hay.")
	long := put("Feed elm", "- Give the zebra hay.\n- Fill the owl bowl.\n- Clean the jay cage.\n- Weigh the emu.\n- Count the auk eggs.\n- Wash the ibis pond.")
	r, err := g.st.Search(ctx, g.w, SearchInput{Text: "zebra hay", Types: []string{"procedure"}, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	ss, ok1 := score(r.Hits, short.Id)
	sl, ok2 := score(r.Hits, long.Id)
	if !ok1 || !ok2 || ss <= sl {
		t.Fatalf("short %v (%v), long %v (%v): want the short procedure first", ss, ok1, sl, ok2)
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
