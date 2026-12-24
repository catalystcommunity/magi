package runner

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
	"github.com/catalystcommunity/magi/primitives/execution/envd"
	sourceapi "github.com/catalystcommunity/magi/primitives/source/api"
)

// sourceCtx is the caller of the in-process source service: the runner
// itself, as admin of its own mirrors.
func sourceCtx(ctx context.Context) context.Context {
	return authn.With(ctx, authn.Principal{Subject: "service:runner", Kind: authn.KindService, Scopes: []string{"source:admin"}})
}

// ensureRepos creates the mirror of each configured repository from its
// upstream.
func (r *Runner) ensureRepos(ctx context.Context) error {
	if err := os.MkdirAll(r.Source.Dir, 0o700); err != nil {
		return err
	}
	for name, repo := range r.Cfg.Repos {
		if _, err := r.Source.GetRepo(sourceCtx(ctx), sourceapi.GetRepoRequest{Name: name}); err == nil {
			// The configuration can name a different upstream now: the
			// repository moved to a different forge.
			old, err := r.Source.SetUpstream(name, repo.Upstream)
			if err != nil {
				return fmt.Errorf("repository %s: %w", name, err)
			}
			if old != repo.Upstream {
				r.Log.Info("the upstream of a mirror changed", "repo", name, "from", old, "to", repo.Upstream)
			}
			continue
		} else if rpc.CodeOf(err) != 404 {
			return err
		}
		r.Log.Info("creating mirror", "repo", name, "upstream", repo.Upstream)
		if _, err := r.Source.CreateRepo(sourceCtx(ctx), sourceapi.CreateRepoRequest{
			Name: name, DefaultBranch: ptr(repo.DefaultBranch), Upstream: ptr(repo.Upstream),
		}); err != nil {
			return err
		}
	}
	return nil
}

func (r *Runner) sandboxEnv() map[string]string { return map[string]string{"GOFLAGS": "-mod=mod"} }

// envd returns a client for the envd of an environment.
func (r *Runner) envd(id string) (*envd.Client, error) {
	if !r.Boxes.Alive(id) {
		if !r.Boxes.Exists(id) {
			return nil, rpc.NotFound("environment %s not found", id)
		}
		if err := r.resumeBox(id); err != nil {
			return nil, err
		}
	}
	return r.Boxes.Client(id, r.Boxes.StartTimeout())
}

// startExec serves the execution API that the apprentice uses, on loopback,
// with a bearer secret that only the apprentice gets: 32 random bytes in a
// file of mode 600 (MAGI_TOKEN_FILE of the apprentice). The secret never
// leaves the machine, so it needs no signature: requireSecret compares it.
func (r *Runner) startExec() (func(), error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	secret := base64.RawURLEncoding.EncodeToString(b)
	name := make([]byte, 8)
	rand.Read(name)
	r.execTokenFile = filepath.Join(r.Cfg.StateDir, "apprentice-token-"+hex.EncodeToString(name))
	if err := os.WriteFile(r.execTokenFile, []byte(secret), 0o600); err != nil {
		return nil, err
	}
	// requireSecret authenticates each call, so the rpc server needs no
	// verifier of tokens.
	ops := executionapi.ExecutionServiceOps(&localExec{r: r})
	open := map[string]bool{}
	for op := range ops {
		open["ExecutionService/"+op] = true
	}
	srv := &rpc.Server{Anonymous: open, MaxBody: 64 << 20, Log: r.Log}
	srv.Register("ExecutionService", ops)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	r.execURL = "http://" + l.Addr().String()
	hs := &http.Server{Handler: requireSecret(secret, rpc.Mux(srv, nil))}
	go hs.Serve(l)
	return func() { hs.Close(); os.Remove(r.execTokenFile) }, nil
}

// requireSecret answers 401, in the error form of lib/rpc, to a request
// without the bearer secret. The comparison takes the same time for each
// wrong secret of the same length, so the time of an answer tells nothing
// of the secret.
func requireSecret(secret string, next http.Handler) http.Handler {
	want := []byte("Bearer " + secret)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if subtle.ConstantTimeCompare([]byte(req.Header.Get("Authorization")), want) != 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(rpc.Error{Code: http.StatusUnauthorized, Message: "invalid token"})
			return
		}
		next.ServeHTTP(w, req)
	})
}

// localExec is the execution API of the runner's sandboxes. It offers
// only the operations that the apprentice uses.
type localExec struct{ r *Runner }

var _ executionapi.ExecutionService = (*localExec)(nil)

var errNotHere = rpc.Errorf(http.StatusNotImplemented, "not available on a runner")

func (l *localExec) Create(context.Context, executionapi.CreateRequest) (executionapi.Environment, error) {
	return executionapi.Environment{}, errNotHere
}
func (l *localExec) Get(context.Context, executionapi.GetRequest) (executionapi.Environment, error) {
	return executionapi.Environment{}, errNotHere
}
func (l *localExec) List(context.Context, executionapi.ListRequest) (executionapi.ListResponse, error) {
	return executionapi.ListResponse{}, errNotHere
}
func (l *localExec) Destroy(context.Context, executionapi.DestroyRequest) (executionapi.Environment, error) {
	return executionapi.Environment{}, errNotHere
}
func (l *localExec) Hold(context.Context, executionapi.HoldRequest) (executionapi.Environment, error) {
	return executionapi.Environment{}, errNotHere
}
func (l *localExec) Extend(context.Context, executionapi.ExtendRequest) (executionapi.Environment, error) {
	return executionapi.Environment{}, errNotHere
}

func (l *localExec) Exec(ctx context.Context, req executionapi.ExecRequest) (executionapi.ExecResult, error) {
	c, err := l.r.envd(req.Environment)
	if err != nil {
		return executionapi.ExecResult{}, err
	}
	req.Env = l.r.taskBrowser(req.Environment, req.Env)
	return c.Exec(ctx, req)
}

func (l *localExec) ReadFile(ctx context.Context, req executionapi.ReadFileRequest) (executionapi.FileContent, error) {
	c, err := l.r.envd(req.Environment)
	if err != nil {
		return executionapi.FileContent{}, err
	}
	return c.ReadFile(ctx, req)
}

func (l *localExec) WriteFile(ctx context.Context, req executionapi.WriteFileRequest) (executionapi.WriteFileResponse, error) {
	c, err := l.r.envd(req.Environment)
	if err != nil {
		return executionapi.WriteFileResponse{}, err
	}
	return c.WriteFile(ctx, req)
}

func (l *localExec) ListFiles(ctx context.Context, req executionapi.ListFilesRequest) (executionapi.ListFilesResponse, error) {
	c, err := l.r.envd(req.Environment)
	if err != nil {
		return executionapi.ListFilesResponse{}, err
	}
	return c.ListFiles(ctx, req)
}
