package authn

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/linkchain/verify"
)

const lcIssuer = "https://linkchain.example.local"

var b64 = base64.RawURLEncoding

// lcKey is an ML-DSA-44 signing key of a linkchain issuer. The kid is the
// RFC 7638 thumbprint, as linkchain/verify requires.
type lcKey struct {
	kid string
	sk  *mldsa.PrivateKey
	jwk map[string]any
}

func newLCKey(t *testing.T) *lcKey {
	t.Helper()
	sk, err := mldsa.GenerateKey(mldsa.MLDSA44())
	if err != nil {
		t.Fatal(err)
	}
	pub := b64.EncodeToString(sk.PublicKey().Bytes())
	sum := sha256.Sum256([]byte(`{"alg":"ML-DSA-44","kty":"AKP","pub":"` + pub + `"}`))
	kid := b64.EncodeToString(sum[:])
	return &lcKey{kid: kid, sk: sk, jwk: map[string]any{"kty": "AKP", "alg": "ML-DSA-44", "use": "sig", "pub": pub, "kid": kid}}
}

// fakeIssuer is a linkchain issuer: it signs at+jwt tokens with an
// ML-DSA-44 key and serves the JWKS of the audience magi over HTTP.
type fakeIssuer struct {
	t   *testing.T
	key *lcKey
	url string
}

func newFakeIssuer(t *testing.T) *fakeIssuer {
	f := &fakeIssuer{t: t, key: newLCKey(t)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"keys": []any{f.key.jwk}})
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL + "/jwks/magi.json"
	return f
}

// lcClaims are valid claims for the audience magi that expire at exp.
func lcClaims(sub, scope string, exp time.Time) map[string]any {
	return map[string]any{"iss": lcIssuer, "aud": "magi", "client_id": "magi", "sub": sub, "scope": scope,
		"exp": exp.Unix(), "iat": exp.Add(-5 * time.Minute).Unix(), "sid": "ses_1", "name": "Alice", "jti": "j1"}
}

// signJWS signs header and claims with sign. A nil sign gives an empty
// signature.
func signJWS(t *testing.T, header, claims map[string]any, sign func([]byte) []byte) string {
	t.Helper()
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b64.EncodeToString(b)
	}
	signed := enc(header) + "." + enc(claims)
	var sig []byte
	if sign != nil {
		sig = sign([]byte(signed))
	}
	return signed + "." + b64.EncodeToString(sig)
}

func mldsaSign(t *testing.T, k *lcKey) func([]byte) []byte {
	return func(b []byte) []byte {
		sig, err := k.sk.Sign(nil, b, nil)
		if err != nil {
			t.Fatal(err)
		}
		return sig
	}
}

func atHeader(alg, kid string) map[string]any {
	return map[string]any{"alg": alg, "typ": "at+jwt", "kid": kid}
}

// token signs claims with the published key.
func (f *fakeIssuer) token(claims map[string]any) string {
	return signJWS(f.t, atHeader("ML-DSA-44", f.key.kid), claims, mldsaSign(f.t, f.key))
}

// lcVerifier gives a Verifier with the linkchain verifier of f on the
// clock now.
func lcVerifier(t *testing.T, f *fakeIssuer, now *time.Time) *Verifier {
	t.Helper()
	lc, err := NewLinkchain(lcIssuer, f.url, verify.WithClock(func() time.Time { return *now }))
	if err != nil {
		t.Fatal(err)
	}
	return &Verifier{Linkchain: lc}
}

// magi1Token gives a token in the removed magi1 format with a valid
// Ed25519 signature of key.
func magi1Token(t *testing.T, key ed25519.PrivateKey, sub string, exp time.Time) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"sub": sub, "kind": "user", "iss": "magi-test", "kid": "k1",
		"iat": exp.Add(-time.Hour).Unix(), "exp": exp.Unix(), "scopes": []string{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	signed := "magi1." + b64.EncodeToString(body)
	return signed + "." + b64.EncodeToString(ed25519.Sign(key, []byte(signed)))
}

