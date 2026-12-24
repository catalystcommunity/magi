// Package tokens gives a Go program of Magi its own bearer token for the
// calls to Magi and to the primitives. A Source has one of two forms:
//
//   - A linkchain credential (Linkchain). The Source gets tokens of the
//     audience "magi" from linkchain through
//     github.com/catalystcommunity/linkchain/tokensource (linkchain
//     docs/design.md sections 5.4 and 7.4). tokensource renews the token
//     before it expires, and renews a machine credential in its file.
//   - A token file (File) with a linkchain access token that a person
//     got for one run of a tool (magi-world and health-eval -token-file).
//     The token does not renew.
//
// The magi1 tokens are removed. A magi1 token in a credential file or in
// a token file is an error, so a magi1 token never goes to linkchain or to
// Magi.
package tokens

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/catalystcommunity/linkchain/tokensource"
)

// Audience is the audience of the linkchain tokens of Magi.
const Audience = "magi"

// Environment variables of the linkchain form (FromEnv).
const (
	EnvLinkchainURL            = "MAGI_LINKCHAIN_URL"
	EnvLinkchainCredentialFile = "MAGI_LINKCHAIN_CREDENTIAL_FILE"
)

// Source gives the current token. A caller asks for the token at each
// call, so that a renewed token is used without a restart.
type Source interface {
	Token(ctx context.Context) (string, error)
}

// Machine is a Source that a machine keeps valid: Keep renews its
// credential until ctx ends, also when the machine makes no calls.
type Machine interface {
	Source
	Keep(ctx context.Context)
}

// Static is a fixed token (tests and tools).
type Static string

// Token gives the fixed token.
func (s Static) Token(context.Context) (string, error) { return string(s), nil }

// Keep does nothing: a fixed token has no renewal.
func (Static) Keep(context.Context) {}

// magi1Prefix starts a token of the removed magi1 format.
const magi1Prefix = "magi1."

// ErrMagi1: a file has a token of the removed magi1 format.
var ErrMagi1 = errors.New("has a magi1 token; magi1 tokens are removed: use a linkchain credential (lib/authn/README.md)")

// File is a token file with a static token, for example a linkchain access
// token for one run of a tool. The Source reads the file at each call, so
// a new token in the file is used without a restart.
type File struct {
	Path string
}

// Token reads the file.
func (f *File) Token(context.Context) (string, error) {
	b, err := os.ReadFile(f.Path)
	if err != nil {
		return "", fmt.Errorf("token file: %w", err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("token file %s is empty", f.Path)
	}
	if strings.HasPrefix(tok, magi1Prefix) {
		return "", fmt.Errorf("token file %s %w", f.Path, ErrMagi1)
	}
	return tok, nil
}

// Keep returns at once: a static token does not renew.
func (f *File) Keep(context.Context) {}

// KeepEvery is the time between two renewal checks of Keep for a linkchain
// credential. tokensource renews at 2/3 of the life of the credential (20
// of 30 days for a machine), so an hour is early enough.
const KeepEvery = time.Hour

// Linkchain gives the tokens of the audience magi from a linkchain
// credential.
type Linkchain struct {
	src *tokensource.Source
	log *slog.Logger
	// every replaces KeepEvery in a test.
	every time.Duration
}

// NewLinkchain gives the linkchain form for the linkchain at baseURL (its
// public URL) and the credential in the file credentialFile. It reads the
// credential file now: a file that is not there, that has no credential,
// or that has a magi1 token is an error. tokensource would send a magi1
// token to linkchain (its legacy renewal), and Magi has no magi1 tokens.
func NewLinkchain(baseURL, credentialFile string, log *slog.Logger, opts ...tokensource.Option) (*Linkchain, error) {
	if b, err := os.ReadFile(credentialFile); err == nil && strings.HasPrefix(strings.TrimSpace(string(b)), magi1Prefix) {
		return nil, fmt.Errorf("credential file %s %w", credentialFile, ErrMagi1)
	}
	src, err := tokensource.New(baseURL, credentialFile, opts...)
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.Default()
	}
	return &Linkchain{src: src, log: log}, nil
}

