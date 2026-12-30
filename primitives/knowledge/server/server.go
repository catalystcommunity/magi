// Package server implements KnowledgeService (docs/knowledge.md).
//
// Access: each record has owners and readers (subjects and groups). The
// caller acts as its own subject, or as act_for with knowledge:act-as. A
// caller sets owners only to the self and to its groups; knowledge:act-as
// permits all owners. knowledge:admin permits all operations. A record that
// the caller cannot see gives "not found".
package server

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/knowledge/api"
	"github.com/catalystcommunity/magi/primitives/knowledge/store"
)

const (
	ScopeActAs = "knowledge:act-as"
	ScopeAdmin = "knowledge:admin"
	// ScopeReadAll permits "all" on search, about, and neighbors: an
	// operator view of the records of all owners, with no write.
	ScopeReadAll = "knowledge:read-all"
	// ScopeUndo permits undo for a caller that is not the person of the
	// records (the Magi service for a person). Only the exact scope
	// counts: a wildcard does not give it.
	ScopeUndo = "knowledge:undo"
	// ScopePromote permits promote for a caller that is not the person of
	// the records. Only the exact scope counts, as for ScopeUndo: a promote
	// makes text of others visible to the prompts.
	ScopePromote = "knowledge:promote"

	defaultLimit = 50
	maxLimit     = 500
	historyLimit = 100
	maxHistory   = 1000
	maxDepth     = 3
	maxText      = 4096
	maxLong      = 64 << 10
	maxProps     = 256
	maxList      = 256
	// maxOrigin is the most bytes of the origin of a write: a few names and
	// ids, not content.
	maxOrigin = 2048
)

// Service implements api.KnowledgeService.
type Service struct{ Store *store.Store }

var _ api.KnowledgeService = (*Service)(nil)

// Register adds the service to s.
func Register(s *rpc.Server, impl *Service) {
	s.Register("KnowledgeService", api.KnowledgeServiceOps(impl))
}

// who returns the caller as a store.Who, acting for actFor when it is set.
func (s *Service) who(ctx context.Context, actFor *string) (store.Who, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return store.Who{}, err
	}
	subject, via := p.Subject, ""
	if actFor != nil && *actFor != "" && *actFor != p.Subject {
		if !p.Has(ScopeActAs) && !p.Has(ScopeAdmin) {
			return store.Who{}, rpc.Denied("acting for another subject needs %s", ScopeActAs)
		}
		subject, via = *actFor, p.Subject
	}
	ps, err := s.Store.Principals(ctx, subject)
	if err != nil {
		return store.Who{}, err
	}
	return store.Who{Subject: subject, Principals: ps, All: p.Has(ScopeAdmin), Via: via}, nil
}

// writer is who for a write with the origin of the request. The history
// keeps the origin. An origin with "trust": "untrusted" makes the write
// untrusted (docs/knowledge.md, "Trust").
func (s *Service) writer(ctx context.Context, actFor, origin *string) (store.Who, error) {
	untrusted, err := checkOrigin(origin)
	if err != nil {
		return store.Who{}, err
	}
	w, err := s.who(ctx, actFor)
	w.Origin, w.Untrusted = origin, untrusted
	return w, err
}

// checkOrigin accepts a JSON object of at most maxOrigin bytes. PostgreSQL
// keeps it as jsonb, which has no NUL character. It reports whether the
// origin says that the write is untrusted: its "trust" is "own" or
// "untrusted".
func checkOrigin(v *string) (bool, error) {
	if v == nil {
		return false, nil
	}
	if len(*v) > maxOrigin {
		return false, rpc.Invalid("origin is longer than %d bytes", maxOrigin)
	}
	var o any
	if !utf8.ValidString(*v) || strings.Contains(*v, `\u0000`) || json.Unmarshal([]byte(*v), &o) != nil {
		return false, rpc.Invalid("origin must be a JSON object")
	}
	m, ok := o.(map[string]any)
	if !ok {
		return false, rpc.Invalid("origin must be a JSON object")
	}
	t, ok := m["trust"]
	if !ok {
		return false, nil
	}
	switch t {
	case store.TrustOwn:
		return false, nil
	case store.TrustUntrusted:
		return true, nil
	}
	return false, rpc.Invalid(`the trust of the origin must be "own" or "untrusted"`)
}

