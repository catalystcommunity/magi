package authn

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIssueVerify(t *testing.T) {
	kf, err := GenerateKeyFile("magi-test")
	if err != nil {
		t.Fatal(err)
	}
	priv, _ := base64.StdEncoding.DecodeString(kf.PrivateKey)
	pub, _ := base64.StdEncoding.DecodeString(kf.PublicKey)
	now := time.Unix(1000, 0)
	iss := &Issuer{Name: kf.Issuer, KeyID: kf.KeyID, Key: priv, Now: func() time.Time { return now }}
	v := &Verifier{Issuer: kf.Issuer, Keys: map[string]ed25519.PublicKey{kf.KeyID: pub}, Now: func() time.Time { return now }}
	tok, err := iss.Issue(Principal{Subject: "service:apprentice", Kind: KindService, Scopes: []string{"workflow:*"}}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	p, err := v.Verify(tok)
	if err != nil || p.Subject != "service:apprentice" || !p.Has("workflow:decide") || p.Has("artifacts:read") {
		t.Fatalf("verify: %+v %v", p, err)
	}
	// Change one character in the middle of the signature. (A change of
	// the last characters can keep the same bytes.)
	i := strings.LastIndexByte(tok, '.') + 20
	c := byte('A')
	if tok[i] == 'A' {
		c = 'B'
	}
	if _, err := v.Verify(tok[:i] + string(c) + tok[i+1:]); err == nil {
		t.Fatal("tampered token accepted")
	}
	// Other spellings of the same signature (the unused low bits of the
	// last character) are refused.
	last := tok[len(tok)-1]
	for _, alt := range "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_" {
		if byte(alt) == last {
			continue
		}
		if _, err := v.Verify(tok[:len(tok)-1] + string(alt)); err == nil {
			t.Fatalf("token with last character %q accepted", alt)
		}
	}
	v.Now = func() time.Time { return now.Add(2 * time.Minute) }
	if _, err := v.Verify(tok); err != ErrExpired {
		t.Fatalf("expiry: %v", err)
	}
}

// stubLinkchain stands in for the linkchain verifier: it accepts only the
// token that it knows and counts its calls.
type stubLinkchain struct {
	token string
	p     Principal
	err   error
	calls int
}

func (s *stubLinkchain) Verify(token string) (Principal, error) {
	s.calls++
	if token != s.token {
		return Principal{}, s.err
	}
	return s.p, nil
}

func jwt(header, payload string) string {
	enc := base64.RawURLEncoding.EncodeToString
	return enc([]byte(header)) + "." + enc([]byte(payload)) + "." + enc([]byte("signature"))
}

func TestIsLinkchain(t *testing.T) {
	for tok, want := range map[string]bool{
		jwt(`{"alg":"ML-DSA-44","typ":"at+jwt","kid":"k1"}`, `{}`): true,
		jwt(`{"alg":"none","typ":"at+jwt"}`, `{}`):                 false,
		jwt(`{"alg":"EdDSA","typ":"at+jwt"}`, `{}`):                false,
		jwt(`{"alg":"ML-DSA-44","typ":"JWT"}`, `{}`):               false,
		jwt(`{"alg":"ML-DSA-44"}`, `{}`):                           false,
		"magi1.e30.c2ln":                                           false,
		"":                                                         false,
	} {
		if got := IsLinkchain(tok); got != want {
			t.Errorf("IsLinkchain(%q) = %v, want %v", tok, got, want)
		}
	}
}

func TestVerifyLinkchain(t *testing.T) {
	now := time.Unix(1000, 0)
	tok := jwt(`{"alg":"ML-DSA-44","typ":"at+jwt"}`, `{"sub":"user:alice@example.local"}`)
	lc := &stubLinkchain{token: tok, err: errors.New("bad signature"),
		p: Principal{Subject: "user:alice@example.local", Name: "Alice", Scopes: []string{"models:*"}, Expires: now.Unix() + 60}}
	v := &Verifier{Issuer: "magi-test", Keys: map[string]ed25519.PublicKey{}, Linkchain: lc, Now: func() time.Time { return now }}
	p, err := v.Verify(tok)
	if err != nil || p.Subject != "user:alice@example.local" || p.Kind != KindUser || p.Token != tok || p.Name != "Alice" ||
		!p.Has("models:admin") || p.Has("artifacts:read") || p.Expires != now.Unix()+60 {
		t.Fatalf("verify: %+v %v", p, err)
	}

	// A token that the linkchain verifier refuses is invalid; it is not
	// tried as a magi1 token.
	other := jwt(`{"alg":"ML-DSA-44","typ":"at+jwt"}`, `{"sub":"user:mallory@example.local"}`)
	if _, err := v.Verify(other); err != ErrInvalid || lc.calls != 2 {
		t.Fatalf("refused token: %v, calls %d", err, lc.calls)
	}
	// alg none goes to the magi1 verifier, which refuses it.
	if _, err := v.Verify(jwt(`{"alg":"none","typ":"at+jwt"}`, `{"sub":"user:alice@example.local"}`)); err != ErrInvalid || lc.calls != 2 {
		t.Fatalf("alg none: %v, calls %d", err, lc.calls)
	}

	for _, sub := range []string{"service:magi", "machine:box"} {
		lc.p.Subject = sub
		if p, err := v.Verify(tok); err != nil || p.Kind != sub[:strings.IndexByte(sub, ':')] {
			t.Fatalf("subject %s: %+v %v", sub, p, err)
		}
	}
	lc.p.Subject = "alice"
	if _, err := v.Verify(tok); err != ErrInvalid {
		t.Fatalf("subject without kind: %v", err)
	}
	lc.p.Subject = "user:alice@example.local"
	v.Now = func() time.Time { return now.Add(2 * time.Minute) }
	if _, err := v.Verify(tok); err != ErrExpired {
		t.Fatalf("expiry: %v", err)
	}
	lc.err = fmt.Errorf("linkchain: %w", ErrExpired)
	if _, err := v.Verify(other); err != ErrExpired {
		t.Fatalf("expired by linkchain: %v", err)
	}

	// Linkchain off: a linkchain token is invalid.
	v.Linkchain = nil
	if _, err := v.Verify(tok); err != ErrInvalid {
		t.Fatalf("linkchain off: %v", err)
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
	for _, c := range [][2]string{{"https://linkchain.example.local", ""}, {"", "https://linkchain.example.local/jwks.json"}} {
		t.Setenv(EnvLinkchainIssuer, c[0])
		t.Setenv(EnvLinkchainJWKS, c[1])
		_, err := LoadVerifier(path)
		if err == nil || !strings.Contains(err.Error(), EnvLinkchainIssuer) || !strings.Contains(err.Error(), EnvLinkchainJWKS) {
			t.Fatalf("one of two set %q: %v", c, err)
		}
	}
	// This build has no linkchain verifier, so both set must not start
	// a service that silently refuses linkchain tokens.
	t.Setenv(EnvLinkchainIssuer, "https://linkchain.example.local")
	t.Setenv(EnvLinkchainJWKS, "https://linkchain.example.local/jwks.json")
	if _, err := LoadVerifier(path); err == nil {
		t.Fatal("both set: started without a linkchain verifier")
	}
}
