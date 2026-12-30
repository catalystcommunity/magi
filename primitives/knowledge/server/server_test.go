package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/authntest"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/knowledge/api"
	"github.com/catalystcommunity/magi/primitives/knowledge/store"
)

func ptr[T any](v T) *T { return &v }

func TestValidation(t *testing.T) {
	s := &Service{Store: &store.Store{}}
	ctx := authn.With(context.Background(), authn.Principal{Subject: "service:x", Scopes: []string{ScopeAdmin}})
	if _, err := s.Search(ctx, api.SearchRequest{Types: []string{"node"}}); rpc.CodeOf(err) == 0 {
		t.Error("search accepted a bad type")
	}
	if err := principalList("owners", []string{"alice"}); rpc.CodeOf(err) != 400 {
		t.Errorf("principal without a prefix: %v", err)
	}
	if err := checkRefs([]api.Ref{{Kind: "bogus", Ref: "x"}}); rpc.CodeOf(err) != 400 {
		t.Errorf("ref kind: %v", err)
	}
}

// testDB creates a database for one test and drops it after. setup runs
// in the new database before the store opens it.
func testDB(t *testing.T, setup ...string) *store.Store {
	base := os.Getenv("MAGI_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("MAGI_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("knowledge_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(base)
	u.Path = "/" + name
	for _, q := range setup {
		c, err := pgx.Connect(ctx, u.String())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
		c.Close(ctx)
	}
	st, err := store.Open(ctx, u.String())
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

type env struct {
	st                      *store.Store
	alice, bob, carol, magi *api.KnowledgeClient
	// operator reads with knowledge:read-all (the admin views of Magi).
	operator *api.KnowledgeClient
	// client gives a client with the token of another principal.
	client func(authn.Principal) *api.KnowledgeClient
}

const (
	alice = "user:alice@example.local"
	bob   = "user:bob@example.local"
	carol = "user:carol@example.local"
)

func newEnv(t *testing.T, setup ...string) env {
	st := testDB(t, setup...)
	iss := authntest.New(t)
	s := &rpc.Server{Verifier: iss.Verifier(t), Log: slog.New(slog.NewTextHandler(os.Stderr, nil))}
	Register(s, &Service{Store: st})
	ts := httptest.NewServer(rpc.Mux(s, nil))
	t.Cleanup(ts.Close)
	client := func(p authn.Principal) *api.KnowledgeClient {
		tok, err := iss.Issue(p, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return api.NewKnowledgeClient(rpc.NewClient(ts.URL, rpc.StaticToken(tok)))
	}
	return env{st: st, client: client,
		alice:    client(authn.Principal{Subject: alice, Kind: authn.KindUser}),
		bob:      client(authn.Principal{Subject: bob, Kind: authn.KindUser}),
		carol:    client(authn.Principal{Subject: carol, Kind: authn.KindUser}),
		magi:     client(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{ScopeActAs}}),
		operator: client(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{ScopeActAs, ScopeReadAll}}),
	}
}

// must returns v. An error panics, which fails the test with a stack trace.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func code(t *testing.T, err error, want int) {
	t.Helper()
	if got := rpc.CodeOf(err); got != want {
		t.Fatalf("want code %d, got %v", want, err)
	}
}

var ctx = context.Background()

func values(cs []api.Claim) []string {
	var out []string
	for _, c := range cs {
		v := ""
		if c.Value != nil {
			v = *c.Value
		}
		if c.Object != nil {
			v = *c.Object
		}
		out = append(out, c.Relation+"="+v+"/"+c.Status)
	}
	slices.Sort(out)
	return out
}

// TestMemory makes each record type and reads it with each query.
func TestMemory(t *testing.T) {
	e := newEnv(t)
	me := must(e.alice.Self(ctx, api.SelfRequest{Label: ptr("Alice")}))
	if again := must(e.alice.Self(ctx, api.SelfRequest{})); again.Id != me.Id || !slices.Contains(me.Aliases, "me") {
		t.Fatalf("self: %+v %+v", me, again)
	}
	rivera := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dr. Rivera", Utterance: ptr("utt_1")}))
	if dup := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "dr. rivera", Aliases: []string{"Rivera"}, Summary: ptr("Dentist")})); dup.Id != rivera.Id || dup.Summary != "Dentist" || !slices.Contains(dup.Aliases, "Rivera") {
		t.Fatalf("put-entity did not find the same entity: %+v", dup)
	}
	office := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "place", Label: "Maple Street Dental",
		External: &api.ExternalRef{System: "zocdoc", Locator: "maple-street"}}))
	if x := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "place", Label: "Maple St Dental", External: &api.ExternalRef{System: "zocdoc", Locator: "maple-street"}})); x.Id != office.Id {
		t.Fatal("external reference did not match")
	}
	dentist := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: me.Id, Relation: "Dentist", Object: &rivera.Id, Utterance: ptr("utt_1")}))
	if dentist.Relation != "dentist" || !dentist.Supported || dentist.Status != "current" {
		t.Fatalf("claim: %+v", dentist)
	}
	if again := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: me.Id, Relation: "dentist", Object: &rivera.Id, Utterance: ptr("utt_2")})); again.Id != dentist.Id {
		t.Fatal("assert-claim made a duplicate")
	}
	must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: rivera.Id, Relation: "works-at", Object: &office.Id}))
	must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: office.Id, Relation: "books-through", Value: ptr("Zocdoc")}))
	_, err := e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: me.Id, Relation: "x", Object: &me.Id})
	code(t, err, 400)
	_, err = e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: me.Id, Relation: "x"})
	code(t, err, 400)

	// Search: a question in words finds the claim, and the response names
	// its entities.
	r := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("Who is my dentist?")}))
	if len(r.Claims) == 0 || r.Claims[0].Id != dentist.Id {
		t.Fatalf("search: %+v", r.Hits)
	}
	if !slices.ContainsFunc(r.Entities, func(x api.Entity) bool { return x.Id == rivera.Id }) {
		t.Fatal("search did not give the object entity")
	}
	// A near label match finds the entity.
	r = must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("tell me about rivera"), Types: []string{"entity"}}))
	if len(r.Entities) == 0 || r.Entities[0].Id != rivera.Id {
		t.Fatalf("label search: %+v", r.Hits)
	}
	if r := must(e.alice.Search(ctx, api.SearchRequest{})); len(r.Hits) == 0 {
		t.Fatal("search without text gave nothing")
	}

	about := must(e.alice.About(ctx, api.AboutRequest{Id: rivera.Id}))
	if len(about.Claims) != 2 || len(about.Related) != 2 || len(about.Evidence) < 2 {
		t.Fatalf("about: %d claims, %d related, %d evidence", len(about.Claims), len(about.Related), len(about.Evidence))
	}
	n := must(e.alice.Neighbors(ctx, api.NeighborsRequest{Id: me.Id, Depth: ptr(uint64(2))}))
	if len(n.Entities) != 3 || len(n.Claims) != 2 {
		t.Fatalf("neighbors: %d entities, %d claims", len(n.Entities), len(n.Claims))
	}
	if n := must(e.alice.Neighbors(ctx, api.NeighborsRequest{Id: me.Id})); len(n.Entities) != 2 {
		t.Fatalf("neighbors depth 1: %d", len(n.Entities))
	}

	// Episodes and procedures.
	start := uint64(time.Now().Add(-time.Hour).UnixMilli())
	ep := must(e.alice.RecordEpisode(ctx, api.RecordEpisodeRequest{Kind: "investigation", Title: "Dentist booking", StartedMs: &start,
		Entities: []string{rivera.Id}, Refs: []api.Ref{{Kind: "utterance", Ref: "utt_1"}}}))
	proc := must(e.alice.PutProcedure(ctx, api.PutProcedureRequest{Name: "book-dentist", Goal: "Book a dentist visit", Steps: "1. Open Zocdoc.", Entities: []string{rivera.Id}}))
	proc2 := must(e.alice.PutProcedure(ctx, api.PutProcedureRequest{Name: "book-dentist", Goal: "Book a dentist visit", Steps: "1. Open Zocdoc. 2. Pick a time.", Entities: []string{rivera.Id}}))
	if proc.Revision != 1 || proc2.Revision != 2 {
		t.Fatalf("revisions %d %d", proc.Revision, proc2.Revision)
	}
	ep = must(e.alice.RecordEpisode(ctx, api.RecordEpisodeRequest{Id: &ep.Id, Procedure: &proc2.Id, Outcome: ptr("succeeded"), Refs: []api.Ref{{Kind: "workflow-run", Ref: "run_1"}}}))
	if len(ep.Refs) != 2 || *ep.Outcome != "succeeded" {
		t.Fatalf("episode update: %+v", ep)
	}
	p := must(e.alice.Get(ctx, api.GetRequest{Id: proc2.Id}))
	if p.Procedure.Uses["succeeded"] != 1 {
		t.Fatalf("procedure uses: %+v", p.Procedure.Uses)
	}
	about = must(e.alice.About(ctx, api.AboutRequest{Id: rivera.Id}))
	if len(about.Episodes) != 1 || len(about.Procedures) != 1 || about.Procedures[0].Revision != 2 {
		t.Fatalf("about: %d episodes, procedures %+v", len(about.Episodes), about.Procedures)
	}
	r = must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("how do I book a dentist"), Types: []string{"procedure"}}))
	if len(r.Procedures) != 1 || r.Procedures[0].Revision != 2 {
		t.Fatalf("procedure search: %+v", r.Procedures)
	}
	tl := must(e.alice.Timeline(ctx, api.TimelineRequest{FromMs: start - 1, ToMs: uint64(time.Now().Add(time.Minute).UnixMilli())}))
	if len(tl.Episodes) != 1 || len(tl.Claims) != 3 || len(tl.Changes) == 0 {
		t.Fatalf("timeline: %d episodes, %d claims, %d changes", len(tl.Episodes), len(tl.Claims), len(tl.Changes))
	}
}

