package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	credentialsapi "github.com/catalystcommunity/magi/primitives/credentials/api"
	egressapi "github.com/catalystcommunity/magi/primitives/egress/goapi"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
	releaseapi "github.com/catalystcommunity/magi/primitives/release/goapi"
	sourceapi "github.com/catalystcommunity/magi/primitives/source/api"
	speechapi "github.com/catalystcommunity/magi/primitives/speech/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// TestCheckDeps: an answer that this build cannot decode (here an empty
// CBOR map, as from a server of an older contract) and a server that does
// not answer are failures. The handler gives 503 and no error text.
func TestCheckDeps(t *testing.T) {
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/cbor")
		w.Write([]byte{0xa0})
	}))
	defer old.Close()
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	cfg := Config{Artifacts: old.URL, Conversation: old.URL, Execution: old.URL, Knowledge: old.URL,
		Source: old.URL, Speech: old.URL, Workflow: down.URL, Egress: old.URL, ServiceToken: tokens.Static("t")}
	sys := New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	got := map[string]error{}
	for _, c := range sys.CheckDeps(context.Background()) {
		got[c.Name] = c.Err
	}
	if len(got) != 8 {
		t.Fatalf("checks: %v", got)
	}
	if e := got["egress"]; e == nil || !strings.Contains(e.Error(), "missing") {
		t.Errorf("egress: want a decode error for a missing field, got %v", e)
	}
	if got["workflow"] == nil {
		t.Error("workflow: a server that does not answer passed")
	}
	if e := got["knowledge"]; e == nil || !strings.Contains(e.Error(), "missing") {
		t.Errorf("knowledge: want a decode error for a missing field, got %v", e)
	}

	rec := httptest.NewRecorder()
	sys.DepsHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/healthz/deps", nil))
	body := rec.Body.String()
	if rec.Code != 503 || !strings.Contains(body, "workflow fail") || strings.Contains(body, "missing") || strings.Contains(body, "refused") {
		t.Errorf("handler: %d %q", rec.Code, body)
	}
}

// countRelease is a release controller that counts its list-targets calls.
// With err set, it refuses each call.
type countRelease struct {
	releaseapi.ReleaseService
	calls atomic.Int32
	err   error
}

func (r *countRelease) ListTargets(context.Context, releaseapi.ListTargetsRequest) (releaseapi.ListTargetsResponse, error) {
	r.calls.Add(1)
	if r.err != nil {
		return releaseapi.ListTargetsResponse{}, r.err
	}
	return releaseapi.ListTargetsResponse{Targets: []releaseapi.Target{}}, nil
}

// closedAddr is an address with no listener: a dial to it is refused.
func closedAddr(t *testing.T) string {
	t.Helper()
	// A socket that is bound but does not listen refuses each dial, and it
	// keeps its port until the test ends. A port that the test frees can go
	// to the listener of a parallel test, and then the dial gets an answer.
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(sa.(*syscall.SockaddrInet4).Port))
}

// depsEnv is a System with all dependencies of CheckDeps. knowledge is
// the URL of the knowledge service ("" for a fake that answers). The
// client of the release controller sends its first refused dials to a
// closed port: the release pod is out of its Service.
func depsEnv(t *testing.T, rel *countRelease, knowledge string, refused int32) (*System, *atomic.Int32) {
	t.Helper()
	sys, _, _ := adminEnv(t, Config{Knowledge: knowledge}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ArtifactService":     artifactsapi.ArtifactServiceOps(depArtifacts{}),
		"ConversationService": conversationapi.ConversationServiceOps(&noticeConv{}),
		"ExecutionService":    executionapi.ExecutionServiceOps(depExecution{}),
		"KnowledgeService":    knowledgeapi.KnowledgeServiceOps(&depKnowledge{}),
		"SourceService":       sourceapi.SourceServiceOps(depSource{}),
		"SpeechService":       speechapi.SpeechServiceOps(depSpeech{}),
		"WorkflowService":     workflowapi.WorkflowServiceOps(&depWorkflow{}),
		"ReleaseService":      releaseapi.ReleaseServiceOps(rel),
	})
	closed := closedAddr(t)
	var dials atomic.Int32
	var d net.Dialer
	cl := rpc.NewClient(sys.Cfg.Release, nil)
	cl.HTTP = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dials.Add(1) <= refused {
			addr = closed
		}
		return d.DialContext(ctx, network, addr)
	}}}
	sys.Release = releaseapi.NewReleaseClient(cl)
	return sys, &dials
}