// readWho is who for a read. With all, the caller reads the records of
// all owners: it needs knowledge:read-all or knowledge:admin.
func (s *Service) readWho(ctx context.Context, actFor *string, all *bool) (store.Who, error) {
	w, err := s.who(ctx, actFor)
	if err != nil || all == nil || !*all {
		return w, err
	}
	p, _ := rpc.Caller(ctx)
	if !p.Has(ScopeReadAll) && !p.Has(ScopeAdmin) {
		return store.Who{}, rpc.Denied("all needs %s", ScopeReadAll)
	}
	w.All = true
	return w, nil
}

// trusted reports whether the caller can set any owners.
func trusted(ctx context.Context) bool {
	p, err := rpc.Caller(ctx)
	return err == nil && (p.Has(ScopeActAs) || p.Has(ScopeAdmin))
}

// owners checks requested owners: the default is the subject; others must
// be the subject or its groups unless the caller is trusted.
func owners(ctx context.Context, w store.Who, requested []string) ([]string, error) {
	o := store.Set(requested)
	if len(o) == 0 {
		return []string{w.Subject}, nil
	}
	if err := principalList("owners", o); err != nil {
		return nil, err
	}
	if !trusted(ctx) {
		for _, x := range o {
			if !slices.Contains(w.Principals, x) {
				return nil, rpc.Denied("owner %s is not you or one of your groups", x)
			}
		}
	}
	return o, nil
}

var principal = regexp.MustCompile(`^(user|service|runner|group):[^\s]{1,250}$`)

func principalList(name string, v []string) error {
	if len(v) > maxList {
		return rpc.Invalid("%s has too many items", name)
	}
	for _, x := range v {
		if !principal.MatchString(x) {
			return rpc.Invalid("%s: %q is not a subject or a group", name, x)
		}
	}
	return nil
}

func mapErr(err error, what string) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrNotFound):
		return rpc.NotFound("%s not found", what)
	case errors.Is(err, store.ErrConflict):
		return rpc.Conflict("%s conflicts with an existing record", what)
	case errors.Is(err, store.ErrInvalid):
		return rpc.Invalid("%s", strings.TrimPrefix(err.Error(), store.ErrInvalid.Error()+": "))
	}
	return err
}

func required(name, v string) error {
	if strings.TrimSpace(v) == "" {
		return rpc.Invalid("%s is required", name)
	}
	return short(name, &v)
}

func short(name string, v *string) error {
	if v != nil && len(*v) > maxText {
		return rpc.Invalid("%s is too long", name)
	}
	return nil
}

func long(name string, v *string) error {
	if v != nil && len(*v) > maxLong {
		return rpc.Invalid("%s is too long", name)
	}
	return nil
}

func texts(name string, v []string) error {
	if len(v) > maxList {
		return rpc.Invalid("%s has too many items", name)
	}
	for _, x := range v {
		if len(x) > maxText {
			return rpc.Invalid("%s has an item that is too long", name)
		}
	}
	return nil
}

func checkProps(p map[string]string) error {
	if len(p) > maxProps {
		return rpc.Invalid("too many properties")
	}
	for k, v := range p {
		if k == "" || len(k) > 256 || len(v) > maxLong {
			return rpc.Invalid("property %q is empty or too long", k)
		}
	}
	return nil
}

func checkConfidence(c *float64) error {
	if c != nil && !(*c >= 0 && *c <= 1) {
		return rpc.Invalid("confidence must be from 0 to 1")
	}
	return nil
}

var refKinds = []string{"utterance", "workflow-run", "artifact", "external", "url", "entity", "claim", "episode", "procedure"}

