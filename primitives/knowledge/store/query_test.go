package store

import (
	"context"
	"fmt"
	"net/url"
	"os"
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

// TestSearchLinksBreakTie: when the words tie, the thing with more links
// to the graph of the person is first. The shape is a miss of a retrieval
// eval: one-off mentions that share the words filled the items.
//
// The words must tie: "project" of the summary of a mention is a second
// word of the question. Thus an is-a value of Daybook has that word. A
// value is not a link. The labels of the mentions ("Days 1") are a little
// more similar to the question than "Daybook", so only the links put
// Daybook first.
func TestSearchLinksBreakTie(t *testing.T) {
	g := newGraph(t)
	for i := range 7 {
		g.link(g.thing(fmt.Sprintf("Days %d", i+1), "calendar service from a friend's side project"), 1)
	}
	daybook := g.thing("Daybook", "calendar service")
	isa := "calendar project"
	if _, err := g.st.Assert(ctx, g.w, ClaimInput{Subject: daybook.Id, Relation: "is-a", Value: &isa, Owners: []string{alice}}); err != nil {
		t.Fatal(err)
	}
	g.link(daybook, 6)
	hits := g.search("What database does the calendar project use?", 4)
	if len(hits) != 4 || hits[0].Id != daybook.Id {
		t.Fatalf("want Daybook first of 4, got %+v", hits)
	}
}

// TestSearchLinksNamedThing: a thing that the question names is first,
// also when a different thing has more links.
func TestSearchLinksNamedThing(t *testing.T) {
	g := newGraph(t)
	corndogs := g.thing("Corndogs", "task-state service")
	busy := g.thing("Taskboard", "task-state service")
	g.link(busy, 12)
	hits := g.search("Which task-state service is Corndogs?", 4)
	if hits[0].Id != corndogs.Id {
		t.Fatalf("want Corndogs first, got %+v", hits)
	}
	if _, ok := score(hits, busy.Id); !ok {
		t.Fatalf("Taskboard is not in %+v", hits)
	}
}

// TestSearchLinksOneMoreWord: one more word of the description wins over
// more links.
func TestSearchLinksOneMoreWord(t *testing.T) {
	g := newGraph(t)
	lone := g.thing("Kestrel", "CLI for K3s clusters")
	busy := g.thing("Foundry", "CLI tool")
	g.link(busy, 15)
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
