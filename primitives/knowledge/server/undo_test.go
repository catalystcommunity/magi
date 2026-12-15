package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/knowledge/api"
)

// refused checks that err is "invalid" with text in it (rl-0005).
func refused(t *testing.T, err error, text string) {
	t.Helper()
	if rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), text) {
		t.Fatalf("want a refusal with %q, got %v", text, err)
	}
}

func claimOf(t *testing.T, c *api.KnowledgeClient, id string) api.Claim {
	t.Helper()
	g := must(c.Get(ctx, api.GetRequest{Id: id}))
	if g.Claim == nil {
		t.Fatalf("%s is not a claim: %+v", id, g)
	}
	return *g.Claim
}

// The undo of a fix, an update, a retraction, a create, and a merge gives
// the record the state that it had before the change. The undo is a row of
// the history with undoes; a second undo is refused.
func TestUndoRestores(t *testing.T) {
	e := newEnv(t)
	dana := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dana", Aliases: []string{"Dee"}}))
	lives := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: dana.Id, Relation: "lives-in", Value: ptr("Tucson")}))

	// fix of a value.
	fix := must(e.alice.Change(ctx, api.ChangeRequest{Id: lives.Id, Operation: "fix", Set: map[string]string{"value": "Phoenix"}})).Change
	u := must(e.alice.Undo(ctx, api.UndoRequest{Change: fix.Id, Reason: ptr("it was Tucson")}))
	if u.Operation != "undo" || u.Record != lives.Id || u.Undoes == nil || *u.Undoes != fix.Id || u.Reason == nil || *u.Reason != "it was Tucson" || u.Actor != alice {
		t.Fatalf("undo row: %+v", u)
	}
	if c := claimOf(t, e.alice, lives.Id); c.Value == nil || *c.Value != "Tucson" || c.Status != "current" {
		t.Fatalf("after the undo of the fix: %+v", c)
	}
	if s := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("Tucson")})); !slices.ContainsFunc(s.Claims, func(c api.Claim) bool { return c.Id == lives.Id }) {
		t.Fatal("the search does not find the restored value")
	}
	if last, _ := lastChange(t, e.alice, lives.Id); last.Id != u.Id {
		t.Fatalf("the last change is %+v, want the undo", last)
	}
	_, err := e.alice.Undo(ctx, api.UndoRequest{Change: fix.Id})
	refused(t, err, "the change "+fix.Id+" is undone already (by the change "+u.Id+")")
	_, err = e.alice.Undo(ctx, api.UndoRequest{Change: u.Id})
	refused(t, err, "a change of the operation undo cannot be undone")

	// fix of the aliases (an array) and of a property.
	props := must(e.alice.Change(ctx, api.ChangeRequest{Id: dana.Id, Operation: "fix", Set: map[string]string{"aliases": "Danny,D", "property.phone": "555"}})).Change
	must(e.alice.Undo(ctx, api.UndoRequest{Change: props.Id}))
	if g := must(e.alice.Get(ctx, api.GetRequest{Id: dana.Id})).Entity; !slices.Equal(g.Aliases, []string{"Dee"}) || len(g.Properties) != 0 {
		t.Fatalf("after the undo of the aliases and the property: %+v", g)
	}

	// fix of an object: the old object, which the fix removed, comes back.
	rivera := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dr. Rivera"}))
	chen := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dr. Chen"}))
	dentist := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: dana.Id, Relation: "dentist", Object: &rivera.Id}))
	obj := must(e.alice.Change(ctx, api.ChangeRequest{Id: dentist.Id, Operation: "fix", Set: map[string]string{"object": chen.Id}})).Change
	if _, err := e.alice.Get(ctx, api.GetRequest{Id: rivera.Id}); rpc.CodeOf(err) != 404 {
		t.Fatalf("the fix kept the old object: %v", err)
	}
	must(e.alice.Undo(ctx, api.UndoRequest{Change: obj.Id}))
	if c := claimOf(t, e.alice, dentist.Id); c.Object == nil || *c.Object != rivera.Id || c.Value != nil {
		t.Fatalf("after the undo of the object: %+v", c)
	}
	if g := must(e.alice.Get(ctx, api.GetRequest{Id: rivera.Id})); g.Entity == nil {
		t.Fatal("the old object did not come back")
	}

	// update: the old claim is current again with its old end; the claim
	// that replaced it is gone.
	visit := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: dana.Id, Relation: "visits", Value: ptr("May"), ValidToMs: ptr(uint64(4102444800000))}))
	upd := must(e.alice.Change(ctx, api.ChangeRequest{Id: visit.Id, Operation: "update", Set: map[string]string{"value": "June"}}))
	uu := must(e.alice.Undo(ctx, api.UndoRequest{Change: upd.Change.Id}))
	// The undo names both claims: an earlier answer that used one of them
	// is out of date.
	if rs, _ := jsonOf(t, uu.After)["records"].([]any); !slices.Equal(rs, []any{visit.Id, upd.Claim.Id}) {
		t.Fatalf("records of the undo of the update: %v", rs)
	}
	if c := claimOf(t, e.alice, visit.Id); c.Status != "current" || c.ReplacedBy != nil || c.ValidToMs == nil || *c.ValidToMs != 4102444800000 || *c.Value != "May" {
		t.Fatalf("after the undo of the update: %+v", c)
	}
	if _, err := e.alice.Get(ctx, api.GetRequest{Id: upd.Claim.Id}); rpc.CodeOf(err) != 404 {
		t.Fatalf("the claim of the update is still there: %v", err)
	}

	// retract of an entity: it and its current and ended claims come back
	// with their statuses. The stale marks that the retraction set go; a
	// mark that was there before stays.
	sam := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Sam"}))
	job := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: sam.Id, Relation: "works-at", Value: ptr("Acme")}))
	old := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: sam.Id, Relation: "lived-in", Value: ptr("Ohio"), ValidToMs: ptr(uint64(1000))}))
	commute := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: dana.Id, Relation: "carpools-with", Value: ptr("Sam"), DerivedFrom: []string{job.Id}}))
	both := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: dana.Id, Relation: "drives", Value: ptr("Sam to Acme"), DerivedFrom: []string{job.Id, lives.Id}}))
	must(e.alice.Change(ctx, api.ChangeRequest{Id: lives.Id, Operation: "fix", Set: map[string]string{"confidence": "0.9"}}))
	if !claimOf(t, e.alice, both.Id).Stale {
		t.Fatal("the fix did not mark the derived claim")
	}
	ret := must(e.alice.Change(ctx, api.ChangeRequest{Id: sam.Id, Operation: "retract"})).Change
	if !claimOf(t, e.alice, commute.Id).Stale {
		t.Fatal("the retraction did not mark the derived claim")
	}
	ur := must(e.alice.Undo(ctx, api.UndoRequest{Change: ret.Id}))
	if rs, _ := jsonOf(t, ur.After)["records"].([]any); len(rs) != 3 || !slices.Contains(rs, any(sam.Id)) || !slices.Contains(rs, any(job.Id)) || !slices.Contains(rs, any(old.Id)) {
		t.Fatalf("records of the undo of the retraction: %v", rs)
	}
	if g := must(e.alice.Get(ctx, api.GetRequest{Id: sam.Id})); g.Entity == nil {
		t.Fatal("the entity did not come back")
	}
	if c := claimOf(t, e.alice, job.Id); c.Status != "current" {
		t.Fatalf("a current claim: %+v", c)
	}
	if c := claimOf(t, e.alice, old.Id); c.Status != "ended" {
		t.Fatalf("an ended claim: %+v", c)
	}
	if claimOf(t, e.alice, commute.Id).Stale {
		t.Fatal("the stale mark of the retraction stays after its undo")
	}
	if !claimOf(t, e.alice, both.Id).Stale {
		t.Fatal("the undo cleared a stale mark of an earlier fix")
	}
	if s := must(e.alice.Search(ctx, api.SearchRequest{Text: ptr("Sam")})); !slices.ContainsFunc(s.Entities, func(x api.Entity) bool { return x.Id == sam.Id }) {
		t.Fatal("the search does not find the entity after the undo")
	}

	// create of a claim and of an entity: the record goes.
	pet := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "animal", Label: "Rex"}))
	color := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: pet.Id, Relation: "color", Value: ptr("brown")}))
	create, _ := lastChange(t, e.alice, color.Id)
	must(e.alice.Undo(ctx, api.UndoRequest{Change: create.Id}))
	if _, err := e.alice.Get(ctx, api.GetRequest{Id: color.Id}); rpc.CodeOf(err) != 404 {
		t.Fatalf("the created claim is still there: %v", err)
	}
	create, _ = lastChange(t, e.alice, pet.Id)
	must(e.alice.Undo(ctx, api.UndoRequest{Change: create.Id}))
	if _, err := e.alice.Get(ctx, api.GetRequest{Id: pet.Id}); rpc.CodeOf(err) != 404 {
		t.Fatalf("the created entity is still there: %v", err)
	}

	// merge: the merged entity and its claim come back. A second undo and
	// an unmerge after it are refused.
	a := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Kim"}))
	b := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Kimberly"}))
	bday := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: b.Id, Relation: "birthday", Value: ptr("May 1")}))
	m := must(e.alice.Merge(ctx, api.MergeRequest{Keep: a.Id, Merge: b.Id}))
	um := must(e.alice.Undo(ctx, api.UndoRequest{Change: m.Id, Reason: ptr("two people")}))
	if um.Operation != "unmerge" || um.Undoes == nil || *um.Undoes != m.Id {
		t.Fatalf("undo of the merge: %+v", um)
	}
	if g := must(e.alice.Get(ctx, api.GetRequest{Id: b.Id})).Entity; g.Id != b.Id || g.MergedInto != nil {
		t.Fatalf("the merged entity: %+v", g)
	}
	if c := claimOf(t, e.alice, bday.Id); c.Subject != b.Id {
		t.Fatalf("the claim did not move back: %+v", c)
	}
	if g := must(e.alice.Get(ctx, api.GetRequest{Id: a.Id})).Entity; slices.Contains(g.Aliases, "Kimberly") {
		t.Fatalf("the kept entity keeps the alias: %+v", g)
	}
	_, err = e.alice.Undo(ctx, api.UndoRequest{Change: m.Id})
	refused(t, err, "the change "+m.Id+" is undone already")
	_, err = e.alice.Unmerge(ctx, api.UnmergeRequest{Change: m.Id})
	refused(t, err, "the entity is not merged")
	// An unmerge writes undoes: the merge counts as undone.
	m2 := must(e.alice.Merge(ctx, api.MergeRequest{Keep: a.Id, Merge: b.Id}))
	must(e.alice.Unmerge(ctx, api.UnmergeRequest{Change: m2.Id}))
	_, err = e.alice.Undo(ctx, api.UndoRequest{Change: m2.Id})
	refused(t, err, "the change "+m2.Id+" is undone already")
}

