package server_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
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
		DB: db, Issuer: keys.Issuer, PublicURL: public,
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

// A login session of the old sign-in still refreshes user tokens until its
// idle end. Each refresh moves the end of the session.
func TestUserRefresh(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	const subject = "user:uid-alice@example.local"
	now := time.Now()
	if err := e.svc.DB.CreateSession(ctx, store.Session{ID: "ses_1", Subject: subject, UserID: "uid-alice", Domain: "example.local", Name: "Alice",
		AuthenticatedMs: now.Add(-time.Second).UnixMilli(), ExpiresMs: now.Add(server.DefaultSessionIdle).UnixMilli()}); err != nil {
		t.Fatal(err)
	}
	tok := e.keys.Token(t, subject)
	ttl := uint64(3600)
	nt, err := e.client(tok).Refresh(ctx, api.RefreshRequest{TtlSeconds: &ttl})
	if err != nil || nt.Subject != subject {
		t.Fatalf("refresh = %+v, %v", nt, err)
	}
	if left := time.Until(time.UnixMilli(int64(nt.ExpiresMs))); left > time.Hour+time.Minute {
		t.Fatalf("a shorter ttl gave %v", left)
	}
	who, err := e.client(nt.Token).WhoAmI(ctx, api.WhoAmIRequest{})
	if err != nil || who.Subject != subject || str(who.Name) != "Alice" || who.Kind != "user" {
		t.Fatalf("who-am-i = %+v, %v", who, err)
	}
	// Each use moves the end of the session: 20 and 40 hours after the
	// sign in, it is there. The first token is still valid for the
	// verifier, which reads the real clock.
	for _, h := range []time.Duration{20, 40} {
		e.offset.Store((h * time.Hour).Milliseconds())
		if _, err := e.client(tok).Refresh(ctx, api.RefreshRequest{}); err != nil {
			t.Fatalf("refresh %v hours after the sign in: %v", h, err)
		}
	}
	// 24 hours with no use end the session.
	e.offset.Store((64*time.Hour + time.Minute).Milliseconds())
	if _, err := e.client(tok).Refresh(ctx, api.RefreshRequest{}); rpc.CodeOf(err) != 403 {
		t.Fatalf("refresh after 24 hours with no use err = %v", err)
	}
}