// TestSearchDescribedThing: a question that describes a thing (its summary
// or its is-a facts) finds that thing before things with a short label
// that shares one word of the question. The shapes are the misses of a
// retrieval eval on a graph of software projects.
func TestSearchDescribedThing(t *testing.T) {
	e := newEnv(t)
	thing := func(label, summary string, isa ...string) api.Entity {
		x := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: label, Summary: ptr(summary), Readers: []string{carol}}))
		for _, v := range isa {
			must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: x.Id, Relation: "is-a", Value: ptr(v)}))
		}
		return x
	}
	ember := thing("Ember", "forum for communities", "forum for communities")
	thing("frontend/theme.css", "")
	thing("Robin Vale", "")
	thing("endorsements", "")
	lantern := thing("Lantern", "static site generator", "static site generator")
	// Only the is-a fact describes Quarry: its summary has other words.
	quarry := thing("Quarry", "code hosting for the team", "git forge")
	for _, l := range []string{"GitLab", "GitHub", "GitHub events", "GitHub Actions"} {
		thing(l, "")
	}
	kestrel := thing("Kestrel", "CLI for K3s clusters", "CLI for K3s clusters")
	for _, l := range []string{"CLI", "Foundry cluster", "client", "web client"} {
		thing(l, "")
	}
	tessera := thing("Tessera", "web components library", "web components library")
	for _, l := range []string{"Compose", "websocks", "src/index.ts"} {
		thing(l, "")
	}
	corndogs := thing("Corndogs", "task-state service", "task-state service")
	must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: corndogs.Id, Relation: "written-in", Value: ptr("Go")}))
	// One describing word of a naming question does not win over the name.
	thing("Gleam", "functional language", "functional language")

	labels := map[string]string{}
	for _, c := range []struct {
		text string
		want api.Entity
	}{
		{"What front-end framework does the forum project use?", ember},
		{"Where is the git forge deployed for testing?", quarry},
		{"Which secrets store does our cluster CLI set up?", kestrel},
		{"What is the web component library published under?", tessera},
		{"What language is Corndogs written in?", corndogs},
	} {
		r := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr(c.text), Limit: ptr(uint64(4))}))
		for _, x := range r.Entities {
			labels[x.Id] = x.Label
		}
		if len(r.Hits) == 0 || r.Hits[0].Type != "entity" || r.Hits[0].Id != c.want.Id {
			var got []string
			for _, h := range r.Hits {
				got = append(got, h.Type+" "+labels[h.Id])
			}
			t.Errorf("%q: want %s first, got %v", c.text, c.want.Label, got)
		}
	}

	// An is-a fact that the person cannot read does not describe the thing
	// for that person. Carol reads Lantern and has an own is-a fact of it.
	must(e.carol.AssertClaim(ctx, api.AssertClaimRequest{Subject: lantern.Id, Relation: "is-a", Value: ptr("chat bridge")}))
	found := func(c *api.KnowledgeClient) bool {
		r := must(c.Search(ctx, api.SearchRequest{Text: ptr("Which chat bridge do we run?"), Types: []string{"entity"}}))
		return slices.ContainsFunc(r.Hits, func(h api.Hit) bool { return h.Id == lantern.Id })
	}
	if !found(e.carol) || found(e.alice) {
		t.Fatalf("is-a fact of carol: carol finds Lantern %v, alice finds Lantern %v", found(e.carol), found(e.alice))
	}
}

// TestSearchNamedThing: a question that names a thing gets that thing
// first, also when the summary of an other thing holds many other words of
// the question.
func TestSearchNamedThing(t *testing.T) {
	e := newEnv(t)
	thing := func(label, summary string) api.Entity {
		return must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: label, Summary: ptr(summary)}))
	}
	corndogs := thing("Corndogs", "task-state service")
	lark := thing("Lark", "language server written in Rust")
	vault := thing("Vaultkeeper", "secrets store that the cluster sets up")
	owl := thing("Night Owl", "pager for the on-call team")
	for _, c := range []struct {
		text        string
		want, other api.Entity
	}{
		{"What language is Corndogs written in?", corndogs, lark},
		{"Which secrets store does Corndogs set up for the cluster?", corndogs, vault},
		// A name of two words.
		{"Which language server written in Rust does Night Owl use?", owl, lark},
	} {
		r := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr(c.text), Types: []string{"entity"}, Limit: ptr(uint64(4))}))
		if len(r.Hits) == 0 || r.Hits[0].Id != c.want.Id {
			t.Errorf("%q: want %s first, got %+v", c.text, c.want.Label, r.Hits)
		}
		// The thing that the other words describe is still in the items.
		if !slices.ContainsFunc(r.Hits, func(h api.Hit) bool { return h.Id == c.other.Id }) {
			t.Errorf("%q: %s is not in %+v", c.text, c.other.Label, r.Hits)
		}
	}
}

// TestAboutDocumentFacts: about with text gives the facts of a document
// that match the text, at most 20, with the entities that they name. The
// facts are on the things of the document, with evidence that points to
// its import episode. Only a document has them.
func TestAboutDocumentFacts(t *testing.T) {
	e := newEnv(t)
	doc := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "document", Label: "Dev Postgres", Summary: ptr("Notes of the dev setup.")}))
	ep := must(e.alice.RecordEpisode(ctx, api.RecordEpisodeRequest{Kind: "import", Title: "Import of dev-postgres.md"}))
	pg := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: "Postgres"}))
	fact := func(relation, value string) api.Claim {
		return must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: pg.Id, Relation: relation, Value: ptr(value),
			Evidence: []api.Ref{{Kind: "episode", Ref: ep.Id}}}))
	}
	var ports []api.Claim
	for i := range 20 {
		ports = append(ports, fact(fmt.Sprintf("port-%d", i), "a port in use"))
	}
	host := fact("listens-on", "host port 5433")
	must(e.alice.RecordEpisode(ctx, api.RecordEpisodeRequest{Id: &ep.Id, Kind: "import", Title: ep.Title, Entities: []string{doc.Id, pg.Id}}))

	text := ptr("Which port is 5433?")
	// 21 facts match: about gives 20, the fact with the rare word first.
	a := must(e.alice.About(ctx, api.AboutRequest{Id: doc.Id, Text: text}))
	if len(a.Facts) != 20 || a.Facts[0].Id != host.Id {
		t.Fatalf("21 facts: %d facts, want 20 with %s first: %+v", len(a.Facts), host.Id, a.Facts)
	}
	if !slices.ContainsFunc(a.Related, func(x api.Entity) bool { return x.Id == pg.Id }) {
		t.Fatalf("the thing of the facts is not in related: %+v", a.Related)
	}
	// 20 facts match: about gives each one.
	must(e.alice.Change(ctx, api.ChangeRequest{Id: ports[0].Id, Operation: "retract"}))
	if a := must(e.alice.About(ctx, api.AboutRequest{Id: doc.Id, Text: text})); len(a.Facts) != 20 || slices.ContainsFunc(a.Facts, func(c api.Claim) bool { return c.Id == ports[0].Id }) {
		t.Fatalf("20 facts: %d facts, or the retracted one: %+v", len(a.Facts), a.Facts)
	}
	if a := must(e.alice.About(ctx, api.AboutRequest{Id: doc.Id})); a.Facts != nil {
		t.Fatalf("no text: facts %+v", a.Facts)
	}
	// The thing is not a document: its facts are its claims.
	if a := must(e.alice.About(ctx, api.AboutRequest{Id: pg.Id, Text: text})); a.Facts != nil || len(a.Claims) != 20 {
		t.Fatalf("a thing with text: %d facts, %d claims", len(a.Facts), len(a.Claims))
	}
	_, err := e.alice.About(ctx, api.AboutRequest{Id: doc.Id, Text: ptr(strings.Repeat("x", 4097))})
	code(t, err, 400)
	if !strings.Contains(err.Error(), "text is too long") {
		t.Fatalf("long text: %v", err)
	}
}

