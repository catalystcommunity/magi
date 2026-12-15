package compose

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	credentialsapi "github.com/catalystcommunity/magi/primitives/credentials/api"
)

// fakeCredentials keeps credentials in memory with the scope rules of the
// credentials primitive (primitives/credentials/README.md).
type fakeCredentials struct {
	mu    sync.Mutex
	rows  map[credentialsapi.CredentialRef]credentialsapi.Credential
	calls []string
}

func (f *fakeCredentials) need(ctx context.Context, op string, scopes ...string) error {
	f.mu.Lock()
	f.calls = append(f.calls, op)
	f.mu.Unlock()
	p, err := rpc.Caller(ctx)
	if err != nil {
		return err
	}
	for _, s := range scopes {
		if p.Has(s) {
			return nil
		}
	}
	return rpc.Denied("%v is required", scopes)
}

func (f *fakeCredentials) PutCredential(ctx context.Context, req credentialsapi.PutCredentialRequest) (credentialsapi.Credential, error) {
	if err := f.need(ctx, "put", "credentials:act-as"); err != nil {
		return credentialsapi.Credential{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ref := credentialsapi.CredentialRef{Owner: req.Owner, System: req.System}
	c := f.rows[ref]
	if req.ExpectedRevision != nil && *req.ExpectedRevision != c.Revision {
		return credentialsapi.Credential{}, rpc.Conflict("the credential changed")
	}
	c = credentialsapi.Credential{Owner: req.Owner, System: req.System, Label: deref(req.Label), Revision: c.Revision + 1, ExpiresMs: deref(req.ExpiresMs), Value: &req.Value}
	f.rows[ref] = c
	c.Value = nil
	return c, nil
}

func (f *fakeCredentials) GetCredential(ctx context.Context, req credentialsapi.CredentialRef) (credentialsapi.Credential, error) {
	if err := f.need(ctx, "get", "credentials:read"); err != nil {
		return credentialsapi.Credential{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.rows[req]
	if !ok {
		return c, rpc.NotFound("no credential")
	}
	return c, nil
}

// owner is the owner rule of the credentials primitive
// (primitives/credentials/server/server.go, owner): a caller that is not a
// person must name an owner other than itself.
func (f *fakeCredentials) owner(ctx context.Context, named *string) error {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return err
	}
	if (named == nil || *named == "" || *named == p.Subject) && p.Kind != authn.KindUser {
		return rpc.Invalid("owner is required")
	}
	return nil
}

func (f *fakeCredentials) ListCredentials(ctx context.Context, req credentialsapi.ListCredentialsRequest) (credentialsapi.ListCredentialsResponse, error) {
	if err := f.need(ctx, "list", "credentials:read", "credentials:act-as"); err != nil {
		return credentialsapi.ListCredentialsResponse{}, err
	}
	if err := f.owner(ctx, req.Owner); err != nil {
		return credentialsapi.ListCredentialsResponse{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	out := credentialsapi.ListCredentialsResponse{Credentials: []credentialsapi.Credential{}}
	for ref, c := range f.rows {
		if ref.Owner == deref(req.Owner) {
			c.Value = nil
			out.Credentials = append(out.Credentials, c)
		}
	}
	return out, nil
}

func (f *fakeCredentials) ForgetCredential(ctx context.Context, req credentialsapi.CredentialRef) (credentialsapi.EmptyResponse, error) {
	if err := f.need(ctx, "forget", "credentials:act-as"); err != nil {
		return credentialsapi.EmptyResponse{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.rows[req]; !ok {
		return credentialsapi.EmptyResponse{}, rpc.NotFound("no credential")
	}
	delete(f.rows, req)
	return credentialsapi.EmptyResponse{}, nil
}

// The Longhouse session of a person is in the credentials service: Magi
// reads the bearer, lists the connection, and forgets the session at a
// disconnect, through the HTTP transport with its own service scopes.
func TestLonghouseSessionInCredentials(t *testing.T) {
	const owner = "user:a@example.local"
	sess := lhSession{Refresh: "refresh-1", Session: "ses_1", Token: "bearer-1", Expires: time.Now().Add(time.Hour).UnixMilli()}
	b, _ := json.Marshal(sess)
	value := string(b)
	ref := credentialsapi.CredentialRef{Owner: owner, System: lhSystem}
	fake := &fakeCredentials{rows: map[credentialsapi.CredentialRef]credentialsapi.Credential{
		ref: {Owner: owner, System: lhSystem, Label: "Longhouse CLI session ses_1", Revision: 3, ExpiresMs: 1_900_000_000_000, Value: &value},
	}}
	// Longhouse refuses each call: the disconnect forgets the session also then.
	lhSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "down", http.StatusServiceUnavailable) }))
	defer lhSrv.Close()
	sys, client, as := adminEnv(t, Config{LonghouseURL: lhSrv.URL}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"CredentialsService": credentialsapi.CredentialsServiceOps(fake),
	})
	if sys.Longhouse == nil || sys.Credentials == nil {
		t.Fatal("the credentials service and LONGHOUSE_URL did not turn on Longhouse")
	}
	if sys.Identity != nil {
		t.Fatal("an identity client with no identity service")
	}

	tok, err := (&lhTokens{l: sys.Longhouse, owner: owner}).Token(context.Background())
	if err != nil || tok != "bearer-1" {
		t.Fatalf("token: %q %v", tok, err)
	}
	conns := sys.connections(context.Background(), owner)
	if len(conns) != 1 || conns[0].System != lhSystem || conns[0].State != "connected" || deref(conns[0].Detail) != "Longhouse CLI session ses_1" {
		t.Fatalf("connections: %+v", conns)
	}
	d, err := client.Disconnect(as(owner), magiapi.DisconnectRequest{System: lhSystem})
	if err != nil || d.State != "none" {
		t.Fatalf("disconnect: %+v %v", d, err)
	}
	fake.mu.Lock()
	_, left := fake.rows[ref]
	calls := append([]string(nil), fake.calls...)
	fake.mu.Unlock()
	if left {
		t.Fatal("the disconnect did not forget the session")
	}
	want := map[string]bool{"get": false, "list": false, "forget": false}
	for _, c := range calls {
		want[c] = true
	}
	for op, seen := range want {
		if !seen {
			t.Errorf("Magi did not call %s of the credentials service (calls %v)", op, calls)
		}
	}
	// A person who did not connect gets the text that tells how.
	if _, err := (&lhTokens{l: sys.Longhouse, owner: "user:b@example.local"}).Token(context.Background()); err == nil || err.Error() != (errNotConnected{lhSystem}).Error() {
		t.Fatalf("not connected: %v", err)
	}
}