// Token gives a token of the audience magi. tokensource keeps it and gets
// a new one at 2/3 of its life.
func (l *Linkchain) Token(ctx context.Context) (string, error) {
	return l.src.Token(ctx, Audience)
}

// Keep asks tokensource for the credential each KeepEvery until ctx ends.
// At 2/3 of the life of a machine credential, tokensource renews it and
// writes the file. A service credential does not renew: an admin writes a
// new file before it expires, and the program starts again.
func (l *Linkchain) Keep(ctx context.Context) {
	every := l.every
	if every <= 0 {
		every = KeepEvery
	}
	last := ""
	for {
		cred, err := l.src.Credential(ctx)
		switch {
		case err != nil:
			l.log.Error("linkchain credential", "err", err)
		case last != "" && cred != last:
			l.log.Info("linkchain credential renewed")
		}
		if err == nil {
			last = cred
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// Credential gives the current credential, renewed when it is due.
func (l *Linkchain) Credential(ctx context.Context) (string, error) {
	return l.src.Credential(ctx)
}

// ErrHalf: only one of the two values of the linkchain form is set.
var ErrHalf = errors.New("set both the linkchain URL and the credential file")

// ErrNone: no value of a Source is set.
var ErrNone = errors.New("the linkchain URL and the credential file are required")

// Config selects the form of a Source.
type Config struct {
	// LinkchainURL and CredentialFile select the linkchain form.
	LinkchainURL, CredentialFile string
	// TokenFile is a file with a static token, when the linkchain form is
	// not set. Only a tool that runs for a short time sets it (magi-world
	// and health-eval -token-file): a machine and a service always use the
	// linkchain form.
	TokenFile string
	Log       *slog.Logger
	// Options go to tokensource.New (tests: a clock, an HTTP client).
	Options []tokensource.Option
}

// Load gives the Source of c: the linkchain form when LinkchainURL and
// CredentialFile are set, else the token file. Only one of the two
// linkchain values is ErrHalf, and no value at all is ErrNone.
func Load(c Config) (Machine, error) {
	switch {
	case c.LinkchainURL != "" && c.CredentialFile != "":
		// A nil *Linkchain in a Machine would not be a nil Machine.
		l, err := NewLinkchain(c.LinkchainURL, c.CredentialFile, c.Log, c.Options...)
		if err != nil {
			return nil, err
		}
		return l, nil
	case c.LinkchainURL != "" || c.CredentialFile != "":
		return nil, ErrHalf
	case c.TokenFile != "":
		return &File{Path: c.TokenFile}, nil
	}
	return nil, ErrNone
}

// FromEnv gives the Source of a service: the linkchain form from
// MAGI_LINKCHAIN_URL and MAGI_LINKCHAIN_CREDENTIAL_FILE. The two variables
// are required.
func FromEnv(log *slog.Logger) (Source, error) {
	u, f := os.Getenv(EnvLinkchainURL), os.Getenv(EnvLinkchainCredentialFile)
	if u == "" || f == "" {
		return nil, fmt.Errorf("linkchain credential: %s and %s are required (%s=%q, %s=%q)",
			EnvLinkchainURL, EnvLinkchainCredentialFile, EnvLinkchainURL, u, EnvLinkchainCredentialFile, f)
	}
	m, err := Load(Config{LinkchainURL: u, CredentialFile: f, Log: log})
	if err != nil {
		return nil, fmt.Errorf("linkchain credential (%s, %s): %w", EnvLinkchainURL, EnvLinkchainCredentialFile, err)
	}
	return m, nil
}

// Func gives a function for the clients that take the token as a func()
// string (lib/rpc, lib/revconn). A failure gives "" and a log line: the
// call then fails with 401, and the log tells why.
func Func(src Source, log *slog.Logger) func() string {
	return func() string {
		if src == nil {
			return ""
		}
		ctx, cancel := context.WithTimeout(context.Background(), tokensource.CallTimeout)
		defer cancel()
		tok, err := src.Token(ctx)
		if err != nil && log != nil {
			log.Error("own token", "err", err)
		}
		return tok
	}
}