// TestAboutNamedFacts: about with a text that names a thing gives the ids
// of its current facts that match the other words of the text. A fact
// with a rare word comes before a fact with a common word. The label words
// do not count: each fact of the thing has them. A thing that the text does
// not name gets no ids, and a retracted fact is not in the ids.
func TestAboutNamedFacts(t *testing.T) {
	e := newEnv(t)
	thing := func(label string) api.Entity {
		return must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: label}))
	}
	pysocha, pagefind, search := thing("Pysocha"), thing("Pagefind"), thing("Search")
	// "search" is a common word: many things have it.
	for i := range 6 {
		thing(fmt.Sprintf("Search tool %d", i))
	}
	link := func(subject, relation string, object api.Entity) api.Claim {
		return must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: subject, Relation: relation, Object: &object.Id}))
	}
	value := func(relation, v string) api.Claim {
		return must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: pysocha.Id, Relation: relation, Value: ptr(v)}))
	}
	value("written-in", "Python")
	value("license", "MIT")
	link(pysocha.Id, "uses", pagefind)
	builtIn := link(pysocha.Id, "built-in-search-provider", pagefind)
	searchPagefind := link(pysocha.Id, "search", pagefind)
	// "stork" is a rare word of the text: this fact is the best match.
	index := value("index-format", "search bundle of stork")
	retracted := value("search-backend", "lunr")
	must(e.alice.Change(ctx, api.ChangeRequest{Id: retracted.Id, Operation: "retract"}))
	link(thing("Pysocha theme").Id, "part-of", pysocha)

	a := must(e.alice.About(ctx, api.AboutRequest{Id: pysocha.Id, Text: ptr("pysocha search with stork?")}))
	if len(a.Matched) != 3 || a.Matched[0] != index.Id {
		t.Fatalf("matched %v, want 3 with %s first", a.Matched, index.Id)
	}
	for _, c := range []api.Claim{builtIn, searchPagefind} {
		if !slices.Contains(a.Matched, c.Id) {
			t.Errorf("%s %s is not in matched %v", c.Relation, pagefind.Label, a.Matched)
		}
	}
	// Without the rare word: the three facts with "search".
	a = must(e.alice.About(ctx, api.AboutRequest{Id: pysocha.Id, Text: ptr("pysocha search?")}))
	if want := []string{builtIn.Id, searchPagefind.Id, index.Id}; !slices.Equal(slices.Sorted(slices.Values(a.Matched)), slices.Sorted(slices.Values(want))) {
		t.Fatalf("pysocha search: matched %v, want %v", a.Matched, want)
	}
	// Search is named too, but no fact of it has "pysocha".
	if a := must(e.alice.About(ctx, api.AboutRequest{Id: search.Id, Text: ptr("pysocha search?")})); len(a.Matched) != 0 {
		t.Fatalf("Search: matched %v", a.Matched)
	}
	// Only the name: no other words.
	if a := must(e.alice.About(ctx, api.AboutRequest{Id: pysocha.Id, Text: ptr("Pysocha?")})); len(a.Matched) != 0 {
		t.Fatalf("only the name: matched %v", a.Matched)
	}
	// The text does not name the thing: a part of a word is not a name.
	if a := must(e.alice.About(ctx, api.AboutRequest{Id: pysocha.Id, Text: ptr("pysochas search?")})); a.Matched != nil {
		t.Fatalf("not named: matched %v", a.Matched)
	}
	if a := must(e.alice.About(ctx, api.AboutRequest{Id: pysocha.Id})); a.Matched != nil {
		t.Fatalf("no text: matched %v", a.Matched)
	}
}

// TestAboutNamedFactsCommonLabel: a label of one common word ("Search") is
// not a name when the text names an other thing whose name weighs more,
// also when a fact of it has the other words of the text. Only the
// entities that the caller can read give the names and the weights.
func TestAboutNamedFactsCommonLabel(t *testing.T) {
	e := newEnv(t)
	thing := func(c *api.KnowledgeClient, label string) api.Entity {
		return must(c.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: label}))
	}
	pysocha, search := thing(e.alice, "Pysocha"), thing(e.alice, "Search")
	for i := range 6 {
		thing(e.alice, fmt.Sprintf("Search tool %d", i))
	}
	feature := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: pysocha.Id, Relation: "has-feature", Object: &search.Id}))
	stork := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: search.Id, Relation: "index-format", Value: ptr("stork")}))

	if a := must(e.alice.About(ctx, api.AboutRequest{Id: search.Id, Text: ptr("pysocha search?")})); a.Matched != nil {
		t.Fatalf("Search for pysocha search: matched %v, want not named", a.Matched)
	}
	if a := must(e.alice.About(ctx, api.AboutRequest{Id: pysocha.Id, Text: ptr("pysocha search?")})); !slices.Equal(a.Matched, []string{feature.Id}) {
		t.Fatalf("Pysocha for pysocha search: matched %v, want %v", a.Matched, []string{feature.Id})
	}
	// A thing of an other person does not name: Search is named.
	thing(e.bob, "Stork")
	if a := must(e.alice.About(ctx, api.AboutRequest{Id: search.Id, Text: ptr("search stork?")})); !slices.Equal(a.Matched, []string{stork.Id}) {
		t.Fatalf("search stork with the Stork of bob: matched %v, want %v", a.Matched, []string{stork.Id})
	}
	thing(e.alice, "Stork")
	if a := must(e.alice.About(ctx, api.AboutRequest{Id: search.Id, Text: ptr("search stork?")})); a.Matched != nil {
		t.Fatalf("search stork: matched %v, want not named", a.Matched)
	}
	// A name of more words weighs more than a name of one word.
	thing(e.alice, "Pysocha theme")
	if a := must(e.alice.About(ctx, api.AboutRequest{Id: pysocha.Id, Text: ptr("pysocha theme search?")})); a.Matched != nil {
		t.Fatalf("pysocha theme search: matched %v, want not named", a.Matched)
	}
	if a := must(e.alice.About(ctx, api.AboutRequest{Id: pysocha.Id, Text: ptr("pysocha search?")})); !slices.Equal(a.Matched, []string{feature.Id}) {
		t.Fatalf("Pysocha with Pysocha theme: matched %v, want %v", a.Matched, []string{feature.Id})
	}
}

// TestSearchLinkedThing: the thing of the person with more links is first.
// Seven one-off mentions have one more word of the question ("project")
// and one link each. They do not fill the items: the six links of Daybook
// win over that word.
func TestSearchLinkedThing(t *testing.T) {
	e := newEnv(t)
	parts := 0
	thing := func(label, summary string, links int) api.Entity {
		x := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: label, Summary: ptr(summary)}))
		for range links {
			parts++
			to := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: fmt.Sprintf("part %d", parts)}))
			must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: x.Id, Relation: "uses", Object: &to.Id}))
		}
		return x
	}
	var mentions []string
	for i := range 7 {
		mentions = append(mentions, thing(fmt.Sprintf("Days %d", i+1), "calendar service from a friend's side project", 1).Id)
	}
	daybook := thing("Daybook", "calendar service", 6)
	r := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("What database does the calendar project use?"), Types: []string{"entity"}, Limit: ptr(uint64(4))}))
	if len(r.Hits) != 4 || r.Hits[0].Id != daybook.Id {
		t.Fatalf("want Daybook first of 4, got %+v", r.Hits)
	}
	// The mentions match the question too, so Daybook is first of them.
	if !slices.Contains(mentions, r.Hits[1].Id) {
		t.Fatalf("want a mention after Daybook, got %+v", r.Hits)
	}
}

// TestSearchSlashWord: "CI" of the question matches "CI/CD" of a summary.
// Five one-off mentions have "CI runner" in the summary. Reactorcide gets
// 1.5 for "ci" and 1.79 for six links, a mention 1.5 and 0. Without the
// slash parts, Reactorcide does not match, and the mentions fill the items.
func TestSearchSlashWord(t *testing.T) {
	e := newEnv(t)
	parts := 0
	thing := func(label, summary string, links int) api.Entity {
		x := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: label, Summary: ptr(summary)}))
		for range links {
			parts++
			to := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: fmt.Sprintf("part %d", parts)}))
			must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: x.Id, Relation: "uses", Object: &to.Id}))
		}
		return x
	}
	reactorcide := thing("Reactorcide", "CI/CD system", 6)
	var mentions []string
	for i := range 5 {
		mentions = append(mentions, thing(fmt.Sprintf("Runner %d", i+1), "CI runner from a friend's side project", 1).Id)
	}
	r := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("Which CI should I expect a new repo to use?"), Types: []string{"entity"}, Limit: ptr(uint64(4))}))
	if len(r.Hits) != 4 || r.Hits[0].Id != reactorcide.Id {
		t.Fatalf("want Reactorcide first of 4, got %+v", r.Hits)
	}
	if !slices.Contains(mentions, r.Hits[1].Id) {
		t.Fatalf("want a mention after Reactorcide, got %+v", r.Hits)
	}
	r = must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("cd"), Types: []string{"entity"}}))
	if !slices.ContainsFunc(r.Hits, func(h api.Hit) bool { return h.Id == reactorcide.Id }) {
		t.Fatalf(`"cd" does not find "CI/CD system": %+v`, r.Hits)
	}
}