// An undo is refused when it would take a later change with it, when a
// claim needs the entity that a create made, and after an erase.
func TestUndoRefusals(t *testing.T) {
	e := newEnv(t)
	dana := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dana"}))
	lives := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: dana.Id, Relation: "lives-in", Value: ptr("Tucson")}))

	// A later change that is not undone: the undo of the earlier fix waits
	// for the undo of the later one.
	f1 := must(e.alice.Change(ctx, api.ChangeRequest{Id: lives.Id, Operation: "fix", Set: map[string]string{"value": "Phoenix"}})).Change
	f2 := must(e.alice.Change(ctx, api.ChangeRequest{Id: lives.Id, Operation: "fix", Set: map[string]string{"value": "Mesa"}})).Change
	_, err := e.alice.Undo(ctx, api.UndoRequest{Change: f1.Id})
	refused(t, err, "the record "+lives.Id+" has the later change "+f2.Id+" (fix) that is not undone")
	if c := claimOf(t, e.alice, lives.Id); *c.Value != "Mesa" {
		t.Fatalf("a refused undo changed the claim: %+v", c)
	}
	must(e.alice.Undo(ctx, api.UndoRequest{Change: f2.Id}))
	must(e.alice.Undo(ctx, api.UndoRequest{Change: f1.Id}))
	if c := claimOf(t, e.alice, lives.Id); *c.Value != "Tucson" {
		t.Fatalf("after both undos: %+v", c)
	}
	// A dispute changes no record: it does not stop an undo.
	f3 := must(e.alice.Change(ctx, api.ChangeRequest{Id: lives.Id, Operation: "fix", Set: map[string]string{"value": "Yuma"}})).Change
	must(e.alice.Dispute(ctx, api.DisputeRequest{Record: lives.Id, Reason: "not sure"}))
	must(e.alice.Undo(ctx, api.UndoRequest{Change: f3.Id}))

	// A claim depends on a created entity.
	create, _ := lastChange(t, e.alice, dana.Id)
	_, err = e.alice.Undo(ctx, api.UndoRequest{Change: create.Id})
	refused(t, err, "the fact "+lives.Id+" depends on the entity "+dana.Id)
	if g := must(e.alice.Get(ctx, api.GetRequest{Id: dana.Id})); g.Entity == nil {
		t.Fatal("a refused undo removed the entity")
	}
	// The claim that an update made is a part of the update.
	upd := must(e.alice.Change(ctx, api.ChangeRequest{Id: lives.Id, Operation: "update", Set: map[string]string{"value": "Flagstaff"}}))
	created, _ := lastChange(t, e.alice, upd.Claim.Id)
	_, err = e.alice.Undo(ctx, api.UndoRequest{Change: created.Id})
	refused(t, err, "the fact "+upd.Claim.Id+" is a part of the update "+upd.Change.Id)

	// After an erase: the retraction and the earlier changes of the record.
	me := must(e.alice.Self(ctx, api.SelfRequest{}))
	pw := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: me.Id, Relation: "password", Value: ptr("hunter2")}))
	pwFix := must(e.alice.Change(ctx, api.ChangeRequest{Id: pw.Id, Operation: "fix", Set: map[string]string{"value": "hunter3"}})).Change
	erase := must(e.alice.Change(ctx, api.ChangeRequest{Id: pw.Id, Operation: "retract", Erase: ptr(true)})).Change
	for _, id := range []string{erase.Id, pwFix.Id} {
		_, err = e.alice.Undo(ctx, api.UndoRequest{Change: id})
		refused(t, err, "the record "+pw.Id+" was erased")
	}
	// An erased record of another person stays unknown.
	_, err = e.bob.Undo(ctx, api.UndoRequest{Change: erase.Id})
	code(t, err, 404)
}