func TestTokens(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	user := e.client(e.keys.Token(t, "user:alice@example.local"))
	admin := e.client(e.keys.Token(t, "service:ops", server.ScopeAdmin))
	req := api.IssueServiceTokenRequest{Subject: "service:worker", Scopes: []string{"workflow:act-as"}, TtlSeconds: 3600}
	if _, err := user.IssueServiceToken(ctx, req); rpc.CodeOf(err) != 403 {
		t.Fatalf("non-admin err = %v", err)
	}
	if _, err := admin.IssueServiceToken(ctx, api.IssueServiceTokenRequest{Subject: "user:x@example.local", TtlSeconds: 60}); rpc.CodeOf(err) != 400 {
		t.Fatalf("user subject err = %v", err)
	}
	tok, err := admin.IssueServiceToken(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	who, err := e.client(tok.Token).WhoAmI(ctx, api.WhoAmIRequest{})
	if err != nil || who.Kind != "service" || who.Subject != "service:worker" || len(who.Scopes) != 1 {
		t.Fatalf("who-am-i = %+v, %v", who, err)
	}
	if _, err := e.client(tok.Token).Refresh(ctx, api.RefreshRequest{}); rpc.CodeOf(err) != 403 {
		t.Fatalf("service refresh err = %v", err)
	}
	// A user token without a login session cannot be refreshed.
	if _, err := user.Refresh(ctx, api.RefreshRequest{}); rpc.CodeOf(err) != 403 {
		t.Fatalf("sessionless refresh err = %v", err)
	}
	if _, err := e.client("").WhoAmI(ctx, api.WhoAmIRequest{}); rpc.CodeOf(err) != 401 {
		t.Fatalf("anonymous who-am-i err = %v", err)
	}
}

func TestMachineRenewal(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	host := e.client(e.keys.Token(t, "inference:box", "inference:host"))
	nt, err := host.Refresh(ctx, api.RefreshRequest{})
	if err != nil {
		t.Fatal(err)
	}
	who, err := e.client(nt.Token).WhoAmI(ctx, api.WhoAmIRequest{})
	if err != nil || who.Subject != "inference:box" || who.Kind != "service" || len(who.Scopes) != 1 || who.Scopes[0] != "inference:host" {
		t.Fatalf("renewed = %+v, %v", who, err)
	}
	if left := time.Until(time.UnixMilli(int64(nt.ExpiresMs))); left < server.MachineTokenTTL-time.Minute {
		t.Fatalf("ttl %v", left)
	}
	// The renewed token renews again.
	if _, err := e.client(nt.Token).Refresh(ctx, api.RefreshRequest{}); err != nil {
		t.Fatal(err)
	}
	// After stop, no current token renews; a token minted later does.
	e.offset.Store(2000)
	if err := e.svc.DB.StopMachine(ctx, "inference:box", e.svc.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client(nt.Token).Refresh(ctx, api.RefreshRequest{}); rpc.CodeOf(err) != 403 {
		t.Fatalf("stopped renewal err = %v", err)
	}
	later := *e.keys.Issuer
	later.Now = func() time.Time { return time.Now().Add(5 * time.Second) }
	tok, err := later.Issue(authn.Principal{Subject: "inference:box", Kind: authn.KindService, Scopes: []string{"inference:host"}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.client(tok).Refresh(ctx, api.RefreshRequest{}); err != nil {
		t.Fatalf("new token after stop: %v", err)
	}
	// Other service tokens still cannot refresh.
	if _, err := e.client(e.keys.Token(t, "service:worker")).Refresh(ctx, api.RefreshRequest{}); rpc.CodeOf(err) != 403 {
		t.Fatalf("service refresh err = %v", err)
	}
}

// A runner is a machine too: stop-machine stops the renewal of one runner,
// and a different runner still renews.
func TestRunnerStop(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	a := e.client(e.keys.Token(t, "runner:box-a", "magi:runner"))
	b := e.client(e.keys.Token(t, "runner:box-b", "magi:runner"))
	nt, err := a.Refresh(ctx, api.RefreshRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if who, err := e.client(nt.Token).WhoAmI(ctx, api.WhoAmIRequest{}); err != nil || who.Subject != "runner:box-a" || len(who.Scopes) != 1 || who.Scopes[0] != "magi:runner" {
		t.Fatalf("renewed = %+v, %v", who, err)
	}
	e.offset.Store(2000)
	if err := e.svc.DB.StopMachine(ctx, "runner:box-a", e.svc.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.client(nt.Token).Refresh(ctx, api.RefreshRequest{}); rpc.CodeOf(err) != 403 {
		t.Fatalf("stopped runner renewal err = %v", err)
	}
	if _, err := b.Refresh(ctx, api.RefreshRequest{}); err != nil {
		t.Fatalf("other runner renewal: %v", err)
	}
}

// MintCap gives each class of minted token its cap: 30 days for a machine
// subject, 7 days for a strong scope, 365 days for the others. The
// shortest cap that applies wins, and the reason names the class. A
// service subject keeps 365 days with any scopes.
func TestMintCap(t *testing.T) {
	day := 24 * time.Hour
	for _, c := range []struct {
		subject string
		scopes  []string
		ttl     time.Duration
		ok      bool
		why     string
	}{
		{"runner:x", []string{"magi:runner"}, 720 * time.Hour, true, "the machine subject runner:x"},
		{"runner:x", []string{"magi:runner"}, 721 * time.Hour, false, "the machine subject runner:x"},
		{"inference:y", []string{"inference:host"}, 720 * time.Hour, true, "the machine subject inference:y"},
		{"inference:y", []string{"inference:host"}, 721 * time.Hour, false, "the machine subject inference:y"},
		{"user:a@example.local", []string{"a", "magi:operate"}, 168 * time.Hour, true, `the strong scope "magi:operate"`},
		{"user:a@example.local", []string{"a", "magi:operate"}, 169 * time.Hour, false, `the strong scope "magi:operate"`},
		{"operator:b", []string{"magi:operate"}, 169 * time.Hour, false, `the strong scope "magi:operate"`},
		{"user:a@example.local", []string{"x:admin"}, 168 * time.Hour, true, `the strong scope "x:admin"`},
		{"user:a@example.local", []string{"x:admin"}, 169 * time.Hour, false, `the strong scope "x:admin"`},
		{"user:a@example.local", []string{"*"}, 168 * time.Hour, true, `the strong scope "*"`},
		{"user:a@example.local", []string{"*"}, 169 * time.Hour, false, `the strong scope "*"`},
		{"user:a@example.local", []string{"magi:*"}, 169 * time.Hour, false, `the strong scope "magi:*"`},
		{"runner:x", []string{"magi:runner", "magi:admin"}, 169 * time.Hour, false, `the strong scope "magi:admin"`},
		{"inference:y", []string{"inference:host", "x:operate"}, 169 * time.Hour, false, `the strong scope "x:operate"`},
		{"user:a@example.local", []string{"a"}, 8760 * time.Hour, true, "a minted token"},
		{"user:a@example.local", []string{"a"}, 8761 * time.Hour, false, "a minted token"},
		{"user:a@example.local", []string{"x:administer", "x:operator"}, 8760 * time.Hour, true, "a minted token"},
		{"service:x", []string{"a"}, 8760 * time.Hour, true, "the service subject service:x"},
		{"service:x", []string{"a"}, 8761 * time.Hour, false, "the service subject service:x"},
		{"service:magi", []string{"conversation:admin"}, 8760 * time.Hour, true, "the service subject service:magi"},
		{"service:magi", []string{"conversation:admin", "release:operate"}, 8761 * time.Hour, false, "the service subject service:magi"},
		{"service:x", []string{"*"}, 8760 * time.Hour, true, "the service subject service:x"},
	} {
		limit, why := server.MintCap(c.subject, c.scopes)
		if ok := c.ttl <= limit; ok != c.ok || !strings.Contains(why, c.why) {
			t.Errorf("MintCap(%s, %v) = %s, %q; ttl %s ok %v, want %v, %q", c.subject, c.scopes, limit, why, c.ttl, ok, c.ok, c.why)
		}
	}
	if got := server.CapDays(server.StrongScopeTTL); got != "7 days" {
		t.Errorf("CapDays(StrongScopeTTL) = %q", got)
	}
	if server.MaxMintTTL != 365*day || server.MachineTokenTTL != 30*day {
		t.Errorf("caps = %s, %s", server.MaxMintTTL, server.MachineTokenTTL)
	}
}