// TestChanges checks the three operations (docs/knowledge.md, "Changes").
func TestChanges(t *testing.T) {
	e := newEnv(t)
	me := must(e.alice.Self(ctx, api.SelfRequest{}))
	dana := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dana"}))
	lives := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: dana.Id, Relation: "lives-in", Value: ptr("Tucson"), Utterance: ptr("utt_1")}))
	party := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: me.Id, Relation: "party-guests", Value: ptr("32")}))
	stew := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: me.Id, Relation: "stew-batches", Value: ptr("3"), DerivedFrom: []string{party.Id}}))

	// fix: in place, no record to follow, the old value in the history.
	r := must(e.alice.Change(ctx, api.ChangeRequest{Id: lives.Id, Operation: "fix", Set: map[string]string{"value": "Phoenix"}, Reason: ptr("misspoke"), Utterance: ptr("utt_2")}))
	if r.Claim == nil || r.Claim.Id != lives.Id || *r.Claim.Value != "Phoenix" || r.Claim.Status != "current" {
		t.Fatalf("fix: %+v", r.Claim)
	}
	if s := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("Tucson"), IncludeEnded: ptr(true)})); len(s.Claims) != 0 {
		t.Fatal("a fixed value is still found")
	}
	h := must(e.alice.History(ctx, api.HistoryRequest{Id: lives.Id}))
	if len(h.Changes) != 2 || h.Changes[1].Operation != "fix" || !strings.Contains(*h.Changes[1].Before, "Tucson") || *h.Changes[1].Utterance != "utt_2" {
		t.Fatalf("history: %+v", h.Changes)
	}

	// fix of an object: the wrong object goes too when nothing else names
	// it; an object that another claim names stays.
	closet := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "place", Label: "basement closet"}))
	garage := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "place", Label: "garage"}))
	router := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "device", Label: "router"}))
	at := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: router.Id, Relation: "located-in", Object: &closet.Id}))
	home := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "place", Label: "Elm house"}))
	sam := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Sam"}))
	must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: sam.Id, Relation: "owns", Object: &home.Id}))
	visits := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: router.Id, Relation: "shipped-to", Object: &home.Id}))
	must(e.alice.Change(ctx, api.ChangeRequest{Id: at.Id, Operation: "fix", Set: map[string]string{"object": garage.Id}}))
	must(e.alice.Change(ctx, api.ChangeRequest{Id: visits.Id, Operation: "fix", Set: map[string]string{"object": garage.Id}}))
	// A value fixed to an object (and back): one of the two at all times.
	coach := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: sam.Id, Relation: "coach", Value: ptr("Jen Park")}))
	parks := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Jen Parks"}))
	if c := must(e.alice.Change(ctx, api.ChangeRequest{Id: coach.Id, Operation: "fix", Set: map[string]string{"object": parks.Id}})); c.Claim == nil || c.Claim.Object == nil || *c.Claim.Object != parks.Id || c.Claim.Value != nil {
		t.Fatalf("value to object: %+v", c.Claim)
	}
	if c := must(e.alice.Change(ctx, api.ChangeRequest{Id: coach.Id, Operation: "fix", Set: map[string]string{"value": "Jen Parks"}})); c.Claim == nil || c.Claim.Value == nil || c.Claim.Object != nil {
		t.Fatalf("object to value: %+v", c.Claim)
	}
	if s := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("closet")})); len(s.Entities) != 0 {
		t.Errorf("the wrong object is still there: %+v", s.Entities)
	}
	if s := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("Elm house")})); !slices.ContainsFunc(s.Entities, func(x api.Entity) bool { return x.Id == home.Id }) {
		t.Errorf("an object that another claim names is gone: %+v", s.Entities)
	}
	if h := must(e.alice.History(ctx, api.HistoryRequest{Id: at.Id})); !strings.Contains(*h.Changes[len(h.Changes)-1].After, closet.Id) {
		t.Errorf("the fix does not name the removed object: %+v", h.Changes)
	}

	// A retracted claim takes an object that only it named with it.
	gym := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "organization", Label: "Arcadia Climbing Gym"}))
	member := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: sam.Id, Relation: "member-of", Object: &gym.Id}))
	owner := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: router.Id, Relation: "bought-by", Object: &sam.Id}))
	must(e.alice.Change(ctx, api.ChangeRequest{Id: member.Id, Operation: "retract"}))
	must(e.alice.Change(ctx, api.ChangeRequest{Id: owner.Id, Operation: "retract"}))
	if s := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("Arcadia")})); len(s.Entities) != 0 {
		t.Errorf("the object of a retracted claim is still there: %+v", s.Entities)
	}
	if s := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("Sam")})); !slices.ContainsFunc(s.Entities, func(x api.Entity) bool { return x.Id == sam.Id }) {
		t.Errorf("an object with other claims is gone: %+v", s.Entities)
	}

	// update: the old claim ends, the new one is current; the past is a query.
	before := uint64(time.Now().UnixMilli())
	time.Sleep(5 * time.Millisecond)
	u := must(e.alice.Change(ctx, api.ChangeRequest{Id: party.Id, Operation: "update", Set: map[string]string{"value": "40"}}))
	if u.Claim.Id == party.Id || *u.Claim.Value != "40" || u.Claim.ValidFromMs == nil {
		t.Fatalf("update: %+v", u.Claim)
	}
	a := must(e.alice.About(ctx, api.AboutRequest{Id: me.Id}))
	if got := values(a.Claims); !slices.Equal(got, []string{"party-guests=40/current", "stew-batches=3/current"}) {
		t.Fatalf("current claims: %v", got)
	}
	a = must(e.alice.About(ctx, api.AboutRequest{Id: me.Id, AtMs: &before}))
	if got := values(a.Claims); !slices.Equal(got, []string{"party-guests=32/ended", "stew-batches=3/current"}) {
		t.Fatalf("claims at a past time: %v", got)
	}
	old := must(e.alice.Get(ctx, api.GetRequest{Id: party.Id}))
	if old.Claim.Status != "ended" || *old.Claim.ReplacedBy != u.Claim.Id {
		t.Fatalf("ended claim: %+v", old.Claim)
	}
	// A claim derived from the changed claim is stale.
	if s := must(e.alice.Get(ctx, api.GetRequest{Id: stew.Id})); !s.Claim.Stale {
		t.Fatal("derived claim is not stale")
	}
	_, err := e.alice.Change(ctx, api.ChangeRequest{Id: party.Id, Operation: "update", Set: map[string]string{"value": "41"}})
	code(t, err, 400)
	_, err = e.alice.Change(ctx, api.ChangeRequest{Id: dana.Id, Operation: "update", Set: map[string]string{"label": "Dana B"}})
	code(t, err, 400)
	_, err = e.alice.Change(ctx, api.ChangeRequest{Id: dana.Id, Operation: "fix", Set: map[string]string{"relation": "x"}})
	code(t, err, 400)

	// fix of an entity: label, alias, property.
	f := must(e.alice.Change(ctx, api.ChangeRequest{Id: dana.Id, Operation: "fix", Set: map[string]string{"label": "Dana Smith", "aliases": "Dana, sis", "property.phone": "555"}}))
	if f.Entity.Label != "Dana Smith" || !slices.Contains(f.Entity.Aliases, "sis") || f.Entity.Properties["phone"] != "555" {
		t.Fatalf("entity fix: %+v", f.Entity)
	}
	if s := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("where does sis live"), Types: []string{"claim"}})); len(s.Claims) != 1 {
		t.Fatalf("claim search after an alias fix: %+v", s.Hits)
	}
	f = must(e.alice.Change(ctx, api.ChangeRequest{Id: dana.Id, Operation: "fix", Set: map[string]string{"property.phone": ""}}))
	if _, ok := f.Entity.Properties["phone"]; ok {
		t.Fatal("empty property value did not remove it")
	}

	// retract: gone from queries; the history keeps it; derived claims stale.
	must(e.alice.Change(ctx, api.ChangeRequest{Id: stew.Id, Operation: "fix", Set: map[string]string{"value": "4"}}))
	must(e.alice.Change(ctx, api.ChangeRequest{Id: dana.Id, Operation: "retract", Reason: ptr("no such person")}))
	_, err = e.alice.Get(ctx, api.GetRequest{Id: lives.Id})
	code(t, err, 404)
	_, err = e.alice.About(ctx, api.AboutRequest{Id: dana.Id})
	code(t, err, 404)
	if s := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("Dana Phoenix")})); len(s.Hits) != 0 {
		t.Fatalf("retracted records found: %+v", s.Hits)
	}
	if h := must(e.alice.History(ctx, api.HistoryRequest{Id: dana.Id})); h.Changes[len(h.Changes)-1].Operation != "retract" {
		t.Fatal("no retraction in the history")
	}
	_, err = e.alice.Change(ctx, api.ChangeRequest{Id: dana.Id, Operation: "fix", Set: map[string]string{"label": "x"}})
	code(t, err, 404)

	// erase: no content in the history.
	ugly := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: me.Id, Relation: "password", Value: ptr("hunter2")}))
	must(e.alice.Change(ctx, api.ChangeRequest{Id: ugly.Id, Operation: "fix", Set: map[string]string{"value": "hunter3"}}))
	must(e.alice.Change(ctx, api.ChangeRequest{Id: ugly.Id, Operation: "retract", Erase: ptr(true)}))
	for _, c := range must(e.alice.History(ctx, api.HistoryRequest{Id: ugly.Id})).Changes {
		if c.Operation != "retract" && (c.Before != nil || c.After != nil) {
			t.Fatalf("erased content in the history: %+v", c)
		}
	}
	var n int
	e.st.DB.QueryRow(ctx, `SELECT count(*) FROM claims WHERE id = $1`, ugly.Id).Scan(&n)
	if n != 0 {
		t.Fatal("erased claim is still stored")
	}

	// evidence: when the last support goes, the claim is unsupported.
	job := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: me.Id, Relation: "works-at", Value: ptr("Brightline"), Utterance: ptr("utt_9")}))
	ev := must(e.alice.About(ctx, api.AboutRequest{Id: me.Id})).Evidence
	i := slices.IndexFunc(ev, func(v api.Evidence) bool { return v.Subject == job.Id })
	must(e.alice.Change(ctx, api.ChangeRequest{Id: ev[i].Id, Operation: "retract"}))
	if c := must(e.alice.Get(ctx, api.GetRequest{Id: job.Id})); c.Claim.Supported {
		t.Fatal("claim without evidence is supported")
	}
}

