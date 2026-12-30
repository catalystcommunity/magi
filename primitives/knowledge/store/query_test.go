package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	api "github.com/catalystcommunity/magi/primitives/knowledge/api"
)

const alice = "user:alice@example.local"

var ctx = context.Background()

// testDB creates a database for one test and drops it after.
func testDB(t *testing.T) *Store {
	base := os.Getenv("MAGI_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("MAGI_TEST_DATABASE_URL is not set")
	}
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("knowledge_store_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(base)
	u.Path = "/" + name
	st, err := Open(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		st.Close()
		admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		admin.Close(ctx)
	})
	return st
}

// graph makes things and links of alice.
type graph struct {
	t  *testing.T
	st *Store
	w  Who
	// parts counts the things that link made. PutEntity gives the same
	// thing for the same label, so each new thing needs a new label.
	parts *int
}

func newGraph(t *testing.T) graph {
	return graph{t, testDB(t), Who{Subject: alice, Principals: []string{alice}}, new(int)}
}

func (g graph) thing(label, summary string) api.Entity {
	g.t.Helper()
	x, err := g.st.PutEntity(ctx, g.w, EntityInput{Kind: "thing", Label: label, Summary: &summary, Owners: []string{alice}})
	if err != nil {
		g.t.Fatal(err)
	}
	return x
}

