package authn

import (
	"crypto/mldsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Linkchain verifies linkchain access tokens with the keys of a JWKS. It
// has the form of Verifier in github.com/catalystcommunity/linkchain/verify
// (New(issuer, audience, alg, jwksURL), Verify(token)), so that the
// upstream package can replace it without a change of the callers.
type Linkchain struct {
	issuer, audience, jwksURL string
	params                    mldsa.Parameters
	client                    *http.Client
	// Now is the clock. Nil: time.Now.
	Now func() time.Time

	mu      sync.Mutex
	keys    map[string]*mldsa.PublicKey
	fetched time.Time // the last good read of the JWKS
	tried   time.Time // the last read of the JWKS
}

// The JWKS is read again after jwksMaxAge, and at most once in
// jwksMinRefetch, so that tokens with random key IDs cannot make each
// request a fetch.
const (
	jwksMaxAge     = 5 * time.Minute
	jwksMinRefetch = 10 * time.Second
	jwksMaxBytes   = 1 << 20
	// nbfLeeway allows for a clock of the issuer that is a little ahead.
	nbfLeeway = 30 * time.Second
)

// NewLinkchain returns a verifier of the tokens of issuer for audience.
// The only supported alg is ML-DSA-44. It reads the JWKS at the first
// token, so a service starts when the issuer is not reachable.
func NewLinkchain(issuer, audience, alg, jwksURL string) (*Linkchain, error) {
	if issuer == "" || audience == "" {
		return nil, fmt.Errorf("linkchain verifier: issuer and audience are required")
	}
	if alg != "ML-DSA-44" {
		return nil, fmt.Errorf("linkchain verifier: alg %q is not supported", alg)
	}
	u, err := url.Parse(jwksURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("linkchain verifier: JWKS URL %q is not an http or https URL", jwksURL)
	}
	return &Linkchain{
		issuer: issuer, audience: audience, jwksURL: jwksURL,
		params: mldsa.MLDSA44(),
		client: &http.Client{Timeout: 10 * time.Second},
	}, nil
}

type linkchainHeader struct {
	Alg  string          `json:"alg"`
	Typ  string          `json:"typ"`
	Kid  string          `json:"kid"`
	Crit json.RawMessage `json:"crit"`
}

type linkchainClaims struct {
	Iss   string          `json:"iss"`
	Sub   string          `json:"sub"`
	Aud   json.RawMessage `json:"aud"`
	Exp   *int64          `json:"exp"`
	Nbf   *int64          `json:"nbf"`
	Iat   int64           `json:"iat"`
	Scope string          `json:"scope"`
	SID   string          `json:"sid"`
	Name  string          `json:"name"`
}

// Verify checks the signature, the issuer, the audience and the times of
// token. An expired token gives an error that wraps ErrExpired.
func (l *Linkchain) Verify(token string) (Principal, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return Principal{}, fmt.Errorf("linkchain token: not a JWS")
	}
	dec := base64.RawURLEncoding.Strict()
	hb, err := dec.DecodeString(parts[0])
	if err != nil {
		return Principal{}, fmt.Errorf("linkchain token: header: %w", err)
	}
	var h linkchainHeader
	if err := json.Unmarshal(hb, &h); err != nil {
		return Principal{}, fmt.Errorf("linkchain token: header: %w", err)
	}
	// The alg comes from the configuration, not from the token: a header
	// cannot select a weaker algorithm.
	if h.Alg != l.params.String() || h.Typ != "at+jwt" || h.Kid == "" {
		return Principal{}, fmt.Errorf("linkchain token: header alg %q typ %q kid %q", h.Alg, h.Typ, h.Kid)
	}
	if len(h.Crit) > 0 {
		return Principal{}, fmt.Errorf("linkchain token: crit header is not supported")
	}
	sig, err := dec.DecodeString(parts[2])
	if err != nil || len(sig) != l.params.SignatureSize() {
		return Principal{}, fmt.Errorf("linkchain token: bad signature encoding")
	}
	key, err := l.key(h.Kid)
	if err != nil {
		return Principal{}, err
	}
	if err := mldsa.Verify(key, []byte(parts[0]+"."+parts[1]), sig, nil); err != nil {
		return Principal{}, fmt.Errorf("linkchain token: signature: %w", err)
	}
	cb, err := dec.DecodeString(parts[1])
	if err != nil {
		return Principal{}, fmt.Errorf("linkchain token: claims: %w", err)
	}
	var c linkchainClaims
	if err := json.Unmarshal(cb, &c); err != nil {
		return Principal{}, fmt.Errorf("linkchain token: claims: %w", err)
	}
	if c.Iss != l.issuer {
		return Principal{}, fmt.Errorf("linkchain token: issuer %q", c.Iss)
	}
	if !audienceHas(c.Aud, l.audience) {
		return Principal{}, fmt.Errorf("linkchain token: audience is not %q", l.audience)
	}
	if c.Sub == "" || c.Exp == nil {
		return Principal{}, fmt.Errorf("linkchain token: sub and exp are required")
	}
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}
	t := now()
	if t.Unix() >= *c.Exp {
		return Principal{}, fmt.Errorf("linkchain token: %w", ErrExpired)
	}
	if c.Nbf != nil && t.Add(nbfLeeway).Unix() < *c.Nbf {
		return Principal{}, fmt.Errorf("linkchain token: not valid yet")
	}
	return Principal{
		Subject:  c.Sub,
		Name:     c.Name,
		Scopes:   strings.Fields(c.Scope),
		Issuer:   c.Iss,
		KeyID:    h.Kid,
		IssuedAt: c.Iat,
		Expires:  *c.Exp,
	}, nil
}