func checkRefs(refs []api.Ref) error {
	if len(refs) > maxList {
		return rpc.Invalid("too many refs")
	}
	for _, r := range refs {
		if !slices.Contains(refKinds, r.Kind) {
			return rpc.Invalid("ref kind must be one of %s", strings.Join(refKinds, ", "))
		}
		if err := errors.Join(required("ref", r.Ref), short("ref title", r.Title)); err != nil {
			return err
		}
	}
	return nil
}

func limit(v *uint64) int {
	if v == nil || *v == 0 {
		return defaultLimit
	}
	return int(min(*v, maxLimit))
}

func (s *Service) PutEntity(ctx context.Context, req api.PutEntityRequest) (api.Entity, error) {
	w, err := s.writer(ctx, req.ActFor, req.Origin)
	if err != nil {
		return api.Entity{}, err
	}
	o, err := owners(ctx, w, req.Owners)
	if err != nil {
		return api.Entity{}, err
	}
	if err := errors.Join(required("kind", req.Kind), required("label", req.Label), texts("aliases", req.Aliases), long("summary", req.Summary),
		checkProps(req.Properties), checkConfidence(req.Confidence), principalList("readers", req.Readers), short("utterance", req.Utterance)); err != nil {
		return api.Entity{}, err
	}
	if x := req.External; x != nil {
		if err := errors.Join(required("external.system", x.System), required("external.locator", x.Locator), short("external.context", x.Context)); err != nil {
			return api.Entity{}, err
		}
	}
	e, err := s.Store.PutEntity(ctx, w, store.EntityInput{Kind: strings.ToLower(strings.TrimSpace(req.Kind)), Label: strings.TrimSpace(req.Label),
		Aliases: req.Aliases, Summary: req.Summary, Properties: req.Properties, External: req.External, Owners: o, Readers: req.Readers,
		Confidence: req.Confidence, Utterance: req.Utterance})
	return e, mapErr(err, "entity")
}

func (s *Service) Self(ctx context.Context, req api.SelfRequest) (api.Entity, error) {
	w, err := s.writer(ctx, req.ActFor, req.Origin)
	if err != nil {
		return api.Entity{}, err
	}
	if err := short("label", req.Label); err != nil {
		return api.Entity{}, err
	}
	label := ""
	if req.Label != nil {
		label = strings.TrimSpace(*req.Label)
	}
	e, err := s.Store.Self(ctx, w, w.Subject, label)
	return e, mapErr(err, "entity")
}

func (s *Service) AssertClaim(ctx context.Context, req api.AssertClaimRequest) (api.Claim, error) {
	w, err := s.writer(ctx, req.ActFor, req.Origin)
	if err != nil {
		return api.Claim{}, err
	}
	o, err := owners(ctx, w, req.Owners)
	if err != nil {
		return api.Claim{}, err
	}
	if err := errors.Join(required("subject", req.Subject), required("relation", req.Relation), long("value", req.Value), short("object", req.Object),
		checkConfidence(req.Confidence), short("authored_by", req.AuthoredBy), texts("derived_from", req.DerivedFrom), checkRefs(req.Evidence),
		principalList("readers", req.Readers), short("utterance", req.Utterance)); err != nil {
		return api.Claim{}, err
	}
	if (req.Object == nil) == (req.Value == nil) {
		return api.Claim{}, rpc.Invalid("give object or value")
	}
	// The subject and the object must be entities that the caller can read.
	if _, err := s.Store.Entity(ctx, s.Store.DB, w, req.Subject); err != nil {
		return api.Claim{}, mapErr(err, "subject")
	}
	if req.Object != nil {
		obj, err := s.Store.Entity(ctx, s.Store.DB, w, *req.Object)
		if err != nil {
			return api.Claim{}, mapErr(err, "object")
		}
		if obj.Id == req.Subject {
			return api.Claim{}, rpc.Invalid("a claim cannot have its subject as object")
		}
		req.Object = &obj.Id
	}
	if req.Value != nil && strings.TrimSpace(*req.Value) == "" {
		return api.Claim{}, rpc.Invalid("value is empty")
	}
	c, err := s.Store.Assert(ctx, w, store.ClaimInput{Subject: req.Subject, Relation: strings.ToLower(strings.TrimSpace(req.Relation)),
		Object: req.Object, Value: req.Value, ValidFrom: req.ValidFromMs, ValidTo: req.ValidToMs, Confidence: req.Confidence,
		AuthoredBy: req.AuthoredBy, DerivedFrom: req.DerivedFrom, Evidence: req.Evidence, Owners: o, Readers: req.Readers, Utterance: req.Utterance})
	return c, mapErr(err, "claim")
}

