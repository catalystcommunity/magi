package server_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/credentials/api"
	"github.com/catalystcommunity/magi/primitives/credentials/internal/testenv"
	"github.com/catalystcommunity/magi/primitives/credentials/server"
	"github.com/catalystcommunity/magi/primitives/credentials/store"
	"github.com/jackc/pgx/v5"
)

const (
	person = "user:019d6ac9-58bf-7303-8a5a-e60fba633239@example.local"
	other  = "user:01a083dc-b31f-7c53-a689-56ea92268809@example.local"
)

func ptr[T any](v T) *T { return &v }

type env struct {
	t    *testing.T
	url  string
	keys testenv.Keys
	svc  *server.Service
}

// serve opens the store on dbURL (this runs the migrations) and serves it
// through the real HTTP transport.
func serve(t *testing.T, dbURL string, keys testenv.Keys, key []byte) env {
	t.Helper()
	db, err := store.Open(context.Background(), dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	svc := &server.Service{DB: db, Key: key}
	s := &rpc.Server{Verifier: keys.Verifier(t)}
	server.Register(s, svc)
	hs := httptest.NewServer(rpc.Mux(s, nil))
	t.Cleanup(hs.Close)
	return env{t: t, url: hs.URL, keys: keys, svc: svc}
}

func newKey() []byte {
	k := make([]byte, 32)
	rand.Read(k)
	return k
}

func setup(t *testing.T) env {
	return serve(t, testenv.Database(t), testenv.NewKeys(t), newKey())
}

func (e env) client(subject string, scopes ...string) *api.CredentialsClient {
	return api.NewCredentialsClient(rpc.NewClient(e.url, rpc.StaticToken(e.keys.Token(e.t, subject, scopes...))))
}

func wantCode(t *testing.T, what string, err error, code int) {
	t.Helper()
	if rpc.CodeOf(err) != code {
		t.Fatalf("%s: error = %v, want code %d", what, err, code)
	}
}

// Each operation through the HTTP transport: encrypted at rest, owner
// rules, the revision check, and the read scope for values.
func TestCredentials(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	user := e.client(person)
	stranger := e.client(other)
	magi := e.client("service:magi", server.ScopeActAs, server.ScopeRead)

	c, err := user.PutCredential(ctx, api.PutCredentialRequest{Owner: person, System: "longhouse", Value: "refresh-1", Label: ptr("CLI session"), ExpectedRevision: ptr(uint64(0))})
	if err != nil || c.Revision != 1 || c.Value != nil || c.Owner != person {
		t.Fatalf("put: %+v %v", c, err)
	}
	if _, err := stranger.PutCredential(ctx, api.PutCredentialRequest{Owner: person, System: "longhouse", Value: "x"}); rpc.CodeOf(err) != 403 {
		t.Fatalf("another user put: %v", err)
	}
	wantCode(t, "a user reads a value", func() error {
		_, err := user.GetCredential(ctx, api.CredentialRef{Owner: person, System: "longhouse"})
		return err
	}(), 403)
	got, err := magi.GetCredential(ctx, api.CredentialRef{Owner: person, System: "longhouse"})
	if err != nil || got.Value == nil || *got.Value != "refresh-1" || got.Label != "CLI session" || got.Revision != 1 {
		t.Fatalf("get: %+v %v", got, err)
	}
	// The value is not in the stored row as plain text.
	row, err := e.svc.DB.Get(ctx, person, "longhouse")
	if err != nil || bytes.Contains(row.ValueEnc, []byte("refresh-1")) {
		t.Fatalf("stored row: %v, plain text in it: %v", err, bytes.Contains(row.ValueEnc, []byte("refresh-1")))
	}
	// A rotation with the old revision after another rotation conflicts.
	if c, err = magi.PutCredential(ctx, api.PutCredentialRequest{Owner: person, System: "longhouse", Value: "refresh-2", ExpectedRevision: ptr(uint64(1))}); err != nil || c.Revision != 2 {
		t.Fatalf("rotate: %+v %v", c, err)
	}
	if _, err = magi.PutCredential(ctx, api.PutCredentialRequest{Owner: person, System: "longhouse", Value: "refresh-x", ExpectedRevision: ptr(uint64(1))}); rpc.CodeOf(err) != 409 {
		t.Fatalf("stale rotate: %v", err)
	}
	if _, err = magi.PutCredential(ctx, api.PutCredentialRequest{Owner: person, System: "longhouse", Value: "refresh-x", ExpectedRevision: ptr(uint64(0))}); rpc.CodeOf(err) != 409 {
		t.Fatalf("create over a row: %v", err)
	}
	got, err = magi.GetCredential(ctx, api.CredentialRef{Owner: person, System: "longhouse"})
	if err != nil || got.Value == nil || *got.Value != "refresh-2" {
		t.Fatalf("value after conflict: %+v %v", got, err)
	}
	// A put replaces the whole credential: the rotation gave no label.
	if got.Label != "" {
		t.Fatalf("label after a put with no label: %q", got.Label)
	}
	list, err := user.ListCredentials(ctx, api.ListCredentialsRequest{})
	if err != nil || len(list.Credentials) != 1 || list.Credentials[0].Value != nil || list.Credentials[0].System != "longhouse" {
		t.Fatalf("list: %+v %v", list, err)
	}
	list, err = magi.ListCredentials(ctx, api.ListCredentialsRequest{Owner: ptr(person)})
	if err != nil || len(list.Credentials) != 1 || list.Credentials[0].Revision != 2 {
		t.Fatalf("list as magi: %+v %v", list, err)
	}
	if _, err := stranger.ForgetCredential(ctx, api.CredentialRef{Owner: person, System: "longhouse"}); rpc.CodeOf(err) != 403 {
		t.Fatalf("another user forget: %v", err)
	}
	if _, err := user.ForgetCredential(ctx, api.CredentialRef{Owner: person, System: "longhouse"}); err != nil {
		t.Fatal(err)
	}
	if _, err := magi.GetCredential(ctx, api.CredentialRef{Owner: person, System: "longhouse"}); rpc.CodeOf(err) != 404 {
		t.Fatalf("after forget: %v", err)
	}
	if _, err := magi.ForgetCredential(ctx, api.CredentialRef{Owner: person, System: "longhouse"}); rpc.CodeOf(err) != 404 {
		t.Fatalf("forget twice: %v", err)
	}
}

// A caller without the scope is refused, for each operation. The old
// identity scopes do not count.
func TestScopes(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	if _, err := e.client(person).PutCredential(ctx, api.PutCredentialRequest{Owner: person, System: "longhouse", Value: "v"}); err != nil {
		t.Fatal(err)
	}
	ref := api.CredentialRef{Owner: person, System: "longhouse"}
	for _, scopes := range [][]string{nil, {"identity:act-as", "identity:present", "identity:admin"}} {
		svc := e.client("service:magi", scopes...)
		wantCode(t, "put", func() error {
			_, err := svc.PutCredential(ctx, api.PutCredentialRequest{Owner: person, System: "longhouse", Value: "w"})
			return err
		}(), 403)
		wantCode(t, "get", func() error { _, err := svc.GetCredential(ctx, ref); return err }(), 403)
		wantCode(t, "list", func() error {
			_, err := svc.ListCredentials(ctx, api.ListCredentialsRequest{Owner: ptr(person)})
			return err
		}(), 403)
		wantCode(t, "forget", func() error { _, err := svc.ForgetCredential(ctx, ref); return err }(), 403)
	}
	// credentials:read reads and lists, but does not change.
	reader := e.client("service:magi", server.ScopeRead)
	if _, err := reader.GetCredential(ctx, ref); err != nil {
		t.Fatalf("get with read: %v", err)
	}
	wantCode(t, "put with read", func() error {
		_, err := reader.PutCredential(ctx, api.PutCredentialRequest{Owner: person, System: "longhouse", Value: "w"})
		return err
	}(), 403)
	wantCode(t, "forget with read", func() error { _, err := reader.ForgetCredential(ctx, ref); return err }(), 403)
	// credentials:act-as changes, but does not read values.
	actor := e.client("service:magi", server.ScopeActAs)
	wantCode(t, "get with act-as", func() error { _, err := actor.GetCredential(ctx, ref); return err }(), 403)
	if _, err := actor.PutCredential(ctx, api.PutCredentialRequest{Owner: person, System: "longhouse", Value: "w"}); err != nil {
		t.Fatalf("put with act-as: %v", err)
	}
	// A service must name the owner.
	wantCode(t, "put with no owner", func() error {
		_, err := actor.PutCredential(ctx, api.PutCredentialRequest{System: "longhouse", Value: "w"})
		return err
	}(), 400)
	// A call with no token is refused by the transport.
	anon := api.NewCredentialsClient(rpc.NewClient(e.url, nil))
	wantCode(t, "anonymous list", func() error {
		_, err := anon.ListCredentials(ctx, api.ListCredentialsRequest{})
		return err
	}(), 401)
}

// Bad input and a missing key.
func TestInvalidAndNotConfigured(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	user := e.client(person)
	for _, req := range []api.PutCredentialRequest{
		{Owner: person, System: "Longhouse", Value: "v"},
		{Owner: person, System: "longhouse", Value: ""},
		{Owner: person, System: "longhouse", Value: string(make([]byte, server.MaxValue+1))},
	} {
		if _, err := user.PutCredential(ctx, req); rpc.CodeOf(err) != 400 {
			t.Fatalf("put %q (%d characters): %v", req.System, len(req.Value), err)
		}
	}
	e.svc.Key = nil
	if _, err := user.PutCredential(ctx, api.PutCredentialRequest{Owner: person, System: "longhouse", Value: "v"}); rpc.CodeOf(err) != 503 {
		t.Fatalf("put with no key: %v", err)
	}
}

func TestLoadKey(t *testing.T) {
	dir := t.TempDir()
	good, bad := filepath.Join(dir, "good"), filepath.Join(dir, "bad")
	k := newKey()
	os.WriteFile(good, []byte(base64.StdEncoding.EncodeToString(k)+"\n"), 0o600)
	os.WriteFile(bad, []byte(base64.StdEncoding.EncodeToString(k[:16])), 0o600)
	if got, err := server.LoadKey(good); err != nil || !bytes.Equal(got, k) {
		t.Fatalf("good key: %v", err)
	}
	if _, err := server.LoadKey(bad); err == nil {
		t.Fatal("a 16-byte key loaded")
	}
}

// identityTable is the table of the identity primitive before this
// primitive (primitives/identity/store/schema.sql of that release).
const identityTable = `CREATE TABLE identity_credentials (
  owner      text   NOT NULL,
  system     text   NOT NULL,
  label      text   NOT NULL DEFAULT '',
  value_enc  bytea  NOT NULL,
  revision   bigint NOT NULL,
  expires_ms bigint NOT NULL DEFAULT 0,
  updated_ms bigint NOT NULL,
  PRIMARY KEY (owner, system)
)`

// oldSeal encrypts value as the identity primitive did: AES-256-GCM,
// nonce || ciphertext, additional data "<owner>\n<system>". It does not
// use the code of this primitive, so a change of the form here fails.
func oldSeal(t *testing.T, key []byte, owner, system, value string) []byte {
	b, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	a, err := cipher.NewGCM(b)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, a.NonceSize())
	rand.Read(nonce)
	return a.Seal(nonce, nonce, []byte(value), []byte(owner+"\n"+system))
}

