package server_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/identity/api"
	"github.com/catalystcommunity/magi/primitives/identity/store"
)

const person = "user:019d6ac9-58bf-7303-8a5a-e60fba633239@example.local"

func ptr[T any](v T) *T { return &v }

func code(err error) int {
	var e *rpc.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return 0
}

// Without application keys, grant operations say so; present needs its scope.
func TestGrantsNeedConfiguration(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	user := e.client(e.keys.Token(t, person))
	if _, err := user.Application(ctx, api.ApplicationRequest{}); code(err) != 503 {
		t.Fatalf("application: %v", err)
	}
	if _, err := user.PresentGrant(ctx, api.PresentGrantRequest{Owner: person, Audience: api.AppRef{Domain: "example.local", UserId: "u", AppId: "cal"}, RequestDigest: make([]byte, 32)}); code(err) != 403 {
		t.Fatalf("present without scope: %v", err)
	}
	list, err := user.ListGrants(ctx, api.ListGrantsRequest{})
	if err != nil || len(list.Grants) != 0 {
		t.Fatalf("list: %+v %v", list, err)
	}
}

// RenewableGrants: active grants near expiry that the domain can renew.
func TestRenewableGrants(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	h := int64(time.Hour / time.Millisecond)
	for _, g := range []store.Grant{
		{ID: "soon", State: "active", ExpiresMs: now + h, RenewableUntilMs: now + 700*h},
		{ID: "later", State: "active", ExpiresMs: now + 20*h, RenewableUntilMs: now + 700*h},
		{ID: "final", State: "active", ExpiresMs: now + h, RenewableUntilMs: now + h},
		{ID: "gone", State: "active", ExpiresMs: now - h, RenewableUntilMs: now + 700*h},
		{ID: "revoked", State: "revoked", ExpiresMs: now + h, RenewableUntilMs: now + 700*h},
	} {
		g.Owner, g.Domain, g.Audience, g.Scopes, g.Bytes, g.CreatedMs, g.UpdatedMs = person, "example.local", "a", []string{"s"}, []byte{1}, now, now
		if err := e.svc.DB.PutGrant(ctx, g); err != nil {
			t.Fatal(err)
		}
		if g.State != "active" {
			e.svc.DB.SetGrantState(ctx, g.ID, g.State, now)
		}
	}
	rows, err := e.svc.DB.RenewableGrants(ctx, now+12*h, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ID != "soon" {
		t.Fatalf("renewable: %+v", rows)
	}
}

// ExpiringGrants: active grants of all owners whose renewal ends soon;
// only a service with identity:act-as may list them.
func TestExpiringGrants(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	now := time.Now().UnixMilli()
	h := int64(time.Hour / time.Millisecond)
	for _, g := range []store.Grant{
		{ID: "ends-soon", State: "active", ExpiresMs: now + 20*h, RenewableUntilMs: now + 48*h},
		{ID: "ends-later", State: "active", ExpiresMs: now + 20*h, RenewableUntilMs: now + 600*h},
		{ID: "ended", State: "active", ExpiresMs: now - 2*h, RenewableUntilMs: now - h},
	} {
		g.Owner, g.Domain, g.Audience, g.Scopes, g.Bytes, g.CreatedMs, g.UpdatedMs = person, "example.local", "a", []string{"s"}, []byte{1}, now, now
		if err := e.svc.DB.PutGrant(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	magi := e.client(e.keys.Token(t, "service:magi", "identity:act-as"))
	r, err := magi.ExpiringGrants(ctx, api.ExpiringGrantsRequest{WithinMs: uint64(72 * h)})
	if err != nil || len(r.Grants) != 1 || r.Grants[0].GrantId != "ends-soon" {
		t.Fatalf("expiring: %+v %v", r, err)
	}
	user := e.client(e.keys.Token(t, person))
	if _, err := user.ExpiringGrants(ctx, api.ExpiringGrantsRequest{WithinMs: 1}); code(err) != 403 {
		t.Fatalf("a person listed all grants: %v", err)
	}
}