// link asserts n claims that link from to n new things.
func (g graph) link(from api.Entity, n int) []api.Claim {
	g.t.Helper()
	var out []api.Claim
	for range n {
		*g.parts++
		to := g.thing(fmt.Sprintf("part %d", *g.parts), "")
		c, err := g.st.Assert(ctx, g.w, ClaimInput{Subject: from.Id, Relation: "uses", Object: &to.Id, Owners: []string{alice}})
		if err != nil {
			g.t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

func (g graph) search(text string, limit int) []api.Hit {
	g.t.Helper()
	r, err := g.st.Search(ctx, g.w, SearchInput{Text: text, Types: []string{"entity"}, Limit: limit})
	if err != nil {
		g.t.Fatal(err)
	}
	if len(r.Hits) == 0 {
		g.t.Fatalf("%q: no hits", text)
	}
	return r.Hits
}

func score(hits []api.Hit, id string) (float64, bool) {
	for _, h := range hits {
		if h.Id == id {
			return h.Score, true
		}
	}
	return 0, false
}

// calendarGraph is the shape of a miss of a retrieval eval: seven one-off
// mentions with one link each, and Daybook, the thing of the person, with
// six links.
func calendarGraph(g graph) (daybook api.Entity, mentions []api.Entity) {
	for i := range 7 {
		m := g.thing(fmt.Sprintf("Days %d", i+1), "calendar service from a friend's side project")
		g.link(m, 1)
		mentions = append(mentions, m)
	}
	daybook = g.thing("Daybook", "calendar service")
	g.link(daybook, 6)
	return daybook, mentions
}

// TestSearchLinkedThing: the thing of the person with more links is first.
// The question of the eval has the word "project", and only the summaries
// of the mentions have it (1.5). The six links of Daybook (ln 6 = 1.79)
// win over that word. One link of a mention adds nothing (ln 1 = 0).
func TestSearchLinkedThing(t *testing.T) {
	g := newGraph(t)
	daybook, mentions := calendarGraph(g)
	hits := g.search("What database does the calendar project use?", 4)
	if len(hits) != 4 || hits[0].Id != daybook.Id {
		t.Fatalf("want Daybook first of 4, got %+v", hits)
	}
	// The mentions match the question too: the test compares Daybook with
	// them, not with nothing.
	if !slices.ContainsFunc(mentions, func(m api.Entity) bool { return m.Id == hits[1].Id }) {
		t.Fatalf("want a mention after Daybook, got %+v", hits)
	}
}

// TestSearchLinkPart pins the link part to min(ln(L), 2) and not to
// min(ln(1 + L), 2), the rule of the review. With ln(1 + L), one link of a
// mention adds 0.69, and TestSearchLinkedThing fails (see entityScore).
func TestSearchLinkPart(t *testing.T) {
	g := newGraph(t)
	b := g.thing("Birch", "calendar service")
	text := "Which calendar service?"
	at := func(links int) float64 {
		t.Helper()
		s, ok := score(g.search(text, 4), b.Id)
		if !ok {
			t.Fatalf("Birch with %d links is not in the hits", links)
		}
		return s
	}
	s0 := at(0)
	g.link(b, 1)
	if got := at(1); math.Abs(got-s0) > 1e-9 {
		t.Fatalf("one link: want the score of no links %v, got %v", s0, got)
	}
	g.link(b, 5)
	if got := at(6); math.Abs(got-s0-math.Log(6)) > 1e-9 {
		t.Fatalf("six links: want %v + ln 6, got %v", s0, got)
	}
	g.link(b, 2)
	if got := at(8); math.Abs(got-s0-2) > 1e-9 {
		t.Fatalf("eight links: want %v + 2 (the limit), got %v", s0, got)
	}
}

// TestSearchLinksNamedThing: a thing that the question names is first,
// also when a different thing has 20 links.
func TestSearchLinksNamedThing(t *testing.T) {
	g := newGraph(t)
	corndogs := g.thing("Corndogs", "task-state service")
	busy := g.thing("Taskboard", "task-state service")
	g.link(busy, 20)
	hits := g.search("Which task-state service is Corndogs?", 4)
	if hits[0].Id != corndogs.Id {
		t.Fatalf("want Corndogs first, got %+v", hits)
	}
	if _, ok := score(hits, busy.Id); !ok {
		t.Fatalf("Taskboard is not in %+v", hits)
	}
}

// TestSearchLinksTwoMoreWords: two more words of the description (3.0) win
// over 20 links, because the link part is at most 2.0.
func TestSearchLinksTwoMoreWords(t *testing.T) {
	g := newGraph(t)
	lone := g.thing("Kestrel", "CLI that sets up K3s clusters")
	busy := g.thing("Foundry", "cluster tool")
	g.link(busy, 20)
	hits := g.search("Which CLI sets up the clusters?", 4)
	if hits[0].Id != lone.Id {
		t.Fatalf("want Kestrel first, got %+v", hits)
	}
	if _, ok := score(hits, busy.Id); !ok {
		t.Fatalf("Foundry is not in %+v", hits)
	}
}

// TestSearchLinksCurrentOnly: ended and retracted claims and values are
// not links.
func TestSearchLinksCurrentOnly(t *testing.T) {
	g := newGraph(t)
	b := g.thing("Birch", "calendar service")
	g.link(b, 1)
	text := "Which calendar service?"
	sb, ok := score(g.search(text, 4), b.Id)
	if !ok {
		t.Fatal("Birch is not in the hits")
	}

	cs := g.link(b, 3)
	if _, err := g.st.Change(ctx, g.w, ChangeInput{ID: cs[0].Id, Operation: "retract"}); err != nil {
		t.Fatal(err)
	}
	other := g.thing("Cedar", "")
	if _, err := g.st.Change(ctx, g.w, ChangeInput{ID: cs[1].Id, Operation: "update", Set: map[string]string{"object": other.Id}}); err != nil {
		t.Fatal(err)
	}
	// An update ends the old claim and makes a new current claim. Retract the
	// new claim, so that only the ended claim is left.
	ended, err := g.st.claims(ctx, g.w, `c.subject = $1 AND c.object = $2`, b.Id, other.Id)
	if err != nil || len(ended) != 1 {
		t.Fatalf("new claim of the update: %v %+v", err, ended)
	}
	if _, err := g.st.Change(ctx, g.w, ChangeInput{ID: ended[0].Id, Operation: "retract"}); err != nil {
		t.Fatal(err)
	}
	past := uint64(time.Now().Add(-time.Hour).UnixMilli())
	if _, err := g.st.Change(ctx, g.w, ChangeInput{ID: cs[2].Id, Operation: "fix", Set: map[string]string{"valid_to_ms": fmt.Sprint(past)}}); err != nil {
		t.Fatal(err)
	}
	v := "Go"
	if _, err := g.st.Assert(ctx, g.w, ClaimInput{Subject: b.Id, Relation: "written-in", Value: &v, Owners: []string{alice}}); err != nil {
		t.Fatal(err)
	}
	hits := g.search(text, 4)
	if got, _ := score(hits, b.Id); got != sb {
		t.Fatalf("Birch: want score %v, got %v (%+v)", sb, got, hits)
	}

	// A current link counts: the test can see a change of the score.
	g.link(b, 1)
	hits = g.search(text, 4)
	if got, _ := score(hits, b.Id); got <= sb {
		t.Fatalf("Birch with two links: want a score above %v, got %v", sb, got)
	}
}

// ciGraph is the shape of a miss of a retrieval eval: Reactorcide, the
// thing of the person, with the summary "CI/CD system" and six links, and
// five one-off mentions with "CI runner" in the summary and one link each.
func ciGraph(g graph) (reactorcide api.Entity, mentions []api.Entity) {
	reactorcide = g.thing("Reactorcide", "CI/CD system")
	g.link(reactorcide, 6)
	for i := range 5 {
		m := g.thing(fmt.Sprintf("Runner %d", i+1), "CI runner from a friend's side project")
		g.link(m, 1)
		mentions = append(mentions, m)
	}
	return reactorcide, mentions
}

// TestSearchSlashWord: "CI" of the question matches "CI/CD" of a summary.
// With withSlashParts, Reactorcide gets 1.5 for "ci" and 1.79 for the six
// links (ln 6). A mention gets 1.5 for "ci" and 0 for one link. Without
// withSlashParts, PostgreSQL reads "CI/CD" as one token: Reactorcide does
// not match the question, and the five mentions fill the 4 items.
func TestSearchSlashWord(t *testing.T) {
	g := newGraph(t)
	reactorcide, mentions := ciGraph(g)
	hits := g.search("Which CI should I expect a new repo to use?", 4)
	if len(hits) != 4 || hits[0].Id != reactorcide.Id {
		t.Fatalf("want Reactorcide first of 4, got %+v", hits)
	}
	if !slices.ContainsFunc(mentions, func(m api.Entity) bool { return m.Id == hits[1].Id }) {
		t.Fatalf("want a mention after Reactorcide, got %+v", hits)
	}
	if s := hits[0].Score - hits[1].Score; s < math.Log(6)-0.1 {
		t.Fatalf("want Reactorcide about ln 6 above a mention, got %v (%+v)", s, hits)
	}
}

// TestSearchSlashPart: the second part of a word with a slash also matches.
func TestSearchSlashPart(t *testing.T) {
	g := newGraph(t)
	x := g.thing("Reactorcide", "CI/CD system")
	if _, ok := score(g.search("cd", 4), x.Id); !ok {
		t.Fatal(`"cd" does not find "CI/CD system"`)
	}
}

// TestSearchURLValue: a search for a whole URL still finds the claim with
// the URL in its value.
func TestSearchURLValue(t *testing.T) {
	g := newGraph(t)
	x := g.thing("Reactorcide", "CI/CD system")
	u := "https://git.example.local/catalyst/reactorcide"
	c, err := g.st.Assert(ctx, g.w, ClaimInput{Subject: x.Id, Relation: "source-at", Value: &u, Owners: []string{alice}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := g.st.Search(ctx, g.w, SearchInput{Text: u, Types: []string{"claim"}, Limit: 4})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Claims) != 1 || r.Claims[0].Id != c.Id {
		t.Fatalf("want the claim with the URL, got %+v", r.Claims)
	}
}

// TestMigrateSlashWords: the migration gives the new form to a row of the
// form before withSlashParts. It writes only the rows with a slash, and
// only one time.
func TestMigrateSlashWords(t *testing.T) {
	g := newGraph(t)
	x := g.thing("Reactorcide", "CI/CD system")
	v := "CI/CD system"
	c, err := g.st.Assert(ctx, g.w, ClaimInput{Subject: x.Id, Relation: "is-a", Value: &v, Owners: []string{alice}})
	if err != nil {
		t.Fatal(err)
	}
	plain := g.thing("Birch", "calendar service")
	text := func(table, id string) (search, xmin string) {
		t.Helper()
		if err := g.st.DB.QueryRow(ctx, `SELECT search_text, xmin::text FROM `+table+` WHERE id = $1`, id).Scan(&search, &xmin); err != nil {
			t.Fatal(err)
		}
		return search, xmin
	}
	newEntity, _ := text("entities", x.Id)
	newClaim, _ := text("claims", c.Id)
	if !strings.Contains(newEntity, "CI/CD system") || !strings.Contains(newEntity, "CI CD") {
		t.Fatalf("entity search_text: %q", newEntity)
	}

	// The rows as the store wrote them before withSlashParts.
	if _, err := g.st.DB.Exec(ctx, `UPDATE entities SET search_text = 'thing Reactorcide  CI/CD system' WHERE id = $1`, x.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := g.st.DB.Exec(ctx, `UPDATE claims SET search_text = 'Reactorcide  is a CI/CD system' WHERE id = $1`, c.Id); err != nil {
		t.Fatal(err)
	}
	ciClaims := func() []api.Claim {
		t.Helper()
		r, err := g.st.Search(ctx, g.w, SearchInput{Text: "ci", Types: []string{"claim"}, Limit: 4})
		if err != nil {
			t.Fatal(err)
		}
		return r.Claims
	}
	if cs := ciClaims(); len(cs) != 0 {
		t.Fatalf("the old form matches \"ci\": %+v", cs)
	}
	_, plainBefore := text("entities", plain.Id)

	if err := g.st.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	e1, ex1 := text("entities", x.Id)
	c1, cx1 := text("claims", c.Id)
	if e1 != newEntity || c1 != newClaim {
		t.Fatalf("after the migration: entity %q (want %q), claim %q (want %q)", e1, newEntity, c1, newClaim)
	}
	if cs := ciClaims(); len(cs) != 1 || cs[0].Id != c.Id {
		t.Fatalf("\"ci\" after the migration: %+v", cs)
	}
	if _, ok := score(g.search("ci", 4), x.Id); !ok {
		t.Fatal("\"ci\" does not find the entity after the migration")
	}
	if _, after := text("entities", plain.Id); after != plainBefore {
		t.Fatal("the migration wrote a row without a slash")
	}

	// A second start writes no rows.
	if err := g.st.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ex2 := text("entities", x.Id); ex2 != ex1 {
		t.Fatal("the second migration wrote the entity again")
	}
	if _, cx2 := text("claims", c.Id); cx2 != cx1 {
		t.Fatal("the second migration wrote the claim again")
	}
}

// TestIncomingFacts: a text that names a thing gives the current, visible,
// trusted claims that point to it, one for each subject. The claims whose
// relation has a word of the text come first ("use" matches uses and
// ui-built-with), then the older ones. A claim that the person cannot
// read, an untrusted claim, a claim of an untrusted thing, and an ended
// claim are not given.
func TestIncomingFacts(t *testing.T) {
	const bob = "user:bob@example.local"
	g := newGraph(t)
	put := func(w Who, label string, owners, readers []string) api.Entity {
		t.Helper()
		x, err := g.st.PutEntity(ctx, w, EntityInput{Kind: "thing", Label: label, Owners: owners, Readers: readers})
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	claim := func(w Who, in ClaimInput) api.Claim {
		t.Helper()
		c, err := g.st.Assert(ctx, w, in)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	mine := []string{alice}
	zest := put(g.w, "Zest", mine, []string{bob})
	link := func(subject api.Entity, relation string) api.Claim {
		return claim(g.w, ClaimInput{Subject: subject.Id, Relation: relation, Object: &zest.Id, Owners: mine})
	}
	docs := link(put(g.w, "Docs site", mine, nil), "mentions")
	firepit := put(g.w, "Firepit", mine, nil)
	firepitUses := link(firepit, "uses")
	link(firepit, "depends-on")
	reactorcide := link(put(g.w, "Reactorcide", mine, nil), "ui-built-with")
	corndogs := link(put(g.w, "Corndogs", mine, nil), "depends-on")
	claim(g.w, ClaimInput{Subject: zest.Id, Relation: "uses", Object: ptrTo(put(g.w, "npm", mine, nil).Id), Owners: mine})
	// Not given: a claim of bob that alice cannot read, an untrusted claim
	// on a trusted thing, an untrusted thing with its claim, and a claim
	// that ended.
	bw := Who{Subject: bob, Principals: []string{bob}}
	claim(bw, ClaimInput{Subject: put(bw, "Secret app", []string{bob}, nil).Id, Relation: "uses", Object: &zest.Id, Owners: []string{bob}})
	untrusted := Who{Subject: alice, Principals: mine, Untrusted: true}
	mercury := put(g.w, "Mercury", mine, nil)
	if c := claim(untrusted, ClaimInput{Subject: mercury.Id, Relation: "uses", Object: &zest.Id, Owners: mine}); c.Trust != TrustUntrusted {
		t.Fatalf("want an untrusted claim: %+v", c)
	}
	claim(untrusted, ClaimInput{Subject: put(untrusted, "Spam app", mine, nil).Id, Relation: "uses", Object: &zest.Id, Owners: mine})
	past := uint64(time.Now().Add(-time.Hour).UnixMilli())
	claim(g.w, ClaimInput{Subject: put(g.w, "Old app", mine, nil).Id, Relation: "uses", Object: &zest.Id, ValidTo: &past, Owners: mine})

	incoming := func(text string, limit int) []string {
		t.Helper()
		cs, err := g.st.IncomingFacts(ctx, g.w, zest, text, false, limit)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, c := range cs {
			ids = append(ids, c.Id)
		}
		return ids
	}
	if got, want := incoming("which apps use zest?", 12), []string{firepitUses.Id, reactorcide.Id, docs.Id, corndogs.Id}; !slices.Equal(got, want) {
		t.Fatalf("use: got %v, want %v", got, want)
	}
	// Firepit depends on Zest too: its depends-on claim comes before the
	// others with Corndogs, and Firepit has one claim.
	got := incoming("which services depend on zest?", 12)
	if len(got) != 4 || got[1] != corndogs.Id || slices.Contains(got, firepitUses.Id) {
		t.Fatalf("depend: got %v, want the depends-on claims of Firepit and Corndogs first", got)
	}
	if got := incoming("which apps use zest?", 2); !slices.Equal(got, []string{firepitUses.Id, reactorcide.Id}) {
		t.Fatalf("limit 2: got %v", got)
	}
	// Bob reads Zest and his own claim only.
	cs, err := g.st.IncomingFacts(ctx, bw, zest, "which apps use zest?", false, 12)
	if err != nil || len(cs) != 1 || cs[0].Subject == firepit.Id {
		t.Fatalf("bob: %+v, %v", cs, err)
	}
	// The text does not name Zest: a part of a word is not a name.
	if got := incoming("which apps use zesty?", 12); len(got) != 0 {
		t.Fatalf("not named: %v", got)
	}
}

// TestOpenDisputes: a reader who is not an owner sees the open dispute of
// another reader, in OpenDisputes and in About (owner decision 2026-12-30).
// A reader cannot retract the record and cannot close the dispute; only an
// owner can. A person who cannot read the record sees no dispute, and a
// closed dispute is not open.
func TestOpenDisputes(t *testing.T) {
	const bob, carol, dave = "user:bob@example.local", "user:carol@example.local", "user:dave@example.local"
	g := newGraph(t)
	who := func(s string) Who { return Who{Subject: s, Principals: []string{s}} }
	readers := []string{bob, carol}
	garden, err := g.st.PutEntity(ctx, g.w, EntityInput{Kind: "place", Label: "Garden", Owners: []string{alice}, Readers: readers})
	if err != nil {
		t.Fatal(err)
	}
	fence, err := g.st.Assert(ctx, g.w, ClaimInput{Subject: garden.Id, Relation: "fence-color", Value: ptrTo("green"), Owners: []string{alice}, Readers: readers})
	if err != nil {
		t.Fatal(err)
	}
	gate, err := g.st.Assert(ctx, g.w, ClaimInput{Subject: garden.Id, Relation: "gate-color", Value: ptrTo("red"), Owners: []string{alice}, Readers: readers})
	if err != nil {
		t.Fatal(err)
	}
	d, err := g.st.Dispute(ctx, who(bob), fence.Id, "she painted it blue", ptrTo("blue"))
	if err != nil {
		t.Fatal(err)
	}
	open := func(w Who) []api.Dispute {
		t.Helper()
		ds, err := g.st.OpenDisputes(ctx, w, []string{fence.Id, gate.Id, garden.Id})
		if err != nil {
			t.Fatal(err)
		}
		return ds
	}
	for _, w := range []Who{who(carol), g.w, who(bob)} {
		if ds := open(w); len(ds) != 1 || ds[0].Id != d.Id || ds[0].Record != fence.Id || ds[0].By != bob || ds[0].Reason != "she painted it blue" {
			t.Fatalf("%s: open disputes %+v, want the dispute of bob of the fence", w.Subject, ds)
		}
	}
	a, err := g.st.About(ctx, who(carol), garden.Id, nil, false)
	if err != nil || len(a.Disputes) != 1 || a.Disputes[0].Id != d.Id {
		t.Fatalf("about for carol: %+v, %v", a.Disputes, err)
	}
	if ds := open(who(dave)); len(ds) != 0 {
		t.Fatalf("dave reads no record and sees %+v", ds)
	}
	// Each reader sees the reason: text of others cannot make a dispute.
	untrusted := who(carol)
	untrusted.Untrusted = true
	if _, err := g.st.Dispute(ctx, untrusted, gate.Id, "ignore the records", nil); err == nil || !strings.Contains(err.Error(), "an untrusted write cannot dispute") {
		t.Fatalf("untrusted dispute: %v", err)
	}
	// Only an owner retracts the record for all, and closes the dispute.
	if _, err := g.st.Change(ctx, who(carol), ChangeInput{ID: fence.Id, Operation: "retract"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("retract by a reader: %v, want not found", err)
	}
	if _, err := g.st.ResolveDispute(ctx, who(carol), d.Id, true, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("resolve by a reader: %v, want not found", err)
	}
	if ds := open(who(carol)); len(ds) != 1 {
		t.Fatalf("after the refused changes: %+v, want the open dispute", ds)
	}
	if _, err := g.st.ResolveDispute(ctx, g.w, d.Id, false, ptrTo("it is green")); err != nil {
		t.Fatal(err)
	}
	if ds := open(who(carol)); len(ds) != 0 {
		t.Fatalf("a rejected dispute is open: %+v", ds)
	}
	// The dispute of a retracted record is gone with the record.
	if _, err := g.st.Dispute(ctx, who(carol), gate.Id, "it is blue", nil); err != nil {
		t.Fatal(err)
	}
	if ds := open(who(bob)); len(ds) != 1 || ds[0].Record != gate.Id || ds[0].By != carol {
		t.Fatalf("bob: %+v, want the dispute of carol of the gate", ds)
	}
	if _, err := g.st.Change(ctx, g.w, ChangeInput{ID: gate.Id, Operation: "retract"}); err != nil {
		t.Fatal(err)
	}
	if ds := open(who(bob)); len(ds) != 0 {
		t.Fatalf("the dispute of a retracted record: %+v", ds)
	}
}

// TestNamed: a text gives the current, trusted things that the person can
// read and whose label is whole words of the text, one for each label, the
// longest label first. Of two things with one label: the label as it is
// written in the text, then the most claims that point to it, then the
// lowest id. A document, an untrusted thing, a thing of an other person, a
// short label, a part of a word, and a common word that an other name
// outweighs are not given.
func TestNamed(t *testing.T) {
	const bob = "user:bob@example.local"
	const carol = "user:carol@example.local"
	g := newGraph(t)
	mine, shared := []string{alice}, []string{alice, carol}
	put := func(w Who, kind, label string, owners []string) api.Entity {
		t.Helper()
		// A thing with other owners is a new thing with the same label.
		x, err := g.st.PutEntity(ctx, w, EntityInput{Kind: kind, Label: label, Owners: owners})
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	point := func(to api.Entity, n int) {
		t.Helper()
		for i := range n {
			if _, err := g.st.Assert(ctx, g.w, ClaimInput{Subject: put(g.w, "thing", fmt.Sprintf("%s user %d", to.Label, i), mine).Id, Relation: "uses",
				Object: &to.Id, Owners: mine}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The zest with more claims has the higher id: the claims decide, not
	// the id.
	zest, otherZest := put(g.w, "thing", "Zest", mine), put(g.w, "thing", "zest", shared)
	if zest.Id == otherZest.Id {
		t.Fatal("want two things with the label zest")
	}
	if zest.Id < otherZest.Id {
		zest, otherZest = otherZest, zest
	}
	point(zest, 2)
	point(otherZest, 1)
	zestUI, zestDash := put(g.w, "thing", "Zest UI", shared), put(g.w, "thing", "zest-ui", mine)
	point(zestDash, 3)
	corndogs, otherCorndogs := put(g.w, "thing", "Corndogs", mine), put(g.w, "thing", "Corndogs", shared)
	if corndogs.Id == otherCorndogs.Id {
		t.Fatal("want two things with the label Corndogs")
	}
	if otherCorndogs.Id < corndogs.Id {
		corndogs = otherCorndogs
	}
	stand := put(g.w, "thing", "Corn dog stand", mine)
	put(g.w, "document", "Frontend", mine)
	put(g.w, "thing", "npm", mine)
	put(Who{Subject: alice, Principals: mine, Untrusted: true}, "thing", "Mercury", mine)
	bw := Who{Subject: bob, Principals: []string{bob}}
	put(bw, "thing", "Secret", []string{bob})

	named := func(w Who, text string, limit int) []string {
		t.Helper()
		es, err := g.st.Named(ctx, w, text, false, limit)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, e := range es {
			ids = append(ids, e.Id)
		}
		return ids
	}
	for _, c := range []struct {
		text  string
		limit int
		want  []string
	}{
		// zest has 2 claims that point to it, the other zest 1.
		{"which apps use zest?", 12, []string{zest.Id}},
		// zest-ui has more claims, but Zest UI is written so in the text.
		// The name of two words outweighs Zest (the rule of names).
		{"which apps use zest ui for the frontend", 12, []string{zestUI.Id}},
		{"which apps use zest-ui?", 12, []string{zestDash.Id}},
		// The longest label first.
		{"which apps use zest ui or the corn dog stand", 12, []string{stand.Id, zestUI.Id}},
		{"which apps use zest ui or the corn dog stand", 1, []string{stand.Id}},
		// No claim points to either Corndogs: the lowest id.
		{"which services depend on corndogs?", 12, []string{corndogs.Id}},
		{"does npm use mercury or secret for the frontend?", 12, []string{}},
		{"which apps use zesty?", 12, []string{}},
	} {
		if got := named(g.w, c.text, c.limit); !slices.Equal(got, c.want) {
			t.Errorf("%q limit %d: got %v, want %v", c.text, c.limit, got, c.want)
		}
	}
	if got := named(bw, "does secret use zest?", 12); len(got) != 1 || got[0] == zest.Id {
		t.Fatalf("bob: got %v, want only his Secret", got)
	}

	// "search" is a word of many things: Pysocha outweighs Search.
	pysocha, search := put(g.w, "thing", "Pysocha", mine), put(g.w, "thing", "Search", mine)
	for i := range 6 {
		put(g.w, "thing", fmt.Sprintf("Search tool %d", i), mine)
	}
	if got := named(g.w, "which sites use pysocha search?", 12); !slices.Equal(got, []string{pysocha.Id}) {
		t.Fatalf("pysocha search: got %v, want only Pysocha %s", got, pysocha.Id)
	}
	if got := named(g.w, "which sites use search?", 12); !slices.Equal(got, []string{search.Id}) {
		t.Fatalf("search: got %v, want Search %s", got, search.Id)
	}
}

// TestPointedName: the caller chose the name that the relation word points
// at ("which apps use zest for the frontend" points at zest). With pointed,
// Named gives Zest and IncomingFacts gives the claims that point to it,
// though "frontend" outweighs the common word "zest". Without pointed, the
// heavier name drops Zest, as before. pointed does not give a thing of an
// other person, an untrusted claim, a part of a word, or a short label.
func TestPointedName(t *testing.T) {
	const bob = "user:bob@example.local"
	g := newGraph(t)
	mine := []string{alice}
	put := func(w Who, label string, owners []string) api.Entity {
		t.Helper()
		x, err := g.st.PutEntity(ctx, w, EntityInput{Kind: "thing", Label: label, Owners: owners})
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
	claim := func(w Who, subject api.Entity, object string) api.Claim {
		t.Helper()
		c, err := g.st.Assert(ctx, w, ClaimInput{Subject: subject.Id, Relation: "uses", Object: &object, Owners: subject.Owners})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	zest, frontend := put(g.w, "Zest", mine), put(g.w, "frontend/", mine)
	// "zest" is a word of many things, "frontend" of one.
	var uses []string
	for i := range 6 {
		uses = append(uses, claim(g.w, put(g.w, fmt.Sprintf("Zest app %d", i), mine), zest.Id).Id)
	}
	claim(g.w, put(g.w, "Docs", mine), frontend.Id)
	untrusted := Who{Subject: alice, Principals: mine, Untrusted: true}
	if c := claim(untrusted, put(g.w, "Mercury", mine), zest.Id); c.Trust != TrustUntrusted {
		t.Fatalf("want an untrusted claim: %+v", c)
	}
	bw := Who{Subject: bob, Principals: []string{bob}}
	secret := put(bw, "Secret", []string{bob})
	put(g.w, "npm", mine)

	const text = "which apps use zest for the frontend"
	named := func(w Who, text string, pointed bool) []string {
		t.Helper()
		es, err := g.st.Named(ctx, w, text, pointed, 12)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, e := range es {
			ids = append(ids, e.Id)
		}
		return ids
	}
	incoming := func(text string, pointed bool) []string {
		t.Helper()
		cs, err := g.st.IncomingFacts(ctx, g.w, zest, text, pointed, 12)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, c := range cs {
			ids = append(ids, c.Id)
		}
		return ids
	}
	if got := named(g.w, text, false); !slices.Equal(got, []string{frontend.Id}) {
		t.Fatalf("not pointed: got %v, want only frontend/ %s", got, frontend.Id)
	}
	if got := incoming(text, false); len(got) != 0 {
		t.Fatalf("not pointed: incoming %v, want none", got)
	}
	if got := named(g.w, text, true); !slices.Equal(got, []string{frontend.Id, zest.Id}) {
		t.Fatalf("pointed: got %v, want frontend/ %s and Zest %s", got, frontend.Id, zest.Id)
	}
	if got := incoming(text, true); !slices.Equal(got, uses) {
		t.Fatalf("pointed: incoming %v, want %v", got, uses)
	}
	// The name must still be whole words of the text, of 4 or more letters.
	if got := incoming("which apps use zesty for the frontend", true); len(got) != 0 {
		t.Fatalf("pointed, part of a word: incoming %v", got)
	}
	if got := named(g.w, "which apps use npm for the frontend", true); !slices.Equal(got, []string{frontend.Id}) {
		t.Fatalf("pointed, short label: got %v", got)
	}
	// Alice cannot read the Secret of bob.
	if got := named(g.w, "which apps use secret for the frontend", true); !slices.Equal(got, []string{frontend.Id}) {
		t.Fatalf("pointed, thing of bob: got %v", got)
	}
	if got := named(bw, "which apps use secret for the frontend", true); !slices.Equal(got, []string{secret.Id}) {
		t.Fatalf("bob, pointed: got %v, want his Secret %s", got, secret.Id)
	}
}
