package server

import (
	"context"
	"crypto/ed25519"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// countQueue is a MemQueue that counts the claims. While hold is set, its
// tasks are not claimable, as a task in a backoff of Corndogs. after runs
// after each empty claim that did not hold.
type countQueue struct {
	MemQueue
	claims atomic.Int32
	hold   atomic.Bool
	after  func()
}

func (q *countQueue) Claim(ctx context.Context, queue string) (*Delivery, error) {
	q.claims.Add(1)
	if q.hold.Load() {
		return nil, nil
	}
	d, err := q.MemQueue.Claim(ctx, queue)
	if d == nil && err == nil && q.after != nil {
		q.after()
	}
	return d, err
}

// waitClaims waits until the queue got n claims.
func (q *countQueue) waitClaims(t *testing.T, n int32) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); q.claims.Load() < n; {
		if time.Now().After(deadline) {
			t.Fatalf("%d claims of the queue, want %d", q.claims.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// claimResult is the result of one claim and the time when it returned.
type claimResult struct {
	r   api.ClaimResponse
	err error
	at  time.Time
}

func claimAsync(w *api.WorkflowClient, worker string, waitMs uint64) <-chan claimResult {
	c := make(chan claimResult, 1)
	go func() {
		r, err := w.Claim(context.Background(), api.ClaimRequest{Queue: "builds", Worker: worker, WaitMs: ptr(waitMs)})
		c <- claimResult{r, err, time.Now()}
	}()
	return c
}

func receive(t *testing.T, c <-chan claimResult) claimResult {
	t.Helper()
	select {
	case got := <-c:
		if got.err != nil {
			t.Fatalf("claim: %v", got.err)
		}
		return got
	case <-time.After(20 * time.Second):
		t.Fatal("the claim did not return")
	}
	return claimResult{}
}

// A submit wakes a waiting claim: it does not wait for the next poll.
func TestClaimWakesOnSubmit(t *testing.T) {
	ctx := context.Background()
	q := &countQueue{}
	e, alice, w := setup(t, q)
	e.svc.ClaimPoll = 10 * time.Second // the poll cannot find the task in time
	must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
	c := claimAsync(w, "w1", 5000)
	q.waitClaims(t, 1)
	run := must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))
	started := time.Now()
	got := receive(t, c)
	if a := got.r.Assignment; a == nil || a.Run != run.Id {
		t.Fatalf("assignment %+v, want run %s", a, run.Id)
	}
	if d := got.at.Sub(started); d > 100*time.Millisecond {
		t.Fatalf("the claim returned %v after the submit, want 100ms or less", d)
	}
}

// One submit wakes all claims of the queue. One of them gets the task; the
// others wait again, and the next submit wakes them.
func TestClaimWakesAllWaiters(t *testing.T) {
	ctx := context.Background()
	q := &countQueue{}
	e, alice, w := setup(t, q)
	e.svc.ClaimPoll = 10 * time.Second
	must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
	cs := []<-chan claimResult{claimAsync(w, "w1", 2000), claimAsync(w, "w2", 2000), claimAsync(w, "w3", 2000)}
	q.waitClaims(t, 3)

	// next returns the first claim that returns, and its index.
	next := func() (int, claimResult) {
		t.Helper()
		var got claimResult
		for deadline := time.After(time.Second); ; {
			for i, c := range cs {
				if c == nil {
					continue
				}
				select {
				case got = <-c:
					cs[i] = nil
					return i, got
				default:
				}
			}
			select {
			case <-deadline:
				t.Fatal("no claim returned")
			case <-time.After(time.Millisecond):
			}
		}
	}

	run1 := must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))
	started := time.Now()
	_, got := next()
	if a := got.r.Assignment; got.err != nil || a == nil || a.Run != run1.Id || got.at.Sub(started) > 100*time.Millisecond {
		t.Fatalf("first claim: %+v %v after %v, want run %s in 100ms", a, got.err, got.at.Sub(started), run1.Id)
	}
	// Each of the 3 claims tried the queue again after the wake.
	q.waitClaims(t, 6)
	time.Sleep(50 * time.Millisecond)
	for i, c := range cs {
		select {
		case got := <-c:
			t.Fatalf("claim %d returned without a task: %+v %v", i, got.r, got.err)
		default:
		}
	}

	run2 := must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))
	started = time.Now()
	_, got = next()
	if a := got.r.Assignment; got.err != nil || a == nil || a.Run != run2.Id || got.at.Sub(started) > 100*time.Millisecond {
		t.Fatalf("second claim: %+v %v after %v, want run %s in 100ms", a, got.err, got.at.Sub(started), run2.Id)
	}
	// The last claim gets no task when its wait ends.
	for _, c := range cs {
		if c != nil {
			if got := receive(t, c); got.r.Assignment != nil {
				t.Fatalf("third claim: %+v, want no assignment", got.r.Assignment)
			}
		}
	}
}