func (s *Service) Change(ctx context.Context, req api.ChangeRequest) (api.ChangeResponse, error) {
	w, err := s.writer(ctx, req.ActFor, req.Origin)
	if err != nil {
		return api.ChangeResponse{}, err
	}
	if err := errors.Join(required("id", req.Id), long("reason", req.Reason), short("utterance", req.Utterance), checkProps(req.Set)); err != nil {
		return api.ChangeResponse{}, err
	}
	// An object must be an entity that the caller can read.
	if o, ok := req.Set["object"]; ok {
		e, err := s.Store.Entity(ctx, s.Store.DB, w, o)
		if err != nil {
			return api.ChangeResponse{}, mapErr(err, "object")
		}
		req.Set["object"] = e.Id
	}
	r, err := s.Store.Change(ctx, w, store.ChangeInput{ID: req.Id, Operation: req.Operation, Set: req.Set, At: req.AtMs,
		Erase: req.Erase != nil && *req.Erase, Reason: req.Reason, Utterance: req.Utterance})
	return r, mapErr(err, "record")
}

func (s *Service) Merge(ctx context.Context, req api.MergeRequest) (api.Change, error) {
	w, err := s.writer(ctx, req.ActFor, req.Origin)
	if err != nil {
		return api.Change{}, err
	}
	if err := errors.Join(required("keep", req.Keep), required("merge", req.Merge), long("reason", req.Reason), short("utterance", req.Utterance)); err != nil {
		return api.Change{}, err
	}
	c, err := s.Store.Merge(ctx, w, req.Keep, req.Merge, req.Reason, req.Utterance)
	return c, mapErr(err, "entity")
}

func (s *Service) Unmerge(ctx context.Context, req api.UnmergeRequest) (api.Change, error) {
	w, err := s.writer(ctx, req.ActFor, req.Origin)
	if err != nil {
		return api.Change{}, err
	}
	if err := required("change", req.Change); err != nil {
		return api.Change{}, err
	}
	c, err := s.Store.Unmerge(ctx, w, req.Change)
	return c, mapErr(err, "merge")
}

// Undo reverts a change. A person can undo the changes of their own
// records; another caller needs knowledge:admin or the exact scope
// knowledge:undo, also with knowledge:act-as: act-as alone lets a
// service write for a person, not take back what the person did.
func (s *Service) Undo(ctx context.Context, req api.UndoRequest) (api.Change, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.Change{}, err
	}
	self := p.Kind == authn.KindUser && (req.ActFor == nil || *req.ActFor == "" || *req.ActFor == p.Subject)
	if !self && !p.Has(ScopeAdmin) && !slices.Contains(p.Scopes, ScopeUndo) {
		return api.Change{}, rpc.Denied("undo is for a person and their own records; another caller needs %s or %s", ScopeUndo, ScopeAdmin)
	}
	w, err := s.writer(ctx, req.ActFor, req.Origin)
	if err != nil {
		return api.Change{}, err
	}
	if err := errors.Join(required("change", req.Change), long("reason", req.Reason)); err != nil {
		return api.Change{}, err
	}
	c, err := s.Store.Undo(ctx, w, req.Change, req.Reason)
	return c, mapErr(err, "change")
}

