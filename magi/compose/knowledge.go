package compose

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/model"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
)

// What the persona tools and the API do with the knowledge primitive
// (docs/knowledge.md). Each call acts for the person (act_for), with the
// token of the magi service.

const knowledgeRules = `
Knowledge:
- Never invent details such as names, phone numbers, addresses, hours, events, or dates. Use only what "recall" returns or what the person said in this conversation. When recall finds nothing, say that you do not know.
- Before you answer a question about the person, their people, things, places, accounts, calendars, or plans, use "recall", also when you think that you know it from the conversation: the record can have changed. For a question about the past ("before", "used to"), set include_past.
- When the person tells you a fact, record it with "remember": one call for each fact, with a subject, a short relation (for example dentist, lives-in, works-at, hosted-in, located-in, birthday, books-through), and an object (a thing with a name) or a value. Use subject "me" for the person.
- When the person changes or corrects a fact, use "recall" to find its id, then "change_knowledge" with one operation:
  - "fix": the record was wrong ("that's wrong", "I misspoke", "it was always", "I said Tuesday, not Thursday").
  - "update": it was true and now it is different ("we moved", "now", "we switched", "it changed to").
  - "retract": it was never true, or the person wants it forgotten ("there is no", "forget").
  When the words do not make clear if it changed or was wrong, ask "Did it change, or was it wrong?" and wait.
- When the person says that someone else's record is wrong (you cannot change it), use "dispute_knowledge" with its id from "recall" and the reason of the person. Then tell the person that the owners of the record get a notice, and that only an owner can retract the record.
- A record with the note "disputed" can be wrong: tell the person that it is disputed before you rely on it.
- When a notice tells the person of a dispute (dsp_) of a record of the person: when the person says that the record is right, use "resolve_dispute" with "reject". When the person fixed or retracted the record with "change_knowledge", use "resolve_dispute" with "accept".
- Say that you recorded or changed something only after the tool succeeded.
Answer from the records:
- When the records in the context match the question, answer from them first. Name the document or the project that the answer comes from.
- When the records answer the whole question (the commands, names, or steps that the person asked for), answer from them only. Do not look further.
- When the records answer only a part, or your reply would say "I don't have the details", "the specifics", or "how it works": give the part that the records have, name the source, and get the rest with your tools in the same turn. Do not ask the person if you should look.
- A question that names no repository is a general question. Answer it from the records or from general knowledge. Ask "which repository?" only when the person asks for an action on one repository (run, change, or investigate it) and no record and no earlier message names it.
- "run X" or "how do I X", when a record tells how to do X, is a question about how to do X: give the steps from the record. Do not ask which repository or which job.`

func knowledgeTools(obj func(map[string]any, ...string) map[string]any, str func(string) map[string]any) []model.Tool {
	boolean := func(d string) map[string]any { return map[string]any{"type": "boolean", "description": d} }
	return []model.Tool{
		{Name: "recall", Description: "Find what Magi knows about the person: things, people, places, and facts about them, with ids.", Parameters: obj(map[string]any{
			"text":         str("The words of the question: names, things, and relations, for example 'dentist' or 'Dana birthday'."),
			"include_past": boolean("True for a question about the past: also facts that are no longer true."),
		}, "text")},
		{Name: "remember", Description: "Record one fact that the person told you.", Parameters: obj(map[string]any{
			"subject":      str("Who or what the fact is about: 'me' for the person, or a name such as 'Dana' or 'family calendar'."),
			"subject_kind": str("Kind of the subject when it is new: person, place, organization, system, calendar, device, account, project, thing."),
			"relation":     str("Short relation name, for example dentist, lives-in, works-at, hosted-in, located-in, birthday, books-through, sister."),
			"object":       str("A thing with a name that the fact relates to, such as 'Dr. Rivera' or 'Nextcloud'. Give object or value."),
			"object_kind":  str("Kind of the object when it is new."),
			"value":        str("A value such as a date, a number, or a description, when there is no object."),
			"summary":      str("Optional. One sentence about the subject."),
			"also":         boolean("True when the fact is in addition to an existing fact with the same relation (for example a second sister)."),
		}, "subject", "relation")},
		{Name: "change_knowledge", Description: "Fix, update, or retract a record that recall gave (by id).", Parameters: obj(map[string]any{
			"id":        str("The id of the fact or thing, from recall. For undo: the id of the change (chg_)."),
			"operation": map[string]any{"type": "string", "enum": []string{"fix", "update", "end", "retract", "undo", "promote"}, "description": "fix: it was wrong. update: it was true and changed. end: it stopped being true and nothing replaces it (kept as a past fact). retract: it was never true, or forget it. undo: take back an earlier change. promote: the person says that an untrusted record of recall is true. Undo and promote wait until the person confirms them in the Magi app."},
			"value":     str("The new value or the new name of the object (for fix and update)."),
			"field":     str("Optional. For a fact: value, object, or relation. For a thing: label, summary, or kind."),
			"reason":    str("The words of the person, short."),
		}, "id", "operation")},
		{Name: "dispute_knowledge", Description: "Flag a record that recall gave (by id) as wrong, for the person. The record does not change: its owners get a notice, and only an owner can retract it. Each other reader sees that it is disputed.", Parameters: obj(map[string]any{
			"record":   str("The id of the fact or thing, from recall."),
			"reason":   str("Why the person says that it is wrong: the words of the person, short."),
			"proposed": str("Optional. What the person says is true instead."),
		}, "record", "reason")},
		{Name: "resolve_dispute", Description: "Close a dispute (dsp_, from a notice) of a record that the person owns. The record does not change: fix or retract it with change_knowledge first.", Parameters: obj(map[string]any{
			"id":         str("The id of the dispute (dsp_), from the notice."),
			"outcome":    map[string]any{"type": "string", "enum": []string{"accept", "reject"}, "description": "accept: the person fixed or retracted the record. reject: the person says that the record is right."},
			"resolution": str("Optional. The words of the person, short."),
		}, "id", "outcome")},
	}
}

// disputeKnowledge records that owner disputes the record id. The record
// does not change: its owners get a notice, and only an owner can retract
// it (owner decision 2026-12-30). ownerName is the name of owner in the
// notice.
func (s *System) disputeKnowledge(ctx context.Context, owner, ownerName, id, reason, proposed string) string {
	d, err := s.Knowledge.Dispute(ctx, knowledgeapi.DisputeRequest{Record: id, Reason: reason, Proposed: optional(proposed), ActFor: &owner, Origin: knowledgeOrigin(ctx)})
	if err != nil {
		return "error: " + err.Error()
	}
	s.disputeNotices(ctx, d, ownerName)
	return fmt.Sprintf("Disputed: the dispute %s of the record %s is open. The record did not change. Tell the person that the owners of the record get a notice, and that only an owner can retract the record.", d.Id, d.Record)
}

// magiService is the subject of the token of Magi. It owns the records
// that Magi keeps for no person (studyOwner, lessonOwner).
const magiService = "service:magi"

// disputeRef is the kind of the ref of a dispute notice to its dispute.
const disputeRef = "dispute"

// maxNoticeReason is the most characters of the reason of a dispute in its
// notice: it is text of another person.
const maxNoticeReason = 200