// Who can undo: a person for their own records, over HTTP with the
// generated client. A service needs the exact scope knowledge:undo (or
// knowledge:admin); act-as alone is denied. The current owners of the
// record decide, not the owners that the change row kept.
func TestUndoAccess(t *testing.T) {
	e := newEnv(t)
	dana := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dana"}))
	lives := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: dana.Id, Relation: "lives-in", Value: ptr("Tucson")}))
	fix := func(v string) api.Change {
		return must(e.alice.Change(ctx, api.ChangeRequest{Id: lives.Id, Operation: "fix", Set: map[string]string{"value": v}})).Change
	}

	// A service with act-as and no undo scope.
	f := fix("Phoenix")
	_, err := e.magi.Undo(ctx, api.UndoRequest{Change: f.Id, ActFor: ptr(alice)})
	code(t, err, 403)
	if !strings.Contains(err.Error(), "needs knowledge:undo or knowledge:admin") {
		t.Fatalf("denied: %v", err)
	}
	// A wildcard of another primitive does not give it.
	other := e.client(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{ScopeActAs, "artifacts:*"}})
	_, err = other.Undo(ctx, api.UndoRequest{Change: f.Id, ActFor: ptr(alice)})
	code(t, err, 403)
	// A person for another person.
	_, err = e.bob.Undo(ctx, api.UndoRequest{Change: f.Id, ActFor: ptr(alice)})
	code(t, err, 403)
	// Another person sees no change.
	_, err = e.bob.Undo(ctx, api.UndoRequest{Change: f.Id})
	code(t, err, 404)
	if c := claimOf(t, e.alice, lives.Id); *c.Value != "Phoenix" {
		t.Fatalf("a denied undo changed the claim: %+v", c)
	}

	// The person for self.
	u := must(e.alice.Undo(ctx, api.UndoRequest{Change: f.Id}))
	if u.Actor != alice || u.Via != nil {
		t.Fatalf("own undo: %+v", u)
	}
	// A service with the scope, for the person.
	f = fix("Mesa")
	svc := e.client(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{ScopeActAs, ScopeUndo}})
	u = must(svc.Undo(ctx, api.UndoRequest{Change: f.Id, ActFor: ptr(alice), Origin: ptr(`{"tool":"change_knowledge"}`)}))
	if u.Actor != alice || u.Via == nil || *u.Via != "service:magi" || u.Origin == nil {
		t.Fatalf("undo for the person: %+v", u)
	}
	// The scope does not reach the records of another person.
	f = fix("Yuma")
	_, err = svc.Undo(ctx, api.UndoRequest{Change: f.Id, ActFor: ptr(bob)})
	code(t, err, 404)
	// An admin.
	admin := e.client(authn.Principal{Subject: "service:ops", Kind: authn.KindService, Scopes: []string{ScopeAdmin}})
	must(admin.Undo(ctx, api.UndoRequest{Change: f.Id}))

	// The change row names bob as an owner; the record is of alice.
	f = fix("Tempe")
	if _, err := e.st.DB.Exec(ctx, `UPDATE changes SET owners = $2 WHERE id = $1`, f.Id, []string{bob}); err != nil {
		t.Fatal(err)
	}
	_, err = e.bob.Undo(ctx, api.UndoRequest{Change: f.Id})
	code(t, err, 404)
	must(e.alice.Undo(ctx, api.UndoRequest{Change: f.Id}))

	// get gives a change to its owner only.
	g := must(e.alice.Get(ctx, api.GetRequest{Id: u.Id}))
	if g.Change == nil || g.Change.Id != u.Id || g.Change.Operation != "undo" {
		t.Fatalf("get of a change: %+v", g)
	}
	_, err = e.carol.Get(ctx, api.GetRequest{Id: u.Id})
	code(t, err, 404)
}

