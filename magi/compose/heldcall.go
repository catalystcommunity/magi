package compose

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// A held call is a tool call that the gate did not run because the turn
// read text that other people or systems wrote (owner decision O6). It
// waits for its person: a confirmation in the app runs it, one time
// (owner decision O7). It is a record in the artifact store, so that it
// lives through a restart of Magi (docs/decisions/0020).
const (
	heldKind = "held-call"
	// heldLabel has the id of the held call, so that one list finds it.
	heldLabel = "magi.held"
	// heldStateLabel is the decision of the person: "confirmed" or
	// "rejected". A record with no decision is open until it expires.
	heldStateLabel = "magi.held.state"
	// heldFor is the time that a held call waits for its person.
	heldFor = 24 * time.Hour
)

// heldNow is the clock of the held calls. A test moves it past heldFor.
var heldNow = time.Now

// heldCall is the body of the record. Vars are the variables of the turn
// that held the call: they have its dispatch (dispatch.go), so that the
// confirmed call has the authority of that turn and no more.
type heldCall struct {
	ID        string            `json:"id"`
	Owner     string            `json:"owner"`
	Persona   string            `json:"persona"`
	Stream    string            `json:"stream"`
	Utterance string            `json:"utterance"`
	Run       string            `json:"run"`
	Vars      map[string]string `json:"vars"`
	Tool      string            `json:"tool"`
	Args      map[string]string `json:"args"`
	Marks     []string          `json:"marks"`
	CreatedMs uint64            `json:"created_ms"`
	ExpiresMs uint64            `json:"expires_ms"`
	// Summary is the text for the person when the arguments do not tell
	// enough (heldWords); else heldSummary makes it.
	Summary string `json:"summary,omitempty"`
}

// heldID names the held call of one call in one turn. A turn that starts
// again and gives the same call gets the same held call, not a second one.
func heldID(t *toolTurn, name string, args map[string]string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s", t.a.Owner, t.a.Run, t.utt.Id, effectKey(name, args))
	return "held_" + hex.EncodeToString(h.Sum(nil))[:16]
}

// holdCall keeps a call that the gate holds and gives the answer for the
// model. It is the only place of this answer.
func (s *System) holdCall(ctx context.Context, t *toolTurn, name string, args map[string]string) string {
	from := slices.Concat(t.ts.untrusted, t.ts.carried)
	rule := heldAlways(name, args)
	if rule == "" {
		rule = "After a turn reads text that other people or systems wrote (here: " + strings.Join(from, ", ") + "), Magi does not keep knowledge, start work, or send text to others in that turn or in the next turn until the person confirms it in the Magi app."
	}
	h, err := s.keepHeld(ctx, t, name, args, from)
	if err != nil {
		if s.Log != nil {
			s.Log.Warn("keep a held call", "utterance", t.utt.Id, "tool", name, "err", err)
		}
		return refusal(fmt.Sprintf("the tool %q did not run.", name), rule,
			"Magi could not keep the call for a confirmation. Tell the person what you wanted to do, that Magi did not do it, and that they can ask again later in their own words.")
	}
	t.ts.held = append(t.ts.held, h.ID)
	next := "Tell the person what you wanted to do, and that it waits as the held call " + h.ID + ": they can confirm or reject it in the Magi app (web or Android) in the next 24 hours. Do not call " + name + " again for it."
	if t.a.Vars["speak"] == "true" {
		// The person hears the reply and does not see a button.
		next = "Say what you wanted to do, and tell the person to check the Magi app to confirm or reject it (the held call " + h.ID + "). Do not call " + name + " again for it."
	}
	return refusal(fmt.Sprintf("the tool %q did not run now. Magi keeps the call as the held call %s for the person.", name, h.ID), rule, next)
}

// keepHeld writes the record of a held call, or finds the record that an
// earlier start of the turn wrote.
func (s *System) keepHeld(ctx context.Context, t *toolTurn, name string, args map[string]string, marks []string) (heldCall, error) {
	if s.Artifacts == nil {
		return heldCall{}, errors.New("no artifact store")
	}
	id := heldID(t, name, args)
	if h, _, ok, err := s.findHeld(ctx, id); err != nil || ok {
		return h, err
	}
	now := heldNow()
	h := heldCall{ID: id, Owner: t.a.Owner, Persona: personaOr(optional(t.a.Vars["persona"])), Stream: t.a.Vars["stream"], Utterance: t.utt.Id,
		Run: t.a.Run, Vars: t.a.Vars, Tool: name, Args: args, Marks: marks, Summary: s.heldWords(ctx, t.a.Owner, name, args),
		CreatedMs: uint64(now.UnixMilli()), ExpiresMs: uint64(now.Add(heldFor).UnixMilli())}
	if h.Stream == "" {
		h.Stream = t.utt.Stream
	}
	b, err := json.Marshal(h)
	if err != nil {
		return heldCall{}, err
	}
	_, err = s.Artifacts.Put(s.AsService(ctx), artifactsapi.PutRequest{MediaType: "application/json", Body: b,
		Labels: map[string]string{labelKind: heldKind, heldLabel: id}})
	return h, err
}