// TestAccess checks owners, readers, groups, disputes, and act_for.
func TestAccess(t *testing.T) {
	e := newEnv(t)
	me := must(e.alice.Self(ctx, api.SelfRequest{}))
	secret := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: me.Id, Relation: "gift-for-bob", Value: ptr("a bike")}))
	_, err := e.bob.Get(ctx, api.GetRequest{Id: secret.Id})
	code(t, err, 404)
	if r := must(e.bob.Search(ctx, api.SearchRequest{Text: ptr("bike")})); len(r.Hits) != 0 {
		t.Fatal("bob found alice's record")
	}
	_, err = e.bob.Change(ctx, api.ChangeRequest{Id: secret.Id, Operation: "retract"})
	code(t, err, 404)
	if h := must(e.bob.History(ctx, api.HistoryRequest{Id: secret.Id})); len(h.Changes) != 0 {
		t.Fatal("bob read alice's history")
	}

	// A household group: members co-own its records.
	_, err = e.alice.PutGroup(ctx, api.PutGroupRequest{Id: "group:house", Label: "House", Members: []string{alice, bob}, Owners: []string{bob}})
	code(t, err, 400)
	must(e.alice.PutGroup(ctx, api.PutGroupRequest{Id: "group:house", Label: "House", Members: []string{alice, bob}}))
	_, err = e.bob.PutGroup(ctx, api.PutGroupRequest{Id: "group:house", Label: "Mine", Members: []string{bob}})
	code(t, err, 404)
	_, err = e.carol.PutEntity(ctx, api.PutEntityRequest{Kind: "place", Label: "House", Owners: []string{"group:house"}})
	code(t, err, 403)
	router := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "device", Label: "Router", Owners: []string{"group:house"}}))
	where := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: router.Id, Relation: "located-in", Value: ptr("basement"), Owners: []string{"group:house"}}))
	fixed := must(e.bob.Change(ctx, api.ChangeRequest{Id: where.Id, Operation: "fix", Set: map[string]string{"value": "garage"}}))
	if *fixed.Claim.Value != "garage" {
		t.Fatal("co-owner fix")
	}
	if h := must(e.alice.History(ctx, api.HistoryRequest{Id: where.Id})); h.Changes[len(h.Changes)-1].Actor != bob {
		t.Fatalf("history actor: %+v", h.Changes)
	}

	// A reader can read and dispute, not change. An own claim is allowed.
	garden := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "place", Label: "Garden", Readers: []string{carol}}))
	shared := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: garden.Id, Relation: "fence-color", Value: ptr("green"), Readers: []string{carol}}))
	if c := must(e.carol.Get(ctx, api.GetRequest{Id: shared.Id})); c.Claim == nil {
		t.Fatal("reader cannot read")
	}
	_, err = e.carol.Change(ctx, api.ChangeRequest{Id: shared.Id, Operation: "fix", Set: map[string]string{"value": "blue"}})
	code(t, err, 404)
	d := must(e.carol.Dispute(ctx, api.DisputeRequest{Record: shared.Id, Reason: "she told me blue", Proposed: ptr("blue")}))
	if d.State != "open" || !slices.Equal(d.Owners, []string{alice}) {
		t.Fatalf("dispute: %+v", d)
	}
	_, err = e.bob.Dispute(ctx, api.DisputeRequest{Record: secret.Id, Reason: "x"})
	code(t, err, 404)
	if l := must(e.alice.ListDisputes(ctx, api.ListDisputesRequest{State: ptr("open")})); len(l.Disputes) != 1 {
		t.Fatal("owner does not see the dispute")
	}
	if a := must(e.alice.About(ctx, api.AboutRequest{Id: garden.Id})); len(a.Disputes) != 1 {
		t.Fatal("about does not give the dispute")
	}
	_, err = e.carol.ResolveDispute(ctx, api.ResolveDisputeRequest{Id: d.Id, Accept: true})
	code(t, err, 404)
	if r := must(e.alice.ResolveDispute(ctx, api.ResolveDisputeRequest{Id: d.Id, Accept: false, Resolution: ptr("it is green")})); r.State != "rejected" {
		t.Fatal("resolve")
	}
	_, err = e.carol.AssertClaim(ctx, api.AssertClaimRequest{Subject: me.Id, Relation: "x", Value: ptr("y")})
	code(t, err, 404)
	carolSees := must(e.carol.AssertClaim(ctx, api.AssertClaimRequest{Subject: garden.Id, Relation: "fence-color", Value: ptr("blue")}))
	if !slices.Equal(carolSees.Owners, []string{carol}) {
		t.Fatal("own claim owners")
	}
	if c := must(e.alice.About(ctx, api.AboutRequest{Id: garden.Id})); slices.ContainsFunc(c.Claims, func(x api.Claim) bool { return x.Id == carolSees.Id }) {
		t.Fatal("alice sees carol's private claim")
	}

	// act_for.
	_, err = e.bob.Search(ctx, api.SearchRequest{ActFor: ptr(alice)})
	code(t, err, 403)
	if r := must(e.magi.Search(ctx, api.SearchRequest{Text: ptr("bike"), ActFor: ptr(alice)})); len(r.Claims) != 1 {
		t.Fatal("act_for search")
	}
	x := must(e.magi.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: "x", ActFor: ptr(alice)}))
	if !slices.Equal(x.Owners, []string{alice}) {
		t.Fatalf("act_for owners: %v", x.Owners)
	}
}

// open-disputes through the HTTP transport: a reader who is not an owner
// sees the open dispute of another reader, also when Magi acts for the
// reader. A person who reads no record sees none. The list has at most 256
// ids.
func TestOpenDisputes(t *testing.T) {
	e := newEnv(t)
	readers := []string{bob, carol}
	garden := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "place", Label: "Garden", Readers: readers}))
	fence := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: garden.Id, Relation: "fence-color", Value: ptr("green"), Readers: readers}))
	d := must(e.bob.Dispute(ctx, api.DisputeRequest{Record: fence.Id, Reason: "she painted it blue"}))
	for name, c := range map[string]func() (api.ListDisputesResponse, error){
		"carol": func() (api.ListDisputesResponse, error) {
			return e.carol.OpenDisputes(ctx, api.OpenDisputesRequest{Records: []string{fence.Id, garden.Id}})
		},
		"magi for carol": func() (api.ListDisputesResponse, error) {
			return e.magi.OpenDisputes(ctx, api.OpenDisputesRequest{Records: []string{fence.Id}, ActFor: ptr(carol)})
		},
	} {
		if r := must(c()); len(r.Disputes) != 1 || r.Disputes[0].Id != d.Id || r.Disputes[0].By != bob || r.Disputes[0].Reason != "she painted it blue" {
			t.Fatalf("%s: %+v, want the dispute of bob", name, r.Disputes)
		}
	}
	dave := e.client(authn.Principal{Subject: "user:dave@example.local", Kind: authn.KindUser})
	if r := must(dave.OpenDisputes(ctx, api.OpenDisputesRequest{Records: []string{fence.Id}})); len(r.Disputes) != 0 {
		t.Fatalf("dave reads no record and sees %+v", r.Disputes)
	}
	// A reader cannot retract the record.
	_, err := e.carol.Change(ctx, api.ChangeRequest{Id: fence.Id, Operation: "retract"})
	code(t, err, 404)
	ids := make([]string, 256)
	for i := range ids {
		ids[i] = fmt.Sprintf("clm_%d", i)
	}
	ids[255] = fence.Id
	if r := must(e.carol.OpenDisputes(ctx, api.OpenDisputesRequest{Records: ids})); len(r.Disputes) != 1 {
		t.Fatalf("256 ids: %+v, want the dispute", r.Disputes)
	}
	_, err = e.carol.OpenDisputes(ctx, api.OpenDisputesRequest{Records: append(ids, "clm_x")})
	code(t, err, 400)
	if !strings.Contains(err.Error(), "records has too many items") {
		t.Fatalf("257 ids: %v", err)
	}
}

// get with a group id through the HTTP transport: the owners and the
// members of the group read it, also a member through a group, and Magi
// with knowledge:act-as reads it with no act_for (the notice of a dispute
// goes to the members). Another person gets "not found".
func TestGetGroup(t *testing.T) {
	e := newEnv(t)
	must(e.alice.PutGroup(ctx, api.PutGroupRequest{Id: "group:kids", Label: "Kids", Members: []string{carol}}))
	must(e.alice.PutGroup(ctx, api.PutGroupRequest{Id: "group:house", Label: "House", Members: []string{bob, "group:kids"}}))
	for name, c := range map[string]*api.KnowledgeClient{"the owner": e.alice, "a member": e.bob, "a member through a group": e.carol, "magi": e.magi} {
		r, err := c.Get(ctx, api.GetRequest{Id: "group:house"})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if g := r.Group; g == nil || g.Id != "group:house" || g.Label != "House" || !slices.Equal(g.Members, []string{"group:kids", bob}) ||
			!slices.Equal(g.Owners, []string{alice}) || r.Claim != nil || r.Entity != nil {
			t.Fatalf("%s: %+v, want the group", name, r)
		}
	}
	dave := e.client(authn.Principal{Subject: "user:dave@example.local", Kind: authn.KindUser})
	_, err := dave.Get(ctx, api.GetRequest{Id: "group:house"})
	code(t, err, 404)
	if !strings.Contains(err.Error(), "group not found") {
		t.Fatalf("dave: %v", err)
	}
	// Magi that acts for dave reads it too: it can act for each member.
	if r := must(e.magi.Get(ctx, api.GetRequest{Id: "group:house", ActFor: ptr("user:dave@example.local")})); r.Group == nil {
		t.Fatal("magi for dave does not read the group")
	}
	_, err = e.alice.Get(ctx, api.GetRequest{Id: "group:none"})
	code(t, err, 404)
}

