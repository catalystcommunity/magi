package compose

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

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

// DepCheck is the result of one dependency check.
type DepCheck struct {
	Name string
	Ms   int64
	Err  error
}

// depTimeout is the time limit of one dependency check.
const depTimeout = 5 * time.Second

// releaseDepWindow is the time limit of the check of the release
// controller. In the preflight and in the stabilization window of a
// release of Magi, the controller runs that release, so it is busy, and its
// pod can be out of its Service for some seconds (dev, 2026-12-13): a
// refused dial is not yet a failure. The other checks keep their rule and
// depTimeout. A variable, so that a test can make it short.
var releaseDepWindow = 10 * time.Second

// releaseDepPause is the time between two tries of the release check.
const releaseDepPause = 500 * time.Millisecond

// CheckDeps calls one read operation of each service that Magi uses, with
// the clients of this build. A call that the server does not answer, or an
// answer that this build cannot decode (a contract that does not agree),
// is an error. The operations return records when the installation has
// records, so that the decoder reads real responses, not only empty lists.
func (s *System) CheckDeps(ctx context.Context) []DepCheck {
	ctx = s.AsService(ctx)
	one := uint64(1)
	checks := []struct {
		name string
		call func(context.Context) error
	}{
		{"workflow", func(ctx context.Context) error {
			if _, err := s.Workflow.GetDefinition(ctx, workflowapi.GetDefinitionRequest{Name: CodeChange}); err != nil {
				return err
			}
			_, err := s.Workflow.ListRuns(ctx, workflowapi.ListRunsRequest{Limit: &one})
			return err
		}},
		{"conversation", func(ctx context.Context) error {
			_, err := s.Conversation.ListPersonas(ctx, conversationapi.ListPersonasRequest{})
			return err
		}},
		{"knowledge", func(ctx context.Context) error {
			_, err := s.Knowledge.Search(ctx, knowledgeapi.SearchRequest{Limit: &one})
			return err
		}},
		{"artifacts", func(ctx context.Context) error {
			_, err := s.Artifacts.List(ctx, artifactsapi.ListRequest{Limit: &one})
			return err
		}},
		{"execution", func(ctx context.Context) error {
			_, err := s.Execution.List(ctx, executionapi.ListRequest{Limit: &one})
			return err
		}},
		{"source", func(ctx context.Context) error {
			_, err := s.Source.ListRepos(ctx, sourceapi.ListReposRequest{Limit: &one})
			return err
		}},
		{"speech", func(ctx context.Context) error {
			_, err := s.Speech.ListVoices(ctx, speechapi.ListVoicesRequest{})
			return err
		}},
	}
	// The credentials service keeps the Longhouse sessions of people
	// (MAGI_CREDENTIALS_URL, with GRANTS). The service refuses a list of a
	// service caller with no owner ("owner is required"), so the check names
	// the persona of Magi: no person, no values, and a real query of the
	// database with credentials:read.
	if s.Credentials != nil {
		checks = append(checks, struct {
			name string
			call func(context.Context) error
		}{"credentials", func(ctx context.Context) error {
			owner := Persona
			_, err := s.Credentials.ListCredentials(ctx, credentialsapi.ListCredentialsRequest{Owner: &owner})
			return err
		}})
	}
	limits := map[string]time.Duration{}
	// The egress proxy is a server of Magi: the model calls with
	// MODEL_EGRESS and the sandboxes of the runners go through it. A release
	// rolls it out before Magi, so the preflight of Magi checks the new
	// proxy. The proxy has a NetworkPolicy: on a node other than the node
	// of the proxy, the first dials of a new pod (the preflight pod) are
	// refused until the policy controller adds the address of the pod,
	// about 0.5 s (dev, 2026-12-14: 6 of 7 nodes). So a refused dial is
	// tried again within depTimeout.
	if s.Egress != nil {
		checks = append(checks, struct {
			name string
			call func(context.Context) error
		}{egressService, func(ctx context.Context) error {
			return retryTransient(ctx, releaseDepPause, func(ctx context.Context) error {
				_, err := s.Egress.ListFlows(ctx, egressapi.ListFlowsRequest{Limit: &one})
				return err
			})
		}})
	}
	if s.Release != nil {
		checks = append(checks, struct {
			name string
			call func(context.Context) error
		}{"release", func(ctx context.Context) error {
			return retryTransient(ctx, releaseDepPause, func(ctx context.Context) error {
				_, err := s.Release.ListTargets(ctx, releaseapi.ListTargetsRequest{})
				return err
			})
		}})
		limits["release"] = releaseDepWindow
	}
	out := make([]DepCheck, len(checks))
	var wg sync.WaitGroup
	for i, c := range checks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			limit, ok := limits[c.name]
			if !ok {
				limit = depTimeout
			}
			cctx, cancel := context.WithTimeout(ctx, limit)
			defer cancel()
			start := time.Now()
			err := c.call(cctx)
			out[i] = DepCheck{Name: c.name, Ms: time.Since(start).Milliseconds(), Err: err}
		}()
	}
	wg.Wait()
	return out
}

// retryTransient calls call until it passes, it fails with an error that a
// second try does not change, or ctx ends. Each try gets only the time that
// is left in ctx. The result is the error of the last try.
func retryTransient(ctx context.Context, pause time.Duration, call func(context.Context) error) error {
	for {
		err := call(ctx)
		if err == nil || !transient(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
	}
}

// transient tells if a second try of a call can pass: the connection did
// not open or broke, the answer did not come in time, or the service (or a
// gateway in front of it) was not there. A refusal of the request and an
// answer that this build cannot decode stay the same.
func transient(err error) bool {
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	var e *rpc.Error
	return errors.As(err, &e) && !rpc.Refused(err)
}

// DepsFailed returns a line for each failed check, or nil.
func DepsFailed(cs []DepCheck) []string {
	var bad []string
	for _, c := range cs {
		if c.Err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", c.Name, c.Err))
		}
	}
	return bad
}

// DepsHandler serves the dependency checks: 200 with "name ok" for each
// service, or 503 when a check fails. The release controller uses it during
// the stabilization window. Do not use it as the readiness probe: then one
// service that stops makes all Magi pods unready.
//
// The path can be public, so the answer has no error text (the log has it),
// and the result is kept for 2 seconds, so that callers cannot multiply the
// calls to the services.
func (s *System) DepsHandler() http.Handler {
	var mu sync.Mutex
	var last []DepCheck
	var at time.Time
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if time.Since(at) > 2*time.Second {
			last, at = s.CheckDeps(context.WithoutCancel(r.Context())), time.Now()
			if bad := DepsFailed(last); bad != nil {
				s.Log.Warn("dependency check", "failed", bad)
			}
		}
		cs := last
		mu.Unlock()
		var b strings.Builder
		for _, c := range cs {
			state := "ok"
			if c.Err != nil {
				state = "fail"
			}
			fmt.Fprintf(&b, "%s %s %dms\n", c.Name, state, c.Ms)
		}
		if DepsFailed(cs) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		w.Write([]byte(b.String()))
	})
}