// audienceHas reports whether the aud claim, a string or an array of
// strings, contains want.
func audienceHas(raw json.RawMessage, want string) bool {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return one == want
	}
	var many []string
	if json.Unmarshal(raw, &many) != nil {
		return false
	}
	for _, a := range many {
		if a == want {
			return true
		}
	}
	return false
}

// key returns the public key kid. It reads the JWKS when the cache is old,
// or when kid is unknown: the issuer can rotate its keys. It tries a read
// at most once in jwksMinRefetch, also after a failed read.
func (l *Linkchain) key(kid string) (*mldsa.PublicKey, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}
	t := now()
	if k, ok := l.keys[kid]; ok && t.Sub(l.fetched) < jwksMaxAge {
		return k, nil
	}
	var fetchErr error
	if l.tried.IsZero() || t.Sub(l.tried) >= jwksMinRefetch {
		l.tried = t
		keys, err := l.fetch()
		if err == nil {
			l.keys, l.fetched = keys, t
		}
		fetchErr = err
	}
	// After a failed read, the old keys stay in use: a short outage of
	// the issuer does not refuse the tokens of known keys.
	if k, ok := l.keys[kid]; ok {
		return k, nil
	}
	if fetchErr != nil {
		return nil, fetchErr
	}
	return nil, fmt.Errorf("linkchain token: unknown key %q", kid)
}

// fetch reads the JWKS. It keeps only the ML-DSA-44 signing keys (kty AKP).
func (l *Linkchain) fetch() (map[string]*mldsa.PublicKey, error) {
	resp, err := l.client.Get(l.jwksURL)
	if err != nil {
		return nil, fmt.Errorf("linkchain JWKS: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("linkchain JWKS: status %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, jwksMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("linkchain JWKS: %w", err)
	}
	if len(b) > jwksMaxBytes {
		return nil, fmt.Errorf("linkchain JWKS: larger than %d bytes", jwksMaxBytes)
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Alg string `json:"alg"`
			Use string `json:"use"`
			Kid string `json:"kid"`
			Pub string `json:"pub"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(b, &set); err != nil {
		return nil, fmt.Errorf("linkchain JWKS: %w", err)
	}
	keys := map[string]*mldsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "AKP" || k.Alg != l.params.String() || k.Kid == "" || (k.Use != "" && k.Use != "sig") {
			continue
		}
		pub, err := base64.RawURLEncoding.DecodeString(k.Pub)
		if err != nil {
			continue
		}
		pk, err := mldsa.NewPublicKey(l.params, pub)
		if err != nil {
			continue
		}
		keys[k.Kid] = pk
	}
	if len(keys) == 0 {
		return nil, errors.New("linkchain JWKS: no ML-DSA-44 signing keys")
	}
	return keys, nil
}