func checksByName(cs []DepCheck) map[string]DepCheck {
	out := map[string]DepCheck{}
	for _, c := range cs {
		out[c.Name] = c
	}
	return out
}

// The preflight of a release reached a release controller that was out of
// its Service for a moment (dev, 2026-12-13: "connect: connection
// refused"). The check of the release controller tries again, and it
// passes. Another dependency keeps its rule: one refused dial fails it.
func TestCheckDepsRetriesARefusedReleaseController(t *testing.T) {
	rel := &countRelease{}
	sys, dials := depsEnv(t, rel, "http://"+closedAddr(t), 1)
	got := checksByName(sys.CheckDeps(context.Background()))
	if len(got) != 8 {
		t.Fatalf("checks: %v", got)
	}
	if c := got["release"]; c.Err != nil {
		t.Fatalf("release: one refused dial failed the check: %v", c.Err)
	}
	if n, c := dials.Load(), rel.calls.Load(); n != 2 || c != 1 {
		t.Fatalf("release: %d dials and %d calls, want 2 and 1", n, c)
	}
	k := got["knowledge"]
	if k.Err == nil || !strings.Contains(k.Err.Error(), "connection refused") {
		t.Fatalf("knowledge: want a refused dial, got %v", k.Err)
	}
	if k.Ms >= releaseDepPause.Milliseconds() {
		t.Fatalf("knowledge: the check took %d ms; it must not try again", k.Ms)
	}
	for _, name := range []string{"workflow", "conversation", "artifacts", "execution", "source", "speech"} {
		if got[name].Err != nil {
			t.Errorf("%s: %v", name, got[name].Err)
		}
	}
}

// A release controller that stays away fails the check at the end of the
// window, with the error of the last dial.
func TestCheckDepsReleaseControllerAwayFails(t *testing.T) {
	old := releaseDepWindow
	releaseDepWindow = 1500 * time.Millisecond
	t.Cleanup(func() { releaseDepWindow = old })
	rel := &countRelease{}
	sys, dials := depsEnv(t, rel, "", 1000)
	start := time.Now()
	c := checksByName(sys.CheckDeps(context.Background()))["release"]
	took := time.Since(start)
	if c.Err == nil || !strings.Contains(c.Err.Error(), "connection refused") {
		t.Fatalf("release: want a refused dial, got %v", c.Err)
	}
	if took < releaseDepWindow-releaseDepPause || took > releaseDepWindow+time.Second {
		t.Fatalf("release: the check ended after %v, want about %v", took, releaseDepWindow)
	}
	if n := dials.Load(); n < 2 || rel.calls.Load() != 0 {
		t.Fatalf("release: %d dials and %d calls, want tries and no call", n, rel.calls.Load())
	}
}

// A release controller that refuses the request gives the same answer at
// a second try: the check fails at once with the refusal.
func TestCheckDepsReleaseControllerRefusalIsNotRetried(t *testing.T) {
	rel := &countRelease{err: rpc.Denied("scope release:read required")}
	sys, _ := depsEnv(t, rel, "", 0)
	c := checksByName(sys.CheckDeps(context.Background()))["release"]
	if c.Err == nil || !strings.Contains(c.Err.Error(), "rpc 403: scope release:read required") {
		t.Fatalf("release: want the refusal, got %v", c.Err)
	}
	if n := rel.calls.Load(); n != 1 {
		t.Fatalf("release: %d calls, want 1", n)
	}
}

