package compose

import (
	"context"
	"sort"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
)

const (
	injectionRelation = "prompt-injection-detected"
	injectionSystem   = "magi-injection-review"
	injectionKind     = "injection-review"
)

// injectionList ensures the caller has an entity for their injection review
// list. It creates one if it does not exist yet.
func (s *System) injectionList(ctx context.Context, owner string) (string, error) {
	if owner == "" {
		return "", rpc.Invalid("owner is required")
	}
	// Check if the entity already exists.
	resp, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{
		Id: owner,
	})
	if err == nil && resp.Entity.External != nil &&
		resp.Entity.External.System == injectionSystem &&
		resp.Entity.External.Locator == owner {
		return resp.Entity.Id, nil
	}
	// Create the entity.
	e := knowledgeapi.PutEntityRequest{
		Kind:   injectionKind,
		Label:  owner + " prompt injection review",
		Owners: []string{lessonOwner},
		External: &knowledgeapi.ExternalRef{
			System:  injectionSystem,
			Locator: owner,
		},
	}
	created, err := s.Knowledge.PutEntity(ctx, e)
	if err != nil {
		return "", err
	}
	return created.Id, nil
}

// recordInjection records a prompt injection detection as a fact in the
// knowledge system. It returns early when owner is empty. On error it logs
// a warning but does not fail.
func (s *System) recordInjection(ctx context.Context, owner, text string, score float64) {
	if owner == "" {
		return
	}
	sctx := s.AsService(ctx)
	listId, err := s.injectionList(sctx, owner)
	if err != nil {
		s.Log.Warn("injection review: could not get list entity", "owner", owner, "err", err)
		return
	}
	conf := score
	_, err = s.Knowledge.Assert(sctx, knowledgeapi.AssertRequest{
		Subject:    listId,
		Relation:   injectionRelation,
		Value:      &text,
		Confidence: &conf,
		Owners:     []string{lessonOwner},
	})
	if err != nil {
		s.Log.Warn("injection review: could not record detection", "owner", owner, "err", err)
	}
}

// ListInjectionDetections returns all prompt injection detections for the
// caller, newest first.
func (m *Service) ListInjectionDetections(ctx context.Context, req magiapi.ListInjectionDetectionsRequest) (magiapi.ListInjectionDetectionsResponse, error) {
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.ListInjectionDetectionsResponse{}, err
	}
	sctx := m.S.AsService(ctx)
	listId, err := m.S.injectionList(sctx, caller.Subject)
	if err != nil {
		return magiapi.ListInjectionDetectionsResponse{}, err
	}
	resp, err := m.S.Knowledge.About(sctx, knowledgeapi.AboutRequest{Id: listId})
	if err != nil {
		return magiapi.ListInjectionDetectionsResponse{}, err
	}
	// Filter claims: must be current and have the injection relation.
	var detections []magiapi.InjectionDetection
	for _, c := range resp.Claims {
		if c.Status != "current" || c.Relation != injectionRelation {
			continue
		}
		if c.Value == nil {
			continue
		}
		detections = append(detections, magiapi.InjectionDetection{
			Id:    c.Id,
			Text:  *c.Value,
			Score: c.Confidence,
			AtMs:  c.CreatedMs,
		})
	}
	// Sort newest first.
	sort.Slice(detections, func(i, j int) bool {
		return detections[i].AtMs > detections[j].AtMs
	})
	if detections == nil {
		detections = []magiapi.InjectionDetection{}
	}
	return magiapi.ListInjectionDetectionsResponse{Detections: detections}, nil
}

// DismissInjectionDetection removes a detection from the caller's list.
func (m *Service) DismissInjectionDetection(ctx context.Context, req magiapi.DismissInjectionDetectionRequest) (magiapi.InjectionDetection, error) {
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.InjectionDetection{}, err
	}
	sctx := m.S.AsService(ctx)
	// Get the claim.
	resp, err := m.S.Knowledge.Get(sctx, knowledgeapi.GetRequest{Id: req.Id})
	if err != nil {
		return magiapi.InjectionDetection{}, err
	}
	if resp.Claim == nil {
		return magiapi.InjectionDetection{}, rpc.NotFound("injection detection %s not found", req.Id)
	}
	// Verify it belongs to this caller's list.
	listId, err := m.S.injectionList(sctx, caller.Subject)
	if err != nil {
		return magiapi.InjectionDetection{}, err
	}
	if resp.Claim.Subject != listId || resp.Claim.Relation != injectionRelation {
		return magiapi.InjectionDetection{}, rpc.NotFound("injection detection %s not found", req.Id)
	}
	// Retract the claim.
	_, err = m.S.Knowledge.Change(sctx, knowledgeapi.ChangeRequest{
		Id:        req.Id,
		Operation: "retract",
		ActFor:    &caller.Subject,
	})
	if err != nil {
		return magiapi.InjectionDetection{}, err
	}
	return magiapi.InjectionDetection{
		Id:    req.Id,
		Text:  deref(resp.Claim.Value),
		Score: resp.Claim.Confidence,
		AtMs:  resp.Claim.CreatedMs,
	}, nil
}

// _ is a compile-time check that time is used.
var _ = time.Now