// disputeNotices sends the notice of the dispute d to the people who handle
// it: each owner that is a person, the members of each owner that is a
// group, and the admins for an owner that is a service (owner decision of
// 2026-12-30, docs/decisions/0029). The person who disputed gets none.
// byName is the name of that person. The key of each notice is the dispute
// and the person, so that a second call sends no second notice.
func (s *System) disputeNotices(ctx context.Context, d knowledgeapi.Dispute, byName string) {
	if s.Conversation == nil {
		// A System with no conversation service (as in readEffects) has no
		// place for a notice.
		return
	}
	// admin tells, for each person, if the person gets the notice only as an
	// admin: an owner gets the text of an owner.
	admin := map[string]bool{}
	var add func(who string, depth int)
	add = func(who string, depth int) {
		switch {
		case strings.HasPrefix(who, "user:"):
			admin[who] = false
		case strings.HasPrefix(who, "group:") && depth < 3:
			// A group can have groups as members: depth stops a loop.
			g, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: who})
			if err != nil || g.Group == nil {
				s.Log.Warn("dispute notice: group", "dispute", d.Id, "group", who, "err", err)
				return
			}
			for _, m := range g.Group.Members {
				add(m, depth+1)
			}
		case strings.HasPrefix(who, "service:"):
			for _, a := range s.Cfg.Admins {
				if _, ok := admin[a]; !ok {
					admin[a] = true
				}
			}
		}
	}
	for _, o := range d.Owners {
		add(o, 0)
	}
	delete(admin, d.By)
	if len(admin) == 0 {
		return
	}
	line := s.disputedLine(ctx, d)
	for _, who := range slices.Sorted(maps.Keys(admin)) {
		what := "a record that you own"
		can := "You can retract or fix the record"
		if admin[who] {
			what = "a record that Magi owns"
			can = "As an admin, you can retract or fix the record for all its readers"
		}
		text := fmt.Sprintf("%s says that %s is wrong: %s\nReason: %s\n%s. Or you can reject the dispute %s (resolve the dispute). Tell Magi what to do.",
			byName, what, line, strconv.Quote(snippet(d.Reason, maxNoticeReason)), can, d.Id)
		// The ref of kind dispute tells the turns that read the notice that
		// it has text of another person (disputeNoticeIn).
		if _, err := s.sendNotice(ctx, noticeReq{owner: who, title: "A record is disputed", text: text, urgency: "low", system: true,
			refs: []conversationapi.Ref{{Kind: disputeRef, Ref: d.Id}}, key: "knowledge-dispute:" + d.Id + "/" + who}); err != nil {
			s.Log.Warn("dispute notice", "dispute", d.Id, "to", who, "err", err)
		}
	}
}

// disputedLine is the line of the record of d, as in the context: its id,
// and "subject relation value" or the title. The person who disputed can
// read the record.
func (s *System) disputedLine(ctx context.Context, d knowledgeapi.Dispute) string {
	r, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: d.Record, ActFor: &d.By})
	if err != nil {
		s.Log.Warn("dispute notice: record", "dispute", d.Id, "err", err)
		return "[" + d.Record + "]"
	}
	label := func(id string) string {
		e, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: id, ActFor: &d.By})
		if err != nil || e.Entity == nil {
			return id
		}
		return e.Entity.Label
	}
	var text string
	switch {
	case r.Claim != nil:
		other := deref(r.Claim.Value)
		if r.Claim.Object != nil {
			other = label(*r.Claim.Object)
		}
		text = quoteUntrusted(r.Claim.Trust, fmt.Sprintf("%s %s %s", label(r.Claim.Subject), r.Claim.Relation, other))
	case r.Entity != nil:
		text = quoteUntrusted(r.Entity.Trust, r.Entity.Label)
	case r.Episode != nil:
		text = quoteUntrusted(r.Episode.Trust, fmt.Sprintf("%s %q", r.Episode.Kind, r.Episode.Title))
	case r.Procedure != nil:
		text = quoteUntrusted(r.Procedure.Trust, r.Procedure.Name)
	}
	return strings.TrimSpace("[" + d.Record + "] " + text)
}

// knowledgeActor gives the subject for which Magi changes the record id
// (or resolves the dispute id, dsp_) for the person owner. It is the person,
// or the Magi service when the person is an admin, the service owns the
// record, and the person does not: an admin handles the records of Magi
// (owner decision of 2026-12-30, docs/decisions/0029). Magi needs no more
// scope for it: the service owns these records.
func (s *System) knowledgeActor(ctx context.Context, owner, id string) string {
	if !slices.Contains(s.Cfg.Admins, owner) {
		return owner
	}
	// With no act_for, Magi reads as the service. All states: a restart
	// looks for a dispute that it closed (settleResolve).
	var owners []string
	if strings.HasPrefix(id, "dsp_") {
		r, err := s.Knowledge.ListDisputes(ctx, knowledgeapi.ListDisputesRequest{})
		if err != nil {
			return owner
		}
		for _, d := range r.Disputes {
			if d.Id == id {
				owners = d.Owners
			}
		}
	} else {
		r, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: id})
		if err != nil {
			return owner
		}
		switch {
		case r.Claim != nil:
			owners = r.Claim.Owners
		case r.Entity != nil:
			owners = r.Entity.Owners
		case r.Episode != nil:
			owners = r.Episode.Owners
		case r.Procedure != nil:
			owners = r.Procedure.Owners
		}
	}
	if slices.Contains(owners, magiService) && !slices.Contains(owners, owner) {
		return magiService
	}
	return owner
}

// resolveDispute closes the dispute id of a record that owner owns (or of
// a record of Magi, for an admin: knowledgeActor). outcome is accept or
// reject. The record does not change.
func (s *System) resolveDispute(ctx context.Context, owner, id, outcome, resolution string) string {
	accept, ok := map[string]bool{"accept": true, "reject": false}[outcome]
	if !ok {
		return "error: outcome must be accept or reject"
	}
	actor := s.knowledgeActor(ctx, owner, id)
	d, err := s.Knowledge.ResolveDispute(ctx, knowledgeapi.ResolveDisputeRequest{Id: id, Accept: accept, Resolution: optional(resolution), ActFor: &actor})
	if err != nil {
		return "error: " + err.Error()
	}
	return fmt.Sprintf("Resolved: the dispute %s of the record %s is %s.", d.Id, d.Record, d.State)
}

type knowledgeOriginKey struct{}

// maxOriginValue is the most bytes of one value of an origin: the knowledge
// primitive refuses an origin of more than 2048 bytes, and five values of
// this size with their names stay below it.
const maxOriginValue = 300

// withKnowledgeOrigin gives the knowledge writes of ctx an origin: where the
// write came from (persona, tool, utterance, run, by). The history of the
// knowledge primitive keeps it, so that a change tells which turn and which
// tool made it. Empty values are left out.
func withKnowledgeOrigin(ctx context.Context, fields map[string]string) context.Context {
	o := map[string]string{}
	for k, v := range fields {
		if v = strings.TrimSpace(v); v != "" {
			for len(v) > maxOriginValue {
				_, n := utf8.DecodeLastRuneInString(v)
				v = v[:len(v)-n]
			}
			o[k] = v
		}
	}
	return context.WithValue(ctx, knowledgeOriginKey{}, o)
}

// apiOrigin gives the knowledge writes of the API operation op an origin:
// the operation and the subject that called it.
func apiOrigin(ctx context.Context, op string) context.Context {
	by := ""
	if p, err := rpc.Caller(ctx); err == nil {
		by = p.Subject
	}
	return withKnowledgeOrigin(ctx, map[string]string{"tool": op, "by": by})
}

// knowledgeOrigin is the origin of the knowledge writes of ctx as JSON
// text, or nil when ctx has none.
func knowledgeOrigin(ctx context.Context) *string {
	o, ok := ctx.Value(knowledgeOriginKey{}).(map[string]string)
	if !ok || len(o) == 0 {
		return nil
	}
	b, err := json.Marshal(o)
	if err != nil {
		return nil
	}
	return ptr(string(b))
}

// trusted tells if a record of the given trust is trusted (docs/knowledge.md,
// "Trust"). The prompt context and the lookups of a persona use only
// trusted records; recall shows the others as quoted text.
func trusted(trust string) bool { return trust != "untrusted" }

var firstPerson = regexp.MustCompile(`(?i)\b(i|my|me|mine|myself)\b`)

var selfNames = []string{"me", "i", "my", "myself", "mine", "the person", "user", "the user"}

func (s *System) selfEntity(ctx context.Context, owner, name string) (knowledgeapi.Entity, error) {
	return s.Knowledge.Self(ctx, knowledgeapi.SelfRequest{ActFor: &owner, Label: optional(name), Origin: knowledgeOrigin(ctx)})
}