// A submit after an empty claim and before the start of the wait is not
// lost: the claim tries the queue again at once.
func TestClaimDoesNotLoseAWakeBeforeItsWait(t *testing.T) {
	ctx := context.Background()
	q := &countQueue{}
	e, alice, w := setup(t, q)
	e.svc.ClaimPoll = 10 * time.Second
	must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
	// The hook runs in the claim, after the empty claim of the queue.
	type startedRun struct {
		run api.Run
		err error
		at  time.Time
	}
	var once sync.Once
	sr := make(chan startedRun, 1)
	q.after = func() {
		once.Do(func() {
			run, err := alice.Start(ctx, api.StartRequest{Definition: "change"})
			sr <- startedRun{run, err, time.Now()}
		})
	}
	got := receive(t, claimAsync(w, "w1", 5000))
	var s startedRun
	select {
	case s = <-sr:
	default:
		t.Fatal("the claim did not run the hook")
	}
	if s.err != nil {
		t.Fatal(s.err)
	}
	if a := got.r.Assignment; a == nil || a.Run != s.run.Id {
		t.Fatalf("assignment %+v, want run %s", a, s.run.Id)
	}
	if d := got.at.Sub(s.at); d > 100*time.Millisecond {
		t.Fatalf("the claim returned %v after the submit, want 100ms or less", d)
	}
}

// The poll finds a task that the queue makes claimable by itself, with no
// submit of this service (for example at the end of a backoff in Corndogs).
func TestClaimPollFindsATaskOfTheQueue(t *testing.T) {
	ctx := context.Background()
	q := &countQueue{}
	q.hold.Store(true)
	_, alice, w := setup(t, q)
	must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
	c := claimAsync(w, "w1", 8000)
	q.waitClaims(t, 1)
	run := must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))
	// The wake of the submit finds no claimable task.
	q.waitClaims(t, 2)
	n := q.claims.Load()
	q.hold.Store(false)
	released := time.Now()
	got := receive(t, c)
	if a := got.r.Assignment; a == nil || a.Run != run.Id {
		t.Fatalf("assignment %+v, want run %s", a, run.Id)
	}
	if d := got.at.Sub(released); d > 3*time.Second {
		t.Fatalf("the poll found the task after %v, want 3s or less (first interval 1s)", d)
	}
	if got := q.claims.Load(); got != n+1 {
		t.Fatalf("%d claims after the release, want 1", got-n)
	}
}

// An idle claim polls with a backoff from 1s up to 5s: in a wait of 10s
// it tries the queue at 0, 1, 3, 7 and 10 seconds, not each 200 ms.
func TestIdleClaimPollsWithBackoff(t *testing.T) {
	t.Parallel()
	q := &countQueue{}
	svc := &Service{Queue: q}
	rs := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": testPub}}}
	rs.Register("WorkflowService", api.WorkflowServiceOps(svc))
	hs := httptest.NewServer(rpc.Mux(rs, nil))
	t.Cleanup(hs.Close)
	e := &env{url: hs.URL, issuer: &authn.Issuer{Name: "test", KeyID: "k1", Key: testPriv}}
	w := e.as(t, "service:apprentice", ScopeWorker)
	start := time.Now()
	got := receive(t, claimAsync(w, "w1", 10_000))
	if got.r.Assignment != nil {
		t.Fatalf("assignment %+v from an empty queue", got.r.Assignment)
	}
	if d := got.at.Sub(start); d < 10*time.Second {
		t.Fatalf("the claim returned after %v, want the wait of 10s", d)
	}
	if n := q.claims.Load(); n < 3 || n > 5 {
		t.Fatalf("%d claims of the queue in 10s, want 3 to 5", n)
	}
}
