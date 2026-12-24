package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	rp "github.com/catalystcommunity/linkkeys/sdks/regular-rp/go"
	"github.com/catalystcommunity/magi/lib/authn"
)

// serve needs the linkchain verifier: without MAGI_LINKCHAIN_ISSUER and
// MAGI_LINKCHAIN_JWKS it does not start. It needs no issuer key.
func TestServeNeedsLinkchain(t *testing.T) {
	t.Setenv(authn.EnvLinkchainIssuer, "")
	t.Setenv(authn.EnvLinkchainJWKS, "")
	err := serve([]string{"--public-url", "https://magi.example.local", "--database-url", "postgres://db.example.local/identity"})
	if err == nil || !strings.Contains(err.Error(), "MAGI_LINKCHAIN_ISSUER and MAGI_LINKCHAIN_JWKS are required") {
		t.Fatalf("serve without linkchain: %v", err)
	}
}

// pq-migrate needs no home domain when the keys are post-quantum. With old
// keys and no home domain it fails and leaves the file as it was.
func TestAppKeysPQMigrate(t *testing.T) {
	dir := t.TempDir()
	rt := filepath.Join(dir, "runtime.json")
	// Nothing listens on port 1: a request fails at once.
	os.WriteFile(rt, []byte(`{"rp_domain": "example.local", "tcp_address": "127.0.0.1:1", "fingerprints": ["`+strings.Repeat("ab", 32)+`"], "api_key": "k"}`), 0o600)
	keys := filepath.Join(dir, "keys.json")
	if err := appKeys([]string{"generate", "--file", keys, "--domain", "home.example.local", "--user-id", "magi-app", "--instance-id", "magi-1"}); err != nil {
		t.Fatal(err)
	}
	if err := appKeys([]string{"pq-migrate", "--file", keys, "--linkkeys-runtime", rt}); err != nil {
		t.Fatalf("post-quantum keys: %v", err)
	}

	old := filepath.Join(dir, "old.json")
	const oldFile = `{"application": {"subject_domain": "home.example.local", "subject_user_id": "magi-app", "application_id": "magi"}, "instance_id": "magi-1",
 "keys": [{"key_id": "sign-1", "seed": "AQAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}, {"key_id": "sign-2", "seed": "AgAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}]}`
	os.WriteFile(old, []byte(oldFile), 0o600)
	err := appKeys([]string{"pq-migrate", "--file", old, "--linkkeys-runtime", rt})
	if !rp.ClassicalAcceptedAt(time.Now()) {
		if err == nil || strings.Contains(err.Error(), "run the command again") {
			t.Fatalf("old keys after the sunset: %v", err)
		}
	} else if err == nil || !strings.Contains(err.Error(), "run the command again") {
		t.Fatalf("old keys with no home domain: %v", err)
	}
	if b, _ := os.ReadFile(old); string(b) != oldFile {
		t.Fatal("the failed migration changed the file")
	}
	if err := appKeys([]string{"pq-migrate", "--file", old}); err == nil {
		t.Fatal("pq-migrate with no runtime file")
	}
	if err := appKeys(nil); err == nil || !strings.Contains(err.Error(), "pq-migrate") {
		t.Fatalf("usage: %v", err)
	}
}