// Promote makes an untrusted record trusted. Like undo, it is for a person
// and their own records; another caller needs the exact scope
// knowledge:promote. knowledge:admin and knowledge:act-as do not give it:
// a promote puts text of others into the prompts, so only the person
// decides it.
func (s *Service) Promote(ctx context.Context, req api.PromoteRequest) (api.Change, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.Change{}, err
	}
	self := p.Kind == authn.KindUser && (req.ActFor == nil || *req.ActFor == "" || *req.ActFor == p.Subject)
	if !self && !slices.Contains(p.Scopes, ScopePromote) {
		return api.Change{}, rpc.Denied("promote is for a person and their own records; another caller needs the exact scope %s", ScopePromote)
	}
	w, err := s.writer(ctx, req.ActFor, req.Origin)
	if err != nil {
		return api.Change{}, err
	}
	if w.Untrusted {
		return api.Change{}, rpc.Denied("an untrusted write cannot promote a record")
	}
	if err := errors.Join(required("id", req.Id), long("reason", req.Reason)); err != nil {
		return api.Change{}, err
	}
	c, err := s.Store.Promote(ctx, w, req.Id, req.Reason)
	return c, mapErr(err, "record")
}

func (s *Service) RecordEpisode(ctx context.Context, req api.RecordEpisodeRequest) (api.Episode, error) {
	w, err := s.writer(ctx, req.ActFor, req.Origin)
	if err != nil {
		return api.Episode{}, err
	}
	o, err := owners(ctx, w, req.Owners)
	if err != nil {
		return api.Episode{}, err
	}
	id := ""
	if req.Id != nil {
		id = *req.Id
	}
	if id == "" {
		if err := errors.Join(required("kind", req.Kind), required("title", req.Title)); err != nil {
			return api.Episode{}, err
		}
	}
	if err := errors.Join(short("title", &req.Title), short("key", req.Key), long("summary", req.Summary), texts("participants", req.Participants), texts("entities", req.Entities),
		checkRefs(req.Refs), short("procedure", req.Procedure), long("outcome", req.Outcome), principalList("readers", req.Readers)); err != nil {
		return api.Episode{}, err
	}
	key := ""
	if req.Key != nil && id == "" {
		key = *req.Key
	}
	e, err := s.Store.RecordEpisode(ctx, w, store.EpisodeInput{ID: id, Key: key, Kind: req.Kind, Title: req.Title, Summary: req.Summary,
		Started: req.StartedMs, Ended: req.EndedMs, Participants: req.Participants, Entities: req.Entities, Refs: req.Refs,
		Procedure: req.Procedure, Outcome: req.Outcome, Owners: o, Readers: req.Readers})
	return e, mapErr(err, "episode")
}

var procedureStatus = []string{"draft", "approved"}

func (s *Service) PutProcedure(ctx context.Context, req api.PutProcedureRequest) (api.Procedure, error) {
	w, err := s.writer(ctx, req.ActFor, req.Origin)
	if err != nil {
		return api.Procedure{}, err
	}
	o, err := owners(ctx, w, req.Owners)
	if err != nil {
		return api.Procedure{}, err
	}
	status := "draft"
	if req.Status != nil {
		status = *req.Status
	}
	if !slices.Contains(procedureStatus, status) {
		return api.Procedure{}, rpc.Invalid("status must be draft or approved")
	}
	if err := errors.Join(required("name", req.Name), required("goal", req.Goal), required("steps", req.Steps), long("steps", &req.Steps),
		checkProps(req.Inputs), long("definition", req.Definition), texts("entities", req.Entities), principalList("readers", req.Readers),
		long("reason", req.Reason)); err != nil {
		return api.Procedure{}, err
	}
	p, err := s.Store.PutProcedure(ctx, w, store.ProcedureInput{Name: strings.TrimSpace(req.Name), Goal: req.Goal, Steps: req.Steps, Inputs: req.Inputs,
		Definition: req.Definition, Status: status, Entities: req.Entities, Owners: o, Readers: req.Readers, Reason: req.Reason})
	return p, mapErr(err, "procedure")
}

