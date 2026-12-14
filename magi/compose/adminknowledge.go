package compose

import (
	"context"
	"strings"
	"sync"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	identityapi "github.com/catalystcommunity/magi/primitives/identity/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
)

// RoleAdminKnowledge is the role that reads the knowledge of all people
// (decision record 0022). Magi reads it with "all" and the scope
// knowledge:read-all of its service token: it can read, not change.
const RoleAdminKnowledge = "admin.knowledge"

func adminEntity(e knowledgeapi.Entity) magiapi.AdminEntity {
	return magiapi.AdminEntity{Id: e.Id, Kind: e.Kind, Label: e.Label, Aliases: nonNil(e.Aliases), Summary: optional(e.Summary),
		Owners: nonNil(e.Owners), UpdatedMs: e.UpdatedMs, Trust: trustOf(e.Trust)}
}

// adminFact is a claim for the admin views; label gives the labels of the
// entities that the caller has.
func adminFact(c knowledgeapi.Claim, label map[string]string) magiapi.AdminFact {
	f := magiapi.AdminFact{Id: c.Id, Subject: c.Subject, SubjectLabel: firstNonEmpty(label[c.Subject], c.Subject), Relation: c.Relation,
		Object: c.Object, Value: c.Value, Status: c.Status, Owners: nonNil(c.Owners), ValidFromMs: c.ValidFromMs, ValidToMs: c.ValidToMs, CreatedMs: c.CreatedMs,
		Trust: trustOf(c.Trust)}
	if c.Object != nil {
		f.ObjectLabel = ptr(firstNonEmpty(label[*c.Object], *c.Object))
	}
	return f
}

// ownerNames gives the display names of the user subjects among owners. A
// failure of the identity service gives no names: the view shows the
// subjects.
func (s *System) ownerNames(ctx context.Context, entities []magiapi.AdminEntity, facts ...[]magiapi.AdminFact) map[string]string {
	names := map[string]string{}
	want := map[string]bool{}
	for _, e := range entities {
		for _, o := range e.Owners {
			want[o] = true
		}
	}
	for _, fs := range facts {
		for _, f := range fs {
			for _, o := range f.Owners {
				want[o] = true
			}
		}
	}
	if s.Identity == nil || len(want) == 0 {
		return names
	}
	r, err := s.Identity.ListUsers(s.AsService(ctx), identityapi.ListUsersRequest{Limit: ptr(uint64(1000))})
	if err != nil {
		s.Log.Warn("admin knowledge: user names", "err", err)
		return names
	}
	for _, u := range r.Users {
		if want[u.Subject] && deref(u.Name) != "" {
			names[u.Subject] = *u.Name
		}
	}
	return names
}

func (m *Service) AdminSearchKnowledge(ctx context.Context, req magiapi.AdminSearchKnowledgeRequest) (magiapi.AdminSearchKnowledgeResponse, error) {
	text := strings.TrimSpace(deref(req.Text))
	if err := m.S.adminCall(ctx, RoleAdminKnowledge, "admin-search-knowledge", text); err != nil {
		return magiapi.AdminSearchKnowledgeResponse{}, err
	}
	limit := uint64(50)
	if l := deref(req.Limit); l > 0 {
		limit = min(l, 500)
	}
	sr := knowledgeapi.SearchRequest{Types: []string{"entity"}, Kind: req.Kind, Limit: ptr(limit), All: ptr(true)}
	if text != "" {
		sr.Text = &text
	}
	res, err := m.S.Knowledge.Search(m.S.AsService(ctx), sr)
	if err != nil {
		return magiapi.AdminSearchKnowledgeResponse{}, err
	}
	out := magiapi.AdminSearchKnowledgeResponse{Entities: []magiapi.AdminEntity{}}
	for _, e := range res.Entities {
		out.Entities = append(out.Entities, adminEntity(e))
	}
	out.Names = m.S.ownerNames(ctx, out.Entities)
	return out, nil
}

func (m *Service) AdminKnowledgeEntity(ctx context.Context, req magiapi.AdminKnowledgeEntityRequest) (magiapi.AdminKnowledgeEntityResponse, error) {
	if err := m.S.adminCall(ctx, RoleAdminKnowledge, "admin-knowledge-entity", req.Id); err != nil {
		return magiapi.AdminKnowledgeEntityResponse{}, err
	}
	if !strings.HasPrefix(req.Id, "ent_") {
		return magiapi.AdminKnowledgeEntityResponse{}, rpc.Invalid("id must be an entity id (ent_...)")
	}
	depth := uint64(1)
	if d := deref(req.Depth); d > 0 {
		depth = min(d, 3)
	}
	// About and neighbors do not need each other: they run at the same
	// time, and the view waits for the slower one only.
	sctx, cancel := context.WithCancel(m.S.AsService(ctx))
	defer cancel()
	var about knowledgeapi.AboutResponse
	var hood knowledgeapi.NeighborsResponse
	var aboutErr, hoodErr error
	var wg sync.WaitGroup
	wg.Go(func() {
		if about, aboutErr = m.S.Knowledge.About(sctx, knowledgeapi.AboutRequest{Id: req.Id, IncludeEnded: ptr(true), All: ptr(true)}); aboutErr != nil {
			cancel()
		}
	})
	wg.Go(func() {
		if hood, hoodErr = m.S.Knowledge.Neighbors(sctx, knowledgeapi.NeighborsRequest{Id: req.Id, Depth: ptr(depth), Limit: ptr(uint64(100)), All: ptr(true)}); hoodErr != nil {
			cancel()
		}
	})
	wg.Wait()
	// The error of about first: neighbors fails only after a cancel when
	// about failed.
	if aboutErr != nil {
		return magiapi.AdminKnowledgeEntityResponse{}, aboutErr
	}
	if hoodErr != nil {
		return magiapi.AdminKnowledgeEntityResponse{}, hoodErr
	}
	label := map[string]string{about.Entity.Id: about.Entity.Label}
	for _, e := range about.Related {
		label[e.Id] = e.Label
	}
	for _, e := range hood.Entities {
		label[e.Id] = e.Label
	}
	out := magiapi.AdminKnowledgeEntityResponse{Entity: adminEntity(about.Entity), Facts: []magiapi.AdminFact{},
		Neighbors: []magiapi.AdminEntity{}, Links: []magiapi.AdminFact{}}
	for _, c := range about.Claims {
		out.Facts = append(out.Facts, adminFact(c, label))
	}
	for _, e := range hood.Entities {
		if e.Id != about.Entity.Id {
			out.Neighbors = append(out.Neighbors, adminEntity(e))
		}
	}
	for _, c := range hood.Claims {
		out.Links = append(out.Links, adminFact(c, label))
	}
	out.Names = m.S.ownerNames(ctx, append([]magiapi.AdminEntity{out.Entity}, out.Neighbors...), out.Facts)
	return out, nil
}
