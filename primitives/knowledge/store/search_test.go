package store

import (
	"fmt"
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