// waiting waits until n sessions of the test database wait for a lock.
func waiting(t *testing.T, e env, n int) {
	t.Helper()
	for range 500 {
		var got int
		if err := e.st.DB.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got >= n {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%d sessions do not wait for a lock", n)
}

// A fix and an undo of the same record in two transactions: the fix is
// never lost. A third transaction holds the row; then the fix and the
// undo wait for it, in both orders.
func TestUndoDuringFix(t *testing.T) {
	e := newEnv(t)
	dana := must(e.alice.PutEntity(ctx, api.PutEntityRequest{Kind: "person", Label: "Dana"}))
	lives := must(e.alice.AssertClaim(ctx, api.AssertClaimRequest{Subject: dana.Id, Relation: "lives-in", Value: ptr("Tucson")}))
	type result struct {
		c   api.Change
		err error
	}
	race := func(fixFirst bool, value string) (fix, undo result) {
		t.Helper()
		f1 := must(e.alice.Change(ctx, api.ChangeRequest{Id: lives.Id, Operation: "fix", Set: map[string]string{"value": "Phoenix"}})).Change
		tx, err := e.st.DB.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM claims WHERE id = $1 FOR UPDATE`, lives.Id); err != nil {
			t.Fatal(err)
		}
		fixes, undos := make(chan result, 1), make(chan result, 1)
		doFix := func() {
			go func() {
				r, err := e.alice.Change(ctx, api.ChangeRequest{Id: lives.Id, Operation: "fix", Set: map[string]string{"value": value}})
				fixes <- result{r.Change, err}
			}()
		}
		doUndo := func() {
			go func() {
				c, err := e.alice.Undo(ctx, api.UndoRequest{Change: f1.Id})
				undos <- result{c, err}
			}()
		}
		first, second := doUndo, doFix
		if fixFirst {
			first, second = doFix, doUndo
		}
		first()
		waiting(t, e, 1)
		second()
		waiting(t, e, 2)
		tx.Rollback(ctx)
		return <-fixes, <-undos
	}

	// The fix is first: the undo finds it as a later change.
	fix, undo := race(true, "Mesa")
	if fix.err != nil {
		t.Fatal(fix.err)
	}
	refused(t, undo.err, "has the later change "+fix.c.Id+" (fix) that is not undone")
	if c := claimOf(t, e.alice, lives.Id); *c.Value != "Mesa" {
		t.Fatalf("the fix is lost: %+v", c)
	}

	// The undo is first: the fix comes after it, and its old value is the
	// value that the undo restored.
	// The undo restores "Mesa", the value before the second "Phoenix".
	fix, undo = race(false, "Yuma")
	if fix.err != nil || undo.err != nil {
		t.Fatalf("fix %v, undo %v", fix.err, undo.err)
	}
	if c := claimOf(t, e.alice, lives.Id); *c.Value != "Yuma" {
		t.Fatalf("the fix is lost: %+v", c)
	}
	if b := jsonOf(t, fix.c.Before); b["value"] != "Mesa" {
		t.Fatalf("the old value of the fix after the undo: %v", b)
	}
}