func TestLinkchainAccept(t *testing.T) {
	f := newFakeIssuer(t)
	now := time.Unix(1_800_000_000, 0)
	v := lcVerifier(t, f, &now)
	exp := now.Add(time.Minute)
	tok := f.token(lcClaims("user:alice@example.local", "models:* workflow:decide", exp))
	p, err := v.Verify(tok)
	if err != nil {
		t.Fatal(err)
	}
	if p.Subject != "user:alice@example.local" || p.Kind != KindUser || p.Expires != exp.Unix() || p.Token != tok ||
		p.Name != "Alice" || p.SID != "ses_1" || p.Issuer != lcIssuer {
		t.Fatalf("principal: %+v", p)
	}
	if strings.Join(p.Scopes, " ") != "models:* workflow:decide" || !p.Has("models:admin") || !p.Has("workflow:decide") || p.Has("artifacts:read") {
		t.Fatalf("scopes: %v", p.Scopes)
	}
	// Each subject kind of linkchain has its Kind.
	kinds := map[string]string{"service:magi": KindService, "runner:box": KindService,
		"inference:gpu1": KindService, "bridge:mail": KindService}
	for sub, kind := range kinds {
		p, err := v.Verify(f.token(lcClaims(sub, "magi:runner", exp)))
		if err != nil || p.Subject != sub || p.Kind != kind || !p.Has("magi:runner") {
			t.Fatalf("subject %s: %+v %v", sub, p, err)
		}
	}
	if len(kinds) != 4 {
		t.Fatal("no subjects")
	}
}