// egressFlows is an egress proxy with one flow.
type egressFlows struct{ calls atomic.Int32 }

func (f *egressFlows) ListFlows(_ context.Context, r egressapi.ListFlowsRequest) (egressapi.ListFlowsResponse, error) {
	f.calls.Add(1)
	if deref(r.Limit) != 1 {
		return egressapi.ListFlowsResponse{}, rpc.Invalid("limit %d", deref(r.Limit))
	}
	return egressapi.ListFlowsResponse{Flows: []egressapi.FlowRecord{{Id: "f1", Environment: "env_1", Owner: "user:kim@example.local",
		Destination: "api.example.local:443", Outcome: "sent", Reasons: []string{}, Plugins: []string{}, SecretsUsed: []string{}}}}, nil
}

// The egress proxy is a server of Magi: with MAGI_EGRESS_URL, the
// dependency checks (and so the preflight of a release of Magi) call
// list-flows through the transport. Without it, there is no check.
func TestCheckDepsEgress(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}}
	eg := &egressFlows{}
	srv.Register("EgressService", egressapi.EgressServiceOps(eg))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	defer h.Close()
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"egress:read"}}, time.Hour)
	check := func(cfg Config) (error, bool) {
		cfg.ServiceToken = tokens.Static(tok)
		for _, c := range New(cfg, nil, slog.New(slog.NewTextHandler(io.Discard, nil))).CheckDeps(context.Background()) {
			if c.Name == "egress" {
				return c.Err, true
			}
		}
		return nil, false
	}
	if err, ok := check(Config{Egress: h.URL}); !ok || err != nil || eg.calls.Load() != 1 {
		t.Fatalf("egress check: %v, %v, %d calls", err, ok, eg.calls.Load())
	}
	if _, ok := check(Config{}); ok {
		t.Fatal("a check of egress with no egress proxy")
	}
}

// A new preflight pod on a node other than the node of the egress proxy:
// the NetworkPolicy refuses its first dials for a moment (dev,
// 2026-12-14). The egress check tries again and passes. An egress proxy
// that stays away fails the check within depTimeout.
func TestCheckDepsEgressRetriesARefusedDial(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}}
	eg := &egressFlows{}
	srv.Register("EgressService", egressapi.EgressServiceOps(eg))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	defer h.Close()
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"egress:read"}}, time.Hour)
	closed := closedAddr(t)
	check := func(refused int32) (DepCheck, int32) {
		sys := New(Config{Egress: h.URL, ServiceToken: tokens.Static(tok)}, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
		var dials atomic.Int32
		var d net.Dialer
		cl := rpc.NewClient(h.URL, nil)
		cl.HTTP = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if dials.Add(1) <= refused {
				addr = closed
			}
			return d.DialContext(ctx, network, addr)
		}}}
		sys.Egress = egressapi.NewEgressClient(cl)
		return checksByName(sys.CheckDeps(context.Background()))["egress"], dials.Load()
	}
	if c, n := check(1); c.Err != nil || n != 2 || eg.calls.Load() != 1 {
		t.Fatalf("egress: one refused dial: %v, %d dials, %d calls", c.Err, n, eg.calls.Load())
	}
	start := time.Now()
	c, n := check(1 << 20)
	if c.Err == nil || !strings.Contains(c.Err.Error(), "connection refused") || n < 2 {
		t.Fatalf("egress away: %v, %d dials", c.Err, n)
	}
	if took := time.Since(start); took > depTimeout+time.Second {
		t.Fatalf("egress away: the check took %v, want at most about %v", took, depTimeout)
	}
}