// Reown gives the records of one episode new owners. The owners must be
// given: the default owner of a write (the caller) is not a choice here.
func (s *Service) Reown(ctx context.Context, req api.ReownRequest) (api.ReownResponse, error) {
	w, err := s.writer(ctx, req.ActFor, req.Origin)
	if err != nil {
		return api.ReownResponse{}, err
	}
	if len(store.Set(req.Owners)) == 0 {
		return api.ReownResponse{}, rpc.Invalid("owners is required")
	}
	o, err := owners(ctx, w, req.Owners)
	if err != nil {
		return api.ReownResponse{}, err
	}
	if err := errors.Join(required("episode", req.Episode), long("reason", req.Reason)); err != nil {
		return api.ReownResponse{}, err
	}
	moved, err := s.Store.Reown(ctx, w, req.Episode, o, req.Reason)
	return api.ReownResponse{Records: moved}, mapErr(err, "episode")
}

var stances = []string{"supports", "contradicts", "mentions"}

func (s *Service) LinkEvidence(ctx context.Context, req api.LinkEvidenceRequest) (api.Evidence, error) {
	w, err := s.writer(ctx, req.ActFor, req.Origin)
	if err != nil {
		return api.Evidence{}, err
	}
	stance := "supports"
	if req.Stance != nil {
		stance = *req.Stance
	}
	if !slices.Contains(stances, stance) {
		return api.Evidence{}, rpc.Invalid("stance must be supports, contradicts, or mentions")
	}
	if err := errors.Join(required("subject", req.Subject), checkRefs([]api.Ref{req.Ref}), long("note", req.Note)); err != nil {
		return api.Evidence{}, err
	}
	v, err := s.Store.LinkEvidence(ctx, w, req.Subject, req.Ref, stance, req.Note)
	return v, mapErr(err, "subject")
}

func (s *Service) Dispute(ctx context.Context, req api.DisputeRequest) (api.Dispute, error) {
	w, err := s.writer(ctx, req.ActFor, req.Origin)
	if err != nil {
		return api.Dispute{}, err
	}
	if err := errors.Join(required("record", req.Record), required("reason", req.Reason), long("reason", &req.Reason), long("proposed", req.Proposed)); err != nil {
		return api.Dispute{}, err
	}
	d, err := s.Store.Dispute(ctx, w, req.Record, req.Reason, req.Proposed)
	return d, mapErr(err, "record")
}

func (s *Service) ResolveDispute(ctx context.Context, req api.ResolveDisputeRequest) (api.Dispute, error) {
	w, err := s.who(ctx, req.ActFor)
	if err != nil {
		return api.Dispute{}, err
	}
	if err := errors.Join(required("id", req.Id), long("resolution", req.Resolution)); err != nil {
		return api.Dispute{}, err
	}
	d, err := s.Store.ResolveDispute(ctx, w, req.Id, req.Accept, req.Resolution)
	return d, mapErr(err, "open dispute")
}

func (s *Service) ListDisputes(ctx context.Context, req api.ListDisputesRequest) (api.ListDisputesResponse, error) {
	w, err := s.who(ctx, req.ActFor)
	if err != nil {
		return api.ListDisputesResponse{}, err
	}
	state := ""
	if req.State != nil {
		state = *req.State
	}
	ds, err := s.Store.Disputes(ctx, w, state)
	return api.ListDisputesResponse{Disputes: ds}, err
}

func (s *Service) OpenDisputes(ctx context.Context, req api.OpenDisputesRequest) (api.ListDisputesResponse, error) {
	w, err := s.who(ctx, req.ActFor)
	if err != nil {
		return api.ListDisputesResponse{}, err
	}
	if err := texts("records", req.Records); err != nil {
		return api.ListDisputesResponse{}, err
	}
	ds, err := s.Store.OpenDisputes(ctx, w, req.Records)
	return api.ListDisputesResponse{Disputes: ds}, err
}

