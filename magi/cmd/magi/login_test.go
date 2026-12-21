package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/mlkem"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	linkchainapi "github.com/catalystcommunity/linkchain/api"
	"github.com/catalystcommunity/linkchain/tokensource"
	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/web"
	identityapi "github.com/catalystcommunity/magi/primitives/identity/api"
)

// loginFakeLinkchain is the TokenService of linkchain for the login tests.
// Its tokens of the audience magi come from the issuer of the Magi test
// server, so Magi takes them. poll-login seals the credential to the
// credential_key of begin-login, as linkchain does. plain makes it a
// wrong server: it gives the credential in plain text and ignores the key.
type loginFakeLinkchain struct {
	mu        sync.Mutex
	iss       *authn.Issuer
	plain     bool
	begins    []linkchainapi.BeginLoginRequest
	exchanges []linkchainapi.ExchangeRequest
	issued    []string
	// renewed has the credentials of the exchanges for the audience
	// linkchain (the renewals).
	renewed []string
	// minted has the class of each credential that a test made (see
	// testCredential): "service" does not renew, as at linkchain; "person"
	// renews; "refused" gets subject_not_permitted for another reason.
	minted map[string]string
}

func (f *loginFakeLinkchain) BeginLogin(_ context.Context, r linkchainapi.BeginLoginRequest) (linkchainapi.BeginLoginResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.begins = append(f.begins, r)
	return linkchainapi.BeginLoginResponse{LoginId: "login-1", Url: "https://linkchain.example.local/login/start?t=start-1",
		ExpiresMs: uint64(time.Now().Add(10 * time.Minute).UnixMilli())}, nil
}