// knowledge:read-all reads the records of all owners with "all", on
// search, about, and neighbors. It changes nothing, and "all" without the
// scope is refused.
func TestReadAll(t *testing.T) {
	e := newEnv(t)
	me := must(e.alice.Self(ctx, api.SelfRequest{}))
	bike := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: "Bike"}))
	gift := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: me.Id, Relation: "gift-for-bob", Object: ptr(bike.Id)}))

	r := must(e.operator.Search(ctx, api.SearchRequest{Text: ptr("bike"), Types: []string{"entity"}, All: ptr(true)}))
	if len(r.Entities) != 1 || r.Entities[0].Id != bike.Id || !slices.Equal(r.Entities[0].Owners, []string{alice}) {
		t.Fatalf("all search: %+v", r.Entities)
	}
	a := must(e.operator.About(ctx, api.AboutRequest{Id: bike.Id, All: ptr(true)}))
	if len(a.Claims) != 1 || a.Claims[0].Id != gift.Id {
		t.Fatalf("all about: %+v", a.Claims)
	}
	n := must(e.operator.Neighbors(ctx, api.NeighborsRequest{Id: bike.Id, All: ptr(true)}))
	if len(n.Entities) != 2 || len(n.Claims) != 1 {
		t.Fatalf("all neighbors: %d entities, %d claims", len(n.Entities), len(n.Claims))
	}
	// Without "all", the scope reads only the records of the caller.
	if r := must(e.operator.Search(ctx, api.SearchRequest{Text: ptr("bike"), Types: []string{"entity"}})); len(r.Entities) != 0 {
		t.Fatal("read-all without all read alice's record")
	}
	// "all" needs the scope.
	_, err := e.magi.Search(ctx, api.SearchRequest{Text: ptr("bike"), All: ptr(true)})
	code(t, err, 403)
	_, err = e.bob.About(ctx, api.AboutRequest{Id: bike.Id, All: ptr(true)})
	code(t, err, 403)
	_, err = e.bob.Neighbors(ctx, api.NeighborsRequest{Id: bike.Id, All: ptr(true)})
	code(t, err, 403)
	// The scope changes nothing that it cannot change without it.
	_, err = e.operator.Change(ctx, api.ChangeRequest{Id: gift.Id, Operation: "retract"})
	code(t, err, 404)
}

func TestMerge(t *testing.T) {
	e := newEnv(t)
	me := must(e.alice.Self(ctx, api.SelfRequest{}))
	a := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dr. Rivera", Summary: ptr("Dentist")}))
	b := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Doctor Rivera", Properties: map[string]string{"phone": "555"}}))
	c1 := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: me.Id, Relation: "dentist", Object: &b.Id}))
	must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: b.Id, Relation: "works-at", Value: ptr("Maple Street Dental")}))
	other := must(e.bob.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Rivera"}))
	_, err := e.alice.Merge(ctx, api.MergeRequest{Keep: a.Id, Merge: other.Id})
	code(t, err, 404)

	m := must(e.alice.Merge(ctx, api.MergeRequest{Keep: a.Id, Merge: b.Id, Reason: ptr("the same dentist")}))
	got := must(e.alice.About(ctx, api.AboutRequest{Id: a.Id}))
	if len(got.Claims) != 2 || !slices.Contains(got.Entity.Aliases, "Doctor Rivera") || got.Entity.Properties["phone"] != "555" {
		t.Fatalf("after merge: %+v %d", got.Entity, len(got.Claims))
	}
	// The merged entity's id leads to the kept entity.
	if v := must(e.alice.About(ctx, api.AboutRequest{Id: b.Id})); v.Entity.Id != a.Id {
		t.Fatal("merged id does not lead to the kept entity")
	}
	if r := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("Doctor Rivera"), Types: []string{"entity"}})); len(r.Entities) != 1 || r.Entities[0].Id != a.Id {
		t.Fatalf("search after merge: %+v", r.Entities)
	}

	must(e.alice.Unmerge(ctx, api.UnmergeRequest{Change: m.Id}))
	got = must(e.alice.About(ctx, api.AboutRequest{Id: a.Id}))
	if len(got.Claims) != 0 || slices.Contains(got.Entity.Aliases, "Doctor Rivera") || got.Entity.Properties["phone"] != "" {
		t.Fatalf("after unmerge: %+v %d", got.Entity, len(got.Claims))
	}
	if c := must(e.alice.Get(ctx, api.GetRequest{Id: c1.Id})); *c.Claim.Object != b.Id {
		t.Fatal("unmerge did not move the claim back")
	}
	_, err = e.alice.Unmerge(ctx, api.UnmergeRequest{Change: m.Id})
	code(t, err, 400)
}

// TestLegacy opens a database of the first schema.
func TestLegacy(t *testing.T) {
	old := `CREATE TABLE nodes (id text PRIMARY KEY, owner text NOT NULL, kind text NOT NULL, label text NOT NULL, summary text NOT NULL DEFAULT '',
		properties jsonb NOT NULL DEFAULT '{}', ext_system text, ext_locator text, ext_context text, scope text NOT NULL, authored_by text,
		confidence double precision NOT NULL, created_ms bigint NOT NULL, updated_ms bigint NOT NULL, search_text text NOT NULL DEFAULT '');
	CREATE TABLE edges (id text PRIMARY KEY, owner text NOT NULL, from_node text NOT NULL REFERENCES nodes(id), to_node text NOT NULL REFERENCES nodes(id),
		relation text NOT NULL, properties jsonb NOT NULL DEFAULT '{}', confidence double precision NOT NULL, created_ms bigint NOT NULL);
	CREATE TABLE evidence (id text PRIMARY KEY, owner text NOT NULL, subject text NOT NULL, ref_kind text NOT NULL, ref text NOT NULL,
		stance text NOT NULL, note text, created_ms bigint NOT NULL, UNIQUE (subject, ref_kind, ref));
	INSERT INTO nodes VALUES ('nod_cal', 'user:alice@example.local', 'calendar', 'Family', 'Family calendar', '{}', 'nod_nc', 'family', NULL, 'private', NULL, 0.7, 1, 1, ''),
		('nod_nc', 'user:alice@example.local', 'system', 'Nextcloud', '', '{}', NULL, NULL, NULL, 'private', NULL, 0.6, 1, 1, '');
	INSERT INTO edges VALUES ('edg_1', 'user:alice@example.local', 'nod_cal', 'nod_nc', 'hosted-in', '{}', 1, 1);
	INSERT INTO evidence VALUES ('evd_1', 'user:alice@example.local', 'nod_cal', 'utterance', 'utt_1', 'supports', NULL, 1);`
	e := newEnv(t, old)
	a := must(e.alice.About(ctx, api.AboutRequest{Id: "nod_cal"}))
	if a.Entity.External == nil || len(a.Claims) != 1 || a.Claims[0].Relation != "hosted-in" || len(a.Evidence) != 1 {
		t.Fatalf("legacy: %+v", a)
	}
	if r := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("which calendar is in nextcloud")})); len(r.Claims) != 1 {
		t.Fatalf("legacy search: %+v", r.Hits)
	}
	// Opening again does not copy again.
	st2, err := store.Open(ctx, e.st.DB.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	st2.Close()
	var n int
	e.st.DB.QueryRow(ctx, `SELECT count(*) FROM entities`).Scan(&n)
	if n != 2 {
		t.Fatalf("entities after reopening: %d", n)
	}
}

// A record-episode with a key records one episode: the caller that lost
// the answer sends the request again and gets the first episode. A
// request with no key records a new episode each time.
func TestRecordEpisodeKey(t *testing.T) {
	e := newEnv(t)
	req := api.RecordEpisodeRequest{Key: ptr("turn/utt_1/abc"), Kind: "event", Title: "Dana visited", Owners: []string{alice}, ActFor: ptr(alice)}
	first := must(e.magi.RecordEpisode(ctx, req))
	again := must(e.magi.RecordEpisode(ctx, req))
	if again.Id != first.Id {
		t.Fatalf("the second request with the key made %s, want %s", again.Id, first.Id)
	}
	other := must(e.magi.RecordEpisode(ctx, api.RecordEpisodeRequest{Kind: "event", Title: "Dana visited", Owners: []string{alice}, ActFor: ptr(alice)}))
	if other.Id == first.Id {
		t.Fatal("a request with no key gave the episode of a key")
	}
	var n int
	if err := e.st.DB.QueryRow(ctx, `SELECT count(*) FROM episodes WHERE title = 'Dana visited'`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("%d episodes, %v; want 2", n, err)
	}
	// The key of an episode that the caller cannot see gives no episode.
	_, err := e.bob.RecordEpisode(ctx, api.RecordEpisodeRequest{Key: ptr("turn/utt_1/abc"), Kind: "event", Title: "Other"})
	code(t, err, 409)
}

// lastChange is the newest change of record id, as alice reads it.
func lastChange(t *testing.T, c *api.KnowledgeClient, id string) (api.Change, int) {
	t.Helper()
	h := must(c.History(ctx, api.HistoryRequest{Id: id}))
	if len(h.Changes) == 0 {
		t.Fatalf("no history of %s", id)
	}
	return h.Changes[len(h.Changes)-1], len(h.Changes)
}

