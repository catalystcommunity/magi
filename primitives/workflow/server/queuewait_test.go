package server

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corndogs "github.com/CatalystCommunity/corndogs/clients/corndogs"
	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// gate is a feature check that fails with a transport error until open.
type gate struct {
	open  atomic.Bool
	tries atomic.Int32
}

var errRefused = errors.New("dial tcp corndogs.example.local:5080: connect: connection refused")

func (g *gate) check(context.Context) error {
	g.tries.Add(1)
	if !g.open.Load() {
		return errRefused
	}
	return nil
}

// waitTries waits until the check ran n times.
func (g *gate) waitTries(t *testing.T, n int32) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); g.tries.Load() < n; {
		if time.Now().After(deadline) {
			t.Fatalf("%d tries of the feature check, want %d", g.tries.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// A queue that restarts fails the feature check for some tries. The
// service waits for it: claim answers 503 until a check passed, and each
// failed try is a warning with its error.
func TestWaitQueueRetriesUntilTheQueueAnswers(t *testing.T) {
	var logs syncBuffer
	g := &gate{}
	svc := &Service{Queue: &MemQueue{}, Log: slog.New(slog.NewTextHandler(&logs, nil)), QueueCheck: g.check, QueueRetry: time.Millisecond}
	rs := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": testPub}}}
	rs.Register("WorkflowService", api.WorkflowServiceOps(svc))
	hs := httptest.NewServer(rpc.Mux(rs, svc.QueueReady))
	t.Cleanup(hs.Close)
	e := &env{url: hs.URL, issuer: &authn.Issuer{Name: "test", KeyID: "k1", Key: testPriv}}
	w := e.as(t, "service:apprentice", ScopeWorker)

	done := make(chan error, 1)
	go func() { done <- svc.WaitQueue(context.Background()) }()
	g.waitTries(t, 3)
	if err := svc.QueueReady(); err == nil {
		t.Fatal("ready before the feature check passed")
	}
	_, err := w.Claim(context.Background(), api.ClaimRequest{Queue: "builds", Worker: "w1"})
	var re *rpc.Error
	if !errors.As(err, &re) || re.Code != 503 || re.Message != "the queue is not ready" {
		t.Fatalf("claim before the check: got %v, want 503 the queue is not ready", err)
	}

	g.open.Store(true)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitQueue: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitQueue did not return after the queue answered")
	}
	if err := svc.QueueReady(); err != nil {
		t.Fatalf("not ready after the check passed: %v", err)
	}
	if r, err := w.Claim(context.Background(), api.ClaimRequest{Queue: "builds", Worker: "w1"}); err != nil || r.Assignment != nil {
		t.Fatalf("claim after the check: %+v %v, want no assignment and no error", r, err)
	}
	warns := 0
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, `msg="queue feature check failed"`) {
			if !strings.Contains(line, errRefused.Error()) {
				t.Fatalf("the warning has no error: %s", line)
			}
			warns++
		}
	}
	if warns < 3 {
		t.Fatalf("%d warnings of a failed check, want 3 or more:\n%s", warns, logs.String())
	}
}

// A queue that answers that it does not have a feature gets the same
// answer on each try: WaitQueue returns the error after one try.
func TestWaitQueueStopsForAMissingFeature(t *testing.T) {
	var tries int
	missing := fmt.Errorf("corndogs: %w", &corndogs.ClientError{Err: fmt.Errorf("%w: feature %q (server 0.7.0)", corndogs.ErrUnsupported, corndogs.FeatureTaskGuards)})
	svc := &Service{Queue: &MemQueue{}, QueueRetry: time.Millisecond, QueueCheck: func(context.Context) error {
		tries++
		return missing
	}}
	err := svc.WaitQueue(context.Background())
	if !errors.Is(err, corndogs.ErrUnsupported) || !strings.Contains(err.Error(), `feature "task-guards-v1"`) {
		t.Fatalf("got %v, want the missing feature task-guards-v1", err)
	}
	if tries != 1 {
		t.Fatalf("%d tries, want 1", tries)
	}
	if svc.QueueReady() == nil {
		t.Fatal("ready after a check that found a missing feature")
	}
}

// A stop signal ends the wait.
func TestWaitQueueEndsWithItsContext(t *testing.T) {
	g := &gate{}
	svc := &Service{Queue: &MemQueue{}, QueueRetry: time.Millisecond, QueueCheck: g.check}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- svc.WaitQueue(ctx) }()
	g.waitTries(t, 2)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitQueue did not return after the stop")
	}
}

// Before the feature check passed, a transition keeps its queue work in
// the database. The sweep sends it after the check.
func TestQueueWorkWaitsForTheCheck(t *testing.T) {
	ctx := context.Background()
	oldSettle := settleMs
	settleMs = 0
	t.Cleanup(func() { settleMs = oldSettle })
	q := &MemQueue{}
	e, alice, w := setup(t, q)
	g := &gate{}
	e.svc.QueueCheck, e.svc.QueueRetry = g.check, time.Millisecond
	must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
	run := must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))
	if n := len(q.tasks); n != 0 {
		t.Fatalf("%d queue tasks before the check, want 0", n)
	}
	if n := openTasks(t, e); n != 1 {
		t.Fatalf("%d open tasks in the database, want 1", n)
	}
	g.open.Store(true)
	if err := e.svc.WaitQueue(ctx); err != nil {
		t.Fatal(err)
	}
	e.svc.SweepOnce(ctx)
	if a := claim(t, w, "builds", 60000); a.Run != run.Id {
		t.Fatalf("claim after the check: %+v, want run %s", a, run.Id)
	}
}