func (f *loginFakeLinkchain) PollLogin(_ context.Context, r linkchainapi.PollLoginRequest) (linkchainapi.PollLoginResponse, error) {
	switch {
	case r.LoginId != "login-1":
		return linkchainapi.PollLoginResponse{}, rpc.NotFound("unknown login")
	case r.Code == nil:
		return linkchainapi.PollLoginResponse{Status: "needs_code"}, nil
	case *r.Code != "code-1":
		return linkchainapi.PollLoginResponse{Status: "failed"}, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plain {
		return linkchainapi.PollLoginResponse{Status: "complete", Credential: ptr("cred-1"), Subject: ptr("user:ada@example.local")}, nil
	}
	if len(f.begins) == 0 || f.begins[len(f.begins)-1].CredentialKey == nil {
		return linkchainapi.PollLoginResponse{}, rpc.Invalid("this test linkchain seals only: begin-login had no credential_key")
	}
	sealed, err := sealCredential(*f.begins[len(f.begins)-1].CredentialKey, "cred-1")
	if err != nil {
		return linkchainapi.PollLoginResponse{}, rpc.Invalid("credential_key: %v", err)
	}
	return linkchainapi.PollLoginResponse{Status: "complete", SealedCredential: &sealed, Subject: ptr("user:ada@example.local")}, nil
}

// sealCredential seals credential to the ML-KEM-768 encapsulation key
// (base64url without padding) as linkchain does: the ciphertext, the
// AES-256-GCM nonce, and the box, sealed with the shared secret and the
// additional data tokensource.SealedCredentialAD.
func sealCredential(key, credential string) (string, error) {
	b, err := base64.RawURLEncoding.Strict().DecodeString(key)
	if err != nil {
		return "", err
	}
	ek, err := mlkem.NewEncapsulationKey768(b)
	if err != nil {
		return "", err
	}
	secret, ciphertext := ek.Encapsulate()
	block, err := aes.NewCipher(secret)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	rand.Read(nonce)
	out := append(ciphertext, nonce...)
	out = gcm.Seal(out, nonce, []byte(credential), []byte(tokensource.SealedCredentialAD))
	return base64.RawURLEncoding.EncodeToString(out), nil
}

func (f *loginFakeLinkchain) Exchange(_ context.Context, r linkchainapi.ExchangeRequest) (linkchainapi.ExchangeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exchanges = append(f.exchanges, r)
	class := f.minted[r.SubjectToken]
	if (r.SubjectToken != "cred-1" && !slices.Contains(f.renewed, r.SubjectToken) && class == "") || r.SubjectTokenType != credentialType {
		return linkchainapi.ExchangeResponse{}, rpc.Errorf(401, "credential_invalid: the session ended")
	}
	if r.Audience == "linkchain" {
		switch class {
		case "service":
			return linkchainapi.ExchangeResponse{}, rpc.Errorf(403, "subject_not_permitted: a service credential does not renew; an admin mints a new one")
		case "refused":
			return linkchainapi.ExchangeResponse{}, rpc.Errorf(403, "subject_not_permitted: user:ada@example.local is not permitted")
		}
		cred := fmt.Sprintf("cred-%d", len(f.renewed)+2)
		f.renewed = append(f.renewed, cred)
		return linkchainapi.ExchangeResponse{Token: cred, Audience: "linkchain", Subject: "user:ada@example.local", Scope: []string{},
			ExpiresMs: uint64(time.Now().Add(24 * time.Hour).UnixMilli())}, nil
	}
	if r.Audience != "magi" {
		return linkchainapi.ExchangeResponse{}, rpc.Errorf(404, "unknown_audience")
	}
	// A magi1 token has no jti: two tokens of one person in one second are
	// the same. Another display name makes each token new.
	tok, err := f.iss.Issue(authn.Principal{Subject: "user:ada@example.local", Kind: authn.KindUser, Name: strings.Repeat("a", len(f.issued)+1)}, time.Hour)
	if err != nil {
		return linkchainapi.ExchangeResponse{}, err
	}
	f.issued = append(f.issued, tok)
	return linkchainapi.ExchangeResponse{Token: tok, Audience: "magi", Subject: "user:ada@example.local", Scope: []string{},
		ExpiresMs: uint64(time.Now().Add(time.Hour).UnixMilli())}, nil
}

func (f *loginFakeLinkchain) WhoAmI(context.Context, linkchainapi.WhoAmIRequest) (linkchainapi.WhoAmIResponse, error) {
	return linkchainapi.WhoAmIResponse{}, rpc.Errorf(401, "not in this test")
}

func (f *loginFakeLinkchain) EndSession(context.Context, linkchainapi.EndSessionRequest) (linkchainapi.EndSessionResponse, error) {
	return linkchainapi.EndSessionResponse{}, rpc.Errorf(401, "not in this test")
}

// loginFakeIdentity is the identity service of Magi for the login with the
// switch off.
type loginFakeIdentity struct {
	identityapi.IdentityService
	begins []identityapi.BeginLoginRequest
	token  string
}

func (f *loginFakeIdentity) BeginLogin(_ context.Context, r identityapi.BeginLoginRequest) (identityapi.BeginLoginResponse, error) {
	f.begins = append(f.begins, r)
	return identityapi.BeginLoginResponse{LoginId: "login-1", Url: "https://magi.example.local/login/start?t=1", ExpiresMs: uint64(time.Now().Add(10 * time.Minute).UnixMilli())}, nil
}

func (f *loginFakeIdentity) PollLogin(_ context.Context, r identityapi.PollLoginRequest) (identityapi.PollLoginResponse, error) {
	if r.Code == nil {
		return identityapi.PollLoginResponse{Status: "needs_code"}, nil
	}
	return identityapi.PollLoginResponse{Status: "complete", Token: &f.token, Subject: ptr("user:ada@example.local")}, nil
}

// loginServers starts a linkchain and a Magi with the page of signIn
// ("identity" or "linkchain") and the identity service, as a deploy
// routes them. The calls go through the real HTTP transport.
func loginServers(t *testing.T, signIn string) (magiURL, linkchainURL string, lc *loginFakeLinkchain, id *loginFakeIdentity, pages *fakePages) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	lc = &loginFakeLinkchain{iss: iss}
	lsrv := &rpc.Server{Log: quiet, Anonymous: map[string]bool{"TokenService/begin-login": true, "TokenService/poll-login": true, "TokenService/exchange": true}}
	lsrv.Register("TokenService", linkchainapi.TokenServiceOps(lc))
	lh := httptest.NewServer(rpc.Mux(lsrv, nil))
	t.Cleanup(lh.Close)

	tok, err := iss.Issue(authn.Principal{Subject: "user:ada@example.local", Kind: authn.KindUser}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	id, pages = &loginFakeIdentity{token: tok}, &fakePages{pages: []magiapi.Page{{Id: "sha256:1", Title: "Trip plan", Persona: "magi", CreatedMs: 1770000000000}}}
	msrv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}, Log: quiet,
		Anonymous: map[string]bool{"IdentityService/begin-login": true, "IdentityService/poll-login": true}}
	msrv.Register("MagiService", magiapi.MagiServiceOps(pages))
	msrv.Register("IdentityService", identityapi.IdentityServiceOps(id))
	s, err := web.ParseSignIn(signIn, lh.URL)
	if err != nil {
		t.Fatal(err)
	}
	mux := rpc.Mux(msrv, nil)
	mux.Handle("/", web.Handler(s))
	mh := httptest.NewServer(mux)
	t.Cleanup(mh.Close)
	return mh.URL, lh.URL, lc, id, pages
}