func connect(t *testing.T, dbURL string) *pgx.Conn {
	conn, err := pgx.Connect(context.Background(), dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) })
	return conn
}

func count(t *testing.T, conn *pgx.Conn, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A database of the release before this primitive: rows that the identity
// primitive wrote decrypt through this primitive after the copy migration.
// A second and a third start change nothing: a forgotten credential does
// not come back, and a rotated one keeps its new value.
func TestCopyFromIdentity(t *testing.T) {
	ctx := context.Background()
	dbURL := testenv.Database(t)
	keys := testenv.NewKeys(t)
	key := newKey()
	conn := connect(t, dbURL)
	if _, err := conn.Exec(ctx, identityTable); err != nil {
		t.Fatal(err)
	}
	type old struct {
		owner, system, label, value string
		revision, expires, updated  int64
	}
	rows := []old{
		{person, "longhouse", "Longhouse CLI session s1", `{"refresh":"r-1"}`, 7, 1_800_000_000_000, 1_700_000_000_123},
		{other, "longhouse", "", "refresh-other", 1, 0, 1_700_000_000_456},
	}
	for _, r := range rows {
		if _, err := conn.Exec(ctx, `INSERT INTO identity_credentials (owner, system, label, value_enc, revision, expires_ms, updated_ms)
		  VALUES ($1,$2,$3,$4,$5,$6,$7)`, r.owner, r.system, r.label, oldSeal(t, key, r.owner, r.system, r.value), r.revision, r.expires, r.updated); err != nil {
			t.Fatal(err)
		}
	}

	e := serve(t, dbURL, keys, key)
	magi := e.client("service:magi", server.ScopeActAs, server.ScopeRead)
	for _, r := range rows {
		got, err := magi.GetCredential(ctx, api.CredentialRef{Owner: r.owner, System: r.system})
		if err != nil || got.Value == nil || *got.Value != r.value || got.Label != r.label ||
			got.Revision != uint64(r.revision) || got.ExpiresMs != uint64(r.expires) || got.UpdatedMs != uint64(r.updated) {
			t.Fatalf("copied row of %s: %+v %v", r.owner, got, err)
		}
	}
	// The ciphertext is the same bytes.
	if n := count(t, conn, `SELECT count(*) FROM credentials c JOIN identity_credentials i
	  ON i.owner = c.owner AND i.system = c.system AND i.value_enc = c.value_enc`); n != len(rows) {
		t.Fatalf("%d rows with the same ciphertext, want %d", n, len(rows))
	}
	// The identity table stays: a later change drops it.
	if n := count(t, conn, `SELECT count(*) FROM identity_credentials`); n != len(rows) {
		t.Fatalf("identity_credentials has %d rows, want %d", n, len(rows))
	}

	// Changes after the copy.
	if _, err := magi.ForgetCredential(ctx, api.CredentialRef{Owner: other, System: "longhouse"}); err != nil {
		t.Fatal(err)
	}
	if c, err := magi.PutCredential(ctx, api.PutCredentialRequest{Owner: person, System: "longhouse", Value: "rotated", ExpectedRevision: ptr(uint64(7))}); err != nil || c.Revision != 8 {
		t.Fatalf("rotate: %+v %v", c, err)
	}
	for start := 2; start <= 3; start++ {
		e := serve(t, dbURL, keys, key)
		magi := e.client("service:magi", server.ScopeActAs, server.ScopeRead)
		got, err := magi.GetCredential(ctx, api.CredentialRef{Owner: person, System: "longhouse"})
		if err != nil || got.Value == nil || *got.Value != "rotated" || got.Revision != 8 {
			t.Fatalf("start %d: rotated row: %+v %v", start, got, err)
		}
		if _, err := magi.GetCredential(ctx, api.CredentialRef{Owner: other, System: "longhouse"}); rpc.CodeOf(err) != 404 {
			t.Fatalf("start %d: the forgotten row came back: %v", start, err)
		}
		if n := count(t, conn, `SELECT count(*) FROM credentials`); n != 1 {
			t.Fatalf("start %d: %d rows, want 1", start, n)
		}
		if n := count(t, conn, `SELECT count(*) FROM credentials_migrations WHERE name = $1`, store.CopyIdentity); n != 1 {
			t.Fatalf("start %d: the migration is recorded %d times", start, n)
		}
	}
}

// Without identity_credentials the copy does nothing and is not recorded.
func TestCopyWithoutIdentityTable(t *testing.T) {
	dbURL := testenv.Database(t)
	e := serve(t, dbURL, testenv.NewKeys(t), newKey())
	conn := connect(t, dbURL)
	if n := count(t, conn, `SELECT count(*) FROM credentials`); n != 0 {
		t.Fatalf("%d rows", n)
	}
	if n := count(t, conn, `SELECT count(*) FROM credentials_migrations`); n != 0 {
		t.Fatalf("%d migrations recorded", n)
	}
	list, err := e.client("service:magi", server.ScopeRead).ListCredentials(context.Background(), api.ListCredentialsRequest{Owner: ptr(person)})
	if err != nil || len(list.Credentials) != 0 {
		t.Fatalf("list: %+v %v", list, err)
	}
}