func (s *Service) PutGroup(ctx context.Context, req api.PutGroupRequest) (api.Group, error) {
	w, err := s.writer(ctx, req.ActFor, req.Origin)
	if err != nil {
		return api.Group{}, err
	}
	if !strings.HasPrefix(req.Id, "group:") || !principal.MatchString(req.Id) {
		return api.Group{}, rpc.Invalid(`id must start with "group:"`)
	}
	if err := errors.Join(required("label", req.Label), principalList("members", req.Members), principalList("owners", req.Owners)); err != nil {
		return api.Group{}, err
	}
	o := store.Set(req.Owners)
	if len(o) == 0 {
		o = []string{w.Subject}
	}
	if !trusted(ctx) && !slices.Contains(o, w.Subject) {
		return api.Group{}, rpc.Invalid("you must be an owner of the group")
	}
	g, err := s.Store.PutGroup(ctx, w, req.Id, req.Label, req.Members, o)
	return g, mapErr(err, "group")
}

var recordTypes = []string{"entity", "claim", "episode", "procedure"}

func (s *Service) Search(ctx context.Context, req api.SearchRequest) (api.SearchResponse, error) {
	for _, t := range req.Types {
		if !slices.Contains(recordTypes, t) {
			return api.SearchResponse{}, rpc.Invalid("types must be from %s", strings.Join(recordTypes, ", "))
		}
	}
	w, err := s.readWho(ctx, req.ActFor, req.All)
	if err != nil {
		return api.SearchResponse{}, err
	}
	in := store.SearchInput{Types: req.Types, At: req.AtMs, IncludeEnded: req.IncludeEnded != nil && *req.IncludeEnded, Limit: limit(req.Limit)}
	if req.Text != nil {
		in.Text = strings.TrimSpace(*req.Text)
	}
	if req.Kind != nil {
		in.Kind = *req.Kind
	}
	if req.Relation != nil {
		in.Relation = *req.Relation
	}
	if err := errors.Join(short("text", &in.Text), short("kind", &in.Kind), short("relation", &in.Relation)); err != nil {
		return api.SearchResponse{}, err
	}
	r, err := s.Store.Search(ctx, w, in)
	return r, mapErr(err, "search")
}

func (s *Service) About(ctx context.Context, req api.AboutRequest) (api.AboutResponse, error) {
	w, err := s.readWho(ctx, req.ActFor, req.All)
	if err != nil {
		return api.AboutResponse{}, err
	}
	if err := short("text", req.Text); err != nil {
		return api.AboutResponse{}, err
	}
	ended := req.IncludeEnded != nil && *req.IncludeEnded
	r, err := s.Store.About(ctx, w, req.Id, req.AtMs, ended)
	if err != nil || req.Text == nil {
		return r, mapErr(err, "entity")
	}
	if r.Entity.Kind != "document" {
		r.Matched, err = s.Store.NamedFacts(ctx, w, r.Entity, *req.Text, req.AtMs, documentFacts)
		return r, mapErr(err, "entity")
	}
	// The facts of a document are on its things, not on the document.
	if r.Facts, err = s.Store.DocumentFacts(ctx, w, r.Entity.Id, *req.Text, req.AtMs, ended, documentFacts); err != nil {
		return r, mapErr(err, "entity")
	}
	have := map[string]bool{r.Entity.Id: true}
	for _, e := range r.Related {
		have[e.Id] = true
	}
	var named []string
	for _, c := range r.Facts {
		for _, id := range []*string{&c.Subject, c.Object} {
			if id != nil && !have[*id] {
				named = append(named, *id)
			}
		}
	}
	more, err := s.Store.Entities(ctx, s.Store.DB, w, named)
	r.Related = append(r.Related, more...)
	return r, mapErr(err, "entity")
}

// documentFacts is the most facts of a document, and the most matched
// claims of a thing that the text names, that about gives for a text.
const documentFacts = 20