// loginEnv puts the profile in a new directory, keeps the browser closed,
// and gives the line on stdin (the code that the person pastes).
func loginEnv(t *testing.T, stdin string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SSH_CONNECTION", "test")
	t.Setenv("MAGI_TOKEN_FILE", "")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	w.WriteString(stdin)
	w.Close()
	saved := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = saved; r.Close() })
}

func readProfile(t *testing.T) (profile, os.FileMode) {
	t.Helper()
	st, err := os.Stat(profilePath())
	if err != nil {
		t.Fatal(err)
	}
	var p profile
	b, _ := os.ReadFile(profilePath())
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	return p, st.Mode().Perm()
}

// With the linkchain sign-in of the server, magi login signs in at
// linkchain for the audience magi; the profile keeps the credential, and
// each run exchanges it for a token at 2/3 of the life of the token.
func TestLinkchainLoginAndExchange(t *testing.T) {
	magiURL, linkchainURL, lc, id, _ := loginServers(t, "linkchain")
	loginEnv(t, "code-1\n")
	c, err := newCLI(profile{Server: magiURL}, "login")
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	out := capture(t, func() error { return c.run("login", nil) })
	if !strings.Contains(out, "\n  https://linkchain.example.local/login/start?t=start-1\n") || !strings.Contains(out, "Signed in as user:ada@example.local.") {
		t.Fatalf("login output:\n%s", out)
	}
	if len(lc.begins) != 1 || lc.begins[0].Client != "magi" || lc.begins[0].IdentityHint != nil || lc.begins[0].ReturnUrl != nil || lc.begins[0].ChooseIdentity != nil {
		t.Fatalf("begin-login requests: %+v", lc.begins)
	}
	// The credential_key is an ML-KEM-768 encapsulation key in base64url
	// without padding, and the fake sealed the credential to it.
	if k := lc.begins[0].CredentialKey; k == nil {
		t.Fatal("begin-login has no credential_key")
	} else if b, err := base64.RawURLEncoding.Strict().DecodeString(*k); err != nil || len(b) != mlkem.EncapsulationKeySize768 {
		t.Fatalf("credential_key %q: %d bytes, %v", *k, len(b), err)
	}
	if len(id.begins) != 0 {
		t.Fatalf("the identity service got a login: %+v", id.begins)
	}
	p, mode := readProfile(t)
	if mode != 0o600 {
		t.Fatalf("profile mode %o", mode)
	}
	if p.Server != magiURL || p.Credential != "cred-1" || p.LinkchainURL != linkchainURL || p.Subject != "user:ada@example.local" || len(lc.issued) != 1 || p.Token != lc.issued[0] {
		t.Fatalf("profile %+v, issued %d", p, len(lc.issued))
	}
	// The token lives 1 hour: the next exchange is after 40 minutes.
	if due := time.UnixMilli(p.TokenDueMs); due.Before(before.Add(39*time.Minute)) || due.After(time.Now().Add(41*time.Minute)) {
		t.Fatalf("token due at %s, %s after the login", due, due.Sub(before))
	}
	if x := lc.exchanges[0]; x.Audience != "magi" || x.SubjectTokenType != credentialType || x.SubjectToken != "cred-1" || x.Scope != nil || x.ActorToken != nil {
		t.Fatalf("exchange request %+v", x)
	}

	// The next run uses the kept token with no exchange, and Magi takes it.
	c, err = newCLI(loadProfile(), "pages")
	if err != nil {
		t.Fatal(err)
	}
	if out := capture(t, func() error { return c.run("pages", nil) }); !strings.Contains(out, "Trip plan") || len(lc.exchanges) != 1 {
		t.Fatalf("pages with the kept token (%d exchanges):\n%s", len(lc.exchanges), out)
	}

	// At 2/3 of its life the token is new, and only the token and the
	// credential (renewed: more than 10 minutes) change in the profile: a
	// --server of the run does not go there.
	c.p.Server = "https://other.example.local"
	if err := c.freshToken(time.Now().Add(41 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	p, mode = readProfile(t)
	if len(lc.issued) != 2 || p.Token != lc.issued[1] || p.Token == lc.issued[0] || p.Server != magiURL || p.Credential != "cred-2" || mode != 0o600 {
		t.Fatalf("after 41 minutes: profile %+v (mode %o), %d tokens", p, mode, len(lc.issued))
	}
	// The renewal comes first, and the token is for the new credential.
	if len(lc.exchanges) != 3 || lc.exchanges[1].Audience != "linkchain" || lc.exchanges[2].Audience != "magi" || lc.exchanges[2].SubjectToken != "cred-2" {
		t.Fatalf("exchanges after 41 minutes: %+v", lc.exchanges)
	}
}

// Each login makes a new key pair, and the profile directory has only the
// profile: the decapsulation key stays in memory.
func TestLinkchainLoginNewKeyEachTime(t *testing.T) {
	magiURL, _, lc, _, _ := loginServers(t, "linkchain")
	var files [][]string
	for range 2 {
		loginEnv(t, "code-1\n")
		c, err := newCLI(profile{Server: magiURL}, "login")
		if err != nil {
			t.Fatal(err)
		}
		if out := capture(t, func() error { return c.run("login", nil) }); !strings.Contains(out, "Signed in as user:ada@example.local.") {
			t.Fatalf("login output:\n%s", out)
		}
		if p, _ := readProfile(t); p.Credential != "cred-1" {
			t.Fatalf("profile %+v", p)
		}
		var names []string
		for _, dir := range []string{os.Getenv("XDG_CONFIG_HOME"), os.Getenv("HOME")} {
			filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					names = append(names, path)
				}
				return nil
			})
		}
		files = append(files, names)
	}
	if len(lc.begins) != 2 || lc.begins[0].CredentialKey == nil || lc.begins[1].CredentialKey == nil || *lc.begins[0].CredentialKey == *lc.begins[1].CredentialKey {
		t.Fatalf("begin-login requests: %+v", lc.begins)
	}
	for _, names := range files {
		if len(names) != 1 || filepath.Base(names[0]) != "cli.json" {
			t.Fatalf("files after the login: %v", names)
		}
	}
}