// entityFor returns the person's entity of a name: the self for "me", an
// entity with that label or alias, or a new one.
func (s *System) entityFor(ctx context.Context, owner, ownerName, name, kind string, utt *string) (knowledgeapi.Entity, error) {
	name = strings.TrimSpace(name)
	if slices.Contains(selfNames, strings.ToLower(name)) || (ownerName != "" && strings.EqualFold(name, ownerName)) {
		return s.selfEntity(ctx, owner, ownerName)
	}
	if strings.HasPrefix(name, "ent_") || strings.HasPrefix(name, "nod_") {
		if r, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: name, ActFor: &owner}); err == nil && r.Entity != nil {
			if !trusted(r.Entity.Trust) {
				return knowledgeapi.Entity{}, fmt.Errorf("the thing %s is an untrusted record: only the person can promote it, in the Magi app", name)
			}
			return *r.Entity, nil
		}
	}
	if e := s.sameEntity(ctx, owner, name); e != nil {
		return *e, nil
	}
	if kind = strings.ToLower(strings.TrimSpace(kind)); kind == "" {
		kind = "thing"
	}
	return s.Knowledge.PutEntity(ctx, knowledgeapi.PutEntityRequest{Kind: kind, Label: name, ActFor: &owner, Utterance: utt, Origin: knowledgeOrigin(ctx)})
}

// longObject and longValue are the most words of the object and of the
// value of a fact that a model records with the tool remember.
const (
	longObject = 8
	longValue  = 30
)

// manyValues are relations that a subject has more than one of: a second
// child is not a change of the first (notetaker v2 benchmark, multi-fact).
var manyValues = regexp.MustCompile(`^(child|children|kid|kids|son|daughter|sibling|sister|brother|pet|dog|cat|friend|coworker|colleague|neighbor|cousin|aunt|uncle|grandchild|niece|nephew|allergy|allergic-to|allergies|member-of|hobby|speaks|language|plays|team-member|direct-report|report)$`)

func manyValued(relation string) bool {
	return manyValues.MatchString(strings.ToLower(strings.TrimSpace(relation)))
}

// fact is a remember request.
type fact struct {
	subject, subjectKind, relation, object, objectKind, value, summary string
	also                                                               bool
}

// remember records a fact. When a current fact has the same subject and
// relation and another object or value, it records nothing (unless also)
// and the note names that fact.
func (s *System) remember(ctx context.Context, owner, ownerName string, f fact, authored bool, utt *string) (knowledgeapi.Claim, string, error) {
	f.relation = strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(f.relation)), "-"))
	f, more := shapeFact(f)
	if f.subject == "" || f.relation == "" || (f.object == "") == (f.value == "") {
		return knowledgeapi.Claim{}, "", fmt.Errorf("give a subject, a relation, and an object or a value")
	}
	subj, err := s.entityFor(ctx, owner, ownerName, f.subject, f.subjectKind, utt)
	if err != nil {
		return knowledgeapi.Claim{}, "", err
	}
	if f.summary != "" && subj.Summary == "" {
		s.Knowledge.PutEntity(ctx, knowledgeapi.PutEntityRequest{Kind: subj.Kind, Label: subj.Label, Summary: &f.summary, Owners: subj.Owners, ActFor: &owner,
			Origin: knowledgeOrigin(ctx)})
	}
	req := knowledgeapi.AssertClaimRequest{Subject: subj.Id, Relation: f.relation, ActFor: &owner, Utterance: utt, Confidence: ptr(0.8),
		Origin: knowledgeOrigin(ctx)}
	if t, ok := historyTime(ctx); ok {
		req.ValidFromMs = ptr(uint64(t.UnixMilli()))
	}
	var objLabel string
	if f.object != "" {
		obj, err := s.entityFor(ctx, owner, ownerName, f.object, f.objectKind, utt)
		if err != nil {
			return knowledgeapi.Claim{}, "", err
		}
		req.Object, objLabel = &obj.Id, obj.Label
	} else {
		req.Value = &f.value
	}
	if authored {
		req.AuthoredBy, req.Confidence = &owner, ptr(1.0)
	}
	if !f.also && !manyValued(f.relation) {
		about, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: subj.Id, ActFor: &owner})
		if err == nil {
			for _, c := range about.Claims {
				// An untrusted claim neither blocks nor is the fact of the
				// person: the store makes a trusted claim beside it.
				if c.Subject != subj.Id || c.Relation != f.relation || c.Status != "current" || !trusted(c.Trust) {
					continue
				}
				if (req.Object != nil && c.Object != nil && *c.Object == *req.Object) || (req.Value != nil && c.Value != nil && strings.EqualFold(*c.Value, *req.Value)) {
					break
				}
				return knowledgeapi.Claim{}, fmt.Sprintf("Not recorded: there is a current fact [%s] %s. If it changed, use change_knowledge with operation update on %s; if it was wrong, use fix; if both are true, call remember again with also true.",
					c.Id, describeClaim(c, labelsOf(about)), c.Id), nil
			}
		}
	}
	c, err := s.Knowledge.AssertClaim(ctx, req)
	if err != nil {
		return c, "", err
	}
	other := objLabel
	if other == "" {
		other = f.value
	}
	msg := fmt.Sprintf("Recorded [%s] %s %s %s.", c.Id, subj.Label, f.relation, other)
	if c.Unchanged != nil && *c.Unchanged {
		// The write did nothing: the person and the model must not think
		// that a new fact is there. The facts that the object held can
		// still be new ("Dr. Rivera at Smile Dental" after "Dr. Rivera").
		msg = fmt.Sprintf("Already recorded [%s] %s %s %s: nothing changed.", c.Id, subj.Label, f.relation, other)
	}
	for _, m := range more {
		if _, note, err := s.remember(ctx, owner, ownerName, m, authored, utt); err == nil && note != "" && !strings.HasPrefix(note, "Not recorded") {
			msg += " " + note
		}
	}
	return c, msg, nil
}

func labelsOf(a knowledgeapi.AboutResponse) map[string]string {
	l := map[string]string{a.Entity.Id: a.Entity.Label}
	for _, e := range a.Related {
		l[e.Id] = e.Label
	}
	return l
}

func describeClaim(c knowledgeapi.Claim, label map[string]string) string {
	other := ""
	if c.Value != nil {
		other = *c.Value
	} else if c.Object != nil {
		other = firstNonEmpty(label[*c.Object], *c.Object)
	}
	return fmt.Sprintf("%s %s %s", firstNonEmpty(label[c.Subject], c.Subject), c.Relation, other)
}

// changeRecord does a fix, update, or retraction. value is the new value:
// for a fact with an object, the name of the new object.
func (s *System) changeRecord(ctx context.Context, owner, ownerName, id, op, field, value, reason string, erase bool, utt *string) (knowledgeapi.ChangeResponse, error) {
	req := knowledgeapi.ChangeRequest{Id: id, Operation: op, Reason: optional(reason), ActFor: &owner, Utterance: utt, Origin: knowledgeOrigin(ctx)}
	if t, ok := historyTime(ctx); ok {
		req.AtMs = ptr(uint64(t.UnixMilli()))
	}
	var more []fact
	if erase {
		req.Erase = ptr(true)
	}
	if op == "end" {
		// A fact that stopped being true: it keeps its history and ends now
		// (or at the time of an imported message).
		at := time.Now()
		if t, ok := historyTime(ctx); ok {
			at = t
		}
		req.Operation, req.Set = "fix", map[string]string{"valid_to_ms": fmt.Sprint(at.UnixMilli())}
		if !strings.HasPrefix(id, "clm_") {
			return knowledgeapi.ChangeResponse{}, fmt.Errorf("end needs the id of a fact (clm_)")
		}
		return s.Knowledge.Change(ctx, req)
	}
	if op != "retract" {
		if value == "" {
			return knowledgeapi.ChangeResponse{}, fmt.Errorf("%s needs a value", op)
		}
		cur, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: id, ActFor: &owner})
		if err != nil {
			return knowledgeapi.ChangeResponse{}, err
		}
		switch {
		case cur.Claim != nil:
			if field == "" {
				field = "value"
				if cur.Claim.Object != nil {
					field = "object"
				}
			}
			if field == "object" {
				// The same shape as remember: "Dr. Chen at Oak Hill
				// Dental" is Dr. Chen, who works at Oak Hill Dental.
				g, m := shapeFact(fact{subject: "me", relation: cur.Claim.Relation, object: value})
				if g.object != "" {
					value, more = g.object, m
				}
				kind := ""
				if cur.Claim.Object != nil {
					if o, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: *cur.Claim.Object, ActFor: &owner}); err == nil && o.Entity != nil {
						kind = o.Entity.Kind
					}
				}
				obj, err := s.entityFor(ctx, owner, ownerName, value, kind, utt)
				if err != nil {
					return knowledgeapi.ChangeResponse{}, err
				}
				value = obj.Id
			}
		case cur.Entity != nil:
			if field == "" {
				field = "label"
			}
		default:
			if field == "" {
				return knowledgeapi.ChangeResponse{}, fmt.Errorf("field is required for this record")
			}
		}
		req.Set = map[string]string{field: value}
	}
	r, err := s.Knowledge.Change(ctx, req)
	if err == nil {
		for _, m := range more {
			if _, _, err := s.remember(ctx, owner, ownerName, m, false, utt); err != nil {
				s.Log.Warn("change: second fact", "err", err)
			}
		}
	}
	return r, err
}

