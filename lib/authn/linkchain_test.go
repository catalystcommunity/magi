package authn

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const lcIssuer = "https://linkchain.example.local"

// fakeIssuer is a linkchain issuer: it signs at+jwt tokens with ML-DSA-44
// keys and serves their JWKS over HTTP.
type fakeIssuer struct {
	t   *testing.T
	srv *httptest.Server

	mu      sync.Mutex
	keys    map[string]*mldsa.PrivateKey // the published keys
	down    bool
	fetches int
}

func newFakeIssuer(t *testing.T) *fakeIssuer {
	f := &fakeIssuer{t: t, keys: map[string]*mldsa.PrivateKey{}}
	f.publish("k1", genKey(t))
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.fetches++
		if f.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		type jwk struct {
			Kty string `json:"kty"`
			Alg string `json:"alg"`
			Use string `json:"use"`
			Kid string `json:"kid"`
			Pub string `json:"pub"`
		}
		set := struct {
			Keys []jwk `json:"keys"`
		}{}
		for kid, k := range f.keys {
			set.Keys = append(set.Keys, jwk{"AKP", "ML-DSA-44", "sig", kid, base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes())})
		}
		json.NewEncoder(w).Encode(set)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func genKey(t *testing.T) *mldsa.PrivateKey {
	k, err := mldsa.GenerateKey(mldsa.MLDSA44())
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func (f *fakeIssuer) publish(kid string, k *mldsa.PrivateKey) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys[kid] = k
}

func (f *fakeIssuer) key(kid string) *mldsa.PrivateKey {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.keys[kid]
}

func (f *fakeIssuer) fetchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetches
}

// claims are valid claims for the audience magi that expire at exp.
func lcClaims(sub, scope string, exp time.Time) map[string]any {
	return map[string]any{"iss": lcIssuer, "aud": "magi", "sub": sub, "scope": scope,
		"exp": exp.Unix(), "iat": exp.Add(-5 * time.Minute).Unix(), "sid": "s1", "name": "Alice"}
}

