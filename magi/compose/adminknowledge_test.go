package compose

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	identityapi "github.com/catalystcommunity/magi/primitives/identity/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
)

// The knowledge admin views read the records of all people with "all", only
// for an operator, and give the names of the owners and the trust of each
// record.
func TestAdminKnowledge(t *testing.T) {
	alice, bob := "user:alice@example.local", "user:bob@example.local"
	bike := knowledgeapi.Entity{Id: "ent_bike", Kind: "thing", Label: "Bike", Owners: []string{alice}, UpdatedMs: 2, Trust: "untrusted"}
	me := knowledgeapi.Entity{Id: "ent_alice", Kind: "person", Label: "Alice", Owners: []string{alice}, UpdatedMs: 1}
	gift := knowledgeapi.Claim{Id: "clm_gift", Subject: me.Id, Relation: "gift-for-bob", Object: ptr(bike.Id), Status: "current", Owners: []string{alice}, CreatedMs: 1, Trust: "untrusted"}
	var mu sync.Mutex
	all := map[string]bool{}
	seen := func(op string, v *bool) {
		mu.Lock()
		defer mu.Unlock()
		all[op] = v != nil && *v
	}
	knowledge := map[string]func(context.Context, []byte) ([]byte, error){
		"search": func(_ context.Context, b []byte) ([]byte, error) {
			req, err := knowledgeapi.DecodeSearchRequest(b)
			if err != nil {
				return nil, err
			}
			seen("search", req.All)
			return knowledgeapi.EncodeSearchResponse(knowledgeapi.SearchResponse{Hits: []knowledgeapi.Hit{}, Entities: []knowledgeapi.Entity{bike}})
		},
		"about": func(_ context.Context, b []byte) ([]byte, error) {
			req, err := knowledgeapi.DecodeAboutRequest(b)
			if err != nil {
				return nil, err
			}
			seen("about", req.All)
			return knowledgeapi.EncodeAboutResponse(knowledgeapi.AboutResponse{Entity: bike, Claims: []knowledgeapi.Claim{gift}, Related: []knowledgeapi.Entity{me}})
		},
		"neighbors": func(_ context.Context, b []byte) ([]byte, error) {
			req, err := knowledgeapi.DecodeNeighborsRequest(b)
			if err != nil {
				return nil, err
			}
			seen("neighbors", req.All)
			return knowledgeapi.EncodeNeighborsResponse(knowledgeapi.NeighborsResponse{Entities: []knowledgeapi.Entity{bike, me}, Claims: []knowledgeapi.Claim{gift}})
		},
	}
	identity := map[string]func(context.Context, []byte) ([]byte, error){
		"list-users": func(context.Context, []byte) ([]byte, error) {
			return identityapi.EncodeListUsersResponse(identityapi.ListUsersResponse{Users: []identityapi.KnownUser{
				{Subject: alice, Name: ptr("Alice A.")}, {Subject: bob, Name: ptr("Bob")}}})
		},
	}
	_, mc, as := adminEnv(t, Config{Admins: []string{"user:admin@example.local"}}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"KnowledgeService": knowledge, "IdentityService": identity,
	})

	// A person who is no operator reads nothing.
	_, err := mc.AdminSearchKnowledge(as(bob), magiapi.AdminSearchKnowledgeRequest{Text: ptr("bike")})
	if rpc.CodeOf(err) != 403 {
		t.Fatalf("not an operator: %v", err)
	}
	_, err = mc.AdminKnowledgeEntity(as(bob), magiapi.AdminKnowledgeEntityRequest{Id: bike.Id})
	if rpc.CodeOf(err) != 403 {
		t.Fatalf("not an operator: %v", err)
	}

	admin := as("user:admin@example.local")
	s, err := mc.AdminSearchKnowledge(admin, magiapi.AdminSearchKnowledgeRequest{Text: ptr("bike")})
	if err != nil || len(s.Entities) != 1 || s.Entities[0].Label != "Bike" || s.Entities[0].Trust != "untrusted" || s.Names[alice] != "Alice A." || s.Names[bob] != "" {
		t.Fatalf("search: %+v %v", s, err)
	}
	e, err := mc.AdminKnowledgeEntity(admin, magiapi.AdminKnowledgeEntityRequest{Id: bike.Id, Depth: ptr(uint64(9))})
	if err != nil {
		t.Fatal(err)
	}
	if e.Entity.Id != bike.Id || len(e.Facts) != 1 || e.Facts[0].SubjectLabel != "Alice" || deref(e.Facts[0].ObjectLabel) != "Bike" || e.Facts[0].Trust != "untrusted" || e.Entity.Trust != "untrusted" {
		t.Fatalf("entity facts: %+v", e)
	}
	// The neighbors leave out the entity itself; the links are the facts
	// between them.
	if len(e.Neighbors) != 1 || e.Neighbors[0].Id != me.Id || e.Neighbors[0].Trust != "own" || len(e.Links) != 1 || e.Names[alice] != "Alice A." {
		t.Fatalf("entity neighbors: %+v", e)
	}
	for _, op := range []string{"search", "about", "neighbors"} {
		if !all[op] {
			t.Errorf("%s did not ask for the records of all owners", op)
		}
	}
	if _, err := mc.AdminKnowledgeEntity(admin, magiapi.AdminKnowledgeEntityRequest{Id: "clm_gift"}); rpc.CodeOf(err) != 400 {
		t.Fatalf("a claim id: %v", err)
	}
}