func (s *Service) Incoming(ctx context.Context, req api.IncomingRequest) (api.IncomingResponse, error) {
	w, err := s.readWho(ctx, req.ActFor, req.All)
	if err != nil {
		return api.IncomingResponse{}, err
	}
	if err := short("text", &req.Text); err != nil {
		return api.IncomingResponse{}, err
	}
	out := api.IncomingResponse{Claims: []api.Claim{}, Entities: []api.Entity{}}
	e, err := s.Store.Entity(ctx, s.Store.DB, w, req.Id)
	if err != nil {
		return out, mapErr(err, "entity")
	}
	if out.Claims, err = s.Store.IncomingFacts(ctx, w, e, req.Text, req.Pointed != nil && *req.Pointed, limit(req.Limit)); err != nil {
		return out, mapErr(err, "entity")
	}
	var subjects []string
	for _, c := range out.Claims {
		subjects = append(subjects, c.Subject)
	}
	out.Entities, err = s.Store.Entities(ctx, s.Store.DB, w, subjects)
	return out, mapErr(err, "entity")
}

func (s *Service) Named(ctx context.Context, req api.NamedRequest) (api.NamedResponse, error) {
	w, err := s.readWho(ctx, req.ActFor, req.All)
	if err != nil {
		return api.NamedResponse{}, err
	}
	if err := short("text", &req.Text); err != nil {
		return api.NamedResponse{}, err
	}
	es, err := s.Store.Named(ctx, w, req.Text, req.Pointed != nil && *req.Pointed, limit(req.Limit))
	return api.NamedResponse{Entities: es}, mapErr(err, "entity")
}

func (s *Service) Neighbors(ctx context.Context, req api.NeighborsRequest) (api.NeighborsResponse, error) {
	w, err := s.readWho(ctx, req.ActFor, req.All)
	if err != nil {
		return api.NeighborsResponse{}, err
	}
	depth := 1
	if req.Depth != nil && *req.Depth > 0 {
		depth = int(min(*req.Depth, maxDepth))
	}
	rel := ""
	if req.Relation != nil {
		rel = *req.Relation
	}
	r, err := s.Store.Neighbors(ctx, w, req.Id, rel, depth, limit(req.Limit))
	return r, mapErr(err, "entity")
}

func (s *Service) Timeline(ctx context.Context, req api.TimelineRequest) (api.TimelineResponse, error) {
	w, err := s.who(ctx, req.ActFor)
	if err != nil {
		return api.TimelineResponse{}, err
	}
	if req.ToMs <= req.FromMs {
		return api.TimelineResponse{}, rpc.Invalid("to_ms must be after from_ms")
	}
	e := ""
	if req.Entity != nil {
		e = *req.Entity
	}
	r, err := s.Store.Timeline(ctx, w, e, req.FromMs, req.ToMs, limit(req.Limit))
	return r, mapErr(err, "timeline")
}

func (s *Service) History(ctx context.Context, req api.HistoryRequest) (api.HistoryResponse, error) {
	w, err := s.who(ctx, req.ActFor)
	if err != nil {
		return api.HistoryResponse{}, err
	}
	// An audit log is longer than a page of search hits: its own limits.
	n, since := uint64(historyLimit), uint64(0)
	if req.Limit != nil && *req.Limit > 0 {
		n = min(*req.Limit, maxHistory)
	}
	if req.SinceMs != nil {
		since = *req.SinceMs
	}
	cs, err := s.Store.History(ctx, w, req.Id, since, int(n))
	return api.HistoryResponse{Changes: cs}, mapErr(err, "record")
}

func (s *Service) Get(ctx context.Context, req api.GetRequest) (api.GetResponse, error) {
	w, err := s.who(ctx, req.ActFor)
	if err != nil {
		return api.GetResponse{}, err
	}
	if strings.HasPrefix(req.Id, "group:") {
		// A caller that can act for each member can read the members.
		g, err := s.Store.Group(ctx, w, req.Id, trusted(ctx))
		return api.GetResponse{Group: &g}, mapErr(err, "group")
	}
	r, err := s.Store.Get(ctx, w, req.Id)
	return r, mapErr(err, "record")
}