// A linkchain that gives the credential in plain text after a
// credential_key does not seal as it must: the login fails, and the
// profile gets no credential.
func TestLinkchainLoginRefusesPlainCredential(t *testing.T) {
	magiURL, _, lc, _, _ := loginServers(t, "linkchain")
	lc.plain = true
	loginEnv(t, "code-1\n")
	c, err := newCLI(profile{Server: magiURL}, "login")
	if err != nil {
		t.Fatal(err)
	}
	var runErr error
	out := capture(t, func() error { runErr = c.run("login", nil); return nil })
	if runErr == nil || !strings.Contains(runErr.Error(), "did not seal the credential") || strings.Contains(out, "Signed in") {
		t.Fatalf("login: %v\n%s", runErr, out)
	}
	if len(lc.begins) != 1 || lc.begins[0].CredentialKey == nil || len(lc.exchanges) != 0 {
		t.Fatalf("begin-login requests %+v, %d exchanges", lc.begins, len(lc.exchanges))
	}
	if b, err := os.ReadFile(profilePath()); err == nil && strings.Contains(string(b), "cred-1") {
		t.Fatalf("the profile has the plain credential: %s", b)
	}
}

// A run renews the credential when its last renewal is more than 10
// minutes ago, and keeps the new credential in the profile. A run within 10
// minutes does not. A renewal that cannot reach linkchain keeps the old
// credential, and the run goes on.
func TestLinkchainCredentialRenewal(t *testing.T) {
	magiURL, linkchainURL, lc, _, _ := loginServers(t, "linkchain")
	loginEnv(t, "code-1\n")
	c, err := newCLI(profile{Server: magiURL}, "login")
	if err != nil {
		t.Fatal(err)
	}
	if out := capture(t, func() error { return c.run("login", nil) }); !strings.Contains(out, "Signed in as user:ada@example.local.") {
		t.Fatalf("login output:\n%s", out)
	}
	if len(lc.exchanges) != 1 || len(lc.renewed) != 0 {
		t.Fatalf("login: %d exchanges, %d renewals", len(lc.exchanges), len(lc.renewed))
	}
	signedIn, _ := readProfile(t)
	if signedIn.CredentialRenewedMs == 0 {
		t.Fatalf("login: no renewal time in the profile %+v", signedIn)
	}
	// runAfter is a run of pages when the last renewal was ago.
	runAfter := func(ago time.Duration, linkchainURL string) profile {
		t.Helper()
		p, _ := readProfile(t)
		p.CredentialRenewedMs, p.LinkchainURL = time.Now().Add(-ago).UnixMilli(), linkchainURL
		if err := saveProfile(p); err != nil {
			t.Fatal(err)
		}
		c, err := newCLI(loadProfile(), "pages")
		if err != nil {
			t.Fatal(err)
		}
		if out := capture(t, func() error { return c.run("pages", nil) }); !strings.Contains(out, "Trip plan") {
			t.Fatalf("pages:\n%s", out)
		}
		p, _ = readProfile(t)
		return p
	}

	// Within 10 minutes: no exchange, the profile stays the same.
	p := runAfter(9*time.Minute, linkchainURL)
	if len(lc.exchanges) != 1 || p.Credential != "cred-1" || p.Token != signedIn.Token {
		t.Fatalf("after 9 minutes: profile %+v, %d exchanges", p, len(lc.exchanges))
	}

	// After 10 minutes: one renewal, and the profile keeps the new
	// credential. The token is not due, so it stays.
	before := time.Now()
	p = runAfter(11*time.Minute, linkchainURL)
	if len(lc.exchanges) != 2 || len(lc.renewed) != 1 || p.Credential != "cred-2" || p.Token != signedIn.Token || p.TokenDueMs != signedIn.TokenDueMs {
		t.Fatalf("after 11 minutes: profile %+v, %d exchanges, renewed %v", p, len(lc.exchanges), lc.renewed)
	}
	if x := lc.exchanges[1]; x.Audience != "linkchain" || x.SubjectTokenType != credentialType || x.SubjectToken != "cred-1" {
		t.Fatalf("renewal request %+v", x)
	}
	if at := time.UnixMilli(p.CredentialRenewedMs); at.Before(before.Add(-time.Second)) || at.After(time.Now()) {
		t.Fatalf("renewed at %s, the run was at %s", at, before)
	}
	if _, mode := readProfile(t); mode != 0o600 {
		t.Fatalf("profile mode %o", mode)
	}

	// linkchain cannot be reached: the old credential and its renewal time
	// stay, and the run goes on with the kept token.
	down := httptest.NewServer(nil)
	down.Close()
	stale := time.Now().Add(-11 * time.Minute).UnixMilli()
	p = runAfter(11*time.Minute, down.URL)
	if p.Credential != "cred-2" || p.Token != signedIn.Token || p.CredentialRenewedMs > stale+1000 || len(lc.exchanges) != 2 {
		t.Fatalf("with linkchain down: profile %+v, %d exchanges", p, len(lc.exchanges))
	}
}

