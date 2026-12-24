package authntest_test

import (
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/authntest"
)

// The tokens of the fake issuer pass the real verifier of lib/authn, from
// Verifier and from LoadVerifier with Setenv. A magi1 token is invalid.
func TestIssuerTokensVerify(t *testing.T) {
	iss := authntest.New(t)
	now := time.Unix(1_800_000_000, 0)
	iss.Now = func() time.Time { return now }
	tok, err := iss.Issue(authn.Principal{Subject: "user:ada@example.local", Name: "Ada", SID: "ses_1", Scopes: []string{"a:read", "b:*"}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	p, err := iss.Verifier(t).Verify(tok)
	if err != nil || p.Subject != "user:ada@example.local" || p.Kind != authn.KindUser || p.Name != "Ada" || p.SID != "ses_1" ||
		!p.Has("a:read") || !p.Has("b:write") || p.Has("c:read") || p.Expires != now.Add(time.Hour).Unix() || p.Token != tok {
		t.Fatalf("principal %+v, %v", p, err)
	}
	iss.Setenv(t)
	v, err := authn.LoadVerifier()
	if err != nil {
		t.Fatal(err)
	}
	if p, err := v.Verify(iss.Token(t, "service:magi", "x:y")); err != nil || p.Kind != authn.KindService || !p.Has("x:y") {
		t.Fatalf("LoadVerifier: %+v, %v", p, err)
	}
	if _, err := v.Verify(authntest.Magi1("service:magi", "*")); err != authn.ErrInvalid {
		t.Fatalf("magi1 token: %v, want ErrInvalid", err)
	}
	// The clock of the issuer is the clock of its verifiers.
	now = now.Add(2 * time.Hour)
	if _, err := iss.Verifier(t).Verify(tok); err != authn.ErrExpired {
		t.Fatalf("expired token: %v", err)
	}
	if _, err := authntest.New(t).Verifier(t).Verify(iss.Token(t, "service:magi")); err != authn.ErrInvalid {
		t.Fatalf("token of another issuer: %v", err)
	}
	if _, err := iss.Issue(authn.Principal{}, time.Hour); err == nil {
		t.Fatal("a token with no subject")
	}
}