// findHeld reads the record of a held call.
func (s *System) findHeld(ctx context.Context, id string) (heldCall, artifactsapi.Artifact, bool, error) {
	sctx := s.AsService(ctx)
	res, err := s.Artifacts.List(sctx, artifactsapi.ListRequest{LabelKey: ptr(heldLabel), LabelValue: ptr(id), Limit: ptr(uint64(10))})
	if err != nil {
		return heldCall{}, artifactsapi.Artifact{}, false, err
	}
	for _, a := range res.Artifacts {
		if a.Labels[labelKind] != heldKind {
			continue
		}
		g, err := s.Artifacts.Get(sctx, artifactsapi.GetRequest{Digest: a.Digest})
		if err != nil {
			return heldCall{}, a, false, err
		}
		var h heldCall
		if json.Unmarshal(g.Body, &h) == nil && h.ID == id {
			return h, g.Artifact, true, nil
		}
	}
	return heldCall{}, artifactsapi.Artifact{}, false, nil
}

// heldState is "open", "confirmed", "rejected", or "expired".
func heldState(h heldCall, a artifactsapi.Artifact, now time.Time) string {
	if st := a.Labels[heldStateLabel]; st != "" {
		return st
	}
	if uint64(now.UnixMilli()) >= h.ExpiresMs {
		return "expired"
	}
	return "open"
}

// heldNotOpen is the refusal of a decision on a held call that does not
// wait for one.
func heldNotOpen(id, state string) error {
	switch state {
	case "confirmed":
		return rpc.Conflict("the held call %s is confirmed already: it ran one time, and its result is in the conversation", id)
	case "rejected":
		return rpc.Conflict("the held call %s was rejected: it does not run. Ask the persona again if you want it now", id)
	case "expired":
		return rpc.Conflict("the held call %s expired: a held call waits %d hours. Ask the persona again if you want it now", id, int(heldFor.Hours()))
	}
	return rpc.Conflict("the held call %s is %s", id, state)
}

// heldSummary is a short form of a call for a person.
func heldSummary(tool string, args map[string]string) string {
	keys := make([]string, 0, len(args))
	for k, v := range args {
		if strings.TrimSpace(v) != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+": "+snippet(args[k], 160))
	}
	w := activityOf(tool, nil)
	out := strings.ToUpper(w[:1]) + w[1:]
	if len(parts) > 0 {
		out += " (" + strings.Join(parts, "; ") + ")"
	}
	return snippet(out, 600)
}

// heldWords is the summary of a call whose arguments do not tell the
// person enough: an undo names the change in short words, from the
// history, and a promote quotes the record. It is "" for other calls.
func (s *System) heldWords(ctx context.Context, owner, tool string, args map[string]string) string {
	if tool == "change_knowledge" && args["operation"] == "promote" {
		return s.promoteWords(ctx, owner, args["id"])
	}
	if tool != "change_knowledge" || args["operation"] != "undo" {
		return ""
	}
	words := "Magi cannot read this change now"
	if s.Knowledge != nil {
		g, err := s.Knowledge.Get(s.AsService(ctx), knowledgeapi.GetRequest{Id: args["id"], ActFor: &owner})
		switch {
		case err == nil && g.Change != nil:
			words = describeChange(*g.Change)
		case rpc.CodeOf(err) == http.StatusNotFound || err == nil:
			words = "there is no such change of yours"
		}
	}
	return snippet("Undo the change "+args["id"]+": "+words, 600)
}

// promoteWords quotes the record of a promote: the person must see the
// exact text that becomes trusted.
func (s *System) promoteWords(ctx context.Context, owner, id string) string {
	words := "Magi cannot read this record now"
	if s.Knowledge != nil {
		g, err := s.Knowledge.Get(s.AsService(ctx), knowledgeapi.GetRequest{Id: id, ActFor: &owner})
		switch {
		case err == nil && g.Entity != nil:
			text := g.Entity.Label + " (" + g.Entity.Kind + ")"
			if g.Entity.Summary != "" {
				text += ": " + g.Entity.Summary
			}
			words = strconv.Quote(text)
		case err == nil && g.Claim != nil:
			label := map[string]string{}
			s.labelClaims(s.AsService(ctx), owner, []knowledgeapi.Claim{*g.Claim}, label)
			words = strconv.Quote(describeClaim(*g.Claim, label))
		case err == nil && g.Episode != nil:
			words = strconv.Quote(g.Episode.Title + ": " + g.Episode.Summary)
		case err == nil && g.Procedure != nil:
			words = strconv.Quote(g.Procedure.Name + ": " + g.Procedure.Goal + " " + g.Procedure.Steps)
		case rpc.CodeOf(err) == http.StatusNotFound || err == nil:
			words = "there is no such record of yours"
		}
	}
	return snippet("Promote the untrusted record "+id+" (Magi then uses it as true): "+words, 600)
}