func jsonOf(t *testing.T, s *string) map[string]any {
	t.Helper()
	if s == nil {
		t.Fatal("no JSON")
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(*s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// TestAuditRows checks the history rows of the writes that change a record
// in place: one row when a field changes, and none for the same write again.
func TestAuditRows(t *testing.T) {
	e := newEnv(t)
	dana := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dana", Utterance: ptr("utt_1")}))
	if _, n := lastChange(t, e.alice, dana.Id); n != 1 {
		t.Fatalf("%d rows after the create", n)
	}
	time.Sleep(2 * time.Millisecond)
	must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dana", Aliases: []string{"sis"}, Utterance: ptr("utt_2")}))
	c, n := lastChange(t, e.alice, dana.Id)
	if n != 2 || c.Operation != "edit" || *c.Utterance != "utt_2" {
		t.Fatalf("edit row: %d rows, %+v", n, c)
	}
	if b, a := jsonOf(t, c.Before), jsonOf(t, c.After); fmt.Sprint(b) != "map[aliases:[]]" || fmt.Sprint(a) != "map[aliases:[sis]]" {
		t.Fatalf("edit before %v, after %v", b, a)
	}
	stamp := must(e.alice.Get(ctx, api.GetRequest{Id: dana.Id})).Entity.UpdatedMs
	if stamp <= dana.UpdatedMs {
		t.Fatalf("the edit did not change updated_ms %d", stamp)
	}
	time.Sleep(2 * time.Millisecond)
	must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dana", Aliases: []string{"sis"}}))
	must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "sis"}))
	if _, n := lastChange(t, e.alice, dana.Id); n != 2 {
		t.Fatalf("the same put again wrote a row: %d rows", n)
	}
	if got := must(e.alice.Get(ctx, api.GetRequest{Id: dana.Id})); got.Entity.UpdatedMs != stamp {
		t.Fatal("the same put again changed updated_ms")
	}
	// A summary of an entity with no summary is a change; a second summary is not.
	must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dana", Summary: ptr("My sister")}))
	must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dana", Summary: ptr("Other")}))
	if c, n := lastChange(t, e.alice, dana.Id); n != 3 || !strings.Contains(*c.After, "My sister") {
		t.Fatalf("summary edit: %d rows, %+v", n, c)
	}

	// An episode: an edit row only for a change. The same refs again add nothing.
	ep := must(e.alice.RecordEpisode(ctx, api.RecordEpisodeRequest{Kind: "task", Title: "Plan the party"}))
	edit := api.RecordEpisodeRequest{Id: &ep.Id, Outcome: ptr("done"), Refs: []api.Ref{{Kind: "workflow-run", Ref: "run_1"}}}
	must(e.alice.RecordEpisode(ctx, edit))
	c, n = lastChange(t, e.alice, ep.Id)
	if n != 2 || c.Operation != "edit" || jsonOf(t, c.After)["outcome"] != "done" || jsonOf(t, c.Before)["outcome"] != nil {
		t.Fatalf("episode edit: %d rows, %+v", n, c)
	}
	if _, ok := jsonOf(t, c.After)["title"]; ok {
		t.Fatalf("the edit names a field that did not change: %s", *c.After)
	}
	again := must(e.alice.RecordEpisode(ctx, edit))
	if _, n := lastChange(t, e.alice, ep.Id); n != 2 || len(again.Refs) != 1 {
		t.Fatalf("the same edit again: %d rows, refs %+v", n, again.Refs)
	}
	_, err := e.bob.RecordEpisode(ctx, api.RecordEpisodeRequest{Id: &ep.Id, Outcome: ptr("failed")})
	code(t, err, 404)

	// Evidence: create, edit, and nothing for the same link.
	lives := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: dana.Id, Relation: "lives-in", Value: ptr("Tucson")}))
	ref := api.Ref{Kind: "url", Ref: "https://example.local/dana"}
	v := must(e.alice.LinkEvidence(ctx, api.LinkEvidenceRequest{Subject: lives.Id, Ref: ref}))
	if c, n := lastChange(t, e.alice, v.Id); n != 1 || c.Operation != "create" || c.Record != v.Id {
		t.Fatalf("evidence create: %d rows, %+v", n, c)
	}
	must(e.alice.LinkEvidence(ctx, api.LinkEvidenceRequest{Subject: lives.Id, Ref: ref, Stance: ptr("contradicts")}))
	c, n = lastChange(t, e.alice, v.Id)
	if n != 2 || c.Operation != "edit" || jsonOf(t, c.Before)["stance"] != "supports" || jsonOf(t, c.After)["stance"] != "contradicts" {
		t.Fatalf("evidence edit: %d rows, %+v", n, c)
	}
	must(e.alice.LinkEvidence(ctx, api.LinkEvidenceRequest{Subject: lives.Id, Ref: ref, Stance: ptr("contradicts")}))
	if _, n := lastChange(t, e.alice, v.Id); n != 2 {
		t.Fatalf("the same link again wrote a row: %d rows", n)
	}

	// A group: create, edit, and nothing for the same put. A removed owner
	// still reads the history of the change.
	g := api.PutGroupRequest{Id: "group:house", Label: "House", Members: []string{alice, bob}, Owners: []string{alice, bob}}
	must(e.alice.PutGroup(ctx, g))
	if c, n := lastChange(t, e.alice, g.Id); n != 1 || c.Operation != "create" {
		t.Fatalf("group create: %d rows, %+v", n, c)
	}
	must(e.alice.PutGroup(ctx, g))
	if _, n := lastChange(t, e.alice, g.Id); n != 1 {
		t.Fatalf("the same group again wrote a row: %d rows", n)
	}
	g.Members, g.Owners = []string{alice}, []string{alice}
	must(e.alice.PutGroup(ctx, g))
	c, n = lastChange(t, e.bob, g.Id)
	if n != 2 || c.Operation != "edit" || !strings.Contains(*c.Before, bob) || strings.Contains(*c.After, `"label"`) {
		t.Fatalf("group edit: %d rows, %+v", n, c)
	}

	// An update keeps the old end of the claim in before.
	visit := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: dana.Id, Relation: "visits", Value: ptr("May"), ValidToMs: ptr(uint64(4102444800000))}))
	must(e.alice.Change(ctx, api.ChangeRequest{Id: visit.Id, Operation: "update", Set: map[string]string{"value": "June"}}))
	c, _ = lastChange(t, e.alice, visit.Id)
	if b := jsonOf(t, c.Before); c.Operation != "update" || b["valid_to_ms"] != float64(4102444800000) {
		t.Fatalf("update before: %+v", c)
	}

	// A retraction keeps the statuses: the entity takes a current and an
	// ended claim with it.
	ended := must(e.alice.Get(ctx, api.GetRequest{Id: visit.Id})).Claim
	if ended.Status != "ended" {
		t.Fatalf("claim status %s, want ended", ended.Status)
	}
	must(e.alice.Change(ctx, api.ChangeRequest{Id: dana.Id, Operation: "retract"}))
	c, _ = lastChange(t, e.alice, dana.Id)
	st, _ := jsonOf(t, c.Before)["status"].(map[string]any)
	if c.Operation != "retract" || st[dana.Id] != "current" || st[lives.Id] != "current" || st[visit.Id] != "ended" {
		t.Fatalf("retraction before: %+v", c)
	}
	// An erase keeps no statuses.
	me := must(e.alice.Self(ctx, api.SelfRequest{}))
	pw := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: me.Id, Relation: "password", Value: ptr("hunter2")}))
	must(e.alice.Change(ctx, api.ChangeRequest{Id: pw.Id, Operation: "retract", Erase: ptr(true)}))
	if c, _ := lastChange(t, e.alice, pw.Id); c.Before != nil {
		t.Fatalf("an erase kept the statuses: %s", *c.Before)
	}

	// An unmerge names the merge that it undoes.
	a := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dr. Rivera"}))
	b := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Doctor Rivera"}))
	m := must(e.alice.Merge(ctx, api.MergeRequest{Keep: a.Id, Merge: b.Id}))
	u := must(e.alice.Unmerge(ctx, api.UnmergeRequest{Change: m.Id}))
	if u.Undoes == nil || *u.Undoes != m.Id || m.Undoes != nil {
		t.Fatalf("unmerge undoes %v, merge undoes %v", u.Undoes, m.Undoes)
	}
}

// TestAuditOrigin checks via and origin over HTTP with the generated client.
func TestAuditOrigin(t *testing.T) {
	e := newEnv(t)
	// A service that acts for a person: the person is the actor, the
	// service is via.
	x := must(e.magi.PutEntity(ctx, api.PutEntityRequest{Kind: "place", Label: "Tucson", ActFor: ptr(alice)}))
	c, _ := lastChange(t, e.alice, x.Id)
	if c.Actor != alice || c.Via == nil || *c.Via != "service:magi" {
		t.Fatalf("act_for: actor %s, via %v", c.Actor, c.Via)
	}
	y := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "place", Label: "Phoenix"}))
	if c, _ := lastChange(t, e.alice, y.Id); c.Actor != alice || c.Via != nil {
		t.Fatalf("own write: actor %s, via %v", c.Actor, c.Via)
	}

	// The origin: a JSON object of at most 2048 bytes.
	pad := func(n int) string { return `{"note":"` + strings.Repeat("x", n-len(`{"note":""}`)) + `"}` }
	_, err := e.magi.PutEntity(ctx, api.PutEntityRequest{Kind: "place", Label: "Mesa", ActFor: ptr(alice), Origin: ptr(pad(maxOrigin + 1))})
	code(t, err, 400)
	if !strings.Contains(err.Error(), "origin is longer than 2048 bytes") {
		t.Fatalf("2049 bytes: %v", err)
	}
	for _, bad := range []string{`["persona"]`, `"magi"`, `null`, `{"a":1} x`, `{"a":"\u0000"}`} {
		_, err = e.magi.AssertClaim(ctx, api.AssertClaimRequest{Subject: x.Id, Relation: "near", Value: ptr("Mesa"), ActFor: ptr(alice), Origin: ptr(bad)})
		code(t, err, 400)
		if !strings.Contains(err.Error(), "origin must be a JSON object") {
			t.Fatalf("origin %s: %v", bad, err)
		}
	}
	if s := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("Mesa")})); len(s.Hits) != 0 {
		t.Fatalf("a write with a bad origin made a record: %+v", s.Hits)
	}
	full := pad(maxOrigin)
	z := must(e.magi.PutEntity(ctx, api.PutEntityRequest{Kind: "place", Label: "Mesa", ActFor: ptr(alice), Origin: &full}))
	if c, _ := lastChange(t, e.alice, z.Id); len(jsonOf(t, c.Origin)["note"].(string)) != maxOrigin-len(`{"note":""}`) {
		t.Fatalf("2048 bytes: origin %v", c.Origin)
	}
	origin := `{"persona": "magi", "tool": "change_knowledge", "utterance": "utt_7"}`
	r := must(e.magi.Change(ctx, api.ChangeRequest{Id: z.Id, Operation: "fix", Set: map[string]string{"summary": "A city"}, ActFor: ptr(alice), Origin: &origin}))
	if o := jsonOf(t, r.Change.Origin); o["persona"] != "magi" || o["tool"] != "change_knowledge" || o["utterance"] != "utt_7" {
		t.Fatalf("change origin: %v", o)
	}
}