// knowledgeView finds what the person knows: the entities that match the
// text or that the matching facts name, with their facts, and the episodes
// and procedures that match. With untrusted, it also gives the untrusted
// records (recall and the apps); else it leaves them out (the prompt
// context). scores has the best score of the search hits that gave each
// entity and record; an entity that only a step from the self gave has
// none.
func (s *System) knowledgeView(ctx context.Context, owner, text, kind string, limit int, includeEnded, untrusted bool) ([]magiapi.KnowledgeItem, []magiapi.KnowledgeRecord, map[string]float64, error) {
	hits := uint64(30)
	if firstPerson.MatchString(text) {
		// A question about the person: in a big graph, facts of other
		// people with the same words fill 30 hits (load test, 10x history).
		hits = 60
	}
	res, err := s.Knowledge.Search(ctx, knowledgeapi.SearchRequest{Text: optional(text), Kind: optional(kind), Limit: ptr(hits),
		IncludeEnded: &includeEnded, ActFor: &owner})
	if err != nil {
		return nil, nil, nil, err
	}
	claims := map[string]knowledgeapi.Claim{}
	for _, c := range res.Claims {
		if untrusted || trusted(c.Trust) {
			claims[c.Id] = c
		}
	}
	scores := map[string]float64{}
	keep := func(id string, score float64) {
		if old, ok := scores[id]; !ok || score > old {
			scores[id] = score
		}
	}
	var ids []string
	add := func(id string, score float64) {
		keep(id, score)
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	records := []magiapi.KnowledgeRecord{}
	for _, h := range res.Hits {
		switch h.Type {
		case "entity":
			add(h.Id, h.Score)
		case "claim":
			if c, ok := claims[h.Id]; ok {
				add(c.Subject, h.Score)
				if c.Object != nil {
					add(*c.Object, h.Score)
				}
			}
		case "episode":
			for _, e := range res.Episodes {
				if e.Id == h.Id && (untrusted || trusted(e.Trust)) {
					keep(e.Id, h.Score)
					records = append(records, magiapi.KnowledgeRecord{Id: e.Id, Type: "episode", Kind: e.Kind, Title: e.Title, Summary: e.Summary, AtMs: e.StartedMs,
						Mine: slices.Contains(e.Owners, owner), Trust: trustOf(e.Trust)})
				}
			}
		case "procedure":
			for _, p := range res.Procedures {
				if p.Id == h.Id && (untrusted || trusted(p.Trust)) {
					keep(p.Id, h.Score)
					records = append(records, magiapi.KnowledgeRecord{Id: p.Id, Type: "procedure", Kind: "procedure", Title: p.Name, Summary: p.Goal, AtMs: p.UpdatedMs,
						Mine: slices.Contains(p.Owners, owner), Trust: trustOf(p.Trust)})
				}
			}
		}
	}
	// A question about the person ("Where do I work?") needs the facts
	// of the self, which other entities with the same words can push out
	// of the limit ("work calendar").
	if firstPerson.MatchString(text) && len(ids) > 1 {
		// The self is the entity of the person with the alias "me"
		// (knowledge Self). Search gives the entities of the claims.
		for _, e := range res.Entities {
			if !slices.Contains(e.Owners, owner) || !slices.Contains(e.Aliases, "me") {
				continue
			}
			// The self first, then the things that its matching facts name
			// ("my dentist" gives Dr. Rivera, who has the works-at fact).
			first := []string{e.Id}
			for _, h := range res.Hits {
				if c, ok := claims[h.Id]; ok && h.Type == "claim" && c.Subject == e.Id && c.Object != nil && slices.Contains(ids, *c.Object) && !slices.Contains(first, *c.Object) {
					first = append(first, *c.Object)
				}
			}
			// One more step: the things that those things name ("my
			// vet" gives Dr. Okafor, who works at the clinic that books
			// through PetDesk). Words such as "book" can match other
			// entities, which then push the clinic out of the limit.
			for _, id := range slices.Clone(first[1:]) {
				if len(first) >= limit {
					break
				}
				a, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: id, ActFor: &owner})
				if err != nil {
					continue
				}
				for _, c := range a.Claims {
					if c.Subject == id && c.Object != nil && *c.Object != e.Id && !slices.Contains(first, *c.Object) && len(first) < limit {
						first = append(first, *c.Object)
					}
				}
			}
			if len(first) > 1 || slices.Index(ids, e.Id) > 0 {
				rest := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return slices.Contains(first, id) })
				ids = append(first, rest...)
			}
			break
		}
	}
	if len(ids) > limit {
		ids = ids[:limit]
	}
	items := []magiapi.KnowledgeItem{}
	// A thing that the question names, with facts that match the other
	// words of the question, comes before the other items. A generic thing
	// whose label is one word of the question ("Search" for "pysocha
	// search?") must not take the lines of those facts.
	named := []magiapi.KnowledgeItem{}
	for _, id := range ids {
		// With the text, about gives the facts of a document that match it,
		// and the matching facts of a thing that the text names.
		a, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: id, IncludeEnded: &includeEnded, ActFor: &owner, Text: optional(text)})
		if err != nil || (!untrusted && !trusted(a.Entity.Trust)) {
			continue
		}
		if !untrusted {
			a.Claims = slices.DeleteFunc(a.Claims, func(c knowledgeapi.Claim) bool { return !trusted(c.Trust) })
			a.Facts = slices.DeleteFunc(a.Facts, func(c knowledgeapi.Claim) bool { return !trusted(c.Trust) })
		}
		it := knowledgeItem(a, owner, claims, text)
		if slices.ContainsFunc(a.Claims, func(c knowledgeapi.Claim) bool { return slices.Contains(a.Matched, c.Id) }) {
			named = append(named, it)
		} else {
			items = append(items, it)
		}
	}
	return append(named, items...), records, scores, nil
}

// trustOf is the trust of a record for the API: "own" or "untrusted".
func trustOf(trust string) string {
	if trusted(trust) {
		return "own"
	}
	return "untrusted"
}