// The dependency checks list the credentials service like the other
// services when Magi uses it (MAGI_CREDENTIALS_URL). An answer that this
// build cannot decode fails the check, and the handler names it.
func TestCheckDepsChecksCredentials(t *testing.T) {
	fake := &fakeCredentials{rows: map[credentialsapi.CredentialRef]credentialsapi.Credential{}}
	sys, _ := depsEnvWith(t, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"CredentialsService": credentialsapi.CredentialsServiceOps(fake),
	})
	got := checksByName(sys.CheckDeps(context.Background()))
	c, ok := got["credentials"]
	if !ok || c.Err != nil {
		t.Fatalf("credentials: checked %v, err %v (checks %v)", ok, c.Err, got)
	}
	if len(got) != 9 {
		t.Fatalf("checks: %v", got)
	}
	if !slices.Equal(fake.calls, []string{"list"}) {
		t.Fatalf("credentials calls: %v", fake.calls)
	}

	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/cbor")
		w.Write([]byte{0xa0})
	}))
	defer old.Close()
	sys.Credentials = credentialsapi.NewCredentialsClient(rpc.NewClient(old.URL, nil))
	c = checksByName(sys.CheckDeps(context.Background()))["credentials"]
	if c.Err == nil || !strings.Contains(c.Err.Error(), "missing") {
		t.Fatalf("credentials: want a decode error for a missing field, got %v", c.Err)
	}
	rec := httptest.NewRecorder()
	sys.DepsHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/healthz/deps", nil))
	if rec.Code != 503 || !strings.Contains(rec.Body.String(), "credentials fail") {
		t.Fatalf("handler: %d %q", rec.Code, rec.Body.String())
	}
}

// The credentials service refuses a list of a service caller with no owner
// (rpc 400 "owner is required"). The check names an owner, so it passes as
// service:magi, and /healthz/deps (the health path and the preflight of a
// release of Magi) answers 200.
func TestCheckDepsCredentialsNamesOwner(t *testing.T) {
	fake := &fakeCredentials{rows: map[credentialsapi.CredentialRef]credentialsapi.Credential{}}
	sys, _ := depsEnvWith(t, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"CredentialsService": credentialsapi.CredentialsServiceOps(fake),
	})
	// The fake has the owner rule of the real service: a list with no owner
	// as service:magi fails for that reason.
	_, err := sys.Credentials.ListCredentials(sys.AsService(context.Background()), credentialsapi.ListCredentialsRequest{})
	if err == nil || !strings.Contains(err.Error(), "owner is required") {
		t.Fatalf("list with no owner: want owner is required, got %v", err)
	}
	if c := checksByName(sys.CheckDeps(context.Background()))["credentials"]; c.Err != nil {
		t.Fatalf("credentials check: %v", c.Err)
	}
	rec := httptest.NewRecorder()
	sys.DepsHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/healthz/deps", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "credentials ok") {
		t.Fatalf("handler: %d %q", rec.Code, rec.Body.String())
	}
}

// depsEnvWith is depsEnv with more services and a release controller that
// answers.
func depsEnvWith(t *testing.T, more map[string]map[string]func(context.Context, []byte) ([]byte, error)) (*System, *countRelease) {
	t.Helper()
	rel := &countRelease{}
	services := map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ArtifactService":     artifactsapi.ArtifactServiceOps(depArtifacts{}),
		"ConversationService": conversationapi.ConversationServiceOps(&noticeConv{}),
		"ExecutionService":    executionapi.ExecutionServiceOps(depExecution{}),
		"KnowledgeService":    knowledgeapi.KnowledgeServiceOps(&depKnowledge{}),
		"SourceService":       sourceapi.SourceServiceOps(depSource{}),
		"SpeechService":       speechapi.SpeechServiceOps(depSpeech{}),
		"WorkflowService":     workflowapi.WorkflowServiceOps(&depWorkflow{}),
		"ReleaseService":      releaseapi.ReleaseServiceOps(rel),
	}
	for k, v := range more {
		services[k] = v
	}
	sys, _, _ := adminEnv(t, Config{}, services)
	return sys, rel
}
