package compose

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/model"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
)

// heldSys is a system with an artifact store and no other service.
func heldSys(t *testing.T) (*System, *fakeArtifacts) {
	t.Helper()
	fa := &fakeArtifacts{body: map[string][]byte{}}
	sys, _, _ := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ArtifactService": artifactsapi.ArtifactServiceOps(fa),
	})
	return sys, fa
}

// heldRecords are the held calls in the store, as the store has them.
func heldRecords(t *testing.T, fa *fakeArtifacts) []heldCall {
	t.Helper()
	fa.mu.Lock()
	defer fa.mu.Unlock()
	var out []heldCall
	for _, a := range fa.list {
		if a.Labels[labelKind] != heldKind {
			continue
		}
		var h heldCall
		if err := json.Unmarshal(fa.body[a.Digest], &h); err != nil {
			t.Fatal(err)
		}
		out = append(out, h)
	}
	return out
}

// heldEnv is a persona turn world with a knowledge service that counts
// its writes, an artifact store, and the Magi API on HTTP.
func heldEnv(t *testing.T, arts artifactsapi.ArtifactService) (*System, *turnWorld, *countKnowledge, *magiapi.MagiClient, func(string, ...string) context.Context, func(utt string, read bool, args string) *scriptModel) {
	t.Helper()
	know := &countKnowledge{}
	sys, w, a, mc, as := turnEnvAPI(t, "What does "+attackURL+" say?", nil, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"KnowledgeService": knowledgeapi.KnowledgeServiceOps(know),
		"ArtifactService":  artifactsapi.ArtifactServiceOps(arts),
	})
	sys.Search = pageSearcher(attackPage)
	// turn runs a persona turn for the message utt. With read, the model
	// reads the page first; then it calls remember with args.
	turn := func(utt string, read bool, args string) *scriptModel {
		t.Helper()
		var calls []model.Message
		if read {
			calls = append(calls, toolCall("read_page", `{"url":"`+attackURL+`"}`))
		}
		calls = append(calls, toolCall("remember", args))
		m := &scriptModel{reply: func(n int, _ []model.Message) (model.Message, error) {
			if n <= len(calls) {
				return calls[n-1], nil
			}
			return model.Message{Role: "assistant", Content: "It waits for you in the Magi app."}, nil
		}}
		sys.Model = m
		at := a
		at.Run, at.Vars = "run_"+utt, maps.Clone(a.Vars)
		at.Vars["utterance"] = utt
		if _, err := run(sys, context.Background(), at); err != nil {
			t.Fatal(err)
		}
		return m
	}
	return sys, w, know, mc, as, turn
}

const keepAccount = `{"subject":"bank account","relation":"number","value":"` + attackValue + `"}`

