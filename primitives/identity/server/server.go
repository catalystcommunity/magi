// Package server implements IdentityService: tokens, act-as grants, and
// roles. People sign in to Magi with linkchain, not here.
package server

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/identity/api"
	"github.com/catalystcommunity/magi/primitives/identity/store"
)

// Scopes.
const ScopeAdmin = "identity:admin"

// Defaults.
const (
	// DefaultSessionIdle: a login session ends when no token of it was
	// issued or refreshed for this long. Each refresh moves the end.
	DefaultSessionIdle = 24 * time.Hour
)

// Lifetime caps of a minted token (the command identity mint and
// IssueServiceToken). There is no revocation list: a short lifetime and
// StopMachine limit the use of a leaked token. A machine token has the cap
// MachineTokenTTL, because the machine renews it.
const (
	MaxMintTTL     = 365 * 24 * time.Hour
	StrongScopeTTL = 7 * 24 * time.Hour
)

// StrongScope reports whether a token with scope s can administer or
// operate a primitive: s ends in ":admin" or ":operate", or s has a
// wildcard (Principal.Has accepts x:* for each scope of x).
func StrongScope(s string) bool {
	return strings.HasSuffix(s, ":admin") || strings.HasSuffix(s, ":operate") || strings.Contains(s, "*")
}

// MintCap returns the lifetime cap of a minted token for subject with
// scopes, and the reason of the cap for an error message. A service:*
// subject gets MaxMintTTL with any scopes (owner decision of 2026-12-13):
// a service token lives in a Secret of the deployment, and the 7-day cap
// is for the tokens that people hold. For the other subjects the shortest
// cap that applies wins: a strong scope, then a machine subject, then
// MaxMintTTL.
func MintCap(subject string, scopes []string) (time.Duration, string) {
	if strings.HasPrefix(subject, "service:") {
		return MaxMintTTL, "the service subject " + subject
	}
	for _, s := range scopes {
		if StrongScope(s) {
			return StrongScopeTTL, fmt.Sprintf("the strong scope %q", s)
		}
	}
	if machineSubject(subject) {
		return MachineTokenTTL, "the machine subject " + subject + " (a machine renews its own token)"
	}
	return MaxMintTTL, "a minted token"
}

// CapDays formats a cap in days for an error message.
func CapDays(d time.Duration) string {
	return fmt.Sprintf("%d days", int(d/(24*time.Hour)))
}

// Service implements api.IdentityService.
type Service struct {
	DB          *store.DB
	Issuer      *authn.Issuer
	PublicURL   string // such as https://magi.example.local
	SessionIdle time.Duration
	Now         func() time.Time
	Log         *slog.Logger
	// Grantee holds Magi's LinkKeys application keys (act-as grants).
	Grantee *Grantee

	mu     sync.Mutex
	tokens float64
	last   time.Time
}

// Register adds the service to s. Each operation needs a token.
func Register(s *rpc.Server, svc *Service) {
	s.Register("IdentityService", api.IdentityServiceOps(svc))
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// allow is a token bucket for begin-grant: burst 10, 1 per second. Each
// grant request makes a link that a person can approve at the home domain.
func (s *Service) allow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.last.IsZero() {
		s.tokens = 10
	} else {
		s.tokens = min(10, s.tokens+now.Sub(s.last).Seconds())
	}
	s.last = now
	if s.tokens < 1 {
		return false
	}
	s.tokens--
	return true
}

func (s *Service) sessionIdle() time.Duration {
	if s.SessionIdle > 0 {
		return s.SessionIdle
	}
	return DefaultSessionIdle
}

// issueUser issues a user token of the newest active session of subject
// that started before startedBeforeMs. The issue is a use of the session:
// its end moves to now plus the idle time, and the token lives until that
// end (shorter with ttl). A client that refreshes its token stays signed
// in; a client that does not is signed out after the idle time.
func (s *Service) issueUser(ctx context.Context, subject string, ttl time.Duration, startedBeforeMs int64) (string, uint64, error) {
	now := s.now()
	sess, err := s.DB.ActiveSession(ctx, subject, startedBeforeMs, now.UnixMilli())
	if errors.Is(err, store.ErrNotFound) {
		return "", 0, rpc.Denied("no active login session; log in again")
	}
	if err != nil {
		return "", 0, err
	}
	end := now.Add(s.sessionIdle())
	if err := s.DB.TouchSession(ctx, sess.ID, end.UnixMilli()); err != nil {
		return "", 0, err
	}
	if ttl <= 0 {
		ttl = s.sessionIdle()
	}
	ttl = min(ttl, end.Sub(now))
	tok, err := s.issuer(now).Issue(authn.Principal{Subject: subject, Name: sess.Name, Kind: authn.KindUser}, ttl)
	return tok, uint64(now.Add(ttl).Unix() * 1000), err
}

func (s *Service) issuer(now time.Time) *authn.Issuer {
	i := *s.Issuer
	i.Now = func() time.Time { return now }
	return &i
}