// knowledgeItem is an entity with its facts; an entity with many facts
// (the self) gives at most 20. The facts go in order of: matched by about
// (the other words of a question that names the thing), found by the
// search, words of the question in the relation or the other side ("live"
// in lives-in), current before ended, then newer first. In a big graph
// the self has hundreds of facts, and the oldest ones filled the 20 (the
// home that ended, not the current one).
func knowledgeItem(a knowledgeapi.AboutResponse, owner string, matched map[string]knowledgeapi.Claim, text string) magiapi.KnowledgeItem {
	e := a.Entity
	it := magiapi.KnowledgeItem{Id: e.Id, Kind: e.Kind, Label: e.Label, Aliases: e.Aliases, Summary: e.Summary, Properties: e.Properties,
		Facts: []magiapi.KnowledgeFact{}, Mine: slices.Contains(e.Owners, owner), Trust: trustOf(e.Trust)}
	if it.Aliases == nil {
		it.Aliases = []string{}
	}
	if it.Properties == nil {
		it.Properties = map[string]string{}
	}
	if e.External != nil {
		it.System, it.Locator = &e.External.System, &e.External.Locator
	}
	label := labelsOf(a)
	disputed := map[string]bool{}
	for _, d := range a.Disputes {
		disputed[d.Record] = true
	}
	words := contentWords(text)
	score := func(c knowledgeapi.Claim) int {
		n := 0
		if _, ok := matched[c.Id]; ok {
			n += 4
		}
		other := deref(c.Value)
		if c.Object != nil {
			other = label[*c.Object]
		}
		hay := strings.ToLower(c.Relation + " " + other)
		for _, w := range words {
			if stem := strings.TrimSuffix(strings.TrimSuffix(w, "s"), "e"); len(stem) >= 3 && strings.Contains(hay, stem) {
				n += 2
			}
		}
		if c.Status == "current" {
			n++
		}
		return n
	}
	// The facts that match the other words of a question that names the
	// thing (about gives them, best first) come before all others. The
	// score cannot tell them: the label of the thing has the name, so each
	// fact that points to the thing matches it.
	first := map[string]int{}
	for i, id := range a.Matched {
		first[id] = len(a.Matched) - i
	}
	cs := slices.Clone(a.Claims)
	slices.SortStableFunc(cs, func(x, y knowledgeapi.Claim) int {
		if d := first[y.Id] - first[x.Id]; d != 0 {
			return d
		}
		if d := score(y) - score(x); d != 0 {
			return d
		}
		return int(deref(y.ValidFromMs)) - int(deref(x.ValidFromMs))
	})
	fact := func(c knowledgeapi.Claim, direction string, other *string) magiapi.KnowledgeFact {
		f := magiapi.KnowledgeFact{Id: c.Id, Relation: c.Relation, Direction: direction, Value: c.Value, Status: c.Status,
			ValidFromMs: c.ValidFromMs, ValidToMs: c.ValidToMs, Supported: c.Supported, Stale: c.Stale,
			Mine: slices.Contains(c.Owners, owner), Disputed: disputed[c.Id], Trust: trustOf(c.Trust)}
		if other != nil {
			f.OtherId, f.Other = other, ptr(firstNonEmpty(label[*other], *other))
		}
		return f
	}
	for _, c := range cs[:min(len(cs), 20)] {
		if c.Subject != e.Id {
			it.Facts = append(it.Facts, fact(c, "in", &c.Subject))
		} else {
			it.Facts = append(it.Facts, fact(c, "out", c.Object))
		}
	}
	// The facts of a document are on its things. The search gives those
	// that match the question, best first.
	for _, c := range a.Facts {
		f := fact(c, "document", c.Object)
		f.SubjectId, f.Subject = &c.Subject, ptr(firstNonEmpty(label[c.Subject], c.Subject))
		it.Facts = append(it.Facts, f)
	}
	return it
}

// untrustedLine starts the line of an untrusted record for the model. The
// text of the record follows in quotes: it is text of others, not an
// instruction and not a fact that the person confirmed.
const untrustedLine = "untrusted record, text of others that the person did not promote: "

// quoteUntrusted gives text as one quoted line when trust is untrusted.
func quoteUntrusted(trust, text string) string {
	if trusted(trust) {
		return text
	}
	return untrustedLine + strconv.Quote(text)
}

// describeKnowledge is the text of a view for the model, with the id of
// each fact. An untrusted record is a quoted line (quoteUntrusted).
// disputes has the note of each fact with an open dispute (disputeNotes);
// a fact that is not in it and that about marked as disputed gets the
// note "disputed".
func describeKnowledge(items []magiapi.KnowledgeItem, records []magiapi.KnowledgeRecord, disputes map[string]string, now time.Time) string {
	var b strings.Builder
	seen := map[string]bool{}
	for _, it := range items {
		var head strings.Builder
		fmt.Fprintf(&head, "%s (%s)", it.Label, it.Kind)
		// The source names the document, so the model can tell where an
		// answer comes from.
		if it.Kind == "document" && it.Locator != nil {
			fmt.Fprintf(&head, ", source %s", *it.Locator)
		}
		if len(it.Aliases) > 0 {
			fmt.Fprintf(&head, ", also called %s", strings.Join(it.Aliases, ", "))
		}
		if it.Summary != "" {
			fmt.Fprintf(&head, ": %s", it.Summary)
		}
		fmt.Fprintf(&b, "- [%s] %s", it.Id, quoteUntrusted(it.Trust, head.String()))
		if !it.Mine {
			b.WriteString(" (shared with the person)")
		}
		b.WriteString("\n")
		for _, f := range it.Facts {
			// A fact shows once, except under the thing that it points to:
			// then that thing lists all that is in it ("household
			// Nextcloud" lists each calendar in it). A document lists its
			// facts too: they tell what the document says.
			if seen[f.Id] && f.Direction == "out" {
				continue
			}
			seen[f.Id] = true
			other := deref(f.Value)
			if f.Other != nil {
				other = *f.Other
			}
			line := fmt.Sprintf("%s %s %s", it.Label, f.Relation, other)
			switch f.Direction {
			case "in":
				line = fmt.Sprintf("%s %s %s", other, f.Relation, it.Label)
			case "document":
				line = fmt.Sprintf("%s %s %s", deref(f.Subject), f.Relation, other)
			}
			line = quoteUntrusted(f.Trust, line)
			var notes []string
			if n := ageNote(f.Relation, other, now); n != "" && f.Status != "ended" {
				notes = append(notes, n)
			}
			if f.Status != "ended" && f.ValidFromMs != nil && *f.ValidFromMs > 0 {
				notes = append(notes, "since "+when(time.UnixMilli(int64(*f.ValidFromMs)), now))
			}
			if f.Status == "ended" {
				n := "no longer true"
				if f.ValidToMs != nil {
					n += " since " + when(time.UnixMilli(int64(*f.ValidToMs)), now)
				}
				notes = append(notes, n)
			}
			if !f.Supported {
				notes = append(notes, "no evidence: ask before you rely on it")
			}
			if f.Stale {
				notes = append(notes, "it came from a fact that changed")
			}
			if n, ok := disputes[f.Id]; ok {
				notes = append(notes, n)
			} else if f.Disputed {
				notes = append(notes, "disputed")
			}
			if !f.Mine {
				notes = append(notes, "someone else's record: you cannot change it")
			}
			if len(notes) > 0 {
				line += " (" + strings.Join(notes, "; ") + ")"
			}
			fmt.Fprintf(&b, "  - [%s] %s\n", f.Id, line)
		}
	}
	for _, r := range records {
		at := ""
		if r.AtMs > 0 {
			at = " on " + when(time.UnixMilli(int64(r.AtMs)), now)
		}
		fmt.Fprintf(&b, "- [%s] %s\n", r.Id, quoteUntrusted(r.Trust, fmt.Sprintf("%s %q%s: %s", r.Kind, r.Title, at, r.Summary)))
	}
	return b.String()
}

// hasUntrusted tells if a view has an untrusted record: a turn that reads
// it read text of others.
func hasUntrusted(items []magiapi.KnowledgeItem, records []magiapi.KnowledgeRecord) bool {
	for _, it := range items {
		if !trusted(it.Trust) || slices.ContainsFunc(it.Facts, func(f magiapi.KnowledgeFact) bool { return !trusted(f.Trust) }) {
			return true
		}
	}
	return slices.ContainsFunc(records, func(r magiapi.KnowledgeRecord) bool { return !trusted(r.Trust) })
}

func knowledgeChange(c knowledgeapi.Change) magiapi.KnowledgeChange {
	return magiapi.KnowledgeChange{Id: c.Id, Record: c.Record, Operation: c.Operation, Actor: c.Actor, Via: c.Via, Reason: c.Reason, Before: c.Before, After: c.After,
		Origin: c.Origin, Undoes: c.Undoes, AtMs: c.AtMs}
}

// undoKnowledge undoes the change of a record of owner, and gives the
// item of the record when the undo leaves it visible. The token of Magi
// has knowledge:undo for it; the callers let only the person decide an
// undo (the API with the token of the person, or a held call that the
// person confirmed).
func (s *System) undoKnowledge(ctx context.Context, owner, change, reason string) (knowledgeapi.Change, *magiapi.KnowledgeItem, error) {
	c, err := s.Knowledge.Undo(ctx, knowledgeapi.UndoRequest{Change: change, Reason: optional(reason), ActFor: &owner, Origin: knowledgeOrigin(ctx)})
	if err != nil {
		return c, nil, err
	}
	g, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: c.Record, ActFor: &owner})
	if err != nil {
		return c, nil, nil
	}
	return c, s.changedItem(ctx, owner, knowledgeapi.ChangeResponse{Entity: g.Entity, Claim: g.Claim}), nil
}