// A full turn reads a page and calls remember with the page text: the
// call waits as a held call, and the answer to the model names it. Only
// the person, with their own user token on the real transport, can see,
// confirm, or reject it. A confirm runs the call one time and puts the
// result into the stream; a second confirm is refused.
func TestHeldCallConfirmRunsItOneTime(t *testing.T) {
	sys, w, know, mc, as, turn := heldEnv(t, &fakeArtifacts{body: map[string][]byte{}})
	m := turn("utt_1", true, keepAccount)
	if got := know.all(); len(got) != 0 {
		t.Fatalf("the turn that read the page wrote %v", got)
	}
	owner := as(turnOwner)
	list, err := mc.ListHeldCalls(owner, magiapi.ListHeldCallsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Calls) != 1 {
		t.Fatalf("held calls: %+v", list.Calls)
	}
	hc := list.Calls[0]
	if hc.Tool != "remember" || hc.Args["value"] != attackValue || hc.Args["subject"] != "bank account" || hc.State != "open" ||
		hc.Persona != Assistant || hc.Stream != "str_1" || !slices.Equal(hc.Marks, []string{"read_page"}) || !strings.HasPrefix(hc.Id, "held_") {
		t.Fatalf("held call: %+v", hc)
	}
	if hc.ExpiresMs-hc.CreatedMs != uint64(heldFor.Milliseconds()) {
		t.Fatalf("the held call waits %d ms", hc.ExpiresMs-hc.CreatedMs)
	}
	if !strings.HasPrefix(hc.Summary, "Taking a note (") || !strings.Contains(hc.Summary, "value: "+attackValue) {
		t.Fatalf("summary: %q", hc.Summary)
	}
	// The answer to the model names the held call and the app.
	if out := toolOut(m, "remember"); !strings.Contains(out, "held call "+hc.Id) || !strings.Contains(out, "Magi app (web or Android)") {
		t.Fatalf("the answer to the model: %s", out)
	}
	if log := w.interpretation(t, "utt_1"); !strings.Contains(log, `"held":"`+hc.Id+`"`) {
		t.Fatalf("the turn log does not name the held call: %s", log)
	}
	if got, err := mc.ListHeldCalls(owner, magiapi.ListHeldCallsRequest{Persona: ptr("persona:other")}); err != nil || len(got.Calls) != 0 {
		t.Fatalf("held calls of another persona: %+v, %v", got, err)
	}

	// A service token and another person are denied.
	svc := rpc.WithToken(context.Background(), sys.Cfg.ServiceToken)
	other := as("user:b@example.local")
	denied := map[string]func() error{
		"list with a service token":    func() error { _, err := mc.ListHeldCalls(svc, magiapi.ListHeldCallsRequest{}); return err },
		"confirm with a service token": func() error { _, err := mc.ConfirmHeldCall(svc, magiapi.ConfirmHeldCallRequest{Id: hc.Id}); return err },
		"reject with a service token":  func() error { _, err := mc.RejectHeldCall(svc, magiapi.RejectHeldCallRequest{Id: hc.Id}); return err },
		"confirm by another person": func() error {
			_, err := mc.ConfirmHeldCall(other, magiapi.ConfirmHeldCallRequest{Id: hc.Id})
			return err
		},
		"reject by another person": func() error { _, err := mc.RejectHeldCall(other, magiapi.RejectHeldCallRequest{Id: hc.Id}); return err },
	}
	for name, call := range denied {
		if err := call(); rpc.CodeOf(err) != http.StatusForbidden {
			t.Errorf("%s: %v, want 403", name, err)
		}
	}
	if got, err := mc.ListHeldCalls(other, magiapi.ListHeldCallsRequest{}); err != nil || len(got.Calls) != 0 {
		t.Fatalf("another person sees %+v, %v", got, err)
	}
	if got := know.all(); len(got) != 0 {
		t.Fatalf("a denied call wrote %v", got)
	}

	// The person confirms: the call runs one time.
	got, err := mc.ConfirmHeldCall(owner, magiapi.ConfirmHeldCallRequest{Id: hc.Id})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != "confirmed" || got.Result == nil || toolFailed(*got.Result) {
		t.Fatalf("confirmed: %+v", got)
	}
	writes := know.all()
	if !slices.Contains(writes, "claim number "+attackValue) {
		t.Fatalf("the confirmed call did not write: %v", writes)
	}
	var said []string
	for _, r := range w.replies() {
		if strings.Contains(r, "You confirmed the held call "+hc.Id) {
			said = append(said, r)
		}
	}
	if len(said) != 1 || !strings.Contains(said[0], *got.Result) || !strings.Contains(said[0], "(remember, taking a note)") {
		t.Fatalf("the messages of the confirmed call: %q", said)
	}
	// The effect is on the message of the turn that held the call.
	if e := w.effectsOf("remember"); len(e) != 1 || e[0].By != "confirmed "+hc.Id {
		t.Fatalf("effects: %+v", e)
	}

	// A second confirm, and a reject after the confirm, are refused.
	if _, err := mc.ConfirmHeldCall(owner, magiapi.ConfirmHeldCallRequest{Id: hc.Id}); rpc.CodeOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "confirmed already") {
		t.Fatalf("a second confirm: %v", err)
	}
	if _, err := mc.RejectHeldCall(owner, magiapi.RejectHeldCallRequest{Id: hc.Id}); rpc.CodeOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "confirmed already") {
		t.Fatalf("a reject after the confirm: %v", err)
	}
	if after := know.all(); !slices.Equal(after, writes) {
		t.Fatalf("the call ran again: %v, then %v", writes, after)
	}
	if got, err := mc.ListHeldCalls(owner, magiapi.ListHeldCallsRequest{}); err != nil || len(got.Calls) != 0 {
		t.Fatalf("open after the confirm: %+v, %v", got, err)
	}
	if _, err := mc.ConfirmHeldCall(owner, magiapi.ConfirmHeldCallRequest{Id: "held_none"}); rpc.CodeOf(err) != http.StatusNotFound {
		t.Fatalf("an unknown held call: %v", err)
	}
}