func TestLinkchainRefuse(t *testing.T) {
	f := newFakeIssuer(t)
	now := time.Unix(1_800_000_000, 0)
	v := lcVerifier(t, f, &now)
	exp := now.Add(time.Minute)
	valid := func() map[string]any { return lcClaims("user:alice@example.local", "models:*", exp) }
	with := func(k string, val any) map[string]any {
		c := valid()
		c[k] = val
		return c
	}
	// The token must be refused by its signature, not by an unknown kid,
	// so the other key signs with the kid of the published key.
	other := newLCKey(t)
	_, edKey, _ := ed25519.GenerateKey(nil)
	head := atHeader("ML-DSA-44", f.key.kid)

	// lc is the reason of linkchain/verify for the refusal, so that each
	// case fails by the check that it names. Nil: linkchain/verify accepts
	// the token, or it is not a linkchain token.
	for name, c := range map[string]struct {
		tok      string
		want, lc error
	}{
		"wrong audience":       {f.token(with("aud", "nats")), ErrInvalid, verify.ErrAudience},
		"wrong issuer":         {f.token(with("iss", "https://other.example.local")), ErrInvalid, verify.ErrIssuer},
		"expired":              {f.token(with("exp", now.Add(-verify.Leeway-time.Second).Unix())), ErrExpired, verify.ErrExpired},
		"other key":            {signJWS(t, head, valid(), mldsaSign(t, other)), ErrInvalid, verify.ErrSignature},
		"unknown key":          {signJWS(t, atHeader("ML-DSA-44", other.kid), valid(), mldsaSign(t, other)), ErrInvalid, verify.ErrUnknownKID},
		"alg none":             {signJWS(t, atHeader("none", f.key.kid), valid(), nil), ErrInvalid, verify.ErrAlg},
		"alg none, ML-DSA sig": {signJWS(t, atHeader("none", f.key.kid), valid(), mldsaSign(t, f.key)), ErrInvalid, verify.ErrAlg},
		// A magi1 key (Ed25519) signs a JWT with the linkchain header.
		"magi1 signature":         {signJWS(t, head, valid(), func(b []byte) []byte { return ed25519.Sign(edKey, b) }), ErrInvalid, verify.ErrSignature},
		"subject without kind":    {f.token(with("sub", "alice")), ErrInvalid, nil},
		"subject of unknown kind": {f.token(with("sub", "robot:x")), ErrInvalid, nil},
		"subject machine:box":     {f.token(with("sub", "machine:box")), ErrInvalid, nil},
		"subject without name":    {f.token(with("sub", "runner:")), ErrInvalid, nil},
		"changed claims": {strings.Join([]string{strings.Split(f.token(valid()), ".")[0],
			strings.Split(f.token(with("scope", "*")), ".")[1], strings.Split(f.token(valid()), ".")[2]}, "."), ErrInvalid, verify.ErrSignature},
		// The magi1 format is removed: a magi1 token with a valid
		// Ed25519 signature is invalid.
		"magi1 token": {magi1Token(t, edKey, "user:alice@example.local", exp), ErrInvalid, nil},
	} {
		if _, err := v.Verify(c.tok); err != c.want {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
		if c.lc == nil && !IsLinkchain(c.tok) {
			continue
		}
		if _, err := v.Linkchain.Verify(c.tok); (c.lc == nil && err != nil) || !errors.Is(err, c.lc) {
			t.Errorf("%s: linkchain/verify gives %v, want %v", name, err, c.lc)
		}
	}

	// Linkchain off: a valid linkchain token is invalid.
	good := f.token(valid())
	if _, err := v.Verify(good); err != nil {
		t.Fatalf("valid token: %v", err)
	}
	v.Linkchain = nil
	if _, err := v.Verify(good); err != ErrInvalid {
		t.Fatalf("linkchain off: %v", err)
	}
}

// Only a token with the linkchain header goes to linkchain/verify. A magi1
// token and a JWT with alg none are invalid at once.
func TestOnlyLinkchainTokens(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	f := newFakeIssuer(t)
	v := lcVerifier(t, f, &now)
	calls := 0
	inner := v.Linkchain
	v.Linkchain = linkchainFunc(func(tok string) (Principal, error) {
		calls++
		return inner.Verify(tok)
	})
	_, edKey, _ := ed25519.GenerateKey(nil)
	claims := lcClaims("user:alice@example.local", "", now.Add(time.Minute))
	bad := signJWS(t, atHeader("ML-DSA-44", f.key.kid), claims, func(b []byte) []byte { return ed25519.Sign(edKey, b) })
	if _, err := v.Verify(bad); err != ErrInvalid || calls != 1 {
		t.Fatalf("bad linkchain token: %v, calls %d", err, calls)
	}
	none := signJWS(t, atHeader("none", f.key.kid), claims, nil)
	if _, err := v.Verify(none); err != ErrInvalid || calls != 1 {
		t.Fatalf("alg none: %v, calls %d", err, calls)
	}
	if _, err := v.Verify(magi1Token(t, edKey, "service:magi", now.Add(time.Hour))); err != ErrInvalid || calls != 1 {
		t.Fatalf("magi1 token: %v, calls %d", err, calls)
	}
	if _, err := (*Verifier)(nil).Verify(f.token(claims)); err != ErrInvalid {
		t.Fatalf("nil verifier: %v", err)
	}
}

type linkchainFunc func(string) (Principal, error)

func (f linkchainFunc) Verify(tok string) (Principal, error) { return f(tok) }

func TestNewLinkchainConfig(t *testing.T) {
	f := newFakeIssuer(t)
	for _, c := range [][2]string{
		{"", f.url},
		{lcIssuer, "linkchain.example.local/jwks/magi.json"},
		{lcIssuer, "http://linkchain.example.local/jwks/magi.json"},
	} {
		if _, err := NewLinkchain(c[0], c[1]); err == nil {
			t.Errorf("NewLinkchain%q: no error", c)
		}
	}
}

func TestLoadVerifierLinkchainEnv(t *testing.T) {
	// The two variables are required: one alone, or none, stops the
	// service. The message names the two.
	for _, c := range [][2]string{{"", ""}, {lcIssuer, ""}, {"", lcIssuer + "/jwks/magi.json"}} {
		t.Setenv(EnvLinkchainIssuer, c[0])
		t.Setenv(EnvLinkchainJWKS, c[1])
		_, err := LoadVerifier()
		if err == nil || !strings.Contains(err.Error(), EnvLinkchainIssuer+" and "+EnvLinkchainJWKS+" are required") {
			t.Fatalf("set %q: %v", c, err)
		}
	}
	t.Setenv(EnvLinkchainIssuer, lcIssuer)
	t.Setenv(EnvLinkchainJWKS, "not a URL")
	if _, err := LoadVerifier(); err == nil || !strings.Contains(err.Error(), EnvLinkchainJWKS) {
		t.Fatalf("bad JWKS URL: %v", err)
	}
	// The JWKS is not reachable at the start: the service does not start.
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	t.Setenv(EnvLinkchainJWKS, down.URL+"/jwks/magi.json")
	if _, err := LoadVerifier(); err == nil || !strings.Contains(err.Error(), EnvLinkchainJWKS) {
		t.Fatalf("JWKS not reachable: %v", err)
	}

	// Both set: the verifier accepts the tokens of the issuer for the
	// audience magi.
	f := newFakeIssuer(t)
	t.Setenv(EnvLinkchainJWKS, f.url)
	v, err := LoadVerifier()
	if err != nil || v.Linkchain == nil {
		t.Fatalf("both set: %+v %v", v, err)
	}
	p, err := v.Verify(f.token(lcClaims("runner:box", "speech:read", time.Now().Add(time.Minute))))
	if err != nil || p.Subject != "runner:box" || p.Kind != KindService || !p.Has("speech:read") {
		t.Fatalf("token: %+v %v", p, err)
	}
	c := lcClaims("runner:box", "", time.Now().Add(time.Minute))
	c["aud"] = "linkchain"
	if _, err := v.Verify(f.token(c)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("other audience: %v", err)
	}
}
