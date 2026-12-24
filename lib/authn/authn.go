// Package authn verifies the bearer tokens of Magi: linkchain access
// tokens, a JWT with the header alg ML-DSA-44 and typ at+jwt for the
// audience magi, verified by github.com/catalystcommunity/linkchain/verify.
// Authentication only establishes who the caller is. Each service decides
// what the caller can do.
package authn

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/catalystcommunity/linkchain/verify"
)

var (
	ErrInvalid = errors.New("invalid token")
	ErrExpired = errors.New("token expired")
)

// Kinds of principal.
const (
	KindUser    = "user"
	KindService = "service"
)

// linkchainKinds gives the Kind of each subject kind of linkchain (design,
// section 3.1). A runner or an inference host is a machine, not a person,
// so it has KindService. A bridge is a program that connects an outside
// system, so it also has KindService.
var linkchainKinds = map[string]string{
	"user":      KindUser,
	"service":   KindService,
	"runner":    KindService,
	"inference": KindService,
	"bridge":    KindService,
}

// Environment variables of the linkchain verifier. LoadVerifier needs both.
const (
	EnvLinkchainIssuer = "MAGI_LINKCHAIN_ISSUER"
	EnvLinkchainJWKS   = "MAGI_LINKCHAIN_JWKS"
)

// Principal is an authenticated caller.
type Principal struct {
	Subject string `json:"sub"`
	// Name is a display name for a user. It is not an identifier.
	Name    string   `json:"name,omitempty"`
	Kind    string   `json:"kind"`
	Scopes  []string `json:"scopes,omitempty"`
	Issuer  string   `json:"iss"`
	Expires int64    `json:"exp"`
	// SID is the linkchain session of a person.
	SID string `json:"-"`
	// Token is the raw token.
	Token string `json:"-"`
}

// Has reports whether the principal holds scope. "*" holds every scope.
// "name:*" holds every scope that starts with "name:".
func (p Principal) Has(scope string) bool {
	for _, s := range p.Scopes {
		if s == "*" || s == scope {
			return true
		}
		if strings.HasSuffix(s, ":*") && strings.HasPrefix(scope, strings.TrimSuffix(s, "*")) {
			return true
		}
	}
	return false
}

// LinkchainVerifier verifies a linkchain access token for the audience
// "magi". It returns the subject, the scopes, the expiry, the session and
// the name of the token. An expired token gives an error that wraps
// ErrExpired.
type LinkchainVerifier interface {
	Verify(token string) (Principal, error)
}

// NewLinkchain returns the verifier of linkchain/verify for the tokens of
// issuer for the audience magi, with the ML-DSA-44 keys of the JWKS at
// jwksURL. Magi has no JWT code of its own: the claims, the JWKS and the
// signature checks are the ones that linkchain tests. verify.New reads the
// JWKS at once and fails when it cannot.
func NewLinkchain(issuer, jwksURL string, opts ...verify.Option) (LinkchainVerifier, error) {
	v, err := verify.New(issuer, "magi", verify.MLDSA44, jwksURL, opts...)
	if err != nil {
		return nil, err
	}
	return linkchain{v: v, issuer: issuer}, nil
}

type linkchain struct {
	v      *verify.Verifier
	issuer string
}

func (l linkchain) Verify(token string) (Principal, error) {
	p, err := l.v.Verify(token)
	if errors.Is(err, verify.ErrExpired) {
		return Principal{}, fmt.Errorf("%w: %w", ErrExpired, err)
	}
	if err != nil {
		return Principal{}, err
	}
	return Principal{
		Subject: p.Subject,
		Name:    p.Name,
		Scopes:  p.Scopes,
		Issuer:  l.issuer,
		Expires: p.Expires.Unix(),
		SID:     p.SID,
	}, nil
}

// Verifier checks linkchain access tokens.
type Verifier struct {
	// Linkchain verifies the tokens. Nil: each token is invalid.
	Linkchain LinkchainVerifier
}

// Verify returns the principal of a valid, unexpired linkchain token. Any
// other token, for example a magi1 token of the old issuer, is invalid.
func (v *Verifier) Verify(token string) (Principal, error) {
	if v == nil || v.Linkchain == nil || !IsLinkchain(token) {
		return Principal{}, ErrInvalid
	}
	p, err := v.Linkchain.Verify(token)
	if err != nil {
		if errors.Is(err, ErrExpired) {
			return Principal{}, ErrExpired
		}
		return Principal{}, ErrInvalid
	}
	// The services decide on the kind, so a subject of an unknown kind
	// gets no access at all.
	subKind, name, _ := strings.Cut(p.Subject, ":")
	kind, ok := linkchainKinds[subKind]
	if !ok || name == "" {
		return Principal{}, ErrInvalid
	}
	p.Kind, p.Token = kind, token
	return p, nil
}

// IsLinkchain reports whether the JWT header of token has alg ML-DSA-44
// and typ at+jwt. Verify refuses a token without that header before it
// asks linkchain/verify.
func IsLinkchain(token string) bool {
	head, _, ok := strings.Cut(token, ".")
	if !ok || len(token) > 16384 {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(head)
	if err != nil {
		return false
	}
	var h struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}
	return json.Unmarshal(b, &h) == nil && h.Alg == "ML-DSA-44" && h.Typ == "at+jwt"
}

type ctxKey struct{}

// With returns a context that carries p.
func With(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// From returns the principal in ctx.
func From(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}

// LoadVerifier gives the verifier of the linkchain tokens of
// MAGI_LINKCHAIN_ISSUER with the JWKS at MAGI_LINKCHAIN_JWKS. The two
// variables are required: a service without them accepts no token, so it
// does not start.
func LoadVerifier() (*Verifier, error) {
	issuer, jwks := os.Getenv(EnvLinkchainIssuer), os.Getenv(EnvLinkchainJWKS)
	if issuer == "" || jwks == "" {
		return nil, fmt.Errorf("linkchain tokens: %s and %s are required (%s=%q, %s=%q)",
			EnvLinkchainIssuer, EnvLinkchainJWKS, EnvLinkchainIssuer, issuer, EnvLinkchainJWKS, jwks)
	}
	lc, err := NewLinkchain(issuer, jwks)
	if err != nil {
		return nil, fmt.Errorf("linkchain tokens (%s, %s): %w", EnvLinkchainIssuer, EnvLinkchainJWKS, err)
	}
	return &Verifier{Linkchain: lc}, nil
}