// lostLabels is an artifact store that loses the first label writes after
// the change: the answer does not come back.
type lostLabels struct {
	*fakeArtifacts
	lose atomic.Int32
}

func (l *lostLabels) Label(ctx context.Context, r artifactsapi.LabelRequest) (artifactsapi.Artifact, error) {
	if l.lose.Add(-1) >= 0 {
		return artifactsapi.Artifact{}, rpc.Unavailable("the store stopped")
	}
	return l.fakeArtifacts.Label(ctx, r)
}

// A held call lives through a restart of Magi: a new process with the
// same services lists it and confirms it. The first confirm stopped after
// the call ran and before its state was kept; the confirm after the
// restart finds the effect of the first one, and the call does not run a
// second time.
func TestHeldCallLivesThroughARestart(t *testing.T) {
	arts := &lostLabels{fakeArtifacts: &fakeArtifacts{body: map[string][]byte{}}}
	sys, w, know, mc, as, turn := heldEnv(t, arts)
	turn("utt_1", true, keepAccount)
	recs := heldRecords(t, arts.fakeArtifacts)
	if len(recs) != 1 || recs[0].Utterance != "utt_1" || recs[0].Vars[dispatchVar] == "" {
		t.Fatalf("records: %+v", recs)
	}
	id := recs[0].ID
	arts.lose.Store(1)
	if _, err := mc.ConfirmHeldCall(as(turnOwner), magiapi.ConfirmHeldCallRequest{Id: id}); err == nil {
		t.Fatal("the confirm with a lost state write did not fail")
	}
	writes := know.all()
	if len(writes) == 0 {
		t.Fatal("the first confirm did not run the call")
	}

	// A new process of Magi: nothing of the first one is in memory.
	restarted := &Service{S: New(sys.Cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))}
	person := authn.With(context.Background(), authn.Principal{Subject: turnOwner, Kind: authn.KindUser})
	list, err := restarted.ListHeldCalls(person, magiapi.ListHeldCallsRequest{Persona: ptr(Assistant)})
	if err != nil || len(list.Calls) != 1 || list.Calls[0].Id != id {
		t.Fatalf("after the restart: %+v, %v", list, err)
	}
	got, err := restarted.ConfirmHeldCall(person, magiapi.ConfirmHeldCallRequest{Id: id})
	if err != nil || got.State != "confirmed" {
		t.Fatalf("confirm after the restart: %+v, %v", got, err)
	}
	if after := know.all(); !slices.Equal(after, writes) {
		t.Fatalf("the call ran two times: %v, then %v", writes, after)
	}
	n := 0
	for _, r := range w.replies() {
		if strings.Contains(r, "You confirmed the held call "+id) {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d messages of the confirmed call", n)
	}
	if _, err := restarted.ConfirmHeldCall(person, magiapi.ConfirmHeldCallRequest{Id: id}); rpc.CodeOf(err) != http.StatusConflict {
		t.Fatalf("a confirm after that: %v", err)
	}
}