// linkchain refuses the credential (401 credential_invalid): the run stops
// and tells the person to sign in again.
func TestLinkchainRefusedCredential(t *testing.T) {
	magiURL, linkchainURL, lc, _, _ := loginServers(t, "linkchain")
	loginEnv(t, "")
	_, err := newCLI(profile{Server: magiURL, Credential: "cred-ended", LinkchainURL: linkchainURL}, "pages")
	if err == nil || !strings.Contains(err.Error(), "linkchain refused the sign-in (credential_invalid: the session ended)") || !strings.Contains(err.Error(), "magi login") {
		t.Fatalf("err = %v", err)
	}
	if len(lc.exchanges) != 1 {
		t.Fatalf("%d exchanges", len(lc.exchanges))
	}
}

// MAGI_TOKEN_FILE gives the token as before: no exchange, also with a
// credential in the profile.
func TestTokenFileWinsOverTheCredential(t *testing.T) {
	magiURL, linkchainURL, lc, _, _ := loginServers(t, "linkchain")
	loginEnv(t, "")
	if err := saveProfile(profile{Server: magiURL, Credential: "cred-1", LinkchainURL: linkchainURL}); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(t.TempDir(), "token")
	os.WriteFile(f, []byte("file-token\n"), 0o600)
	t.Setenv("MAGI_TOKEN_FILE", f)
	c, err := newCLI(loadProfile(), "pages")
	if err != nil {
		t.Fatal(err)
	}
	if c.p.Token != "file-token" || len(lc.exchanges) != 0 {
		t.Fatalf("token %q, %d exchanges", c.p.Token, len(lc.exchanges))
	}
}

// Without the switch, magi login is the login of the identity service, as
// before.
func TestIdentityLoginWithoutTheSwitch(t *testing.T) {
	magiURL, _, lc, id, _ := loginServers(t, "")
	loginEnv(t, "code-1\n")
	c, err := newCLI(profile{Server: magiURL}, "login")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.run("login", nil); err == nil || err.Error() != "login USER@DOMAIN" {
		t.Fatalf("login with no identity: %v", err)
	}
	out := capture(t, func() error { return c.run("login", []string{"ada@example.local"}) })
	if !strings.Contains(out, "https://magi.example.local/login/start?t=1") || !strings.Contains(out, "Signed in as user:ada@example.local.") {
		t.Fatalf("login output:\n%s", out)
	}
	if len(id.begins) != 1 || id.begins[0].Identity != "ada@example.local" || deref(id.begins[0].Client) != "cli" || len(lc.begins) != 0 {
		t.Fatalf("identity begins %+v, linkchain begins %d", id.begins, len(lc.begins))
	}
	p, mode := readProfile(t)
	if p.Token != id.token || p.Credential != "" || p.LinkchainURL != "" || mode != 0o600 {
		t.Fatalf("profile %+v (mode %o)", p, mode)
	}
}

