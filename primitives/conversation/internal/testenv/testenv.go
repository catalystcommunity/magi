// Package testenv gives tests a disposable database and test tokens.
package testenv

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/authntest"
	"github.com/jackc/pgx/v5"
)

// Database creates a uniquely named database and returns its URL. The
// database is dropped when the test ends. The test is skipped when
// MAGI_TEST_DATABASE_URL is not set.
//
// The URL connects as a new role that owns the database and is not a
// superuser, as in production. A superuser would skip row-level security.
func Database(t testing.TB) string {
	t.Helper()
	base := os.Getenv("MAGI_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("MAGI_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	b := make([]byte, 6)
	rand.Read(b)
	name := "magi_test_" + hex.EncodeToString(b)
	pw := make([]byte, 12)
	rand.Read(pw)
	password := hex.EncodeToString(pw)
	for _, q := range []string{
		"CREATE ROLE " + name + " LOGIN NOSUPERUSER NOBYPASSRLS PASSWORD '" + password + "'",
		"CREATE DATABASE " + name + " OWNER " + name,
	} {
		if _, err := admin.Exec(ctx, q); err != nil {
			admin.Close(ctx)
			t.Fatalf("create test database: %v", err)
		}
	}
	t.Cleanup(func() {
		admin.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		admin.Exec(ctx, "DROP ROLE IF EXISTS "+name)
		admin.Close(ctx)
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	u.User = url.UserPassword(name, password)
	return u.String()
}

// Keys is a test token issuer: a fake linkchain that signs linkchain
// access tokens (lib/authn/authntest).
type Keys struct {
	Issuer *authntest.Issuer
}

// NewKeys starts a new fake issuer.
func NewKeys(t testing.TB) Keys {
	t.Helper()
	return Keys{Issuer: authntest.New(t)}
}

// Verifier gives a verifier of the tokens of the issuer.
func (k Keys) Verifier(t testing.TB) *authn.Verifier {
	t.Helper()
	return k.Issuer.Verifier(t)
}

// Token issues a token of one hour for subject with scopes. The kind of
// the subject (user:, service:, runner:, ...) gives the kind of the
// principal.
func (k Keys) Token(t testing.TB, subject string, scopes ...string) string {
	t.Helper()
	return k.Issuer.Token(t, subject, scopes...)
}