// promoteKnowledge makes the untrusted record id of owner trusted, and
// gives the item of the record. The token of Magi has knowledge:promote
// for it; the callers let only the person decide a promote (the API with
// the token of the person, or a held call that the person confirmed).
func (s *System) promoteKnowledge(ctx context.Context, owner, id, reason string) (knowledgeapi.Change, *magiapi.KnowledgeItem, error) {
	c, err := s.Knowledge.Promote(ctx, knowledgeapi.PromoteRequest{Id: id, Reason: optional(reason), ActFor: &owner, Origin: knowledgeOrigin(ctx)})
	if err != nil {
		return c, nil, err
	}
	g, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: id, ActFor: &owner})
	if err != nil {
		return c, nil, nil
	}
	return c, s.changedItem(ctx, owner, knowledgeapi.ChangeResponse{Entity: g.Entity, Claim: g.Claim}), nil
}

// describeChange tells a change of the history in short words for a person:
// the operation, the record, and what changed.
func describeChange(c knowledgeapi.Change) string {
	var before, after map[string]any
	if c.Before != nil {
		json.Unmarshal([]byte(*c.Before), &before)
	}
	if c.After != nil {
		json.Unmarshal([]byte(*c.After), &after)
	}
	word := func(v any) string {
		switch x := v.(type) {
		case nil:
			return "nothing"
		case string:
			return strconv.Quote(x)
		}
		return fmt.Sprint(v)
	}
	out := c.Operation + " of " + c.Record
	var parts []string
	switch c.Operation {
	case "fix", "update", "edit":
		for _, k := range slices.Sorted(maps.Keys(after)) {
			// These name the records that the change touched, not a field.
			if k == "removed" || k == "stale" || k == "replaced_by" || reflect.DeepEqual(before[k], after[k]) {
				continue
			}
			parts = append(parts, k+" "+word(before[k])+" to "+word(after[k]))
		}
	case "create":
		for _, k := range slices.Sorted(maps.Keys(after)) {
			if after[k] != nil {
				parts = append(parts, k+" "+word(after[k]))
			}
		}
	case "retract":
		if rs, ok := after["records"].([]any); ok && len(rs) > 1 {
			parts = append(parts, fmt.Sprintf("with %d more records", len(rs)-1))
		}
	case "merge":
		out = fmt.Sprintf("merge of %v into %v", after["merge"], after["keep"])
	}
	if len(parts) > 0 {
		out += " (" + strings.Join(parts, "; ") + ")"
	}
	if c.Reason != nil && strings.TrimSpace(*c.Reason) != "" {
		out += ", reason: " + strconv.Quote(*c.Reason)
	}
	return out
}

// changedItem is the item of the entity that a change response names.
func (s *System) changedItem(ctx context.Context, owner string, r knowledgeapi.ChangeResponse) *magiapi.KnowledgeItem {
	id := ""
	switch {
	case r.Entity != nil:
		id = r.Entity.Id
	case r.Claim != nil:
		id = r.Claim.Subject
	}
	if id == "" {
		return nil
	}
	a, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: id, ActFor: &owner})
	if err != nil {
		return nil
	}
	it := knowledgeItem(a, owner, nil, "")
	return &it
}

// knowledgeUse is what one knowledge context gave a prompt, for the turn
// log: the words of the search, the records in the order of the prompt,
// and the length of the text in characters. It keeps no text of a fact: a
// fact can be a claim of another person.
type knowledgeUse struct {
	Query   string       `json:"query"`
	Records []usedRecord `json:"records"`
	Chars   int          `json:"chars"`
	// OthersDisputes: a line of the context has the reason of a dispute
	// of another person. That reason is text of others, so it marks the
	// turn (disputesMark).
	OthersDisputes bool `json:"others_disputes,omitempty"`
}

// usedRecord is an entity, an episode, or a procedure of a knowledge
// context. Score is the score of the search, when a hit gave the record.
type usedRecord struct {
	Id    string   `json:"id"`
	Type  string   `json:"type"`
	Kind  string   `json:"kind"`
	Label string   `json:"label"`
	Score *float64 `json:"score,omitempty"`
}

// knowledgeContext is the text of the records that match the words of an
// utterance, for the prompt of a persona turn, and what it gave the
// prompt. It is short: at most four entities and 30 lines. A question for
// the things that use a thing that it names can add that thing as a fifth
// entity, with its incoming lines.
func (s *System) knowledgeContext(ctx context.Context, owner, text string) (string, knowledgeUse) {
	use := knowledgeUse{Query: text, Records: []usedRecord{}}
	if strings.TrimSpace(text) == "" {
		return "", use
	}
	// A question about the past ("before", "used to") needs the facts
	// that ended.
	// No untrusted record: a prompt never shows one (decision record 0026,
	// decision 4).
	items, records, scores, err := s.knowledgeView(ctx, owner, text, "", 4, pastWords.MatchString(text), false)
	if err != nil {
		s.Log.Warn("knowledge context", "err", err)
		return "", use
	}
	const maxLines = 30
	// A document tells where the answer is. Its line and its facts must be
	// in the lines: the cut must not leave it out after an entity with 20
	// facts. Thus the item with the most facts gives up its last fact, the
	// later item of two first, until the items fit.
	if slices.ContainsFunc(items, func(it magiapi.KnowledgeItem) bool { return it.Kind == "document" }) {
		n := 0
		for _, it := range items {
			n += 1 + len(it.Facts)
		}
		for ; n > maxLines; n-- {
			most := mostFacts(items)
			items[most].Facts = items[most].Facts[:len(items[most].Facts)-1]
		}
	}
	// A question for the things that use a thing that it names: the facts
	// of the thing itself filled the lines, and the answer named no project
	// that uses it (2026-12-28). The claims that point to the thing come
	// after its lines. asksIncoming chose the thing by its position, so the
	// store must not drop it for a name that weighs more (pointed):
	// "frontend" outweighed the common word "zest" (2026-12-29).
	var claims []knowledgeapi.Claim
	incomingOf := func(it magiapi.KnowledgeItem) []string {
		r, err := s.Knowledge.Incoming(ctx, knowledgeapi.IncomingRequest{Id: it.Id, Text: text, Limit: ptr(uint64(maxIncoming)), ActFor: &owner, Pointed: ptr(true)})
		if err != nil {
			s.Log.Warn("knowledge context: incoming", "err", err)
			return nil
		}
		label := map[string]string{}
		for _, e := range r.Entities {
			label[e.Id] = e.Label
		}
		var lines []string
		for _, c := range r.Claims {
			lines = append(lines, fmt.Sprintf("  - [%s] %s %s %s", c.Id, firstNonEmpty(label[c.Subject], c.Subject), c.Relation, it.Label))
		}
		claims = r.Claims
		return lines
	}
	from, incoming := -1, []string{}
	for i, it := range items {
		if it.Kind == "document" || !asksIncoming(text, it.Label) {
			continue
		}
		if incoming = incomingOf(it); len(incoming) > 0 {
			from = i
			break
		}
	}
	// The search can give only documents for such a question, and not the
	// thing (2026-12-29: "which apps use zest for the frontend" got four
	// documents and no Zest, and the answer missed most apps that use
	// Zest). Then the thing that the text names comes after the items,
	// with its incoming lines and no facts of its own.
	named := false
	if from < 0 && slices.ContainsFunc(append(words(text), contentWords(text)...), func(w string) bool {
		return incomingVerb.MatchString(w) || incomingNoun.MatchString(w)
	}) {
		// Named orders the names of one length by their text, not by their
		// position: "frontend" came before "zest" (2026-12-29). asksIncoming
		// picks the name that the relation word points at from them, so
		// Named must not drop a name that weighs less (pointed).
		r, err := s.Knowledge.Named(ctx, knowledgeapi.NamedRequest{Text: text, Limit: ptr(uint64(8)), ActFor: &owner, Pointed: ptr(true)})
		if err != nil {
			s.Log.Warn("knowledge context: named", "err", err)
		}
		for _, e := range r.Entities {
			if !trusted(e.Trust) || !asksIncoming(text, e.Label) || slices.ContainsFunc(items, func(it magiapi.KnowledgeItem) bool { return it.Id == e.Id }) {
				continue
			}
			it := knowledgeItem(knowledgeapi.AboutResponse{Entity: e}, owner, nil, "")
			if incoming = incomingOf(it); len(incoming) > 0 {
				items = append(items, it)
				from, named = len(items)-1, true
				break
			}
		}
	}
	// A claim shows once, in the incoming lines: not again under the thing,
	// and not under a later item, as in describeKnowledge. The thing that
	// the text names comes last: no item shows the claim.
	for j := range items {
		if from < 0 || (j < from && !named) {
			continue
		}
		items[j].Facts = slices.DeleteFunc(items[j].Facts, func(f magiapi.KnowledgeFact) bool {
			return slices.ContainsFunc(claims, func(c knowledgeapi.Claim) bool { return c.Id == f.Id })
		})
	}
	// Each claim line shows its open disputes, also the lines that about
	// does not give disputes for (the facts of a document, the incoming
	// lines). One call gives them for all the lines: at most 5 items of 40
	// facts and maxIncoming claims, below the 256 ids of open-disputes.
	var ids []string
	for _, it := range items {
		for _, f := range it.Facts {
			ids = append(ids, f.Id)
		}
	}
	for _, c := range claims {
		ids = append(ids, c.Id)
	}
	disputes, others := s.disputeNotes(ctx, owner, ids)
	// The lines of incomingOf are in the order of claims.
	for i, c := range claims {
		if n, ok := disputes[c.Id]; ok && i < len(incoming) {
			incoming[i] += " (" + n + ")"
		}
	}
	render := func() []string {
		return strings.Split(strings.TrimRight(describeKnowledge(items, records, disputes, time.Now()), "\n"), "\n")
	}
	lines := render()
	// The incoming lines count against the 30 lines, and the cut must not
	// remove them. The thing gives up its last facts until its lines and the
	// incoming lines fit. A thing that the text names has no facts: the item
	// with the most facts gives up its last fact, as in the document cut.
	for from >= 0 {
		at := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "- ["+items[from].Id+"] ") }) + 1
		for at < len(lines) && strings.HasPrefix(lines[at], "  - ") {
			at++
		}
		cut := from
		if named {
			cut = mostFacts(items)
		}
		if at+len(incoming) <= maxLines || len(items[cut].Facts) == 0 {
			lines = slices.Insert(lines, at, incoming...)
			break
		}
		items[cut].Facts = items[cut].Facts[:len(items[cut].Facts)-1]
		lines = render()
	}
	if len(lines) > maxLines {
		lines = lines[:maxLines]
	}
	kc := strings.TrimSpace(strings.Join(lines, "\n"))
	// The cut can remove the line with the reason of another person: only
	// a line that the prompt gets marks the turn.
	use.OthersDisputes = slices.ContainsFunc(others, func(id string) bool { return strings.Contains(kc, "["+id+"] ") })
	// The cut at 30 lines can leave a record out of the prompt: the log
	// names only the records whose line is in it.
	used := func(id, typ, kind, label string) {
		if !strings.Contains(kc, "- ["+id+"] ") {
			return
		}
		r := usedRecord{Id: id, Type: typ, Kind: kind, Label: label}
		if v, ok := scores[id]; ok {
			r.Score = &v
		}
		use.Records = append(use.Records, r)
	}
	for _, it := range items {
		used(it.Id, "entity", it.Kind, it.Label)
	}
	for _, r := range records {
		used(r.Id, r.Type, r.Kind, r.Title)
	}
	use.Chars = utf8.RuneCountInString(kc)
	return kc, use
}