// On a machine with a display and no SSH_CONNECTION, magi login opens the
// URL in a browser. With --remote, before or after USER@DOMAIN, it opens
// no browser and does the rest of the login: it prints the URL, waits, and
// reads the code. This is so with both sign-ins of the server.
func TestLoginRemoteOpensNoBrowser(t *testing.T) {
	url := map[string]string{"linkchain": "https://linkchain.example.local/login/start?t=start-1", "": "https://magi.example.local/login/start?t=1"}
	for _, tc := range []struct {
		signIn string
		args   []string
		open   bool   // the login opens the URL in a browser
		hint   string // the identity that the login got
	}{
		{"linkchain", nil, true, ""},
		{"linkchain", []string{"--remote"}, false, ""},
		{"linkchain", []string{"--remote", "ada@example.local"}, false, "ada@example.local"},
		{"linkchain", []string{"ada@example.local", "--remote"}, false, "ada@example.local"},
		{"", []string{"ada@example.local"}, true, "ada@example.local"},
		{"", []string{"--remote", "ada@example.local"}, false, "ada@example.local"},
		{"", []string{"ada@example.local", "--remote"}, false, "ada@example.local"},
	} {
		t.Run(tc.signIn+" "+strings.Join(tc.args, " "), func(t *testing.T) {
			magiURL, _, lc, id, _ := loginServers(t, tc.signIn)
			loginEnv(t, "code-1\n")
			// Not headless: a desktop session.
			t.Setenv("SSH_CONNECTION", "")
			t.Setenv("DISPLAY", ":0")
			if headless() {
				t.Fatal("headless with a display and no SSH_CONNECTION")
			}
			var opened []string
			saved := openBrowser
			openBrowser = func(u string) error { opened = append(opened, u); return nil }
			t.Cleanup(func() { openBrowser = saved })

			c, err := newCLI(profile{Server: magiURL}, "login")
			if err != nil {
				t.Fatal(err)
			}
			out := capture(t, func() error { return c.run("login", tc.args) })
			if !strings.Contains(out, "\n  "+url[tc.signIn]+"\n") || !strings.Contains(out, "Signed in as user:ada@example.local.") {
				t.Fatalf("login output:\n%s", out)
			}
			if !tc.open && len(opened) != 0 {
				t.Fatalf("the login opened a browser: %v", opened)
			}
			if tc.open && (len(opened) != 1 || opened[0] != url[tc.signIn]) {
				t.Fatalf("browser opened %v, want %s", opened, url[tc.signIn])
			}
			if p, _ := readProfile(t); p.Token == "" {
				t.Fatalf("profile %+v", p)
			}
			if tc.signIn == "linkchain" {
				if len(lc.begins) != 1 || deref(lc.begins[0].IdentityHint) != tc.hint || len(id.begins) != 0 {
					t.Fatalf("linkchain begins %+v, identity begins %d", lc.begins, len(id.begins))
				}
			} else if len(id.begins) != 1 || id.begins[0].Identity != tc.hint || len(lc.begins) != 0 {
				t.Fatalf("identity begins %+v, linkchain begins %d", id.begins, len(lc.begins))
			}
		})
	}
}

// The server went back to the identity sign-in after a linkchain sign-in
// whose session ended. magi login forgets the credential, and the next run
// uses the identity token with no exchange at linkchain.
func TestIdentityLoginForgetsTheLinkchainSignIn(t *testing.T) {
	magiURL, linkchainURL, lc, id, _ := loginServers(t, "")
	loginEnv(t, "code-1\n")
	if err := saveProfile(profile{Server: magiURL, Token: "old-token", Credential: "cred-ended", LinkchainURL: linkchainURL, TokenDueMs: 1, CredentialRenewedMs: 1}); err != nil {
		t.Fatal(err)
	}
	c, err := newCLI(loadProfile(), "login")
	if err != nil {
		t.Fatal(err)
	}
	if out := capture(t, func() error { return c.run("login", []string{"ada@example.local"}) }); !strings.Contains(out, "Signed in as user:ada@example.local.") {
		t.Fatalf("login output:\n%s", out)
	}
	p, mode := readProfile(t)
	if p.Token != id.token || p.Credential != "" || p.LinkchainURL != "" || p.TokenDueMs != 0 || p.CredentialRenewedMs != 0 || p.Server != magiURL || mode != 0o600 {
		t.Fatalf("profile after identity login %+v (mode %o)", p, mode)
	}
	c, err = newCLI(loadProfile(), "pages")
	if err != nil {
		t.Fatal(err)
	}
	if out := capture(t, func() error { return c.run("pages", nil) }); !strings.Contains(out, "Trip plan") || c.p.Token != id.token || len(lc.exchanges) != 0 {
		t.Fatalf("next run (token %q, %d exchanges):\n%s", c.p.Token, len(lc.exchanges), out)
	}
}

