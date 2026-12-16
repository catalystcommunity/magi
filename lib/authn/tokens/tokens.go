// Package tokens gives a Go program of Magi its own bearer token for the
// calls to Magi and to the primitives. A Source has one of two forms:
//
//   - A magi1 token file (File). The Source reads the file at each call.
//     A machine (runner:<name>, inference:<name>) renews the token in the
//     file through the identity primitive (lib/authn/renew).
//   - A linkchain credential (Linkchain). The Source gets tokens of the
//     audience "magi" from linkchain through
//     github.com/catalystcommunity/linkchain/tokensource (linkchain
//     docs/design.md sections 5.4 and 7.4). tokensource renews the token
//     before it expires, and renews a machine credential in its file. A
//     magi1 token in the credential file renews at the first call (the
//     legacy renewal of linkchain), so that a machine moves to linkchain
//     with a copy of its token file.
//
// The linkchain form needs the URL of linkchain and the credential file
// together. With them, the linkchain form wins over the token file.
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

	"github.com/catalystcommunity/magi/lib/authn/renew"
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

// File is a magi1 token file.
type File struct {
	Path string
	// Refresh gets a new token for the current one (the refresh call of
	// the identity primitive). Nil: Keep does not renew the file.
	Refresh func(ctx context.Context, current string) (renew.Token, error)
	Log     *slog.Logger
}

// Token reads the file. A file that another process renewed gives the new
// token at the next call.
func (f *File) Token(context.Context) (string, error) {
	b, err := os.ReadFile(f.Path)
	if err != nil {
		return "", fmt.Errorf("token file: %w", err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("token file %s is empty", f.Path)
	}
	return tok, nil
}

// Keep renews the token in the file when 2/3 of its life has passed
// (lib/authn/renew), until ctx ends. Without Refresh it returns at once.
func (f *File) Keep(ctx context.Context) {
	if f.Refresh == nil {
		return
	}
	(&renew.Renewer{File: f.Path, Refresh: f.Refresh, Log: f.Log}).Run(ctx)
}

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
// credential file now: a file that is not there or that has no credential
// is an error.
func NewLinkchain(baseURL, credentialFile string, log *slog.Logger, opts ...tokensource.Option) (*Linkchain, error) {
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
var ErrHalf = errors.New("set both the linkchain URL and the credential file, or neither")

// Config selects the form of a Source.
type Config struct {
	// LinkchainURL and CredentialFile select the linkchain form.
	LinkchainURL, CredentialFile string
	// TokenFile is the magi1 token file, when the linkchain form is not
	// set.
	TokenFile string
	// Refresh renews the magi1 token of a machine (File.Refresh).
	Refresh func(ctx context.Context, current string) (renew.Token, error)
	Log     *slog.Logger
	// Options go to tokensource.New (tests: a clock, an HTTP client).
	Options []tokensource.Option
}

// Load gives the Source of c: the linkchain form when LinkchainURL and
// CredentialFile are set, else the token file. Only one of the two
// linkchain values is ErrHalf. With no value at all, Load gives nil: the
// program has no token.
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
		return &File{Path: c.TokenFile, Refresh: c.Refresh, Log: c.Log}, nil
	}
	return nil, nil
}

// FromEnv gives the Source of a service: the linkchain form from
// MAGI_LINKCHAIN_URL and MAGI_LINKCHAIN_CREDENTIAL_FILE, else the token
// file tokenFile. It reads the token file now, so that a file that is not
// there stops the start, as before. With no value at all, it gives nil.
func FromEnv(tokenFile string, log *slog.Logger) (Source, error) {
	u, f := os.Getenv(EnvLinkchainURL), os.Getenv(EnvLinkchainCredentialFile)
	m, err := Load(Config{LinkchainURL: u, CredentialFile: f, TokenFile: tokenFile, Log: log})
	if errors.Is(err, ErrHalf) {
		return nil, fmt.Errorf("linkchain credential: set both %s and %s, or neither (%s=%q, %s=%q)",
			EnvLinkchainURL, EnvLinkchainCredentialFile, EnvLinkchainURL, u, EnvLinkchainCredentialFile, f)
	}
	if err != nil {
		return nil, fmt.Errorf("linkchain credential (%s, %s): %w", EnvLinkchainURL, EnvLinkchainCredentialFile, err)
	}
	if m == nil {
		return nil, nil
	}
	if fs, ok := m.(*File); ok {
		if _, err := fs.Token(context.Background()); err != nil {
			return nil, err
		}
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
