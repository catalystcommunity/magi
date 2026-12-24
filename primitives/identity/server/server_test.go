package server_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/authntest"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/identity/api"
	"github.com/catalystcommunity/magi/primitives/identity/internal/testenv"
	"github.com/catalystcommunity/magi/primitives/identity/server"
	"github.com/catalystcommunity/magi/primitives/identity/store"
)

const public = "https://magi.example.local"

type env struct {
	t      *testing.T
	hs     *httptest.Server
	svc    *server.Service
	keys   testenv.Keys
	offset *atomic.Int64 // service clock offset in ms
}

func setup(t *testing.T) env {
	ctx := context.Background()
	db, err := store.Open(ctx, testenv.Database(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	keys := testenv.NewKeys(t)
	var off atomic.Int64
	svc := &server.Service{
		DB: db, PublicURL: public,
		Now: func() time.Time { return time.Now().Add(time.Duration(off.Load()) * time.Millisecond) },
	}
	s := &rpc.Server{Verifier: keys.Verifier(t)}
	server.Register(s, svc)
	mux := rpc.Mux(s, nil)
	svc.Routes(mux)
	hs := httptest.NewTLSServer(mux)
	t.Cleanup(hs.Close)
	return env{t: t, hs: hs, svc: svc, keys: keys, offset: &off}
}

func (e env) client(token string) *api.IdentityClient {
	c := rpc.NewClient(e.hs.URL, rpc.StaticToken(token))
	c.HTTP = e.hs.Client()
	return api.NewIdentityClient(c)
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// People sign in with linkchain. The login operations and the browser
// login routes of the old sign-in are gone; the grant callback stays.
func TestNoSignIn(t *testing.T) {
	e := setup(t)
	hc := e.hs.Client()
	for _, op := range []string{"begin-login", "poll-login"} {
		resp, err := hc.Post(e.hs.URL+"/rpc/IdentityService/"+op, "application/cbor", bytes.NewReader([]byte{0xa0}))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404", op, resp.StatusCode)
		}
	}
	for _, path := range []string{"/login/start?t=lst_x", "/login/callback?lk_state=x"} {
		resp, err := hc.Get(e.hs.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: status %d, want 404", path, resp.StatusCode)
		}
	}
	// Without application keys the grant callback says so.
	resp, err := hc.Get(e.hs.URL + "/login/grant/callback?act_as_grant_id=g1&nonce=n1")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("grant callback: status %d, want 503", resp.StatusCode)
	}
}

// The identity service issues no tokens: refresh and issue-service-token
// are gone, also for an admin (404 through the real transport).
func TestNoTokenOperations(t *testing.T) {
	keys := testenv.NewKeys(t)
	s := &rpc.Server{Verifier: keys.Verifier(t)}
	server.Register(s, &server.Service{})
	hs := httptest.NewServer(rpc.Mux(s, nil))
	t.Cleanup(hs.Close)
	admin := rpc.NewClient(hs.URL, rpc.StaticToken(keys.Token(t, "service:ops", server.ScopeAdmin, "*")))
	ops := []string{"refresh", "issue-service-token"}
	for _, op := range ops {
		if _, err := admin.Call(context.Background(), "IdentityService", op, []byte{0xa0}); rpc.CodeOf(err) != http.StatusNotFound {
			t.Errorf("%s: %v, want 404", op, err)
		}
	}
	if len(ops) != 2 {
		t.Fatal("no operations")
	}
}

// who-am-i tells the principal of a linkchain token through the real
// transport and the generated client. A magi1 token and no token get 401.
func TestWhoAmI(t *testing.T) {
	keys := testenv.NewKeys(t)
	s := &rpc.Server{Verifier: keys.Verifier(t)}
	server.Register(s, &server.Service{})
	hs := httptest.NewServer(rpc.Mux(s, nil))
	t.Cleanup(hs.Close)
	client := func(tok string) *api.IdentityClient {
		return api.NewIdentityClient(rpc.NewClient(hs.URL, rpc.StaticToken(tok)))
	}
	ctx := context.Background()
	exp := time.Now().Add(time.Hour)
	tok, err := keys.Issuer.Issue(authn.Principal{Subject: "user:alice@example.local", Name: "Alice", Scopes: []string{"magi:use"}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	who, err := client(tok).WhoAmI(ctx, api.WhoAmIRequest{})
	if err != nil || who.Subject != "user:alice@example.local" || str(who.Name) != "Alice" || who.Kind != "user" ||
		len(who.Scopes) != 1 || who.Scopes[0] != "magi:use" || who.ExpiresMs/1000 < uint64(exp.Unix()-5) {
		t.Fatalf("who-am-i = %+v, %v", who, err)
	}
	if who, err := client(keys.Token(t, "runner:box", "magi:runner")).WhoAmI(ctx, api.WhoAmIRequest{}); err != nil || who.Kind != "service" || who.Subject != "runner:box" {
		t.Fatalf("runner who-am-i = %+v, %v", who, err)
	}
	if _, err := client("").WhoAmI(ctx, api.WhoAmIRequest{}); rpc.CodeOf(err) != 401 {
		t.Fatalf("anonymous who-am-i err = %v", err)
	}
	if _, err := client(authntest.Magi1("user:alice@example.local", "*")).WhoAmI(ctx, api.WhoAmIRequest{}); rpc.CodeOf(err) != 401 {
		t.Fatalf("magi1 who-am-i err = %v", err)
	}
}