// testCredential is a credential in the form of linkchain (a JWS) with the
// subject sub and the expiry exp. The fake linkchain takes it as a
// credential of the class.
func testCredential(lc *loginFakeLinkchain, class, sub string, exp time.Time) string {
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	claims := map[string]any{"iss": "https://linkchain.example.local", "sub": sub, "aud": "linkchain", "client_id": "linkchain",
		"iat": time.Now().Unix(), "exp": exp.Unix(), "jti": "jti-" + class}
	if strings.HasPrefix(sub, "user:") {
		claims["sid"] = "sid-1"
	}
	cred := enc(map[string]string{"alg": "EdDSA", "kid": "k1", "typ": "at+jwt"}) + "." + enc(claims) + ".c2ln"
	lc.mu.Lock()
	defer lc.mu.Unlock()
	if lc.minted == nil {
		lc.minted = map[string]string{}
	}
	lc.minted[cred] = class
	return cred
}

// captureStderr gives what run writes to stderr.
func captureStderr(t *testing.T, run func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stderr
	os.Stderr = w
	run()
	w.Close()
	os.Stderr = saved
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A service credential that an admin minted does not renew: each run only
// exchanges it for a token of the audience magi when the token is due, and
// the profile keeps the new token and the same credential.
func TestServiceCredentialExchangesOnly(t *testing.T) {
	magiURL, linkchainURL, lc, _, _ := loginServers(t, "linkchain")
	loginEnv(t, "")
	cred := testCredential(lc, "service", "service:coding-eval", time.Now().Add(30*24*time.Hour))
	if err := saveProfile(profile{Server: magiURL, Credential: cred, LinkchainURL: linkchainURL}); err != nil {
		t.Fatal(err)
	}
	var c *cli
	stderr := captureStderr(t, func() {
		var err error
		if c, err = newCLI(loadProfile(), "pages"); err != nil {
			t.Fatal(err)
		}
	})
	if stderr != "" {
		t.Fatalf("stderr with 30 days left:\n%s", stderr)
	}
	if out := capture(t, func() error { return c.run("pages", nil) }); !strings.Contains(out, "Trip plan") {
		t.Fatalf("pages:\n%s", out)
	}
	if len(lc.exchanges) != 1 || len(lc.renewed) != 0 {
		t.Fatalf("exchanges %+v, renewed %v", lc.exchanges, lc.renewed)
	}
	if x := lc.exchanges[0]; x.Audience != "magi" || x.SubjectToken != cred || x.SubjectTokenType != credentialType {
		t.Fatalf("exchange request %+v", x)
	}
	p, mode := readProfile(t)
	if len(lc.issued) != 1 || p.Token != lc.issued[0] || p.Credential != cred || p.CredentialRenewedMs != 0 || p.TokenDueMs == 0 || mode != 0o600 {
		t.Fatalf("profile %+v (mode %o), %d tokens", p, mode, len(lc.issued))
	}

	// Not due: no exchange. Due (41 minutes later): one exchange for the
	// audience magi, and again no renewal.
	if err := c.freshToken(time.Now().Add(time.Minute)); err != nil || len(lc.exchanges) != 1 {
		t.Fatalf("before the token is due: %v, %d exchanges", err, len(lc.exchanges))
	}
	if err := c.freshToken(time.Now().Add(41 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(lc.exchanges) != 2 || lc.exchanges[1].Audience != "magi" || lc.exchanges[1].SubjectToken != cred || len(lc.renewed) != 0 {
		t.Fatalf("exchanges after 41 minutes: %+v", lc.exchanges)
	}
	if p, _ := readProfile(t); len(lc.issued) != 2 || p.Token != lc.issued[1] || p.Credential != cred {
		t.Fatalf("profile after 41 minutes %+v", p)
	}
}

// A person's credential in the form of linkchain renews as before: first
// the renewal, then the token for the new credential.
func TestPersonCredentialRenews(t *testing.T) {
	magiURL, linkchainURL, lc, _, _ := loginServers(t, "linkchain")
	loginEnv(t, "")
	cred := testCredential(lc, "person", "user:ada@example.local", time.Now().Add(24*time.Hour))
	if err := saveProfile(profile{Server: magiURL, Credential: cred, LinkchainURL: linkchainURL}); err != nil {
		t.Fatal(err)
	}
	if _, err := newCLI(loadProfile(), "pages"); err != nil {
		t.Fatal(err)
	}
	if len(lc.exchanges) != 2 || lc.exchanges[0].Audience != "linkchain" || lc.exchanges[0].SubjectToken != cred ||
		lc.exchanges[1].Audience != "magi" || lc.exchanges[1].SubjectToken != "cred-2" {
		t.Fatalf("exchanges %+v", lc.exchanges)
	}
	if p, _ := readProfile(t); p.Credential != "cred-2" || p.CredentialRenewedMs == 0 || len(lc.issued) != 1 || p.Token != lc.issued[0] {
		t.Fatalf("profile %+v", p)
	}
}

// A renewal of a person's credential that gets subject_not_permitted for
// another reason stops the run, as before.
func TestPersonCredentialRenewalNotPermitted(t *testing.T) {
	magiURL, linkchainURL, lc, _, _ := loginServers(t, "linkchain")
	loginEnv(t, "")
	cred := testCredential(lc, "refused", "user:ada@example.local", time.Now().Add(24*time.Hour))
	_, err := newCLI(profile{Server: magiURL, Credential: cred, LinkchainURL: linkchainURL}, "pages")
	if err == nil || err.Error() != "linkchain refused the sign-in (subject_not_permitted: user:ada@example.local is not permitted); sign in again with magi login" {
		t.Fatalf("err = %v", err)
	}
	if len(lc.exchanges) != 1 || lc.exchanges[0].Audience != "linkchain" {
		t.Fatalf("exchanges %+v", lc.exchanges)
	}
}

// When a service credential expires in less than 14 days, each run prints
// one warning line on stderr with the expiry date. At 14 days and more, and
// for a person's credential, there is no warning.
func TestServiceCredentialExpiryWarning(t *testing.T) {
	magiURL, linkchainURL, lc, _, _ := loginServers(t, "linkchain")
	loginEnv(t, "")
	now := time.Unix(time.Now().Unix(), 0)
	for _, tc := range []struct {
		name, class, sub string
		left             time.Duration
		warn             bool
	}{
		{"service 15 days", "service", "service:coding-eval", 15 * 24 * time.Hour, false},
		{"service 14 days", "service", "service:coding-eval", 14 * 24 * time.Hour, false},
		{"service 14 days less 1 s", "service", "service:coding-eval", 14*24*time.Hour - time.Second, true},
		{"service 1 day", "service", "service:coding-eval", 24 * time.Hour, true},
		{"person 1 day", "person", "user:ada@example.local", 24 * time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exp := now.Add(tc.left)
			cred := testCredential(lc, tc.class, tc.sub, exp)
			// The token is not due and the credential is new: no exchange.
			c := &cli{p: profile{Server: magiURL, Token: "kept", TokenDueMs: now.Add(time.Hour).UnixMilli(), Credential: cred,
				LinkchainURL: linkchainURL, CredentialRenewedMs: now.UnixMilli()}, ctx: context.Background()}
			before := len(lc.exchanges)
			stderr := captureStderr(t, func() {
				if err := c.freshToken(now); err != nil {
					t.Fatal(err)
				}
			})
			want := ""
			if tc.warn {
				want = "magi: the service credential of service:coding-eval expires on " + exp.Format(time.DateOnly) + "; an admin must mint a new one\n"
			}
			if stderr != want || len(lc.exchanges) != before {
				t.Fatalf("stderr %q, want %q; %d exchanges", stderr, want, len(lc.exchanges)-before)
			}
		})
	}

	// Each run warns: also a run through newCLI.
	cred := testCredential(lc, "service", "service:coding-eval", time.Now().Add(13*24*time.Hour))
	if err := saveProfile(profile{Server: magiURL, Credential: cred, LinkchainURL: linkchainURL}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		stderr := captureStderr(t, func() {
			if _, err := newCLI(loadProfile(), "pages"); err != nil {
				t.Fatal(err)
			}
		})
		if strings.Count(stderr, "\n") != 1 || !strings.Contains(stderr, "the service credential of service:coding-eval expires on ") {
			t.Fatalf("stderr of a run:\n%s", stderr)
		}
	}
}