// TestAuditLog checks history with an empty id: the changes of all
// records that the caller owns, newest first, cut by since_ms and limit.
func TestAuditLog(t *testing.T) {
	e := newEnv(t)
	dana := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dana"}))
	must(e.bob.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Bob's friend"}))
	time.Sleep(2 * time.Millisecond)
	lives := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: dana.Id, Relation: "lives-in", Value: ptr("Tucson")}))
	time.Sleep(2 * time.Millisecond)
	since := uint64(time.Now().UnixMilli())
	time.Sleep(2 * time.Millisecond)
	must(e.alice.Change(ctx, api.ChangeRequest{Id: lives.Id, Operation: "fix", Set: map[string]string{"value": "Phoenix"}}))
	must(e.bob.PutEntity(ctx, api.PutEntityRequest{Kind: "place", Label: "Bob's town"}))

	h := must(e.alice.History(ctx, api.HistoryRequest{}))
	var got []string
	for _, c := range h.Changes {
		got = append(got, c.Operation+" "+c.Record)
	}
	if want := []string{"fix " + lives.Id, "create " + lives.Id, "create " + dana.Id}; !slices.Equal(got, want) {
		t.Fatalf("audit log of alice = %v, want %v", got, want)
	}
	if h := must(e.alice.History(ctx, api.HistoryRequest{SinceMs: &since})); len(h.Changes) != 1 || h.Changes[0].Operation != "fix" {
		t.Fatalf("since_ms: %+v", h.Changes)
	}
	if h := must(e.alice.History(ctx, api.HistoryRequest{Limit: ptr(uint64(2))})); len(h.Changes) != 2 || h.Changes[0].Operation != "fix" {
		t.Fatalf("limit 2: %+v", h.Changes)
	}
	// The limit of the history of one record keeps the newest changes, oldest first.
	if h := must(e.alice.History(ctx, api.HistoryRequest{Id: lives.Id, Limit: ptr(uint64(1))})); len(h.Changes) != 1 || h.Changes[0].Operation != "fix" {
		t.Fatalf("limit 1 of a record: %+v", h.Changes)
	}
	if h := must(e.alice.History(ctx, api.HistoryRequest{Id: lives.Id})); len(h.Changes) != 2 || h.Changes[0].Operation != "create" {
		t.Fatalf("history of a record: %+v", h.Changes)
	}
	if h := must(e.carol.History(ctx, api.HistoryRequest{})); len(h.Changes) != 0 {
		t.Fatalf("carol read the changes of others: %+v", h.Changes)
	}
	// A service that acts for alice reads her audit log.
	if h := must(e.magi.History(ctx, api.HistoryRequest{ActFor: ptr(alice)})); len(h.Changes) != 3 {
		t.Fatalf("act_for: %+v", h.Changes)
	}

	// More changes than the maximum: 0 gives 100, 5000 gives 1000.
	if _, err := e.st.DB.Exec(ctx, `INSERT INTO changes (id, record, operation, actor, owners, at_ms)
		SELECT 'chg_many_' || i, 'ent_many', 'edit', $1, ARRAY[$1], i FROM generate_series(1, 1200) i`, alice); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ limit, want uint64 }{{0, 100}, {5000, 1000}, {1000, 1000}, {150, 150}} {
		h := must(e.alice.History(ctx, api.HistoryRequest{Limit: &c.limit}))
		if uint64(len(h.Changes)) != c.want || h.Changes[0].Operation != "fix" {
			t.Fatalf("limit %d: %d changes, want %d", c.limit, len(h.Changes), c.want)
		}
	}
}

// TestNamed: named through the HTTP transport gives the things that a text
// names, for the person of act_for. A thing of an other person and a
// document are not given, and a long text is refused.
func TestNamed(t *testing.T) {
	e := newEnv(t)
	zest := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: "Zest"}))
	must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "document", Label: "Frontend"}))
	must(e.bob.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: "Corndogs"}))

	r := must(e.magi.Named(ctx, api.NamedRequest{Text: "which apps use zest or corndogs for the frontend?", ActFor: ptr(alice)}))
	if len(r.Entities) != 1 || r.Entities[0].Id != zest.Id {
		t.Fatalf("entities %+v, want only Zest", r.Entities)
	}
	if r := must(e.alice.Named(ctx, api.NamedRequest{Text: "which apps use it?"})); len(r.Entities) != 0 {
		t.Fatalf("not named: %+v", r)
	}
	_, err := e.alice.Named(ctx, api.NamedRequest{Text: strings.Repeat("x", 4097)})
	code(t, err, 400)
	if !strings.Contains(err.Error(), "text is too long") {
		t.Fatalf("long text: %v", err)
	}
}

// TestIncoming: incoming through the HTTP transport gives the claims that
// point to a thing that the text names, with their subjects. An unknown
// thing and a long text are refused.
func TestIncoming(t *testing.T) {
	e := newEnv(t)
	thing := func(label string) api.Entity {
		return must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: label}))
	}
	zest, firepit, vcsstar := thing("Zest"), thing("Firepit"), thing("VCSStar")
	uses := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: firepit.Id, Relation: "uses", Object: &zest.Id}))
	webUI := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: vcsstar.Id, Relation: "web-ui-built-with", Object: &zest.Id}))
	must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: zest.Id, Relation: "uses", Object: ptr(thing("npm").Id)}))

	r := must(e.magi.Incoming(ctx, api.IncomingRequest{Id: zest.Id, Text: "which apps use zest?", ActFor: ptr(alice)}))
	if len(r.Claims) != 2 || r.Claims[0].Id != uses.Id || r.Claims[1].Id != webUI.Id {
		t.Fatalf("claims %+v, want uses and web-ui-built-with", r.Claims)
	}
	var labels []string
	for _, x := range r.Entities {
		labels = append(labels, x.Label)
	}
	if slices.Sort(labels); !slices.Equal(labels, []string{"Firepit", "VCSStar"}) {
		t.Fatalf("entities %v", labels)
	}
	if r := must(e.alice.Incoming(ctx, api.IncomingRequest{Id: zest.Id, Text: "which apps use it?"})); len(r.Claims) != 0 || len(r.Entities) != 0 {
		t.Fatalf("not named: %+v", r)
	}
	// Bob cannot read Zest.
	_, err := e.bob.Incoming(ctx, api.IncomingRequest{Id: zest.Id, Text: "which apps use zest?"})
	code(t, err, 404)
	_, err = e.alice.Incoming(ctx, api.IncomingRequest{Id: zest.Id, Text: strings.Repeat("x", 4097)})
	code(t, err, 400)
	if !strings.Contains(err.Error(), "text is too long") {
		t.Fatalf("long text: %v", err)
	}
}

// TestPointed: named and incoming with pointed through the HTTP transport.
// "frontend" outweighs the common word "zest" in "which apps use zest for
// the frontend". Without pointed, Zest is not named and has no incoming
// claims. With pointed, named gives Zest and incoming gives its claims.
func TestPointed(t *testing.T) {
	e := newEnv(t)
	thing := func(label string) api.Entity {
		return must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: label}))
	}
	zest, frontend := thing("Zest"), thing("frontend/")
	var uses []string
	for i := range 6 {
		uses = append(uses, must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: thing(fmt.Sprintf("Zest app %d", i)).Id, Relation: "uses", Object: &zest.Id})).Id)
	}
	const text = "which apps use zest for the frontend"
	ids := func(es []api.Entity) []string {
		out := []string{}
		for _, x := range es {
			out = append(out, x.Id)
		}
		return out
	}
	r := must(e.magi.Named(ctx, api.NamedRequest{Text: text, ActFor: ptr(alice)}))
	if got := ids(r.Entities); !slices.Equal(got, []string{frontend.Id}) {
		t.Fatalf("not pointed: entities %v, want only frontend/ %s", got, frontend.Id)
	}
	if r := must(e.magi.Incoming(ctx, api.IncomingRequest{Id: zest.Id, Text: text, ActFor: ptr(alice)})); len(r.Claims) != 0 {
		t.Fatalf("not pointed: claims %+v, want none", r.Claims)
	}
	r = must(e.magi.Named(ctx, api.NamedRequest{Text: text, ActFor: ptr(alice), Pointed: ptr(true)}))
	if got := ids(r.Entities); !slices.Equal(got, []string{frontend.Id, zest.Id}) {
		t.Fatalf("pointed: entities %v, want frontend/ %s and Zest %s", got, frontend.Id, zest.Id)
	}
	in := must(e.magi.Incoming(ctx, api.IncomingRequest{Id: zest.Id, Text: text, ActFor: ptr(alice), Pointed: ptr(true)}))
	var got []string
	for _, c := range in.Claims {
		got = append(got, c.Id)
	}
	if !slices.Equal(got, uses) || len(in.Entities) != len(uses) {
		t.Fatalf("pointed: claims %v, want %v; %d entities", got, uses, len(in.Entities))
	}
	// Bob cannot read Zest, also with pointed.
	_, err := e.bob.Incoming(ctx, api.IncomingRequest{Id: zest.Id, Text: text, Pointed: ptr(true)})
	code(t, err, 404)
}
