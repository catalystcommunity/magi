package compose

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/authntest"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
	knowledgeserver "github.com/catalystcommunity/magi/primitives/knowledge/server"
	knowledgestore "github.com/catalystcommunity/magi/primitives/knowledge/store"
)

// testDatabase makes a new database on MAGI_TEST_DATABASE_URL and drops
// it after the test.
func testDatabase(t *testing.T, prefix string) string {
	t.Helper()
	base := os.Getenv("MAGI_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("MAGI_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		admin.Close(ctx)
	})
	u, _ := url.Parse(base)
	u.Path = "/" + name
	return u.String()
}

// testDatabaseAsRole is testDatabase with a new role that owns the database
// and is not a superuser, as in an installation. A superuser skips
// row-level security, so a store that depends on it (conversation) needs
// such a role.
func testDatabaseAsRole(t *testing.T, prefix string) string {
	t.Helper()
	base := os.Getenv("MAGI_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("MAGI_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	pw := make([]byte, 12)
	rand.Read(pw)
	password := hex.EncodeToString(pw)
	for _, q := range []string{
		"CREATE ROLE " + name + " LOGIN NOSUPERUSER NOBYPASSRLS PASSWORD '" + password + "'",
		"CREATE DATABASE " + name + " OWNER " + name,
	} {
		if _, err := admin.Exec(ctx, q); err != nil {
			admin.Close(ctx)
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Exec(ctx, "DROP ROLE IF EXISTS "+name)
		admin.Close(ctx)
	})
	u, _ := url.Parse(base)
	u.User = url.UserPassword(name, password)
	u.Path = "/" + name
	return u.String()
}

// graphSystem is a System with a knowledge service on a new test database
// (MAGI_TEST_DATABASE_URL). The magi service acts for the person.
func graphSystem(t *testing.T) *System {
	t.Helper()
	ctx := context.Background()
	st, err := knowledgestore.Open(ctx, testDatabase(t, "compose_graph"))
	if err != nil {
		t.Fatal(err)
	}
	iss := authntest.New(t)
	srv := &rpc.Server{Verifier: iss.Verifier(t), Log: slog.New(slog.DiscardHandler)}
	knowledgeserver.Register(srv, &knowledgeserver.Service{Store: st})
	ts := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(func() {
		ts.Close()
		st.Close()
	})
	testIssuer, testVerifier = iss, srv.Verifier
	tok, err := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService,
		Scopes: []string{knowledgeserver.ScopeActAs, knowledgeserver.ScopeUndo, knowledgeserver.ScopePromote, "workflow:act-as", "workflow:worker", "workflow:decide"}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return &System{Log: slog.New(slog.DiscardHandler), Cfg: Config{ServiceToken: tokens.Static(tok)},
		Knowledge: knowledgeapi.NewKnowledgeClient(rpc.NewClient(ts.URL, rpc.StaticToken(tok)))}
}

// The issuer and verifier of the newest graphSystem, for more services.
var (
	testIssuer   *authntest.Issuer
	testVerifier *authn.Verifier
)

const graphOwner = "user:kg-test@example.local"

func rememberAll(t *testing.T, s *System, facts ...fact) {
	t.Helper()
	for _, f := range facts {
		if _, note, err := s.remember(context.Background(), graphOwner, "Kim", f, true, nil); err != nil || strings.HasPrefix(note, "Not recorded") {
			t.Fatalf("remember %+v: %v %s", f, err, note)
		}
	}
}

// A question about the person reaches two steps: me -> vet -> clinic,
// also when other words of the question ("book") match other entities.
func TestContextFollowsTwoSteps(t *testing.T) {
	s := graphSystem(t)
	rememberAll(t, s,
		fact{subject: "me", relation: "dentist", object: "Dr. Rivera at Maple Street Dental", objectKind: "person"},
		fact{subject: "Maple Street Dental", relation: "books-through", object: "Zocdoc"},
		fact{subject: "me", relation: "vet", object: "Dr. Okafor at Birch Lane Animal Clinic", objectKind: "person"},
		fact{subject: "Birch Lane Animal Clinic", relation: "books-through", object: "PetDesk"},
		fact{subject: "me", relation: "sister", object: "Dana", objectKind: "person"},
	)
	got, _ := s.knowledgeContext(context.Background(), graphOwner, "How do I book the vet?")
	if !strings.Contains(got, "Birch Lane Animal Clinic books-through PetDesk") {
		t.Fatalf("context has no clinic booking:\n%s", got)
	}
}

// A question that describes a thing gets that thing first, before things
// with a short label that shares one word. A question that names a thing
// gets that thing first.
func TestContextDescribedThing(t *testing.T) {
	s := graphSystem(t)
	ctx := context.Background()
	rememberAll(t, s,
		fact{subject: "Ember", relation: "is-a", value: "forum for communities", summary: "forum for communities"},
		fact{subject: "Lantern", relation: "is-a", value: "static site generator", summary: "static site generator"},
		fact{subject: "Corndogs", relation: "is-a", value: "task-state service", summary: "task-state service"},
		fact{subject: "Corndogs", relation: "written-in", object: "Go"},
		fact{subject: "Gleam", relation: "is-a", value: "functional language", summary: "functional language"},
		// Two words of the naming question describe Lark: the name still wins.
		fact{subject: "Lark", relation: "is-a", value: "language server written in Rust", summary: "language server written in Rust"},
	)
	for _, l := range []string{"frontend/theme.css", "endorsements", "Robin Vale"} {
		if _, err := s.Knowledge.PutEntity(ctx, knowledgeapi.PutEntityRequest{Kind: "thing", Label: l, ActFor: ptr(graphOwner)}); err != nil {
			t.Fatal(err)
		}
	}
	for text, want := range map[string]string{
		"What front-end framework does the forum project use?": "Ember",
		"What language is Corndogs written in?":                "Corndogs",
	} {
		got, _ := s.knowledgeContext(ctx, graphOwner, text)
		if !regexp.MustCompile(`^- \[ent_[^\]]+\] ` + want + ` \(`).MatchString(got) {
			t.Errorf("%q: want %s first:\n%s", text, want, got)
		}
	}
}

// A fix with "X at Y" keeps the shape of the graph.
func TestFixShapesObject(t *testing.T) {
	s := graphSystem(t)
	ctx := context.Background()
	rememberAll(t, s, fact{subject: "me", relation: "dentist", object: "Dr. Rivera", objectKind: "person"})
	items, _, _, err := s.knowledgeView(ctx, graphOwner, "dentist", "", 4, false, false)
	if err != nil || len(items) == 0 {
		t.Fatal(err)
	}
	id := ""
	for _, it := range items {
		for _, f := range it.Facts {
			if f.Relation == "dentist" {
				id = f.Id
			}
		}
	}
	if _, err := s.changeRecord(ctx, graphOwner, "Kim", id, "update", "", "Dr. Chen at Oak Hill Dental", "switched", false, nil); err != nil {
		t.Fatal(err)
	}
	got, _ := s.knowledgeContext(ctx, graphOwner, "Who is my dentist?")
	// A fact can end with "(since <date>)"; the time of the run decides.
	if !regexp.MustCompile(`dentist Dr\. Chen( \(since [^)]*\))?(\n|$)`).MatchString(got) || strings.Contains(got, "Chen at Oak") {
		t.Fatalf("context:\n%s", got)
	}
	if got, _ := s.knowledgeContext(ctx, graphOwner, "Where does Dr. Chen work?"); !strings.Contains(got, "Dr. Chen works-at Oak Hill Dental") {
		t.Fatalf("context:\n%s", got)
	}
}

// knowledge-history with an empty id is the audit log of the caller: the
// changes of the own records, newest first, with via, origin, and undoes.
// It goes through the Magi API with a user token.
func TestKnowledgeAuditLog(t *testing.T) {
	s := graphSystem(t)
	ctx := context.Background()
	rememberAll(t, s,
		fact{subject: "Dana", subjectKind: "person", relation: "birthday", value: "March 3, 1990"},
		fact{subject: "Danielle", subjectKind: "person", relation: "lives-in", value: "Tucson"},
	)
	const other = "user:lee@example.local"
	if _, note, err := s.remember(ctx, other, "Lee", fact{subject: "me", relation: "lives-in", value: "Boise"}, true, nil); err != nil || strings.HasPrefix(note, "Not recorded") {
		t.Fatalf("remember for %s: %v %s", other, err, note)
	}
	srv := &rpc.Server{Verifier: testVerifier, Log: s.Log}
	srv.Register("MagiService", magiapi.MagiServiceOps(&Service{S: s}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	client := func(subject string) *magiapi.MagiClient {
		tok, err := testIssuer.Issue(authn.Principal{Subject: subject, Kind: authn.KindUser}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return magiapi.NewMagiClient(rpc.NewClient(h.URL, rpc.StaticToken(tok)))
	}
	kim, lee := client(graphOwner), client(other)

	before, err := kim.KnowledgeHistory(ctx, magiapi.KnowledgeHistoryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Changes) == 0 {
		t.Fatal("no audit log")
	}
	for i, c := range before.Changes {
		if c.Actor != graphOwner || c.Via == nil || *c.Via != "service:magi" {
			t.Fatalf("change of another person or with no via: %+v", c)
		}
		if i > 0 && c.AtMs > before.Changes[i-1].AtMs {
			t.Fatalf("not newest first: %+v", before.Changes)
		}
	}

	ids := map[string]string{}
	found, err := s.Knowledge.Search(s.AsService(ctx), knowledgeapi.SearchRequest{Text: ptr("Dana Danielle"), Types: []string{"entity"}, ActFor: ptr(graphOwner)})
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range found.Entities {
		ids[e.Label] = e.Id
	}
	time.Sleep(2 * time.Millisecond)
	since := uint64(time.Now().UnixMilli())
	time.Sleep(2 * time.Millisecond)
	merged, err := kim.MergeKnowledge(ctx, magiapi.MergeKnowledgeRequest{Keep: ids["Dana"], Merge: ids["Danielle"], Reason: ptr("the same person")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := kim.UnmergeKnowledge(ctx, magiapi.UnmergeKnowledgeRequest{Change: merged.Change.Id}); err != nil {
		t.Fatal(err)
	}

	last, err := kim.KnowledgeHistory(ctx, magiapi.KnowledgeHistoryRequest{Limit: ptr(uint64(1))})
	if err != nil {
		t.Fatal(err)
	}
	if len(last.Changes) != 1 || last.Changes[0].Operation != "unmerge" || last.Changes[0].Undoes == nil || *last.Changes[0].Undoes != merged.Change.Id {
		t.Fatalf("limit 1: %+v", last.Changes)
	}
	var origin map[string]string
	if o := last.Changes[0].Origin; o == nil || json.Unmarshal([]byte(*o), &origin) != nil || origin["tool"] != "unmerge-knowledge" || origin["by"] != graphOwner {
		t.Fatalf("origin of the unmerge: %v", origin)
	}
	recent, err := kim.KnowledgeHistory(ctx, magiapi.KnowledgeHistoryRequest{SinceMs: &since})
	if err != nil {
		t.Fatal(err)
	}
	var ops []string
	for _, c := range recent.Changes {
		ops = append(ops, c.Operation)
	}
	if !slices.Equal(ops, []string{"unmerge", "merge"}) {
		t.Fatalf("since_ms: %v", ops)
	}

	// The other person reads only the own changes.
	theirs, err := lee.KnowledgeHistory(ctx, magiapi.KnowledgeHistoryRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(theirs.Changes) == 0 {
		t.Fatal("no audit log of the other person")
	}
	for _, c := range theirs.Changes {
		if c.Actor != other {
			t.Fatalf("the other person read a change of %s: %+v", c.Actor, c)
		}
	}
}

// docQuestions are the sparse questions of a retrieval eval (2026-12-28)
// that got no help: the document that answers each one, with its source.
var docQuestions = []struct{ question, title, source, fact string }{
	{"503 from envoy after a rollout but the pod is ready", "Catalyst cluster: Contour OOM stops route updates", "catalyst-contour.md", "Envoy answers 503 after a rollout"},
	{"solid input loses focus each keystroke in a list", "SolidJS: inputs inside <For> lose focus when the array is rebuilt", "solidjs-for-focus.md", "focus on each keystroke"},
	{"catalystlinkkeys tools.sh up fails: port already in use", "Dev Postgres on host port 5433 (catalystlinkkeys)", "catalystlinkkeys-postgres.md", "port already in use"},
}

// docGraph is the shape of the eval graph: the three documents of
// docQuestions, imported as learn-document does, and noise. The noise is
// the things of the turn log (Envoy, solid(), list, Solid, csilctl,
// tools.sh, CatalystLinkKeys), one-off things whose labels and summaries
// have the common words of the questions, and three unrelated documents.
func docGraph(t *testing.T) *System {
	t.Helper()
	s := graphSystem(t)
	ctx := s.AsService(context.Background())
	put := func(kind, label, summary string, links int) {
		t.Helper()
		x, err := s.Knowledge.PutEntity(ctx, knowledgeapi.PutEntityRequest{Kind: kind, Label: label, Summary: optional(summary),
			Owners: []string{studyOwner}, Readers: []string{graphOwner}})
		if err != nil {
			t.Fatal(err)
		}
		for i := range links {
			to, err := s.Knowledge.PutEntity(ctx, knowledgeapi.PutEntityRequest{Kind: "thing", Label: fmt.Sprintf("%s part %d", label, i),
				Owners: []string{studyOwner}, Readers: []string{graphOwner}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Knowledge.AssertClaim(ctx, knowledgeapi.AssertClaimRequest{Subject: x.Id, Relation: "uses", Object: &to.Id,
				Owners: []string{studyOwner}, Readers: []string{graphOwner}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	put("thing", "Envoy", "proxy of the cluster", 6)
	put("thing", "Catalyst", "", 8)
	for _, l := range []string{"solid()", "Solid", "list", "tools.sh", "CatalystLinkKeys"} {
		put("thing", l, "", 3)
	}
	put("thing", "csilctl", "", 0)
	for i := range 12 {
		put("thing", fmt.Sprintf("Catalyst service %d", i), "a service of the Catalyst cluster with a list of pods that are ready", 0)
	}
	for i := range 10 {
		put("thing", fmt.Sprintf("Solid widget %d", i), "solid input widget for a list", 0)
		put("thing", fmt.Sprintf("Port map %d", i), "port in use by a tool that fails", 0)
	}
	put("document", "Rollout notes", "How a rollout of the web app goes.", 0)
	put("document", "Reading list", "Books to read next.", 0)
	put("document", "Router ports", "Which port each router uses.", 0)

	s.LibrarianModel = &sectionModel{
		sections: []string{docQuestions[0].title, "Symptoms", "Cause", docQuestions[1].title, "Why focus goes", "Keep focus", docQuestions[2].title, "Ports"},
		answers: map[string]string{
			"Symptoms": thingItem("Envoy", "answers", "503 after a rollout", "") + "," + thingItem("pod", "is", "Ready", ""),
			"Cause":    thingItem("Contour", "status", "OOMKilled", "") + "," + thingItem("Envoy", "gets-route-updates-from", "Contour", ""),
			"Why focus goes": thingItem("For component", "keys-rows-by", "reference", "") + "," +
				thingItem("input element", "loses", "focus on each keystroke", ""),
			"Keep focus": thingItem("array", "keeps", "the same objects", ""),
			"Ports": thingItem("dev Postgres", "listens-on", "host port 5433", "") + "," +
				thingItem("tools.sh", "fails-with", "port already in use", ""),
		}}
	texts := []string{
		"# " + docQuestions[0].title + "\n\nNotes from the incident review.\n\n## Symptoms\n- Envoy answers 503 after a rollout.\n- The pod is Ready.\n\n" +
			"## Cause\n- Contour was OOMKilled.\n- Envoy gets no route updates from Contour.\n",
		"# " + docQuestions[1].title + "\n\nNotes from the admin app.\n\n## Why focus goes\n- The For component keys each row by reference.\n" +
			"- The input element loses focus on each keystroke in the list.\n\n## Keep focus\n- The array keeps the same objects.\n",
		"# " + docQuestions[2].title + "\n\nNotes for the dev setup.\n\n## Ports\n- The dev Postgres listens on host port 5433.\n" +
			"- tools.sh up fails with port already in use.\n",
	}
	for i, q := range docQuestions {
		if _, err := s.learnDocument(ctx, graphOwner, magiapi.LearnDocumentRequest{Title: q.title, Text: texts[i], Source: q.source}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// The document that answers a sparse question is in the context, with
// its source and its fact that answers the question, in the 30 lines.
// Before, the context had only things that matched one word of the
// question (2026-12-28), and the facts of the document did not count.
func TestContextFindsTheDocument(t *testing.T) {
	s := docGraph(t)
	ctx := context.Background()
	for _, q := range docQuestions {
		kc, use := s.knowledgeContext(ctx, graphOwner, q.question)
		head := regexp.MustCompile(`(?m)^- \[ent_[^\]]+\] ` + regexp.QuoteMeta(q.title+" (document), source "+q.source+": ") + `.*\n((?:  - .*\n?)*)`).FindStringSubmatch(kc)
		if head == nil {
			t.Errorf("%q: the context has no line of the document %q:\n%s", q.question, q.title, kc)
			continue
		}
		if !strings.Contains(head[1], q.fact) {
			t.Errorf("%q: the document has no fact with %q:\n%s", q.question, q.fact, kc)
		}
		if n := len(strings.Split(kc, "\n")); n > 30 {
			t.Errorf("%q: %d lines", q.question, n)
		}
		if !slices.ContainsFunc(use.Records, func(r usedRecord) bool { return r.Kind == "document" && r.Label == q.title }) {
			t.Errorf("%q: the turn log does not name the document: %s", q.question, js(use))
		}
	}
}

// A question with a rare word and a common word, each the label of a
// thing: the rare thing is first. Catalyst has more links and its word is
// in many entities; Contour is a thing of one document.
func TestContextRareWordFirst(t *testing.T) {
	s := docGraph(t)
	kc, _ := s.knowledgeContext(context.Background(), graphOwner, "Why does Contour restart on Catalyst?")
	if !regexp.MustCompile(`^- \[ent_[^\]]+\] Contour \(`).MatchString(kc) {
		t.Fatalf("want Contour first:\n%s", kc)
	}
	if !strings.Contains(kc, "] Catalyst (thing)") {
		t.Fatalf("Catalyst is not in the context:\n%s", kc)
	}
}

// A question names a thing and has one more word: "pysocha search?". The
// facts of Pysocha with "search" are in the 30 lines, before the thing
// Search, whose label is the common word. Before (2026-12-28), each fact
// that points to Pysocha matched its name as well, the newer facts of
// Pysocha filled its 20, and the answer did not name Pagefind. "search" is
// a more common word than "pysocha": more things have it. Thus a fact
// "Pysocha has-feature Search" does not make Search a named thing, and
// Search does not come before the facts of Pysocha. The summary of Search
// has the words of the question, so the search gives Search first.
func TestContextNamedThingFacts(t *testing.T) {
	for _, feature := range []bool{false, true} {
		t.Run(fmt.Sprintf("has-feature %v", feature), func(t *testing.T) {
			s := graphSystem(t)
			ctx := s.AsService(context.Background())
			put := func(kind, label, summary string) knowledgeapi.Entity {
				t.Helper()
				x, err := s.Knowledge.PutEntity(ctx, knowledgeapi.PutEntityRequest{Kind: kind, Label: label, Summary: optional(summary),
					Owners: []string{studyOwner}, Readers: []string{graphOwner}})
				if err != nil {
					t.Fatal(err)
				}
				return x
			}
			claim := func(subject, relation string, object *string, value string) knowledgeapi.Claim {
				t.Helper()
				c, err := s.Knowledge.AssertClaim(ctx, knowledgeapi.AssertClaimRequest{Subject: subject, Relation: relation, Object: object, Value: optional(value),
					Owners: []string{studyOwner}, Readers: []string{graphOwner}})
				if err != nil {
					t.Fatal(err)
				}
				return c
			}
			pysocha, pagefind, search := put("thing", "Pysocha", "static site generator"), put("thing", "Pagefind", ""), put("thing", "Search", "the search of Pysocha sites")
			// The parts of Pysocha are newer than its search facts.
			for i := range 24 {
				claim(put("thing", fmt.Sprintf("Pysocha module %d", i), "").Id, "part-of", &pysocha.Id, "")
			}
			for i := range 30 {
				claim(put("thing", fmt.Sprintf("Search tool %d", i), "").Id, "uses", &search.Id, "")
			}
			put("document", "Retrieval comparison", "A comparison of search tools.")
			claim(pysocha.Id, "uses", &pagefind.Id, "")
			searchFacts := []knowledgeapi.Claim{
				claim(pysocha.Id, "search", &pagefind.Id, ""),
				claim(pysocha.Id, "built-in-search-provider", &pagefind.Id, ""),
				claim(pysocha.Id, "search-index", nil, "built at deploy"),
			}
			for _, r := range []string{"written-in", "license", "theme", "deploys-to", "config-format", "template-engine", "markup"} {
				claim(pysocha.Id, r, nil, "value of "+r)
			}
			if feature {
				claim(pysocha.Id, "has-feature", &search.Id, "")
			}

			kc, _ := s.knowledgeContext(context.Background(), graphOwner, "pysocha search?")
			// The items have more than 30 lines: the cut makes them fit. A fact
			// shows once, so the lines can be fewer than 30.
			lines := strings.Split(kc, "\n")
			if len(lines) > 30 || strings.Count(kc, "] Search tool ") >= 20 {
				t.Fatalf("%d lines, want at most 30 after a cut:\n%s", len(lines), kc)
			}
			if !strings.HasPrefix(lines[0], "- ["+pysocha.Id+"] Pysocha (thing)") {
				t.Fatalf("want Pysocha first:\n%s", kc)
			}
			searchAt := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "- ["+search.Id+"] ") })
			if searchAt < 0 {
				searchAt = len(lines)
			}
			for _, c := range searchFacts {
				at := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "  - ["+c.Id+"] Pysocha "+c.Relation+" ") })
				if at < 0 || at > searchAt {
					t.Errorf("the fact %s %s is at line %d, the thing Search at %d:\n%s", c.Id, c.Relation, at, searchAt, kc)
				}
			}
		})
	}
}

// zestGraph: Zest has 30 facts of its own that match the words of the
// questions better than the facts that point to it: they fill the 30 hits
// of the search and the 20 facts of Zest in the context. Six projects use
// Zest, and the docs site mentions it, first. more is the count of more
// apps that use Zest.
func zestGraph(t *testing.T, more int) *System {
	s := graphSystem(t)
	fs := []fact{{subject: "Docs site", relation: "mentions", object: "Zest"}}
	for _, p := range [][2]string{{"Firepit", "uses"}, {"Reactorcide", "ui-built-with"}, {"VCSStar", "web-ui-built-with"}, {"TallyOwl", "uses"},
		{"Mercury", "ui-built-with"}, {"LinkKeys", "web-ui-built-with"}} {
		fs = append(fs, fact{subject: p[0], relation: p[1], object: "Zest"})
	}
	for i := range more {
		fs = append(fs, fact{subject: fmt.Sprintf("App %d", i+1), relation: "uses", object: "Zest"})
	}
	for i := range 30 {
		fs = append(fs, fact{subject: "Zest", relation: "publish-step", value: fmt.Sprintf("frontend apps use publish step %d", i+1), also: true})
	}
	rememberAll(t, s, fs...)
	return s
}

// incomingLine is a line of the context with a claim that points to Zest.
var incomingLine = regexp.MustCompile(`(?m)^  - \[clm_[^\]]+\] (.+) (uses|ui-built-with|web-ui-built-with|mentions) Zest$`)

// A question for the things that use a thing that it names gets the claims
// that point to the thing, after the lines of the thing. Before
// (2026-12-28), the facts of Zest itself filled the context. A question
// that names the thing and asks for something else gets no such lines.
func TestContextIncoming(t *testing.T) {
	s := zestGraph(t, 0)
	kc, _ := s.knowledgeContext(context.Background(), graphOwner, "which apps use zest for the frontend")
	lines := strings.Split(kc, "\n")
	if len(lines) > 30 {
		t.Fatalf("%d lines, want at most 30:\n%s", len(lines), kc)
	}
	var got []string
	for _, m := range incomingLine.FindAllStringSubmatch(kc, -1) {
		got = append(got, m[1])
	}
	// The things whose relation has "use" come first, the docs site last.
	if want := []string{"Firepit", "Reactorcide", "VCSStar", "TallyOwl", "Mercury", "LinkKeys", "Docs site"}; !slices.Equal(got, want) {
		t.Fatalf("incoming %v, want %v:\n%s", got, want, kc)
	}
	// The lines come after the lines of Zest.
	zest := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "] Zest (thing)") })
	first := slices.IndexFunc(lines, func(l string) bool { return strings.HasSuffix(l, "] Firepit uses Zest") })
	if zest < 0 || first < zest || !strings.Contains(lines[first-1], "Zest publish-step ") {
		t.Fatalf("Zest at line %d, Firepit uses Zest at %d:\n%s", zest, first, kc)
	}

	kc, _ = s.knowledgeContext(context.Background(), graphOwner, "how does zest publish?")
	if !strings.Contains(kc, "Zest publish-step ") {
		t.Fatalf("no facts of Zest:\n%s", kc)
	}
	for _, p := range []string{"Firepit", "Reactorcide", "VCSStar"} {
		if strings.Contains(kc, p) {
			t.Errorf("how does zest publish: %s is in the context:\n%s", p, kc)
		}
	}
}

// The incoming lines are at most 12, one for each thing, and they fit in
// the 30 lines: Zest gives up its last facts, 3 of its 20. With 12 things,
// all are there; with 13, the docs site, which does not use Zest, is not.
func TestContextIncomingLimit(t *testing.T) {
	for _, c := range []struct {
		more int
		docs bool
	}{{5, true}, {6, false}} {
		t.Run(fmt.Sprintf("%d things", 7+c.more), func(t *testing.T) {
			s := zestGraph(t, c.more)
			kc, _ := s.knowledgeContext(context.Background(), graphOwner, "which apps use zest for the frontend")
			lines := strings.Split(kc, "\n")
			got := incomingLine.FindAllString(kc, -1)
			own := strings.Count(kc, "] Zest publish-step ")
			if len(lines) != 30 || len(got) != 12 || own != 17 || !strings.HasSuffix(lines[29], got[11]) {
				t.Fatalf("%d lines, %d incoming, %d facts of Zest, want 30, 12, and 17, with the incoming lines last:\n%s", len(lines), len(got), own, kc)
			}
			if strings.Contains(kc, "] Docs site mentions Zest") != c.docs {
				t.Fatalf("docs site: want %v:\n%s", c.docs, kc)
			}
		})
	}
}

// zestDocsGraph: four documents match the question "which apps use zest
// for the frontend" better than the thing Zest: the search gives them as
// the four items, and not Zest (2026-12-29). The documents name other
// apps. Firepit, Reactorcide, VCSStar, and more apps use Zest, and Zest has
// 20 facts of its own. Document i
// has facts[i] facts (an import episode is their evidence).
func zestDocsGraph(t *testing.T, more int, facts ...int) *System {
	t.Helper()
	s := graphSystem(t)
	ctx := s.AsService(context.Background())
	for i, d := range [][2]string{
		{"Zest test setup and commands", "How the frontend apps run the Zest tests, which commands to use, and the test setup of each app."},
		{"Longhouse technology stack", "Longhouse uses Zest for the frontend; which apps use the same frontend stack."},
		{"Publishing to npm from Reactorcide", "Which frontend apps use npm publishing, and how Zest apps publish from Reactorcide."},
		{"CatalystLinkKeys password manager forms", "The frontend forms of the LinkKeys apps use Zest components."},
	} {
		doc, err := s.Knowledge.PutEntity(ctx, knowledgeapi.PutEntityRequest{Kind: "document", Label: d[0], Summary: optional(d[1]), Owners: []string{graphOwner},
			ActFor: ptr(graphOwner)})
		if err != nil {
			t.Fatal(err)
		}
		if i >= len(facts) {
			continue
		}
		ep, err := s.Knowledge.RecordEpisode(ctx, knowledgeapi.RecordEpisodeRequest{Kind: "import", Title: d[0], Entities: []string{doc.Id}, Owners: []string{graphOwner},
			ActFor: ptr(graphOwner)})
		if err != nil {
			t.Fatal(err)
		}
		part, err := s.Knowledge.PutEntity(ctx, knowledgeapi.PutEntityRequest{Kind: "thing", Label: fmt.Sprintf("Section %d", i+1), Owners: []string{graphOwner},
			ActFor: ptr(graphOwner)})
		if err != nil {
			t.Fatal(err)
		}
		for j := range facts[i] {
			if _, err := s.Knowledge.AssertClaim(ctx, knowledgeapi.AssertClaimRequest{Subject: part.Id, Relation: "says", Value: optional(fmt.Sprintf("frontend apps use zest, note %d", j+1)),
				Evidence: []knowledgeapi.Ref{{Kind: "episode", Ref: ep.Id}}, Owners: []string{graphOwner}, ActFor: ptr(graphOwner)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	fs := []fact{
		{subject: "Firepit", relation: "uses", object: "Zest"},
		{subject: "Reactorcide", relation: "ui-built-with", object: "Zest"},
		{subject: "VCSStar", relation: "web-ui-built-with", object: "Zest"},
	}
	for i := range more {
		fs = append(fs, fact{subject: fmt.Sprintf("App %d", i+1), relation: "uses", object: "Zest"})
	}
	// Zest has facts of its own: they fill its 20 facts when the search
	// gives Zest.
	for i := range 20 {
		fs = append(fs, fact{subject: "Zest", relation: "publish-step", value: fmt.Sprintf("publish step %d", i+1), also: true})
	}
	rememberAll(t, s, fs...)
	return s
}

// The search gives four documents and no Zest for a question for the apps
// that use Zest: the context gets Zest after the documents, with the claims
// that point to it. Before (2026-12-29), the context had no such lines,
// and the answer missed Firepit, Reactorcide, and VCSStar. A question that
// names Zest and asks for something else gets no such lines.
func TestContextIncomingNamedThing(t *testing.T) {
	s := zestDocsGraph(t, 0)
	kc, use := s.knowledgeContext(context.Background(), graphOwner, "which apps use zest")
	lines := strings.Split(kc, "\n")
	if len(lines) < 5 || slices.ContainsFunc(lines[:4], func(l string) bool { return !strings.Contains(l, " (document)") }) {
		t.Fatalf("want four documents first:\n%s", kc)
	}
	var got []string
	for _, m := range incomingLine.FindAllStringSubmatch(kc, -1) {
		got = append(got, m[1])
	}
	if want := []string{"Firepit", "Reactorcide", "VCSStar"}; !slices.Equal(got, want) {
		t.Fatalf("incoming %v, want %v:\n%s", got, want, kc)
	}
	if !regexp.MustCompile(`^- \[ent_[^\]]+\] Zest \(thing\)$`).MatchString(lines[4]) || !strings.HasSuffix(lines[5], "] Firepit uses Zest") {
		t.Fatalf("want Zest after the documents, then its incoming lines:\n%s", kc)
	}
	if !slices.ContainsFunc(use.Records, func(r usedRecord) bool { return r.Kind == "thing" && r.Label == "Zest" }) {
		t.Fatalf("the turn log does not name Zest: %s", js(use))
	}

	kc, _ = s.knowledgeContext(context.Background(), graphOwner, "how does zest publish")
	if !strings.Contains(kc, " (document)") || !strings.Contains(kc, "] Zest publish-step ") {
		t.Fatalf("no documents or no facts of Zest:\n%s", kc)
	}
	for _, p := range []string{"Firepit", "] Reactorcide ui-built-with Zest", "VCSStar"} {
		if strings.Contains(kc, p) {
			t.Errorf("how does zest publish: %s is in the context:\n%s", p, kc)
		}
	}
}

// "which apps use zest for the frontend" gets the incoming lines of Zest,
// the thing that "use" points at, and not of the thing "frontend/", which
// is only after "for the". Before (2026-12-29), Named gave "frontend/"
// before Zest, and the answer named only the apps with a frontend/
// directory. The search gives Zest as an item (zestGraph) or only
// documents (zestDocsGraph, the Named path).
func TestContextIncomingPointedThing(t *testing.T) {
	for _, c := range []struct {
		name  string
		graph func(*testing.T) *System
		want  []string
	}{
		{"items", func(t *testing.T) *System { return zestGraph(t, 0) }, []string{"Firepit", "Reactorcide", "VCSStar", "TallyOwl", "Mercury", "LinkKeys", "Docs site"}},
		{"named", func(t *testing.T) *System { return zestDocsGraph(t, 0) }, []string{"Firepit", "Reactorcide", "VCSStar"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := c.graph(t)
			// The summary matches the question: the search can give
			// frontend/ before Zest.
			if _, err := s.Knowledge.PutEntity(s.AsService(context.Background()), knowledgeapi.PutEntityRequest{Kind: "thing", Label: "frontend/",
				Summary: optional("The frontend directory of the apps, which use it for the frontend."), Owners: []string{graphOwner}, ActFor: ptr(graphOwner)}); err != nil {
				t.Fatal(err)
			}
			rememberAll(t, s,
				fact{subject: "Longhouse", relation: "has-directory", object: "frontend/"},
				fact{subject: "CatalystLinkKeys", relation: "has-directory", object: "frontend/"},
				fact{subject: "LinkKeys", relation: "uses", object: "frontend/"},
			)
			// Only one thing gets incoming lines: with those of Zest, frontend/
			// has none. The search can give frontend/ as an item with its own
			// facts.
			kc, _ := s.knowledgeContext(context.Background(), graphOwner, "which apps use zest for the frontend")
			var got []string
			for _, m := range incomingLine.FindAllStringSubmatch(kc, -1) {
				got = append(got, m[1])
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("incoming %v, want %v:\n%s", got, c.want, kc)
			}
		})
	}
}

// "zest" is a word of many things and "frontend" of few: "frontend"
// outweighs "zest" in "which apps use zest for the frontend". The context
// still gets the incoming lines of Zest, the thing that "use" points at.
// Before (2026-12-29), the rule of the knowledge store dropped Zest for the
// heavier name, and the context had no incoming lines.
func TestContextIncomingCommonName(t *testing.T) {
	for _, c := range []struct {
		name  string
		graph func(*testing.T) *System
		want  []string
	}{
		{"items", func(t *testing.T) *System { return zestGraph(t, 0) }, []string{"Firepit", "Reactorcide", "VCSStar", "TallyOwl", "Mercury", "LinkKeys", "Docs site"}},
		{"named", func(t *testing.T) *System { return zestDocsGraph(t, 0) }, []string{"Firepit", "Reactorcide", "VCSStar"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := c.graph(t)
			ctx := s.AsService(context.Background())
			for i := range 12 {
				if _, err := s.Knowledge.PutEntity(ctx, knowledgeapi.PutEntityRequest{Kind: "thing", Label: fmt.Sprintf("Zest widget %d", i+1), Owners: []string{graphOwner},
					ActFor: ptr(graphOwner)}); err != nil {
					t.Fatal(err)
				}
			}
			rememberAll(t, s, fact{subject: "Longhouse", relation: "has-directory", object: "frontend/"})
			const text = "which apps use zest for the frontend"
			// The test needs the heavier name: without pointed, the store does
			// not name Zest.
			r, err := s.Knowledge.Named(ctx, knowledgeapi.NamedRequest{Text: text, ActFor: ptr(graphOwner)})
			if err != nil || slices.ContainsFunc(r.Entities, func(e knowledgeapi.Entity) bool { return e.Label == "Zest" }) {
				t.Fatalf("want a graph where frontend/ outweighs Zest: %+v, %v", r.Entities, err)
			}
			kc, _ := s.knowledgeContext(context.Background(), graphOwner, text)
			var got []string
			for _, m := range incomingLine.FindAllStringSubmatch(kc, -1) {
				got = append(got, m[1])
			}
			if !slices.Equal(got, c.want) {
				t.Fatalf("incoming %v, want %v:\n%s", got, c.want, kc)
			}
		})
	}
}

// The incoming lines of a thing that the text names fit in the 30 lines:
// the documents give up facts, the one with the most facts first. At 30
// lines (4 documents, 13 facts, Zest, 12 incoming lines), no document
// gives up a fact. One fact more: the document with 6 facts gives up one.
func TestContextIncomingNamedThingLimit(t *testing.T) {
	for _, c := range []struct {
		facts, want []int
	}{{[]int{4, 3, 3, 3}, []int{4, 3, 3, 3}}, {[]int{6, 3, 3, 2}, []int{5, 3, 3, 2}}} {
		t.Run(fmt.Sprint(c.facts), func(t *testing.T) {
			s := zestDocsGraph(t, 9, c.facts...)
			kc, _ := s.knowledgeContext(context.Background(), graphOwner, "which apps use zest for the frontend")
			lines := strings.Split(kc, "\n")
			got := incomingLine.FindAllString(kc, -1)
			if len(lines) != 30 || len(got) != 12 || !strings.HasSuffix(lines[29], got[11]) {
				t.Fatalf("%d lines, %d incoming, want 30 and 12, with the incoming lines last:\n%s", len(lines), len(got), kc)
			}
			for i, want := range c.want {
				if n := strings.Count(kc, fmt.Sprintf("] Section %d says ", i+1)); n != want {
					t.Errorf("document %d: %d facts, want %d:\n%s", i+1, n, want, kc)
				}
			}
		})
	}
}

// Each claim line of the context shows an open dispute with its reason:
// a named line (a fact of Zest that about matched), an incoming line (a
// claim that points to Zest), and a document line. Before (2026-12-30),
// only the lines of about showed "disputed", and with no reason.
func TestContextShowsDisputes(t *testing.T) {
	ctx := context.Background()
	// dispute disputes the claim of the line that matches line, and gives
	// its id.
	dispute := func(s *System, kc, line, reason string) string {
		t.Helper()
		m := regexp.MustCompile(`(?m)^  - \[(clm_[^\]]+)\] ` + line + `$`).FindStringSubmatch(kc)
		if m == nil {
			t.Fatalf("no line %q:\n%s", line, kc)
		}
		if _, err := s.Knowledge.Dispute(ctx, knowledgeapi.DisputeRequest{Record: m[1], Reason: reason, ActFor: ptr(graphOwner)}); err != nil {
			t.Fatal(err)
		}
		return m[1]
	}
	check := func(kc string, want ...string) {
		t.Helper()
		lines := strings.Split(kc, "\n")
		if len(lines) > 30 {
			t.Fatalf("%d lines, want at most 30:\n%s", len(lines), kc)
		}
		for _, w := range want {
			if !slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "  - [") && strings.HasSuffix(l, w) }) {
				t.Errorf("no line that ends with %q:\n%s", w, kc)
			}
		}
		if n := strings.Count(kc, "disputed"); n != len(want) {
			t.Errorf("%d notes of a dispute, want %d:\n%s", n, len(want), kc)
		}
	}

	s := zestGraph(t, 0)
	const q = "which apps use zest for the frontend"
	kc, _ := s.knowledgeContext(ctx, graphOwner, q)
	named := dispute(s, kc, `Zest publish-step frontend apps use publish step 1(?: \(.*\))?`, "it is step 2")
	in := dispute(s, kc, `Firepit uses Zest`, "Firepit uses Solid")
	kc, _ = s.knowledgeContext(ctx, graphOwner, q)
	check(kc, `disputed by the person: "it is step 2")`, "] Firepit uses Zest (disputed by the person: \"Firepit uses Solid\")")
	if !strings.Contains(kc, "  - ["+named+"] Zest publish-step") || !strings.Contains(kc, "  - ["+in+"] Firepit uses Zest (disputed") {
		t.Fatalf("the notes are not on the lines of the disputed claims:\n%s", kc)
	}

	s = zestDocsGraph(t, 0, 2)
	const q2 = "which apps use zest"
	kc, _ = s.knowledgeContext(ctx, graphOwner, q2)
	doc := dispute(s, kc, `Section 1 says frontend apps use zest, note 1`, "note 1 is old")
	in = dispute(s, kc, `Reactorcide ui-built-with Zest`, "it moved to Solid")
	kc, _ = s.knowledgeContext(ctx, graphOwner, q2)
	check(kc, "["+doc+"] Section 1 says frontend apps use zest, note 1 (disputed by the person: \"note 1 is old\")",
		"["+in+"] Reactorcide ui-built-with Zest (disputed by the person: \"it moved to Solid\")")
}