// TestAdminKnowledgeEntityAtSameTime: the entity view calls about and
// neighbors at the same time. Each fake waits until the other one started:
// calls one after the other fail. An error of about is the error of the
// view.
func TestAdminKnowledgeEntityAtSameTime(t *testing.T) {
	bike := knowledgeapi.Entity{Id: "ent_bike", Kind: "thing", Label: "Bike", Owners: []string{"user:alice@example.local"}}
	started := map[string]chan struct{}{"about": make(chan struct{}), "neighbors": make(chan struct{})}
	var missing bool
	meet := func(op, other string) error {
		close(started[op])
		select {
		case <-started[other]:
			return nil
		case <-time.After(5 * time.Second):
			return rpc.Unavailable("%s did not start while %s ran", other, op)
		}
	}
	knowledge := map[string]func(context.Context, []byte) ([]byte, error){
		"about": func(context.Context, []byte) ([]byte, error) {
			if err := meet("about", "neighbors"); err != nil {
				return nil, err
			}
			if missing {
				return nil, rpc.NotFound("no entity")
			}
			return knowledgeapi.EncodeAboutResponse(knowledgeapi.AboutResponse{Entity: bike, Claims: []knowledgeapi.Claim{}, Related: []knowledgeapi.Entity{}})
		},
		"neighbors": func(context.Context, []byte) ([]byte, error) {
			if err := meet("neighbors", "about"); err != nil {
				return nil, err
			}
			return knowledgeapi.EncodeNeighborsResponse(knowledgeapi.NeighborsResponse{Entities: []knowledgeapi.Entity{bike}, Claims: []knowledgeapi.Claim{}})
		},
	}
	_, mc, as := adminEnv(t, Config{Admins: []string{"user:admin@example.local"}}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"KnowledgeService": knowledge,
	})
	admin := as("user:admin@example.local")
	e, err := mc.AdminKnowledgeEntity(admin, magiapi.AdminKnowledgeEntityRequest{Id: bike.Id})
	if err != nil || e.Entity.Id != bike.Id {
		t.Fatalf("entity: %+v %v", e, err)
	}
	started = map[string]chan struct{}{"about": make(chan struct{}), "neighbors": make(chan struct{})}
	missing = true
	if _, err := mc.AdminKnowledgeEntity(admin, magiapi.AdminKnowledgeEntityRequest{Id: bike.Id}); rpc.CodeOf(err) != 404 {
		t.Fatalf("about not found: want 404, got %v", err)
	}
}
