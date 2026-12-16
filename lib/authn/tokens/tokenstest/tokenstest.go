// Package tokenstest is a fake linkchain for the tests of the programs that
// get their tokens through lib/authn/tokens. It answers the operation
// TokenService/exchange of linkchain with the generated codec of the
// linkchain contract, as tokensource calls it. It does not sign the
// tokens: tokensource does not check a signature, linkchain does. It also
// answers the legacy renewal of a magi1 token of a machine (Magi1): an
// exchange of the magi1 token for a credential.
package tokenstest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/catalystcommunity/linkchain/api"
	"github.com/catalystcommunity/linkchain/tokensource"
)

// Linkchain is a fake linkchain over HTTP on the loopback address.
type Linkchain struct {
	URL string
	// Subject is the subject of the credentials and tokens, for example
	// "service:magi" or "runner:r1".
	Subject string
	// Renews: the credential renews (a machine). False: linkchain refuses
	// the renewal with 403 (a service credential).
	Renews bool
	// TokenLife is the life of a token of an audience (default 1 hour),
	// and CredentialLife the life of a renewed credential (default 30
	// days).
	TokenLife, CredentialLife time.Duration
	// Scope is the scope claim of the audience tokens.
	Scope string
	// Now is the clock of the fake (default time.Now).
	Now func() time.Time

	mu       sync.Mutex
	valid    map[string]bool // the credentials that linkchain accepts
	magi1    map[string]bool // the magi1 tokens that the legacy renewal accepts
	issued   []string        // the audience tokens, in their order
	renewals int
	legacy   int // the legacy renewals
}

// Start starts a fake linkchain for subject. It stops at the end of t.
func Start(t testing.TB, subject string, renews bool) *Linkchain {
	t.Helper()
	l := &Linkchain{Subject: subject, Renews: renews, valid: map[string]bool{}, magi1: map[string]bool{}}
	hs := httptest.NewServer(http.HandlerFunc(l.serve))
	t.Cleanup(hs.Close)
	l.URL = hs.URL
	return l
}

func (l *Linkchain) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

func (l *Linkchain) life(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// token gives a token in the form of a linkchain JWT (header, claims,
// signature) with an unsigned signature part.
func token(claims map[string]any) string {
	b, _ := json.Marshal(claims)
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"ML-DSA-44","typ":"at+jwt"}`))
	return head + "." + base64.RawURLEncoding.EncodeToString(b) + ".c2ln"
}

// Credential mints a credential of the subject that linkchain accepts,
// issued at iat and valid until exp, as an admin mints one.
func (l *Linkchain) Credential(iat, exp time.Time) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.credential(iat, exp)
}

func (l *Linkchain) credential(iat, exp time.Time) string {
	tok := token(map[string]any{"iss": l.URL, "sub": l.Subject, "aud": tokensource.Audience,
		"iat": iat.Unix(), "exp": exp.Unix(), "jti": fmt.Sprint(len(l.valid) + 1)})
	l.valid[tok] = true
	return tok
}

// Magi1 gives a magi1 token of the subject, issued at iat and valid until
// exp, that the legacy renewal of the fake accepts. The legacy renewal
// needs Renews, as the renewal of a credential. The fake does not
// check the signature: the real linkchain checks it with the issuer keys
// of Magi.
func (l *Linkchain) Magi1(iat, exp time.Time) string {
	b, _ := json.Marshal(map[string]any{"sub": l.Subject, "kind": "service", "iss": "magi", "kid": "magi-test",
		"iat": iat.Unix(), "exp": exp.Unix()})
	tok := "magi1." + base64.RawURLEncoding.EncodeToString(b) + ".c2ln"
	l.mu.Lock()
	defer l.mu.Unlock()
	l.magi1[tok] = true
	return tok
}

// WriteCredential mints a credential (Credential) and writes it to a new
// file of mode 600 in a new directory. It gives the path.
func (l *Linkchain) WriteCredential(t testing.TB, iat, exp time.Time) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(path, []byte(l.Credential(iat, exp)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// WaitRewritten waits until the file at path holds other content than old,
// and gives the new content. It fails t after 5 seconds. The fake counts a
// renewal (Renewals) when it answers, before tokensource writes the file,
// so a test of the file waits for the file and not for the count.
func WaitRewritten(t testing.TB, path, old string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		b, err := os.ReadFile(path)
		if err == nil && string(b) != old {
			return string(b)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the credential file %s was not rewritten (%v)", path, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Issued gives the audience tokens that the fake issued, in their order.
func (l *Linkchain) Issued() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.issued...)
}

// Renewals gives the number of renewed credentials.
func (l *Linkchain) Renewals() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.renewals
}

// LegacyRenewals gives the number of magi1 tokens that the legacy renewal
// changed into a credential.
func (l *Linkchain) LegacyRenewals() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.legacy
}

func (l *Linkchain) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/rpc/TokenService/exchange" {
		fail(w, http.StatusNotFound, "not_found: "+r.Method+" "+r.URL.Path)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	req, err := api.DecodeExchangeRequest(body)
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	legacy := l.magi1[req.SubjectToken]
	if req.SubjectTokenType != tokensource.CredentialType || !(l.valid[req.SubjectToken] || legacy) {
		fail(w, http.StatusUnauthorized, "invalid_token: the credential is not valid")
		return
	}
	if legacy && req.Audience != tokensource.Audience {
		fail(w, http.StatusUnauthorized, "invalid_token: a magi1 token gives only a credential")
		return
	}
	now := l.now()
	var resp api.ExchangeResponse
	if req.Audience == tokensource.Audience {
		if !l.Renews {
			fail(w, http.StatusForbidden, "subject_not_permitted: a service credential does not renew")
			return
		}
		exp := now.Add(l.life(l.CredentialLife, 30*24*time.Hour))
		resp = api.ExchangeResponse{Token: l.credential(now, exp), Audience: req.Audience, Subject: l.Subject,
			Scope: []string{}, ExpiresMs: uint64(exp.UnixMilli())}
		if legacy {
			l.legacy++
		} else {
			l.renewals++
		}
	} else {
		exp := now.Add(l.life(l.TokenLife, time.Hour))
		tok := token(map[string]any{"iss": l.URL, "sub": l.Subject, "aud": req.Audience, "scope": l.Scope,
			"iat": now.Unix(), "exp": exp.Unix(), "jti": fmt.Sprintf("t%d", len(l.issued)+1)})
		l.issued = append(l.issued, tok)
		resp = api.ExchangeResponse{Token: tok, Audience: req.Audience, Subject: l.Subject,
			Scope: strings.Fields(l.Scope), ExpiresMs: uint64(exp.UnixMilli())}
		if resp.Scope == nil {
			resp.Scope = []string{}
		}
	}
	b, err := api.EncodeExchangeResponse(resp)
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/cbor")
	w.Write(b)
}

// fail answers with the JSON error body of linkchain.
func fail(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"code": status, "message": msg})
}
