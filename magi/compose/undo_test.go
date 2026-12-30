package compose

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/model"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
	knowledgeserver "github.com/catalystcommunity/magi/primitives/knowledge/server"
	knowledgestore "github.com/catalystcommunity/magi/primitives/knowledge/store"
)

// change-knowledge with the operation undo, through rpc.Mux with the
// generated Magi client: the service token is denied, and the token of the
// person undoes the change.
func TestUndoKnowledgeOverHTTP(t *testing.T) {
	s := graphSystem(t)
	ctx := context.Background()
	rememberAll(t, s, fact{subject: "Dana", subjectKind: "person", relation: "lives-in", value: "Tucson"})
	found, err := s.Knowledge.Search(s.AsService(ctx), knowledgeapi.SearchRequest{Text: ptr("Dana lives"), Types: []string{"claim"}, ActFor: ptr(graphOwner)})
	if err != nil || len(found.Claims) != 1 {
		t.Fatalf("the fact: %+v, %v", found.Claims, err)
	}
	lives := found.Claims[0].Id
	fix, err := s.changeRecord(s.AsService(ctx), graphOwner, "Kim", lives, "fix", "", "Phoenix", "misspoke", false, nil)
	if err != nil {
		t.Fatal(err)
	}

	srv := &rpc.Server{Verifier: testVerifier, Log: s.Log}
	srv.Register("MagiService", magiapi.MagiServiceOps(&Service{S: s}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	client := func(tok string) *magiapi.MagiClient {
		return magiapi.NewMagiClient(rpc.NewClient(h.URL, rpc.StaticToken(tok)))
	}
	personTok, err := testIssuer.Issue(authn.Principal{Subject: graphOwner, Kind: authn.KindUser}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	value := func() string {
		g, err := s.Knowledge.Get(s.AsService(ctx), knowledgeapi.GetRequest{Id: lives, ActFor: ptr(graphOwner)})
		if err != nil || g.Claim == nil {
			t.Fatalf("the fact: %+v, %v", g, err)
		}
		return deref(g.Claim.Value)
	}

	req := magiapi.ChangeKnowledgeRequest{Id: fix.Change.Id, Operation: "undo", Reason: ptr("it was Tucson")}
	_, err = client(s.serviceToken(ctx)).ChangeKnowledge(ctx, req)
	if rpc.CodeOf(err) != http.StatusForbidden || !strings.Contains(err.Error(), "an undo needs the token of a person") {
		t.Fatalf("the service token: %v", err)
	}
	if v := value(); v != "Phoenix" {
		t.Fatalf("a denied undo changed the fact to %q", v)
	}

	person := client(personTok)
	r, err := person.ChangeKnowledge(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if r.Change.Operation != "undo" || r.Change.Undoes == nil || *r.Change.Undoes != fix.Change.Id || r.Change.Actor != graphOwner || deref(r.Change.Reason) != "it was Tucson" {
		t.Fatalf("the undo: %+v", r.Change)
	}
	var origin map[string]string
	if o := r.Change.Origin; o == nil || json.Unmarshal([]byte(*o), &origin) != nil || origin["tool"] != "change-knowledge" || origin["by"] != graphOwner {
		t.Fatalf("origin of the undo: %v", r.Change.Origin)
	}
	if r.Item == nil || !strings.Contains(describeKnowledge([]magiapi.KnowledgeItem{*r.Item}, nil, nil, time.Now()), "Tucson") {
		t.Fatalf("the item after the undo: %+v", r.Item)
	}
	if v := value(); v != "Tucson" {
		t.Fatalf("after the undo the fact is %q", v)
	}
	_, err = person.ChangeKnowledge(ctx, req)
	if rpc.CodeOf(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "is undone already") {
		t.Fatalf("a second undo: %v", err)
	}
}

// In each turn, also in a turn that read no text of others, the gate holds
// an undo of change_knowledge: the rule names owner decision O5, and the
// handler does not run. Other operations in that turn are not held, and a
// confirmed undo is not held again.
func TestUndoIsAlwaysHeld(t *testing.T) {
	sys, fa := heldSys(t)
	ctx := context.Background()
	args := map[string]string{"id": "chg_1", "operation": "undo", "reason": "wrong"}
	g := gateTurn(turnOwner, "change_knowledge")
	g.a.Run, g.utt.Id = "run_1", "utt_1"
	res := sys.toolGate(ctx, g, "change_knowledge", args)
	assertRefusal(t, res, "Magi undoes it only after the person confirms it in the Magi app (owner decision O5)")
	id, _ := res.Call["held"].(string)
	if id == "" || !strings.Contains(res.Out, "held call "+id) {
		t.Fatalf("no held call: %s", res.Out)
	}
	recs := heldRecords(t, fa)
	if len(recs) != 1 || recs[0].ID != id || recs[0].Tool != "change_knowledge" || len(recs[0].Marks) != 0 ||
		!strings.HasPrefix(recs[0].Summary, "Undo the change chg_1: ") {
		t.Fatalf("records: %+v", recs)
	}
	if s := heldToAPI(recs[0], "open", nil).Summary; s != recs[0].Summary {
		t.Fatalf("the summary of the API: %q", s)
	}
	fix := map[string]string{"id": "clm_1", "operation": "fix", "value": "x"}
	if sys.holds(ctx, g, "change_knowledge", toolRules["change_knowledge"], fix) {
		t.Fatal("a fix in a turn that read no text of others was held")
	}
	g.confirmed = id
	if sys.holds(ctx, g, "change_knowledge", toolRules["change_knowledge"], args) {
		t.Fatal("a confirmed undo was held again")
	}
}

// describeChange tells a change in short words: the operation, the record,
// and each changed field with its old and new value.
func TestDescribeChange(t *testing.T) {
	for _, c := range []struct {
		in   knowledgeapi.Change
		want string
	}{
		{knowledgeapi.Change{Operation: "fix", Record: "clm_1", Before: ptr(`{"value":"Tucson"}`), After: ptr(`{"value":"Phoenix","stale":["clm_2"]}`), Reason: ptr("misspoke")},
			`fix of clm_1 (value "Tucson" to "Phoenix"), reason: "misspoke"`},
		{knowledgeapi.Change{Operation: "update", Record: "clm_1", Before: ptr(`{"relation":"lives-in","object":null,"value":"May","valid_to_ms":null}`),
			After: ptr(`{"replaced_by":"clm_3","relation":"lives-in","object":null,"value":"June","valid_to_ms":5}`)},
			`update of clm_1 (valid_to_ms nothing to 5; value "May" to "June")`},
		{knowledgeapi.Change{Operation: "create", Record: "ent_1", After: ptr(`{"kind":"person","label":"Dana"}`)}, `create of ent_1 (kind "person"; label "Dana")`},
		{knowledgeapi.Change{Operation: "retract", Record: "ent_1", After: ptr(`{"records":["ent_1","clm_1","clm_2"],"erased":false}`)}, `retract of ent_1 (with 2 more records)`},
		{knowledgeapi.Change{Operation: "merge", Record: "ent_2", After: ptr(`{"keep":"ent_1","merge":"ent_2"}`)}, `merge of ent_2 into ent_1`},
	} {
		if got := describeChange(c.in); got != c.want {
			t.Errorf("%s: %q, want %q", c.in.Operation, got, c.want)
		}
	}
}

// undoTurnEnv is a persona turn world with the knowledge service on a test
// database, an artifact store, and the Magi API on HTTP. turn runs a turn
// for the message utt in which the model calls change_knowledge with args.
func undoTurnEnv(t *testing.T) (*turnWorld, *knowledgestore.Store, *magiapi.MagiClient, func(string, ...string) context.Context, func(utt, args string) *scriptModel) {
	t.Helper()
	ctx := context.Background()
	st, err := knowledgestore.Open(ctx, testDatabase(t, "compose_undo"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	sys, w, a, mc, as := turnEnvAPI(t, "Take back that change of Dana", nil, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"KnowledgeService": knowledgeapi.KnowledgeServiceOps(&knowledgeserver.Service{Store: st}),
		"ArtifactService":  artifactsapi.ArtifactServiceOps(&fakeArtifacts{body: map[string][]byte{}}),
	})
	turn := func(utt, args string) *scriptModel {
		t.Helper()
		m := &scriptModel{reply: func(n int, _ []model.Message) (model.Message, error) {
			if n == 1 {
				return toolCall("change_knowledge", args), nil
			}
			return model.Message{Role: "assistant", Content: "It waits for you in the Magi app."}, nil
		}}
		sys.Model = m
		at := a
		at.Run, at.Vars = "run_"+utt, maps.Clone(a.Vars)
		at.Vars["utterance"] = utt
		if _, err := run(sys, ctx, at); err != nil {
			t.Fatal(err)
		}
		return m
	}
	return w, st, mc, as, turn
}

// A persona proposes an undo with change_knowledge: the call waits as a
// held call that names the change, and nothing changes. The confirmation
// of the person undoes the change, as the person; a rejection changes
// nothing.
func TestPersonaUndoIsAHeldCall(t *testing.T) {
	w, st, mc, as, turn := undoTurnEnv(t)
	ctx := context.Background()
	me := knowledgestore.Who{Subject: turnOwner, Principals: []string{turnOwner}}
	dana, err := st.PutEntity(ctx, me, knowledgestore.EntityInput{Kind: "person", Label: "Dana", Owners: []string{turnOwner}})
	if err != nil {
		t.Fatal(err)
	}
	claim := func(relation, value string) string {
		c, err := st.Assert(ctx, me, knowledgestore.ClaimInput{Subject: dana.Id, Relation: relation, Value: &value, Owners: []string{turnOwner}})
		if err != nil {
			t.Fatal(err)
		}
		return c.Id
	}
	fix := func(id, value string) string {
		r, err := st.Change(ctx, me, knowledgestore.ChangeInput{ID: id, Operation: "fix", Set: map[string]string{"value": value}, Reason: ptr("she moved")})
		if err != nil {
			t.Fatal(err)
		}
		return r.Change.Id
	}
	valueOf := func(id string) string {
		g, err := st.Get(ctx, me, id)
		if err != nil || g.Claim == nil {
			t.Fatalf("%s: %+v, %v", id, g, err)
		}
		return deref(g.Claim.Value)
	}
	undoes := func(change string) int {
		var n int
		if err := st.DB.QueryRow(ctx, `SELECT count(*) FROM changes WHERE undoes = $1`, change).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	lives := claim("lives-in", "Tucson")
	moved := fix(lives, "Phoenix")

	m := turn("utt_1", `{"id":"`+moved+`","operation":"undo","reason":"she did not move"}`)
	if v := valueOf(lives); v != "Phoenix" || undoes(moved) != 0 {
		t.Fatalf("the turn changed the fact: %q, %d undos", v, undoes(moved))
	}
	owner := as(turnOwner)
	list, err := mc.ListHeldCalls(owner, magiapi.ListHeldCallsRequest{})
	if err != nil || len(list.Calls) != 1 {
		t.Fatalf("held calls: %+v, %v", list, err)
	}
	hc := list.Calls[0]
	want := `Undo the change ` + moved + `: fix of ` + lives + ` (value "Tucson" to "Phoenix"), reason: "she moved"`
	if hc.Tool != "change_knowledge" || hc.Args["operation"] != "undo" || hc.Args["id"] != moved || hc.Summary != want || len(hc.Marks) != 0 {
		t.Fatalf("held call: %+v\nwant the summary %q", hc, want)
	}
	if out := toolOut(m, "change_knowledge"); !strings.Contains(out, "held call "+hc.Id) || !strings.Contains(out, "owner decision O5") {
		t.Fatalf("the answer to the model: %s", out)
	}

	got, err := mc.ConfirmHeldCall(owner, magiapi.ConfirmHeldCallRequest{Id: hc.Id})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "confirmed" || got.Result == nil || !strings.HasPrefix(*got.Result, "Undone: the change "+moved) {
		t.Fatalf("confirmed: %+v", got)
	}
	if v := valueOf(lives); v != "Tucson" {
		t.Fatalf("after the confirmation the fact is %q", v)
	}
	h, err := st.History(ctx, me, lives, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	u := h[len(h)-1]
	var origin map[string]string
	json.Unmarshal([]byte(deref(u.Origin)), &origin)
	if u.Operation != "undo" || deref(u.Undoes) != moved || u.Actor != turnOwner || deref(u.Via) != "service:magi" || origin["by"] != "confirmed "+hc.Id ||
		deref(u.Reason) != "she did not move" {
		t.Fatalf("the undo: %+v (origin %v)", u, origin)
	}

	// A second proposal, rejected: nothing changes.
	job := claim("works-at", "Acme")
	changed := fix(job, "Initech")
	next, err := w.post(conversationapi.PostRequest{Stream: "str_1", Text: "Take back the job change", Author: ptr(turnOwner), AuthorKind: ptr("human"), Modality: ptr("text")})
	if err != nil {
		t.Fatal(err)
	}
	turn(next.Id, `{"id":"`+changed+`","operation":"undo"}`)
	list, err = mc.ListHeldCalls(owner, magiapi.ListHeldCallsRequest{})
	if err != nil || len(list.Calls) != 1 || list.Calls[0].Args["id"] != changed {
		t.Fatalf("held calls: %+v, %v", list, err)
	}
	if _, err := mc.RejectHeldCall(owner, magiapi.RejectHeldCallRequest{Id: list.Calls[0].Id}); err != nil {
		t.Fatal(err)
	}
	if v := valueOf(job); v != "Initech" || undoes(changed) != 0 {
		t.Fatalf("after the rejection: %q, %d undos", v, undoes(changed))
	}
}

// An undo can make an earlier answer wrong: it counts as a change of each
// record in its after.records, and the note of an earlier answer that used
// one of them names the undo and the record as it was.
func TestUndoSupersedesAnEarlierAnswer(t *testing.T) {
	after := `{"records":["clm_old","clm_new"],"status":{"clm_new":"retracted","clm_old":"current"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/cbor")
		b, err := knowledgeapi.EncodeTimelineResponse(knowledgeapi.TimelineResponse{Episodes: []knowledgeapi.Episode{}, Claims: []knowledgeapi.Claim{},
			Changes: []knowledgeapi.Change{{Id: "c1", Record: "clm_old", Operation: "update", AtMs: 10},
				{Id: "c2", Record: "clm_old", Operation: "undo", Undoes: ptr("c1"), After: &after, Reason: ptr("she did not move"), AtMs: 20}}})
		if err != nil {
			t.Error(err)
		}
		w.Write(b)
	}))
	defer srv.Close()
	sys := New(Config{Knowledge: srv.URL, ServiceToken: tokens.Static("t")}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	changes, last := sys.recordChanges(context.Background(), "user:a", 1)
	if last != 20 || changes["clm_old"].Id != "c2" || changes["clm_new"].Id != "c2" {
		t.Fatalf("changes %+v, last %d", changes, last)
	}
	old := conversationapi.Utterance{CreatedMs: 15, Attachments: recordRefs("- [clm_new] Dana lives-in Phoenix")}
	note := supersededNote(old, changes)
	for _, want := range []string{supersededPrefix, `(the person said: "she did not move")`, "undoes an earlier change of it", "The record was: Dana lives-in Phoenix"} {
		if !strings.Contains(note, want) {
			t.Errorf("note %q has no %q", note, want)
		}
	}
}