// signJWS signs header and claims with key. A nil key gives an empty
// signature.
func signJWS(t *testing.T, header, claims map[string]any, key *mldsa.PrivateKey) string {
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	signed := enc(header) + "." + enc(claims)
	var sig []byte
	if key != nil {
		var err error
		if sig, err = key.Sign(nil, []byte(signed), nil); err != nil {
			t.Fatal(err)
		}
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func atHeader(kid string) map[string]any {
	return map[string]any{"alg": "ML-DSA-44", "typ": "at+jwt", "kid": kid}
}

// token signs claims with the published key k1.
func (f *fakeIssuer) token(claims map[string]any) string {
	return signJWS(f.t, atHeader("k1"), claims, f.key("k1"))
}

// magi1Verifier gives a Verifier with one magi1 key and the linkchain
// verifier of f, both on the clock now.
func magi1Verifier(t *testing.T, f *fakeIssuer, now *time.Time) (*Verifier, *Issuer) {
	kf, err := GenerateKeyFile("magi-test")
	if err != nil {
		t.Fatal(err)
	}
	priv, _ := base64.StdEncoding.DecodeString(kf.PrivateKey)
	pub, _ := base64.StdEncoding.DecodeString(kf.PublicKey)
	clock := func() time.Time { return *now }
	lc, err := NewLinkchain(lcIssuer, "magi", "ML-DSA-44", f.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	lc.Now = clock
	v := &Verifier{Issuer: kf.Issuer, Keys: map[string]ed25519.PublicKey{kf.KeyID: pub}, Linkchain: lc, Now: clock}
	return v, &Issuer{Name: kf.Issuer, KeyID: kf.KeyID, Key: priv, Now: clock}
}

func TestLinkchainAccept(t *testing.T) {
	f := newFakeIssuer(t)
	now := time.Now()
	v, _ := magi1Verifier(t, f, &now)
	exp := now.Add(time.Minute)
	tok := f.token(lcClaims("user:alice@example.local", "models:* workflow:decide", exp))
	p, err := v.Verify(tok)
	if err != nil {
		t.Fatal(err)
	}
	if p.Subject != "user:alice@example.local" || p.Kind != KindUser || p.Expires != exp.Unix() || p.Token != tok ||
		p.Name != "Alice" || p.Issuer != lcIssuer || p.KeyID != "k1" {
		t.Fatalf("principal: %+v", p)
	}
	if strings.Join(p.Scopes, " ") != "models:* workflow:decide" || !p.Has("models:admin") || !p.Has("workflow:decide") || p.Has("artifacts:read") {
		t.Fatalf("scopes: %v", p.Scopes)
	}

	for _, sub := range []string{"service:magi", "machine:box"} {
		p, err := v.Verify(f.token(lcClaims(sub, "", exp)))
		if err != nil || p.Kind != sub[:strings.IndexByte(sub, ':')] || len(p.Scopes) != 0 {
			t.Fatalf("subject %s: %+v %v", sub, p, err)
		}
	}
	// aud can be an array.
	c := lcClaims("user:alice@example.local", "", exp)
	c["aud"] = []string{"other", "magi"}
	if _, err := v.Verify(f.token(c)); err != nil {
		t.Fatalf("aud array: %v", err)
	}
	// The JWKS is read once for all these tokens.
	if n := f.fetchCount(); n != 1 {
		t.Fatalf("JWKS fetches: %d", n)
	}
}

func TestLinkchainRefuse(t *testing.T) {
	f := newFakeIssuer(t)
	now := time.Now()
	v, magi1 := magi1Verifier(t, f, &now)
	exp := now.Add(time.Minute)
	valid := func() map[string]any { return lcClaims("user:alice@example.local", "models:*", exp) }
	with := func(k string, val any) map[string]any {
		c := valid()
		if val == nil {
			delete(c, k)
		} else {
			c[k] = val
		}
		return c
	}
	// A magi1 signature (Ed25519) over a JWT with the linkchain header.
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	body, _ := json.Marshal(valid())
	signed := enc(`{"alg":"ML-DSA-44","typ":"at+jwt","kid":"`+magi1.KeyID+`"}`) + "." + base64.RawURLEncoding.EncodeToString(body)
	magi1Signed := signed + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(magi1.Key, []byte(signed)))
	magi1Tok, err := magi1.Issue(Principal{Subject: "user:alice@example.local", Kind: KindUser}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	for name, c := range map[string]struct {
		tok  string
		want error
	}{
		"wrong audience":        {f.token(with("aud", "other")), ErrInvalid},
		"wrong audience array":  {f.token(with("aud", []string{"other"})), ErrInvalid},
		"no audience":           {f.token(with("aud", nil)), ErrInvalid},
		"wrong issuer":          {f.token(with("iss", "https://other.example.local")), ErrInvalid},
		"expired":               {f.token(with("exp", now.Add(-time.Second).Unix())), ErrExpired},
		"no expiry":             {f.token(with("exp", nil)), ErrInvalid},
		"not valid yet":         {f.token(with("nbf", now.Add(time.Hour).Unix())), ErrInvalid},
		"no subject":            {f.token(with("sub", nil)), ErrInvalid},
		"subject without kind":  {f.token(with("sub", "alice")), ErrInvalid},
		"other key":             {signJWS(t, atHeader("k1"), valid(), genKey(t)), ErrInvalid},
		"unknown key":           {signJWS(t, atHeader("k9"), valid(), genKey(t)), ErrInvalid},
		"alg none":              {signJWS(t, map[string]any{"alg": "none", "typ": "at+jwt", "kid": "k1"}, valid(), nil), ErrInvalid},
		"magi1 signature":       {magi1Signed, ErrInvalid},
		"crit header":           {signJWS(t, map[string]any{"alg": "ML-DSA-44", "typ": "at+jwt", "kid": "k1", "crit": []string{"x"}}, valid(), f.key("k1")), ErrInvalid},
		"changed claims":        {strings.Join([]string{strings.Split(f.token(valid()), ".")[0], strings.Split(f.token(with("scope", "*")), ".")[1], strings.Split(f.token(valid()), ".")[2]}, "."), ErrInvalid},
		"magi1 token unchanged": {magi1Tok, nil},
	} {
		if _, err := v.Verify(c.tok); err != c.want {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}

	// Linkchain off: a valid linkchain token is invalid.
	v.Linkchain = nil
	if _, err := v.Verify(f.token(valid())); err != ErrInvalid {
		t.Fatalf("linkchain off: %v", err)
	}
}

// A linkchain token goes to the linkchain verifier only, also when it
// fails there.
func TestLinkchainNoFallback(t *testing.T) {
	now := time.Now()
	f := newFakeIssuer(t)
	v, _ := magi1Verifier(t, f, &now)
	calls := 0
	inner := v.Linkchain
	v.Linkchain = linkchainFunc(func(tok string) (Principal, error) {
		calls++
		return inner.Verify(tok)
	})
	bad := signJWS(t, atHeader("k1"), lcClaims("user:alice@example.local", "", now.Add(time.Minute)), genKey(t))
	if _, err := v.Verify(bad); err != ErrInvalid || calls != 1 {
		t.Fatalf("bad linkchain token: %v, calls %d", err, calls)
	}
	// alg none is not a linkchain token: the magi1 verifier refuses it.
	none := signJWS(t, map[string]any{"alg": "none", "typ": "at+jwt"}, lcClaims("user:alice@example.local", "", now.Add(time.Minute)), nil)
	if _, err := v.Verify(none); err != ErrInvalid || calls != 1 {
		t.Fatalf("alg none: %v, calls %d", err, calls)
	}
}

type linkchainFunc func(string) (Principal, error)

func (f linkchainFunc) Verify(tok string) (Principal, error) { return f(tok) }

// The issuer rotates its key: a token of a new key ID reads the JWKS
// again, but not more than once in jwksMinRefetch.
func TestLinkchainKeyRotation(t *testing.T) {
	f := newFakeIssuer(t)
	now := time.Now()
	v, _ := magi1Verifier(t, f, &now)
	c := func() map[string]any { return lcClaims("user:alice@example.local", "", now.Add(time.Minute)) }
	if _, err := v.Verify(f.token(c())); err != nil || f.fetchCount() != 1 {
		t.Fatalf("first token: %v, fetches %d", err, f.fetchCount())
	}
	k2 := genKey(t)
	f.publish("k2", k2)
	now = now.Add(time.Second)
	if _, err := v.Verify(signJWS(t, atHeader("k2"), c(), k2)); err != ErrInvalid || f.fetchCount() != 1 {
		t.Fatalf("new key within the refetch interval: %v, fetches %d", err, f.fetchCount())
	}
	now = now.Add(jwksMinRefetch)
	if _, err := v.Verify(signJWS(t, atHeader("k2"), c(), k2)); err != nil || f.fetchCount() != 2 {
		t.Fatalf("new key: %v, fetches %d", err, f.fetchCount())
	}

	// The issuer is down after the cache is old: the known keys stay in
	// use, and the reads are limited.
	f.mu.Lock()
	f.down = true
	f.mu.Unlock()
	now = now.Add(jwksMaxAge)
	for range 3 {
		if _, err := v.Verify(f.token(c())); err != nil {
			t.Fatalf("issuer down, known key: %v", err)
		}
	}
	if n := f.fetchCount(); n != 3 {
		t.Fatalf("fetches while down: %d", n)
	}
}

// The JWKS is not reachable at the first token: the token is invalid.
func TestLinkchainIssuerDown(t *testing.T) {
	f := newFakeIssuer(t)
	f.down = true
	now := time.Now()
	v, _ := magi1Verifier(t, f, &now)
	if _, err := v.Verify(f.token(lcClaims("user:alice@example.local", "", now.Add(time.Minute)))); err != ErrInvalid {
		t.Fatalf("issuer down: %v", err)
	}
}

func TestNewLinkchainConfig(t *testing.T) {
	for _, c := range [][4]string{
		{"", "magi", "ML-DSA-44", "https://linkchain.example.local/jwks.json"},
		{lcIssuer, "", "ML-DSA-44", "https://linkchain.example.local/jwks.json"},
		{lcIssuer, "magi", "EdDSA", "https://linkchain.example.local/jwks.json"},
		{lcIssuer, "magi", "ML-DSA-44", "linkchain.example.local/jwks.json"},
		{lcIssuer, "magi", "ML-DSA-44", "file:///etc/jwks.json"},
	} {
		if _, err := NewLinkchain(c[0], c[1], c[2], c[3]); err == nil {
			t.Errorf("NewLinkchain%q: no error", c)
		}
	}
}

func TestLoadVerifierLinkchainEnv(t *testing.T) {
	kf, err := GenerateKeyFile("magi-test")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "issuer.json")
	b, _ := json.Marshal(kf)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvLinkchainIssuer, "")
	t.Setenv(EnvLinkchainJWKS, "")
	if v, err := LoadVerifier(path); err != nil || v.Linkchain != nil || v.Issuer != "magi-test" {
		t.Fatalf("both empty: %+v %v", v, err)
	}
	for _, c := range [][2]string{{lcIssuer, ""}, {"", lcIssuer + "/jwks.json"}} {
		t.Setenv(EnvLinkchainIssuer, c[0])
		t.Setenv(EnvLinkchainJWKS, c[1])
		_, err := LoadVerifier(path)
		if err == nil || !strings.Contains(err.Error(), EnvLinkchainIssuer) || !strings.Contains(err.Error(), EnvLinkchainJWKS) {
			t.Fatalf("one of two set %q: %v", c, err)
		}
	}
	t.Setenv(EnvLinkchainIssuer, lcIssuer)
	t.Setenv(EnvLinkchainJWKS, "not a URL")
	if _, err := LoadVerifier(path); err == nil || !strings.Contains(err.Error(), EnvLinkchainJWKS) {
		t.Fatalf("bad JWKS URL: %v", err)
	}

	// Both set: the verifier accepts the tokens of the issuer for the
	// audience magi.
	f := newFakeIssuer(t)
	t.Setenv(EnvLinkchainJWKS, f.srv.URL)
	v, err := LoadVerifier(path)
	if err != nil || v.Linkchain == nil {
		t.Fatalf("both set: %+v %v", v, err)
	}
	p, err := v.Verify(f.token(lcClaims("machine:box", "speech:read", time.Now().Add(time.Minute))))
	if err != nil || p.Subject != "machine:box" || p.Kind != KindMachine || !p.Has("speech:read") {
		t.Fatalf("token: %+v %v", p, err)
	}
	c := lcClaims("machine:box", "", time.Now().Add(time.Minute))
	c["aud"] = "linkchain"
	if _, err := v.Verify(f.token(c)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("other audience: %v", err)
	}
}
