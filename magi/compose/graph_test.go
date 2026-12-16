package compose

import (
	"context"
	"crypto/ed25519"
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
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}, Log: slog.New(slog.DiscardHandler)}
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
	testIssuer   *authn.Issuer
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
	got := s.knowledgeContext(context.Background(), graphOwner, "How do I book the vet?")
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
		got := s.knowledgeContext(ctx, graphOwner, text)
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
	items, _, err := s.knowledgeView(ctx, graphOwner, "dentist", "", 4, false, false)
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
	got := s.knowledgeContext(ctx, graphOwner, "Who is my dentist?")
	// A fact can end with "(since <date>)"; the time of the run decides.
	if !regexp.MustCompile(`dentist Dr\. Chen( \(since [^)]*\))?(\n|$)`).MatchString(got) || strings.Contains(got, "Chen at Oak") {
		t.Fatalf("context:\n%s", got)
	}
	if got := s.knowledgeContext(ctx, graphOwner, "Where does Dr. Chen work?"); !strings.Contains(got, "Dr. Chen works-at Oak Hill Dental") {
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