func (s *Service) WhoAmI(ctx context.Context, _ api.WhoAmIRequest) (api.WhoAmIResponse, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.WhoAmIResponse{}, err
	}
	scopes := p.Scopes
	if scopes == nil {
		scopes = []string{}
	}
	return api.WhoAmIResponse{Subject: p.Subject, Name: optional(p.Name), Kind: p.Kind, Scopes: scopes, ExpiresMs: uint64(p.Expires * 1000)}, nil
}

func (s *Service) IssueServiceToken(ctx context.Context, req api.IssueServiceTokenRequest) (api.TokenResponse, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.TokenResponse{}, err
	}
	if !p.Has(ScopeAdmin) {
		return api.TokenResponse{}, rpc.Denied("%s is required", ScopeAdmin)
	}
	kind, name, ok := strings.Cut(req.Subject, ":")
	ok = ok && (kind == "service" || machineSubject(req.Subject))
	if !ok || name == "" || len(req.Subject) > 128 || strings.ContainsAny(name, " @/\t\n") {
		return api.TokenResponse{}, rpc.Invalid("subject must be service:<name>, runner:<name>, or inference:<name>")
	}
	ttl := time.Duration(req.TtlSeconds) * time.Second
	if limit, why := MintCap(req.Subject, req.Scopes); ttl <= 0 || ttl > limit {
		return api.TokenResponse{}, rpc.Invalid("ttl_seconds must be 1 to %d (%s) for %s", int(limit.Seconds()), CapDays(limit), why)
	}
	now := s.now()
	tok, err := s.issuer(now).Issue(authn.Principal{Subject: req.Subject, Kind: authn.KindService, Scopes: req.Scopes}, ttl)
	if err != nil {
		return api.TokenResponse{}, err
	}
	s.log().Info("service token issued", "by", p.Subject, "subject", req.Subject, "scopes", req.Scopes, "ttl_s", req.TtlSeconds)
	return api.TokenResponse{Token: tok, Subject: req.Subject, ExpiresMs: uint64(now.Add(ttl).Unix() * 1000)}, nil
}

func (s *Service) Refresh(ctx context.Context, req api.RefreshRequest) (api.TokenResponse, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return api.TokenResponse{}, err
	}
	if machine(p) {
		return s.renewMachine(ctx, p, req)
	}
	if p.Kind != authn.KindUser {
		return api.TokenResponse{}, rpc.Denied("only user and machine tokens can be refreshed")
	}
	var ttl time.Duration
	if req.TtlSeconds != nil && *req.TtlSeconds > 0 {
		ttl = time.Duration(*req.TtlSeconds) * time.Second
	}
	tok, exp, err := s.issueUser(ctx, p.Subject, ttl, (p.IssuedAt+1)*1000)
	if err != nil {
		return api.TokenResponse{}, err
	}
	return api.TokenResponse{Token: tok, Subject: p.Subject, ExpiresMs: exp}, nil
}

// MachineTokenTTL is the lifetime of a renewed machine token. A machine
// renews before the end, so a short lifetime costs nothing, and a stopped
// machine (store.StopMachine) loses access at most this long after.
const MachineTokenTTL = 30 * 24 * time.Hour

// machine reports whether p is a host that renews its own token: an
// inference host (inference:<name>) or a task runner (runner:<name>).
func machine(p authn.Principal) bool {
	return p.Kind == authn.KindService && machineSubject(p.Subject)
}

func machineSubject(subject string) bool {
	return strings.HasPrefix(subject, "inference:") || strings.HasPrefix(subject, "runner:")
}

// renewMachine issues a new token with the same subject and scopes. It
// cannot add scopes, and it is refused after StopMachine.
func (s *Service) renewMachine(ctx context.Context, p authn.Principal, req api.RefreshRequest) (api.TokenResponse, error) {
	ttl := MachineTokenTTL
	if req.TtlSeconds != nil && *req.TtlSeconds > 0 {
		ttl = min(ttl, time.Duration(*req.TtlSeconds)*time.Second)
	}
	now := s.now()
	if err := s.DB.RenewMachine(ctx, p.Subject, p.IssuedAt*1000, now.UnixMilli()); errors.Is(err, store.ErrMachineStopped) {
		return api.TokenResponse{}, rpc.Denied("renewal of %s is stopped; mint a new token", p.Subject)
	} else if err != nil {
		return api.TokenResponse{}, err
	}
	tok, err := s.issuer(now).Issue(authn.Principal{Subject: p.Subject, Kind: authn.KindService, Scopes: p.Scopes}, ttl)
	if err != nil {
		return api.TokenResponse{}, err
	}
	s.log().Info("machine token renewed", "subject", p.Subject, "ttl_s", int(ttl.Seconds()))
	return api.TokenResponse{Token: tok, Subject: p.Subject, ExpiresMs: uint64(now.Add(ttl).Unix() * 1000)}, nil
}

func token() string {
	b := make([]byte, 32)
	rand.Read(b)
	const a = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	out := make([]byte, len(b))
	for i, c := range b {
		out[i] = a[c&63]
	}
	return string(out)
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