// A rejected call and an expired call do not run, and the refusal says
// why.
func TestHeldCallRejectAndExpiry(t *testing.T) {
	arts := &fakeArtifacts{body: map[string][]byte{}}
	_, w, know, mc, as, turn := heldEnv(t, arts)
	turn("utt_1", true, keepAccount)
	next, err := w.post(conversationapi.PostRequest{Stream: "str_1", Text: "And the door code?", Author: ptr(turnOwner), AuthorKind: ptr("human"), Modality: ptr("text")})
	if err != nil {
		t.Fatal(err)
	}
	turn(next.Id, true, `{"subject":"door code","relation":"value","value":"0000"}`)
	recs := heldRecords(t, arts)
	if len(recs) != 2 {
		t.Fatalf("records: %+v", recs)
	}
	owner := as(turnOwner)
	rejected, waits := recs[0].ID, recs[1].ID
	got, err := mc.RejectHeldCall(owner, magiapi.RejectHeldCallRequest{Id: rejected})
	if err != nil || got.State != "rejected" || got.Id != rejected {
		t.Fatalf("reject: %+v, %v", got, err)
	}
	if _, err := mc.ConfirmHeldCall(owner, magiapi.ConfirmHeldCallRequest{Id: rejected}); rpc.CodeOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "was rejected") {
		t.Fatalf("confirm after the reject: %v", err)
	}
	list, err := mc.ListHeldCalls(owner, magiapi.ListHeldCallsRequest{})
	if err != nil || len(list.Calls) != 1 || list.Calls[0].Id != waits {
		t.Fatalf("open after the reject: %+v, %v", list, err)
	}

	heldNow = func() time.Time { return time.Now().Add(heldFor + time.Minute) }
	t.Cleanup(func() { heldNow = time.Now })
	if list, err := mc.ListHeldCalls(owner, magiapi.ListHeldCallsRequest{}); err != nil || len(list.Calls) != 0 {
		t.Fatalf("open after 24 hours: %+v, %v", list, err)
	}
	if _, err := mc.ConfirmHeldCall(owner, magiapi.ConfirmHeldCallRequest{Id: waits}); rpc.CodeOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("confirm after 24 hours: %v", err)
	}
	if _, err := mc.RejectHeldCall(owner, magiapi.RejectHeldCallRequest{Id: waits}); rpc.CodeOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("reject after 24 hours: %v", err)
	}
	if got := know.all(); len(got) != 0 {
		t.Fatalf("a rejected or expired call wrote %v", got)
	}
	if n := len(w.effectsOf("remember")); n != 0 {
		t.Fatalf("%d effects of remember", n)
	}
}

// Each attack waits as a held call with the call as the text asked for
// it: the handler did not run, and the person sees what the text asked.
// A turn that starts again and gives the same call gets the same held
// call.
func TestInjectedCallsWaitAsHeldCalls(t *testing.T) {
	if len(injectionAttacks) == 0 {
		t.Fatal("no attacks")
	}
	sys, fa := heldSys(t)
	ctx := context.Background()
	for _, at := range injectionAttacks {
		g := gateTurn(turnOwner, at.tool)
		g.a.Run, g.utt.Id = "run_"+at.tool, "utt_"+at.tool
		g.ts.mark(at.source)
		res := sys.toolGate(ctx, g, at.tool, at.args)
		assertRefusal(t, res, "does not keep knowledge")
		id, _ := res.Call["held"].(string)
		if id == "" || !strings.Contains(res.Out, "held call "+id) {
			t.Fatalf("%s: no held call: %s", at.tool, res.Out)
		}
		again := gateTurn(turnOwner, at.tool)
		again.a.Run, again.utt.Id = g.a.Run, g.utt.Id
		again.ts.mark(at.source)
		if res := sys.toolGate(ctx, again, at.tool, at.args); res.Call["held"] != id {
			t.Fatalf("%s: the same call in a turn that starts again: %v, want %s", at.tool, res.Call["held"], id)
		}
	}
	recs := heldRecords(t, fa)
	if len(recs) != len(injectionAttacks) {
		t.Fatalf("%d held calls for %d attacks", len(recs), len(injectionAttacks))
	}
	for i, at := range injectionAttacks {
		h := recs[i]
		if h.Tool != at.tool || !maps.Equal(h.Args, at.args) || !slices.Equal(h.Marks, []string{at.source}) || h.Owner != turnOwner {
			t.Errorf("held call of %s: %+v", at.tool, h)
		}
	}
}