func heldToAPI(h heldCall, state string, result *string) magiapi.HeldCall {
	args, marks := h.Args, h.Marks
	if args == nil {
		args = map[string]string{}
	}
	if marks == nil {
		marks = []string{}
	}
	summary := h.Summary
	if summary == "" {
		summary = heldSummary(h.Tool, h.Args)
	}
	return magiapi.HeldCall{Id: h.ID, Persona: h.Persona, Stream: h.Stream, Tool: h.Tool, Args: args, Summary: summary,
		Marks: marks, State: state, CreatedMs: h.CreatedMs, ExpiresMs: h.ExpiresMs, Result: result}
}

// heldPerson gives the person who can see and decide held calls: the
// subject of a user token. A service token, the token of a device, or a
// persona cannot. Text in the conversation has no token at all.
func heldPerson(ctx context.Context) (string, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return "", err
	}
	if p.Kind != authn.KindUser || !(principal{subject: p.Subject}).person() {
		return "", rpc.Denied("only a person, signed in with their own account, can see, confirm, or reject a held call")
	}
	return p.Subject, nil
}

// heldLocks make the decisions on one held call happen one after the
// other: two confirms at the same time do not both run the call.
var heldLocks = &keyedMutex{m: map[string]*keyedEntry{}}

// decideHeld finds a held call of the caller that is open, under its lock.
// The caller must call unlock.
func (m *Service) decideHeld(ctx context.Context, id string) (h heldCall, unlock func(), err error) {
	who, err := heldPerson(ctx)
	if err != nil {
		return h, nil, err
	}
	unlock = heldLocks.lock(id)
	h, a, ok, err := m.S.findHeld(ctx, id)
	switch {
	case err != nil:
	case !ok:
		err = rpc.NotFound("there is no held call %s", id)
	case h.Owner != who:
		err = rpc.Denied("the held call %s is not yours: only its person can confirm or reject it", id)
	default:
		if st := heldState(h, a, heldNow()); st != "open" {
			err = heldNotOpen(id, st)
		}
	}
	if err != nil {
		unlock()
		return heldCall{}, nil, err
	}
	return h, unlock, nil
}

// ListHeldCalls gives the open held calls of the caller.
func (m *Service) ListHeldCalls(ctx context.Context, req magiapi.ListHeldCallsRequest) (magiapi.ListHeldCallsResponse, error) {
	who, err := heldPerson(ctx)
	if err != nil {
		return magiapi.ListHeldCallsResponse{}, err
	}
	now := heldNow()
	out := magiapi.ListHeldCallsResponse{Calls: []magiapi.HeldCall{}}
	err = listRecords(ctx, m.S, heldKind, func(a artifactsapi.Artifact, b []byte) {
		var h heldCall
		if json.Unmarshal(b, &h) != nil || h.Owner != who || heldState(h, a, now) != "open" {
			return
		}
		if p := deref(req.Persona); p != "" && h.Persona != p {
			return
		}
		out.Calls = append(out.Calls, heldToAPI(h, "open", nil))
	})
	if err != nil {
		return magiapi.ListHeldCallsResponse{}, err
	}
	sort.SliceStable(out.Calls, func(i, j int) bool { return out.Calls[i].CreatedMs > out.Calls[j].CreatedMs })
	return out, nil
}

// RejectHeldCall closes a held call of the caller: it does not run.
func (m *Service) RejectHeldCall(ctx context.Context, req magiapi.RejectHeldCallRequest) (magiapi.HeldCall, error) {
	h, unlock, err := m.decideHeld(ctx, req.Id)
	if err != nil {
		return magiapi.HeldCall{}, err
	}
	defer unlock()
	if err := m.S.labelHeld(ctx, h.ID, "rejected"); err != nil {
		return magiapi.HeldCall{}, err
	}
	return heldToAPI(h, "rejected", nil), nil
}

