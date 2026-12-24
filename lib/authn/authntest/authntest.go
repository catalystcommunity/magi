// Package authntest is a fake linkchain issuer for the tests of the
// services that verify tokens with lib/authn. It signs linkchain access
// tokens of the audience magi with an ML-DSA-44 key, and serves the JWKS
// of that key over HTTP on the loopback address. The verifier of a test is
// the real one (linkchain/verify), so a test token passes the same checks
// as a token of linkchain.
package authntest

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/catalystcommunity/linkchain/verify"

	"github.com/catalystcommunity/magi/lib/authn"
)

var b64 = base64.RawURLEncoding

// Issuer is a fake linkchain issuer.
type Issuer struct {
	// URL is the issuer of the tokens (the claim iss).
	URL string
	// JWKS is the URL of the JWKS of the audience magi.
	JWKS string
	// Now is the clock of Issue and of the verifiers of this issuer
	// (default time.Now). Set it before the first call.
	Now func() time.Time

	kid string
	sk  *mldsa.PrivateKey
	n   atomic.Int64
}

// New starts a fake issuer. Its JWKS server stops at the end of t.
func New(t testing.TB) *Issuer {
	t.Helper()
	sk, err := mldsa.GenerateKey(mldsa.MLDSA44())
	if err != nil {
		t.Fatal(err)
	}
	pub := b64.EncodeToString(sk.PublicKey().Bytes())
	// linkchain/verify requires the RFC 7638 thumbprint as the kid.
	sum := sha256.Sum256([]byte(`{"alg":"ML-DSA-44","kty":"AKP","pub":"` + pub + `"}`))
	i := &Issuer{kid: b64.EncodeToString(sum[:]), sk: sk}
	jwks, _ := json.Marshal(map[string]any{"keys": []any{map[string]any{
		"kty": "AKP", "alg": "ML-DSA-44", "use": "sig", "pub": pub, "kid": i.kid}}})
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write(jwks)
	}))
	t.Cleanup(hs.Close)
	i.URL, i.JWKS = hs.URL, hs.URL+"/jwks/magi.json"
	return i
}

func (i *Issuer) now() time.Time {
	if i.Now != nil {
		return i.Now()
	}
	return time.Now()
}

// Issue signs a token of the audience magi for the subject, the name, the
// scopes and the session of p that lasts ttl. The subject of a linkchain
// token gives the kind of the principal, so p.Kind has no effect.
func (i *Issuer) Issue(p authn.Principal, ttl time.Duration) (string, error) {
	if p.Subject == "" {
		return "", errors.New("issue: a subject is required")
	}
	now := i.now()
	c := map[string]any{"iss": i.URL, "aud": "magi", "client_id": "magi", "sub": p.Subject,
		"scope": strings.Join(p.Scopes, " "), "iat": now.Unix(), "exp": now.Add(ttl).Unix(),
		"jti": fmt.Sprintf("j%d", i.n.Add(1))}
	if p.Name != "" {
		c["name"] = p.Name
	}
	if p.SID != "" {
		c["sid"] = p.SID
	}
	return i.Sign(c), nil
}

// Token issues a token of one hour for subject with scopes.
func (i *Issuer) Token(t testing.TB, subject string, scopes ...string) string {
	t.Helper()
	tok, err := i.Issue(authn.Principal{Subject: subject, Scopes: scopes}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// Sign signs claims as they are, with the header of a linkchain access
// token. A test of a refusal changes a claim of a valid token with it.
func (i *Issuer) Sign(claims map[string]any) string {
	head, _ := json.Marshal(map[string]any{"alg": "ML-DSA-44", "typ": "at+jwt", "kid": i.kid})
	body, _ := json.Marshal(claims)
	signed := b64.EncodeToString(head) + "." + b64.EncodeToString(body)
	sig, err := i.sk.Sign(nil, []byte(signed), nil)
	if err != nil {
		panic(err)
	}
	return signed + "." + b64.EncodeToString(sig)
}

// Linkchain gives the verifier of linkchain/verify for this issuer, on the
// clock of the issuer.
func (i *Issuer) Linkchain(t testing.TB) authn.LinkchainVerifier {
	t.Helper()
	lc, err := authn.NewLinkchain(i.URL, i.JWKS, verify.WithClock(i.now))
	if err != nil {
		t.Fatal(err)
	}
	return lc
}

// Verifier gives a Verifier that accepts the tokens of this issuer.
func (i *Issuer) Verifier(t testing.TB) *authn.Verifier {
	t.Helper()
	return &authn.Verifier{Linkchain: i.Linkchain(t)}
}

// Setenv sets MAGI_LINKCHAIN_ISSUER and MAGI_LINKCHAIN_JWKS to this issuer
// for the test, so that authn.LoadVerifier accepts its tokens.
func (i *Issuer) Setenv(t testing.TB) {
	t.Setenv(authn.EnvLinkchainIssuer, i.URL)
	t.Setenv(authn.EnvLinkchainJWKS, i.JWKS)
}

// Magi1 gives a token in the removed magi1 format: "magi1.<payload>.<Ed25519
// signature>", with a valid signature of a new key. A test checks with it
// that a service refuses a magi1 token.
func Magi1(subject string, scopes ...string) string {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	kind := authn.KindService
	if strings.HasPrefix(subject, "user:") {
		kind = authn.KindUser
	}
	now := time.Now()
	body, _ := json.Marshal(map[string]any{"sub": subject, "kind": kind, "scopes": scopes, "iss": "magi",
		"kid": "k1", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()})
	signed := "magi1." + b64.EncodeToString(body)
	return signed + "." + b64.EncodeToString(ed25519.Sign(priv, []byte(signed)))
}
