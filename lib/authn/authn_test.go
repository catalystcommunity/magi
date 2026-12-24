package authn

import (
	"encoding/base64"
	"testing"
)

func TestHas(t *testing.T) {
	p := Principal{Scopes: []string{"workflow:*", "artifacts:read"}}
	for scope, want := range map[string]bool{"workflow:decide": true, "artifacts:read": true, "artifacts:write": false, "workflows:x": false} {
		if p.Has(scope) != want {
			t.Errorf("Has(%q) = %v, want %v", scope, !want, want)
		}
	}
	if !(Principal{Scopes: []string{"*"}}).Has("anything:at-all") {
		t.Error("* does not hold every scope")
	}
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
