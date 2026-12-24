// Command gen writes lib/authn-rs/testdata/authn-vector.json: linkchain
// access tokens of the audience magi, signed with a fixed ML-DSA-44 test
// key, and the JWKS of that key. The Rust tests verify them. The vector
// also has a magi1 token of the removed format, which each verifier must
// refuse.
//
//	cd primitives/release/testdata/gen && GOWORK=off go run . > ../../../../lib/authn-rs/testdata/authn-vector.json
package main

import (
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	issuer = "https://linkchain.example.local"
	// now is more than the leeway of 60 s after the end of "expired".
	now    = 1790000200
	issued = 1790000000
)

var b64 = base64.RawURLEncoding

func main() {
	seed := make([]byte, mldsa.PrivateKeySize)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	sk, err := mldsa.NewPrivateKey(mldsa.MLDSA44(), seed)
	if err != nil {
		panic(err)
	}
	pub := b64.EncodeToString(sk.PublicKey().Bytes())
	// The kid is the RFC 7638 thumbprint, as linkchain gives it.
	sum := sha256.Sum256([]byte(`{"alg":"ML-DSA-44","kty":"AKP","pub":"` + pub + `"}`))
	kid := b64.EncodeToString(sum[:])
	n := 0
	issue := func(sub string, scopes []string, ttl time.Duration) string {
		n++
		head, _ := json.Marshal(map[string]any{"alg": "ML-DSA-44", "typ": "at+jwt", "kid": kid})
		body, _ := json.Marshal(map[string]any{"iss": issuer, "aud": "magi", "client_id": "magi", "sub": sub,
			"scope": strings.Join(scopes, " "), "iat": issued, "exp": issued + int64(ttl/time.Second), "jti": fmt.Sprintf("vector-%d", n)})
		signed := b64.EncodeToString(head) + "." + b64.EncodeToString(body)
		sig, err := sk.Sign(nil, []byte(signed), nil)
		if err != nil {
			panic(err)
		}
		return signed + "." + b64.EncodeToString(sig)
	}
	long := 100 * 365 * 24 * time.Hour
	out := map[string]any{
		"issuer": issuer,
		"jwks": map[string]any{"keys": []any{map[string]any{
			"kty": "AKP", "alg": "ML-DSA-44", "use": "sig", "pub": pub, "kid": kid}}},
		"now":      now,
		"operator": issue("service:magi", []string{"release:operate"}, long),
		"reader":   issue("user:ana@example.local", []string{"release:read"}, long),
		"wildcard": issue("user:root@example.local", []string{"*"}, long),
		"noscope":  issue("user:bob@example.local", nil, long),
		"expired":  issue("service:magi", []string{"release:operate"}, time.Minute),
		"magi1":    magi1(),
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.Encode(out)
}

// magi1 is a validly signed token of the removed magi1 format, for the
// tests that each verifier refuses it.
func magi1() string {
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	body, _ := json.Marshal(map[string]any{"sub": "service:magi", "kind": "service", "scopes": []string{"release:operate"},
		"iss": "magi.example.local", "kid": "test-kid-1", "iat": issued, "exp": issued + 100*365*24*3600})
	signed := "magi1." + b64.EncodeToString(body)
	return signed + "." + b64.EncodeToString(ed25519.Sign(priv, []byte(signed)))
}
