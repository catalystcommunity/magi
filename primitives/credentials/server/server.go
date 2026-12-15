// Package server implements CredentialsService: credentials that people
// gave Magi for systems without act-as grants, such as the refresh token
// of a command-line session. Magi keeps them encrypted with AES-256-GCM.
package server

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/credentials/api"
	"github.com/catalystcommunity/magi/primitives/credentials/store"
)

// Scopes for services.
const (
	ScopeActAs = "credentials:act-as" // name another owner in put, list, and forget
	ScopeRead  = "credentials:read"   // read credential values; list the credentials of another owner
	ScopeAdmin = "credentials:admin"  // put, list, and forget for each owner
)

// MaxValue is the longest value in characters.
const MaxValue = 8192

// Service implements api.CredentialsService.
type Service struct {
	DB *store.DB
	// Key encrypts the values (32 bytes). Without it each operation
	// returns 503.
	Key []byte
	Now func() time.Time
}

// Register adds the service to s.
func Register(s *rpc.Server, svc *Service) {
	s.Register("CredentialsService", api.CredentialsServiceOps(svc))
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// LoadKey reads a base64 32-byte key file.
func LoadKey(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(k) != 32 {
		return nil, errors.New("credential key: the file must hold 32 bytes in base64")
	}
	return k, nil
}

// AAD is the additional data of the value of owner for system. It binds a
// ciphertext to its row, so a value copied to another row does not
// decrypt. The identity primitive used the same form, so its rows decrypt
// here with no change.
func AAD(owner, system string) []byte { return []byte(owner + "\n" + system) }

func (s *Service) aead() (cipher.AEAD, error) {
	if len(s.Key) != 32 {
		return nil, rpc.Unavailable("credentials are not configured")
	}
	b, err := aes.NewCipher(s.Key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// owner returns the owner of a call: the caller when named is empty or the
// caller, else named when the caller has one of scopes.
func owner(p authn.Principal, named *string, scopes ...string) (string, error) {
	if named == nil || *named == "" || *named == p.Subject {
		if p.Kind != authn.KindUser {
			return "", rpc.Invalid("owner is required")
		}
		return p.Subject, nil
	}
	for _, s := range scopes {
		if p.Has(s) {
			return *named, nil
		}
	}
	return "", rpc.Denied("only the owner can do this")
}

var systemRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func (s *Service) PutCredential(ctx context.Context, req api.PutCredentialRequest) (api.Credential, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.Credential{}, err
	}
	who, err := owner(p, &req.Owner, ScopeActAs, ScopeAdmin)
	if err != nil {
		return api.Credential{}, err
	}
	if !systemRE.MatchString(req.System) || req.Value == "" || len(req.Value) > MaxValue {
		return api.Credential{}, rpc.Invalid("system must be a short lower-case name, and value 1 to %d characters", MaxValue)
	}
	a, err := s.aead()
	if err != nil {
		return api.Credential{}, err
	}
	nonce := make([]byte, a.NonceSize())
	rand.Read(nonce)
	enc := a.Seal(nonce, nonce, []byte(req.Value), AAD(who, req.System))
	label := ""
	if req.Label != nil {
		label = *req.Label
	}
	var exp int64
	if req.ExpiresMs != nil {
		exp = int64(*req.ExpiresMs)
	}
	expected := int64(-1)
	if req.ExpectedRevision != nil {
		expected = int64(*req.ExpectedRevision)
	}
	now := s.now().UnixMilli()
	rev, err := s.DB.Put(ctx, store.Credential{Owner: who, System: req.System, Label: label, ValueEnc: enc, ExpiresMs: exp, UpdatedMs: now}, expected)
	if errors.Is(err, store.ErrConflict) {
		return api.Credential{}, rpc.Conflict("the credential changed; read it again")
	}
	if err != nil {
		return api.Credential{}, err
	}
	return api.Credential{Owner: who, System: req.System, Label: label, Revision: uint64(rev), ExpiresMs: uint64(exp), UpdatedMs: uint64(now)}, nil
}

// GetCredential returns the value. Only a service with credentials:read
// reads values: an owner cannot read a stored credential back.
func (s *Service) GetCredential(ctx context.Context, req api.CredentialRef) (api.Credential, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.Credential{}, err
	}
	if !p.Has(ScopeRead) {
		return api.Credential{}, rpc.Denied("%s is required", ScopeRead)
	}
	c, err := s.DB.Get(ctx, req.Owner, req.System)
	if errors.Is(err, store.ErrNotFound) {
		return api.Credential{}, rpc.NotFound("no %s credential for %s", req.System, req.Owner)
	}
	if err != nil {
		return api.Credential{}, err
	}
	a, err := s.aead()
	if err != nil {
		return api.Credential{}, err
	}
	n := a.NonceSize()
	if len(c.ValueEnc) < n {
		return api.Credential{}, errors.New("credential is damaged")
	}
	v, err := a.Open(nil, c.ValueEnc[:n], c.ValueEnc[n:], AAD(c.Owner, c.System))
	if err != nil {
		return api.Credential{}, errors.New("credential does not decrypt")
	}
	value := string(v)
	return api.Credential{Owner: c.Owner, System: c.System, Label: c.Label, Revision: uint64(c.Revision), ExpiresMs: uint64(c.ExpiresMs), UpdatedMs: uint64(c.UpdatedMs), Value: &value}, nil
}

func (s *Service) ListCredentials(ctx context.Context, req api.ListCredentialsRequest) (api.ListCredentialsResponse, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.ListCredentialsResponse{}, err
	}
	who, err := owner(p, req.Owner, ScopeRead, ScopeActAs, ScopeAdmin)
	if err != nil {
		return api.ListCredentialsResponse{}, err
	}
	rows, err := s.DB.List(ctx, who)
	if err != nil {
		return api.ListCredentialsResponse{}, err
	}
	out := api.ListCredentialsResponse{Credentials: []api.Credential{}}
	for _, c := range rows {
		out.Credentials = append(out.Credentials, api.Credential{Owner: c.Owner, System: c.System, Label: c.Label, Revision: uint64(c.Revision), ExpiresMs: uint64(c.ExpiresMs), UpdatedMs: uint64(c.UpdatedMs)})
	}
	return out, nil
}

func (s *Service) ForgetCredential(ctx context.Context, req api.CredentialRef) (api.EmptyResponse, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.EmptyResponse{}, err
	}
	who, err := owner(p, &req.Owner, ScopeActAs, ScopeAdmin)
	if err != nil {
		return api.EmptyResponse{}, err
	}
	if err := s.DB.Delete(ctx, who, req.System); errors.Is(err, store.ErrNotFound) {
		return api.EmptyResponse{}, rpc.NotFound("no such credential")
	} else if err != nil {
		return api.EmptyResponse{}, err
	}
	return api.EmptyResponse{}, nil
}