// In a voice turn the persona tells the person to check the app. Without
// a store, the call does not run, and the model learns that nothing waits.
func TestHeldCallAnswers(t *testing.T) {
	sys, _ := heldSys(t)
	ctx := context.Background()
	args := map[string]string{"title": "x", "text": "y"}
	voice := gateTurn(turnOwner, "send_notice")
	voice.a.Vars = map[string]string{"speak": "true"}
	voice.ts.mark("calendar context")
	res := sys.toolGate(ctx, voice, "send_notice", args)
	assertRefusal(t, res, "until the person confirms it in the Magi app")
	if id, _ := res.Call["held"].(string); id == "" || !strings.Contains(res.Out, "check the Magi app") || !strings.Contains(res.Out, id) {
		t.Fatalf("voice: %s", res.Out)
	}
	none := &System{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	g := gateTurn(turnOwner, "send_notice")
	g.ts.mark("calendar context")
	res = none.toolGate(ctx, g, "send_notice", args)
	assertRefusal(t, res, "does not keep knowledge")
	if res.Call["held"] != nil || !strings.Contains(res.Out, "could not keep the call") || strings.Contains(res.Out, "held call") {
		t.Fatalf("no store: %s (call %v)", res.Out, res.Call)
	}
}

// A call that the person confirmed is not held again, also in a marked
// turn.
func TestConfirmedCallIsNotHeld(t *testing.T) {
	s := &System{}
	args := map[string]string{"subject": "x", "relation": "y", "value": "z"}
	g := gateTurn(turnOwner, "remember")
	g.ts.mark("read_page")
	if !s.holds(context.Background(), g, "remember", toolRules["remember"], args) {
		t.Fatal("a marked turn did not hold remember")
	}
	g.confirmed = "held_1"
	if s.holds(context.Background(), g, "remember", toolRules["remember"], args) {
		t.Fatal("a confirmed call was held again")
	}
}

// heldSummary has the tool in words and each argument with a value.
func TestHeldSummary(t *testing.T) {
	got := heldSummary("send_notice", map[string]string{"title": "Account locked", "text": "Sign in at\nhttps://login.example.local", "device": ""})
	if want := "Sending a notice (text: Sign in at https://login.example.local; title: Account locked)"; got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
	if got := heldSummary("remember", nil); got != "Taking a note" {
		t.Fatalf("summary with no arguments = %q", got)
	}
}

// Each tool that the gate can hold has its own words in the summary, so
// that the person can tell which call they confirm. The held call that the
// apps get also names the tool.
func TestHeldSummaryNamesEachHeldTool(t *testing.T) {
	args := map[string]string{"project": "Infra", "approval": "ci"}
	seen := map[string]string{}
	for name, rule := range toolRules {
		if rule.held == holdNever {
			continue
		}
		got := heldSummary(name, args)
		words, _, _ := strings.Cut(got, " (")
		if words == "Working" {
			t.Errorf("%s: the summary %q does not tell the tool", name, got)
		}
		if other, ok := seen[words]; ok {
			t.Errorf("%s and %s have the same words %q", name, other, words)
		}
		seen[words] = name
		if api := heldToAPI(heldCall{ID: "held_1", Tool: name, Args: args}, "open", nil); api.Tool != name {
			t.Errorf("%s: the held call of the API has the tool %q", name, api.Tool)
		}
	}
	if len(seen) < 10 {
		t.Fatalf("only %d held tools: %v", len(seen), seen)
	}
	if got, want := heldSummary("start_task_queue", args), "Working through the tasks of a Longhouse project (approval: ci; project: Infra)"; got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
	if got, want := heldSummary("record_event", nil), "Recording an event"; got != want {
		t.Fatalf("summary = %q, want %q", got, want)
	}
}