// ConfirmHeldCall runs a held call of the caller, one time, and puts its
// result into the stream of its persona.
func (m *Service) ConfirmHeldCall(ctx context.Context, req magiapi.ConfirmHeldCallRequest) (magiapi.HeldCall, error) {
	h, unlock, err := m.decideHeld(ctx, req.Id)
	if err != nil {
		return magiapi.HeldCall{}, err
	}
	defer unlock()
	// The call acts as the turn that held it did: with the service token
	// and the dispatch of the turn.
	sctx := m.S.AsService(ctx)
	res, err := m.S.runHeld(sctx, h)
	if err != nil {
		return magiapi.HeldCall{}, err
	}
	out := strings.TrimPrefix(res.Out, repeatMark)
	// The post has a key, so a confirm that runs again after a failure
	// below posts no second message.
	links := []conversationapi.NewLink{}
	if h.Utterance != "" {
		links = append(links, conversationapi.NewLink{Target: conversationapi.Ref{Kind: "utterance", Ref: h.Utterance}, Kind: "refers-to"})
	}
	var refs []conversationapi.Ref
	if res.Ref != nil {
		refs = append(refs, *res.Ref)
		kind := "refers-to"
		if res.Ref.Kind == "workflow-run" {
			kind = "started"
		}
		links = append(links, conversationapi.NewLink{Target: *res.Ref, Kind: kind})
	}
	// The message names the call, not its arguments: the arguments can be
	// the text of others, and later turns read this message as words of
	// the persona.
	text := fmt.Sprintf("You confirmed the held call %s (%s, %s). Result: %s", h.ID, h.Tool, activityOf(h.Tool, nil), out)
	if _, err := m.S.Conversation.Post(sctx, conversationapi.PostRequest{Stream: h.Stream, Text: text, Author: ptr(h.Persona), AuthorKind: ptr("persona"),
		Modality: ptr("text"), Attachments: refs, Links: links, Key: ptr("held:" + h.ID)}); err != nil {
		return magiapi.HeldCall{}, fmt.Errorf("post the result of the held call: %w", err)
	}
	if err := m.S.labelHeld(ctx, h.ID, "confirmed"); err != nil {
		return magiapi.HeldCall{}, err
	}
	return heldToAPI(h, "confirmed", &out), nil
}

// labelHeld records the decision of the person on each record of a held
// call.
func (s *System) labelHeld(ctx context.Context, id, state string) error {
	sctx := s.AsService(ctx)
	res, err := s.Artifacts.List(sctx, artifactsapi.ListRequest{LabelKey: ptr(heldLabel), LabelValue: ptr(id), Limit: ptr(uint64(10))})
	if err != nil {
		return err
	}
	for _, a := range res.Artifacts {
		if a.Labels[labelKind] != heldKind {
			continue
		}
		if _, err := s.Artifacts.Label(sctx, artifactsapi.LabelRequest{Digest: a.Digest, Labels: map[string]string{heldStateLabel: state}}); err != nil {
			return err
		}
	}
	return nil
}

// runHeld runs a confirmed call through toolGate as a normal call of its
// tool, in the turn that held it: its intent and its effect go on the
// message of that turn (docs/decisions/0004). A confirm after a restart
// finds the effect and does not run the call again; an intent with no
// effect is settled first, as in a turn that starts again (settle.go).
// The gate does not hold the call again: the person confirmed it.
func (s *System) runHeld(ctx context.Context, h heldCall) (toolResult, error) {
	au, err := s.restore(h.Owner, h.Vars)
	if err != nil {
		return toolResult{}, rpc.Conflict("the held call %s cannot run: %v", h.ID, err)
	}
	as := conversationLens{person: h.Owner, persona: h.Persona}
	t := &toolTurn{a: workflowapi.Assignment{Run: h.Run, Owner: h.Owner, Vars: h.Vars}, as: as,
		ts: &turnState{pages: map[string]bool{}, effects: map[string]effect{}}, tools: au.Tools, by: "confirmed " + h.ID, confirmed: h.ID}
	if h.Utterance != "" {
		if t.utt, err = s.Conversation.GetUtterance(ctx, conversationapi.GetUtteranceRequest{Id: h.Utterance, Person: as.p(), Persona: as.v()}); err != nil {
			return toolResult{}, fmt.Errorf("read the message of the held call: %w", err)
		}
		effects, open, _, err := s.readEffects(ctx, h.Utterance)
		if err != nil {
			return toolResult{}, fmt.Errorf("read the actions of the turn of the held call: %w", err)
		}
		key := effectKey(h.Tool, h.Args)
		t.ts.effects = effects
		t.ts.doubt = s.settle(ctx, t, slices.DeleteFunc(open, func(in intent) bool { return in.Key != key }))
	}
	return s.toolGate(ctx, t, h.Tool, h.Args), nil
}