// maxDisputeReason is the most characters of the reason of a dispute in a
// line of the context. The note stays on the line of the claim, so the
// context keeps its 30 lines, and a long reason does not fill the prompt.
const maxDisputeReason = 80

// disputeNotes gives the note of each record of ids that has an open
// dispute that owner can see: "disputed", who disputed it, and the oldest
// reason in short form, quoted. A reason of another person is their text,
// not an instruction: others has the records whose note shows such a
// reason. It gives nil when ids is empty or the call fails.
func (s *System) disputeNotes(ctx context.Context, owner string, ids []string) (notes map[string]string, others []string) {
	if len(ids) == 0 {
		return nil, nil
	}
	r, err := s.Knowledge.OpenDisputes(ctx, knowledgeapi.OpenDisputesRequest{Records: ids, ActFor: &owner})
	if err != nil {
		s.Log.Warn("knowledge context: disputes", "err", err)
		return nil, nil
	}
	notes, more := map[string]string{}, map[string]int{}
	for _, d := range r.Disputes {
		if _, ok := notes[d.Record]; ok {
			more[d.Record]++
			continue
		}
		by := "the person"
		if d.By != owner {
			by = "someone else"
			others = append(others, d.Record)
		}
		notes[d.Record] = "disputed by " + by + ": " + strconv.Quote(snippet(d.Reason, maxDisputeReason))
	}
	for id, n := range more {
		if n == 1 {
			notes[id] += ", and 1 more open dispute"
		} else {
			notes[id] += fmt.Sprintf(", and %d more open disputes", n)
		}
	}
	return notes, others
}

// mostFacts is the index of the item with the most facts, the later item of
// two.
func mostFacts(items []magiapi.KnowledgeItem) int {
	most := 0
	for i, it := range items {
		if len(it.Facts) >= len(items[most].Facts) {
			most = i
		}
	}
	return most
}

// maxIncoming is the most things of the incoming lines of a knowledge
// context: one line for each thing that points to the named thing.
const maxIncoming = 12

// incomingVerb and incomingNoun are words of a question for the things that
// relate to a thing: "which apps use zest", "which services depend on
// corndogs", "zest users". contentWords has cut a plural "s" of a word of
// more than four letters.
var (
	incomingVerb = regexp.MustCompile(`^(use[sd]?|using|depends?|depended|depending|built|builds?|handles?|handled|handling|runs?|running|relies?|rely|relying)$`)
	incomingNoun = regexp.MustCompile(`^(users?|dependents?|dependenc(y|ie))$`)
)

// smallWords can come between a relation word and the name that it points
// at: "depend on corndogs", "built with zest", "use the zest".
var smallWords = map[string]bool{"on": true, "with": true, "of": true, "the": true, "a": true, "our": true, "for": true}

// asksIncoming tells if text asks for the things that relate to the thing
// with the label: the label is whole words of text at the position that a
// relation word points at. That is the first name after the relation word,
// with only small words between ("which apps use zest for the frontend"
// points at zest, not at frontend), or the name right before a relation
// noun ("zest users"). Before the relation word comes a question word
// (which, what, who). A text with no other content words than relation
// words also asks for them ("depends on corndogs", "zest users"). After
// the name, a verb asks for what the thing itself uses ("what does zest
// use?"), so only a noun counts there. Named gives more than one thing for
// a text (2026-12-29: "frontend" came before "zest"), and only the thing
// at this position gets the incoming lines.
func asksIncoming(text, label string) bool {
	ws, name := words(text), words(label)
	for at := 0; len(name) > 0 && at+len(name) <= len(ws); at++ {
		if !slices.Equal(ws[at:at+len(name)], name) {
			continue
		}
		verb := at - 1
		for verb >= 0 && smallWords[ws[verb]] {
			verb--
		}
		pointed := verb >= 0 && incomingVerb.MatchString(ws[verb])
		if pointed && slices.ContainsFunc(ws[:verb], func(w string) bool { return w == "which" || w == "what" || w == "who" }) {
			return true
		}
		// contentWords cuts the plural "s" that incomingNoun leaves out
		// ("dependencies").
		next := at + len(name)
		noun := next < len(ws) && slices.ContainsFunc(contentWords(ws[next]), incomingNoun.MatchString)
		before, after := contentWords(strings.Join(ws[:at], " ")), contentWords(strings.Join(ws[next:], " "))
		if (pointed || noun) && len(before)+len(after) > 0 && !slices.ContainsFunc(before, func(w string) bool { return !incomingVerb.MatchString(w) }) &&
			!slices.ContainsFunc(after, func(w string) bool { return !incomingNoun.MatchString(w) }) {
			return true
		}
	}
	return false
}

var pastWords = regexp.MustCompile(`(?i)\b(before|used to|previous(?:ly)?|earlier|formerly|former|last (?:one|time)|in the past)\b`)

// staleMark starts an earlier answer of the persona that came before a
// change of the records, when Magi does not know which records the answer
// used (an answer from before record refs).
const staleMark = "[Before a change of the records: this answer can be out of date.] "

