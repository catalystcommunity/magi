// Package server implements IdentityService: act-as grants and roles.
// People sign in to Magi with linkchain, and linkchain issues the tokens,
// not this service.
package server

import (
	"context"
	"crypto/rand"
	"log/slog"
	"sync"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/identity/api"
	"github.com/catalystcommunity/magi/primitives/identity/store"
)

// Scopes.
const ScopeAdmin = "identity:admin"

// Service implements api.IdentityService.
type Service struct {
	DB        *store.DB
	PublicURL string // such as https://magi.example.local
	Now       func() time.Time
	Log       *slog.Logger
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
