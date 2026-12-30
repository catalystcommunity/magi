package server

import (
	"slices"
	"strings"
	"testing"

	api "github.com/catalystcommunity/magi/primitives/knowledge/api"
)

// reown moves the episode and the records of it alone to the new owners.
// A thing that an other episode (a study) also supports keeps its owners,
// and so does a record of other owners. The new owner retracts a moved
// claim, reads its history, and resolves its dispute; a reader still
// cannot retract it. Only an owner of the episode moves it.
func TestReown(t *testing.T) {
	e := newEnv(t)
	const magi = "service:magi"
	readers := []string{alice, bob}
	ref := func(id string) []api.Ref { return []api.Ref{{Kind: "episode", Ref: id}} }
	study := must(e.magi.RecordEpisode(ctx, api.RecordEpisodeRequest{Kind: "import", Title: "Study of shop", Owners: []string{magi}, Readers: readers}))
	answer := must(e.magi.RecordEpisode(ctx, api.RecordEpisodeRequest{Kind: "import", Title: "Import of investigation run_1", Owners: []string{magi}, Readers: readers}))
	link := func(subject, episode string) {
		t.Helper()
		must(e.magi.LinkEvidence(ctx, api.LinkEvidenceRequest{Subject: subject, Ref: ref(episode)[0]}))
	}
	shop := must(e.magi.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: "Shop", Owners: []string{magi}, Readers: readers}))
	link(shop.Id, study.Id)
	link(shop.Id, answer.Id)
	pagefind := must(e.magi.PutEntity(ctx, api.PutEntityRequest{Kind: "thing", Label: "Pagefind", Owners: []string{magi}, Readers: readers}))
	link(pagefind.Id, answer.Id)
	uses := must(e.magi.AssertClaim(ctx, api.AssertClaimRequest{Subject: shop.Id, Relation: "uses", Object: &pagefind.Id, Evidence: ref(answer.Id),
		Owners: []string{magi}, Readers: readers}))
	both := must(e.magi.AssertClaim(ctx, api.AssertClaimRequest{Subject: shop.Id, Relation: "language", Value: ptr("Go"), Evidence: ref(study.Id),
		Owners: []string{magi}, Readers: readers}))
	both = must(e.magi.AssertClaim(ctx, api.AssertClaimRequest{Subject: shop.Id, Relation: "language", Value: ptr("Go"), Evidence: ref(answer.Id),
		Owners: []string{magi}, Readers: readers}))
	// A record of other owners with evidence of the episode is not moved.
	carols := must(e.magi.AssertClaim(ctx, api.AssertClaimRequest{Subject: shop.Id, Relation: "color", Value: ptr("red"), Evidence: ref(answer.Id),
		Owners: []string{carol}, Readers: readers}))
	d := must(e.bob.Dispute(ctx, api.DisputeRequest{Record: uses.Id, Reason: "the shop uses Lunr"}))

	_, err := e.bob.Reown(ctx, api.ReownRequest{Episode: answer.Id, Owners: []string{bob}})
	code(t, err, 404)
	if !strings.Contains(err.Error(), "episode not found") {
		t.Fatalf("a reader moves the episode: %v", err)
	}
	_, err = e.magi.Reown(ctx, api.ReownRequest{Episode: answer.Id})
	code(t, err, 400)
	if !strings.Contains(err.Error(), "owners is required") {
		t.Fatalf("no owners: %v", err)
	}

	res := must(e.magi.Reown(ctx, api.ReownRequest{Episode: answer.Id, Owners: []string{alice}, Reason: ptr("the person who asked owns the answer")}))
	if want := []string{answer.Id, pagefind.Id, uses.Id}; !slices.Equal(res.Records, want) {
		t.Fatalf("moved %q, want %q", res.Records, want)
	}
	owners := func(id string) []string {
		t.Helper()
		var o []string
		if err := e.st.DB.QueryRow(ctx, `SELECT owners FROM entities WHERE id = $1 UNION ALL SELECT owners FROM claims WHERE id = $1
			UNION ALL SELECT owners FROM episodes WHERE id = $1`, id).Scan(&o); err != nil {
			t.Fatalf("owners of %s: %v", id, err)
		}
		return o
	}
	for id, want := range map[string]string{answer.Id: alice, pagefind.Id: alice, uses.Id: alice, study.Id: magi, shop.Id: magi, both.Id: magi, carols.Id: carol} {
		if got := owners(id); !slices.Equal(got, []string{want}) {
			t.Errorf("owners of %s = %q, want %s", id, got, want)
		}
	}
	h := must(e.alice.History(ctx, api.HistoryRequest{Id: uses.Id}))
	if n := len(h.Changes); n < 2 || h.Changes[0].Operation != "create" || h.Changes[n-1].Operation != "reown" ||
		deref(h.Changes[n-1].Reason) != "the person who asked owns the answer" {
		t.Fatalf("the history of the moved claim for the new owner = %+v", h.Changes)
	}
	_, err = e.alice.Undo(ctx, api.UndoRequest{Change: h.Changes[len(h.Changes)-1].Id})
	code(t, err, 400)
	if !strings.Contains(err.Error(), "a change of the operation reown cannot be undone") {
		t.Fatalf("undo of a reown: %v", err)
	}
	if r := must(e.alice.ListDisputes(ctx, api.ListDisputesRequest{})); !slices.ContainsFunc(r.Disputes, func(x api.Dispute) bool { return x.Id == d.Id }) {
		t.Fatalf("the new owner does not get the dispute: %+v", r.Disputes)
	}
	// The old owner owns the episode no more. For the new owner, the same
	// owners again move nothing.
	_, err = e.magi.Reown(ctx, api.ReownRequest{Episode: answer.Id, Owners: []string{alice}})
	code(t, err, 404)
	if again := must(e.alice.Reown(ctx, api.ReownRequest{Episode: answer.Id, Owners: []string{alice}})); again.Records == nil || len(again.Records) != 0 {
		t.Fatalf("a second reown moved %q", again.Records)
	}

	_, err = e.bob.Change(ctx, api.ChangeRequest{Id: uses.Id, Operation: "retract"})
	code(t, err, 404)
	must(e.alice.Change(ctx, api.ChangeRequest{Id: uses.Id, Operation: "retract"}))
	_, err = e.alice.Change(ctx, api.ChangeRequest{Id: both.Id, Operation: "retract"})
	code(t, err, 404)
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