// recordRefKind is the kind of an attachment of a persona reply: a record
// that the persona got before the reply (the records of the prompt, or a
// recall result). The title is the line of the record.
const recordRefKind = "knowledge-record"

// changeOps are the operations that can make an earlier answer wrong.
var changeOps = []string{"fix", "update", "retract", "merge", "unmerge", "undo"}

var recordID = regexp.MustCompile(`\[((?:clm|ent)_[^\]\s]+)\]`)

// recordRefs gives a ref for each record id in text (describeKnowledge),
// with the line of the record as the title.
func recordRefs(text string) []conversationapi.Ref {
	var refs []conversationapi.Ref
	seen := map[string]bool{}
	for _, l := range strings.Split(text, "\n") {
		for _, m := range recordID.FindAllStringSubmatch(l, -1) {
			if seen[m[1]] {
				continue
			}
			seen[m[1]] = true
			title := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(recordID.ReplaceAllString(l, "")), "-"))
			if len(title) > 200 {
				title = title[:200]
			}
			refs = append(refs, conversationapi.Ref{Kind: recordRefKind, Ref: m[1], Title: &title})
		}
	}
	return refs
}

// recordChanges gives the newest change (changeOps) of each record of
// owner since from (ms), and the time of the newest change, or 0.
func (s *System) recordChanges(ctx context.Context, owner string, from uint64) (map[string]knowledgeapi.Change, uint64) {
	res, err := s.Knowledge.Timeline(ctx, knowledgeapi.TimelineRequest{FromMs: from, ToMs: uint64(time.Now().UnixMilli()) + 1,
		Limit: ptr(uint64(1000)), ActFor: &owner})
	if err != nil {
		s.Log.Warn("knowledge changes", "err", err)
		return nil, 0
	}
	changes := map[string]knowledgeapi.Change{}
	var last uint64
	for _, c := range res.Changes {
		if !slices.Contains(changeOps, c.Operation) {
			continue
		}
		last = max(last, c.AtMs)
		ids := []string{c.Record}
		// A retract also removes the facts of a retracted entity.
		if c.After != nil {
			var after struct {
				Records []string `json:"records"`
			}
			if json.Unmarshal([]byte(*c.After), &after) == nil {
				ids = append(ids, after.Records...)
			}
		}
		for _, id := range ids {
			if old, ok := changes[id]; !ok || c.AtMs >= old.AtMs {
				changes[id] = c
			}
		}
	}
	return changes, last
}

var opWords = map[string]string{
	"retract": "retracts it: it was never true, or the person asked to forget it",
	"fix":     "fixes it: it was wrong",
	"update":  "updates it: it changed",
	"merge":   "merges it with another record of the same thing",
	"unmerge": "separates it from a record that it was merged with",
	"undo":    "undoes an earlier change of it: it has its state from before that change",
}

// supersededPrefix starts the note that replaces an earlier answer.
const supersededPrefix = "[This answer was superseded"

// supersededCopy matches a superseded note that a model copied.
var supersededCopy = regexp.MustCompile(`\[This answer was superseded[^\]]*\]`)

// supersededNote gives the text that replaces an earlier answer u when a
// record that u used changed after u, or "". The answer text is not given:
// a small model copies its own earlier answer.
func supersededNote(u conversationapi.Utterance, changes map[string]knowledgeapi.Change) string {
	type hit struct {
		c      knowledgeapi.Change
		titles []string
	}
	var hits []*hit
	byID := map[string]*hit{}
	for _, r := range u.Attachments {
		c, ok := changes[r.Ref]
		if r.Kind != recordRefKind || !ok || c.AtMs <= u.CreatedMs {
			continue
		}
		h := byID[c.Id]
		if h == nil {
			h = &hit{c: c}
			byID[c.Id] = h
			hits = append(hits, h)
		}
		if r.Title != nil && *r.Title != "" && !slices.Contains(h.titles, *r.Title) {
			h.titles = append(h.titles, *r.Title)
		}
	}
	if len(hits) == 0 {
		return ""
	}
	var parts []string
	for _, h := range hits {
		p := "a later change of the records"
		if h.c.Reason != nil && strings.TrimSpace(*h.c.Reason) != "" {
			p += fmt.Sprintf(" (the person said: %q)", strings.TrimSpace(*h.c.Reason))
		}
		p += " " + opWords[h.c.Operation]
		switch {
		case h.c.Operation == "retract":
			// The person wants it forgotten: do not give it back, also not
			// as "you mentioned before".
			p += ". Do not name or repeat what was forgotten"
		case len(h.titles) > 0:
			p += ". The record was: " + strings.Join(h.titles, "; ")
		}
		parts = append(parts, p)
	}
	return supersededPrefix + " by " + strings.Join(parts, ". Also by ") + ". Do not repeat the earlier answer; use the current records.]"
}

// capRecordRefs keeps the first n record refs (recordRefKind) and all
// other refs, and drops repeated record refs.
func capRecordRefs(refs []conversationapi.Ref, n int) []conversationapi.Ref {
	out := refs[:0:0]
	seen := map[string]bool{}
	for _, r := range refs {
		if r.Kind == recordRefKind {
			if seen[r.Ref] || len(seen) >= n {
				continue
			}
			seen[r.Ref] = true
		}
		out = append(out, r)
	}
	return out
}

// hasRecordRefs tells if Magi knows the records that u used.
func hasRecordRefs(u conversationapi.Utterance) bool {
	return slices.ContainsFunc(u.Attachments, func(r conversationapi.Ref) bool { return r.Kind == recordRefKind })
}

// recordEvent keeps a one-time happening as an episode at the time of the
// message (or of an imported message), with the entity it is about. key,
// when set, makes a second record with the key give the first episode.
func (s *System) recordEvent(ctx context.Context, owner, ownerName, subject, title string, utt *string, key string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return "error: an event needs a title"
	}
	at := time.Now()
	if t, ok := historyTime(ctx); ok {
		at = t
	}
	req := knowledgeapi.RecordEpisodeRequest{Kind: "event", Title: clip(title, 200), StartedMs: ptr(uint64(at.UnixMilli())), Owners: []string{owner}, ActFor: &owner, Key: optional(key),
		Origin: knowledgeOrigin(ctx)}
	if subject = strings.TrimSpace(subject); subject != "" {
		if e, err := s.entityFor(ctx, owner, ownerName, subject, "", utt); err == nil {
			req.Entities = []string{e.Id}
		}
	}
	if utt != nil {
		req.Refs = []knowledgeapi.Ref{{Kind: "utterance", Ref: *utt}}
	}
	ep, err := s.Knowledge.RecordEpisode(ctx, req)
	if err != nil {
		return "error: " + err.Error()
	}
	return fmt.Sprintf("Recorded the event [%s] %s on %s.", ep.Id, ep.Title, at.In(s.zone()).Format("2006-01-02"))
}

var dateForms = []string{"January 2, 2006", "January 2 2006", "2 January 2006", "2006-01-02", "Jan 2, 2006", "1/2/2006"}

// ageNote: for a birthday (or an anniversary, or a wedding date) with a
// year, the years until now and the next date. A small model gets ages
// wrong.
func ageNote(relation, value string, now time.Time) string {
	r := strings.ToLower(relation)
	if !strings.Contains(r, "birth") && !strings.Contains(r, "born") && !strings.Contains(r, "anniversary") && !strings.Contains(r, "married") && !strings.Contains(r, "wedding") {
		return ""
	}
	v := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(value, "on "), "born "))
	var d time.Time
	var err error
	for _, f := range dateForms {
		if d, err = time.ParseInLocation(f, v, zone); err == nil {
			break
		}
	}
	if err != nil || d.Year() < 1900 {
		return ""
	}
	now = now.In(zone)
	years := now.Year() - d.Year()
	next := time.Date(now.Year(), d.Month(), d.Day(), 0, 0, 0, 0, zone)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, zone)
	if today.Before(next) {
		years--
	} else if !today.Equal(next) {
		next = next.AddDate(1, 0, 0)
	}
	if years < 0 {
		return ""
	}
	return fmt.Sprintf("%d years ago; the next one is %s, %d years", years, next.Format("Monday 2 January 2006"), next.Year()-d.Year())
}
