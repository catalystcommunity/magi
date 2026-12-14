package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/workflow/api"
	"github.com/catalystcommunity/magi/primitives/workflow/store"
)

var testPub, testPriv, _ = ed25519.GenerateKey(rand.Reader)

type env struct {
	svc     *Service
	st      *store.Store
	url     string
	issuer  *authn.Issuer
	clients map[string]*api.WorkflowClient
}

// testDB creates a database for one test and drops it afterwards.
func testDB(t *testing.T) string {
	base := os.Getenv("MAGI_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("MAGI_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	name := "wf_test_" + strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(newID("")))
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)")
		admin.Close(ctx)
	})
	u, _ := url.Parse(base)
	u.Path = "/" + name
	return u.String()
}

// backends returns the queues to test: memory always, Corndogs when
// MAGI_TEST_CORNDOGS_URL is set.
func backends(t *testing.T, run func(t *testing.T, q func(t *testing.T) Queue)) {
	t.Run("memory", func(t *testing.T) { run(t, func(*testing.T) Queue { return &MemQueue{} }) })
	t.Run("corndogs", func(t *testing.T) {
		addr := os.Getenv("MAGI_TEST_CORNDOGS_URL")
		if addr == "" {
			t.Skip("MAGI_TEST_CORNDOGS_URL is not set")
		}
		run(t, func(t *testing.T) Queue {
			q, err := NewCorndogs(context.Background(), addr, "test."+newID("")+".")
			if err != nil {
				t.Fatal(err)
			}
			return q
		})
	})
}

func newEnv(t *testing.T, dbURL string, q Queue) *env {
	ctx := context.Background()
	st, err := store.Open(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: testPriv}
	svc := &Service{Store: st, Queue: q, ClaimPoll: 50 * time.Millisecond, WatchPoll: 50 * time.Millisecond}
	rs := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": testPub}}}
	rs.Register("WorkflowService", api.WorkflowServiceOps(svc))
	hs := httptest.NewServer(rpc.Mux(rs, nil))
	t.Cleanup(hs.Close)
	return &env{svc: svc, st: st, url: hs.URL, issuer: iss, clients: map[string]*api.WorkflowClient{}}
}

// as returns a client for subject with scopes.
func (e *env) as(t *testing.T, subject string, scopes ...string) *api.WorkflowClient {
	kind := authn.KindUser
	if strings.HasPrefix(subject, "service:") {
		kind = authn.KindService
	}
	tok, err := e.issuer.Issue(authn.Principal{Subject: subject, Kind: kind, Scopes: scopes}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return api.NewWorkflowClient(rpc.NewClient(e.url, rpc.StaticToken(tok)))
}

func setup(t *testing.T, q Queue) (*env, *api.WorkflowClient, *api.WorkflowClient) {
	e := newEnv(t, testDB(t), q)
	return e, e.as(t, "user:alice@example.local"), e.as(t, "service:apprentice", ScopeWorker)
}

func code(t *testing.T, err error, want int) {
	t.Helper()
	if got := rpc.CodeOf(err); got != want {
		t.Fatalf("error code %d (%v), want %d", got, err, want)
	}
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func claim(t *testing.T, w *api.WorkflowClient, queue string, leaseMs uint64) *api.Assignment {
	t.Helper()
	r, err := w.Claim(context.Background(), api.ClaimRequest{Queue: queue, Worker: "w1", WaitMs: ptr(uint64(3000)), LeaseMs: ptr(leaseMs)})
	if err != nil || r.Assignment == nil {
		t.Fatalf("claim %s: %+v %v", queue, r, err)
	}
	return r.Assignment
}

func TestTaskHumanTask(t *testing.T) {
	backends(t, func(t *testing.T, q func(*testing.T) Queue) {
		ctx := context.Background()
		e, alice, w := setup(t, q(t))
		bob := e.as(t, "user:bob@example.local")
		admin := e.as(t, "user:root@example.local", ScopeAdmin)

		def := must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
		if def.Revision != 1 {
			t.Fatalf("revision %d", def.Revision)
		}
		_, err := bob.PutDefinition(ctx, testDef())
		code(t, err, 403) // alice owns the name
		bad := testDef()
		bad.Start = "nope"
		_, err = alice.PutDefinition(ctx, bad)
		code(t, err, 400)
		if got := must[api.Definition](t)(bob.GetDefinition(ctx, api.GetDefinitionRequest{Name: "change"})); got.Revision != 1 || len(got.Steps) != 3 {
			t.Fatalf("get-definition: %+v", got)
		}

		run := must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change", Key: ptr("k1"), Vars: map[string]string{"repo": "magi"}}))
		again := must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change", Key: ptr("k1")}))
		if again.Id != run.Id || run.Status != RunRunning || run.History[0].Status != StepPending {
			t.Fatalf("idempotent start: %s %s %+v", run.Id, again.Id, run)
		}
		_, err = bob.Start(ctx, api.StartRequest{Definition: "change", Owner: ptr("user:alice@example.local")})
		code(t, err, 403)
		other := must[api.Run](t)(e.as(t, "service:magi", ScopeActAs).Start(ctx, api.StartRequest{Definition: "change", Owner: ptr("user:carol@example.local")}))
		if other.Owner != "user:carol@example.local" {
			t.Fatalf("act-as owner: %s", other.Owner)
		}

		// A new revision does not change a running run.
		d2 := testDef()
		d2.Description = ptr("second")
		if must[api.Definition](t)(alice.PutDefinition(ctx, d2)).Revision != 2 {
			t.Fatal("revision 2 expected")
		}

		_, err = alice.Claim(ctx, api.ClaimRequest{Queue: "builds", Worker: "x"})
		code(t, err, 403) // needs workflow:worker
		a := claim(t, w, "builds", 60000)
		if a.Step != "build" || a.Attempt != 1 || a.Vars["repo"] != "magi" || a.Owner != "user:alice@example.local" {
			t.Fatalf("assignment: %+v", a)
		}
		must[api.Ack](t)(w.Heartbeat(ctx, api.HeartbeatRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, LeaseMs: ptr(uint64(60000))}))
		must[api.Ack](t)(w.Progress(ctx, api.ProgressRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Note: "compiling", Ref: ptr("log:1")}))
		_, err = w.Progress(ctx, api.ProgressRequest{Run: a.Run, Step: a.Step, Claim: "clm_wrong", Note: "x"})
		code(t, err, 409)

		// watch-run returns when the run changes.
		before := must[api.Run](t)(alice.GetRun(ctx, api.GetRunRequest{Id: a.Run}))
		if before.History[0].Status != StepClaimed || len(before.History[0].Progress) != 1 {
			t.Fatalf("claimed run: %+v", before.History[0])
		}
		start := time.Now()
		quiet := must[api.Run](t)(alice.WatchRun(ctx, api.WatchRunRequest{Id: a.Run, AfterMs: before.UpdatedMs, WaitMs: ptr(uint64(300))}))
		if quiet.UpdatedMs != before.UpdatedMs || time.Since(start) < 250*time.Millisecond {
			t.Fatalf("watch-run without a change returned early: %v", time.Since(start))
		}
		watched := make(chan api.Run, 1)
		go func() {
			r, _ := alice.WatchRun(ctx, api.WatchRunRequest{Id: a.Run, AfterMs: before.UpdatedMs, WaitMs: ptr(uint64(10000))})
			watched <- r
		}()
		time.Sleep(200 * time.Millisecond)
		// A step cannot change a variable that the run started with (for
		// whom and where the run works), and cannot write the variables of
		// the workflow service. The step stays claimed.
		for _, bad := range []map[string]string{{"repo": "other"}, {"artifact": "art_1", "repo": "other"}, {StartKeysVar: ""}, {"workflow.x": "1"}} {
			_, err = w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: "ok", Outputs: bad})
			code(t, err, 400)
		}
		if got := must[api.Run](t)(alice.GetRun(ctx, api.GetRunRequest{Id: a.Run})); got.Vars["repo"] != "magi" || got.Vars["artifact"] != "" ||
			got.CurrentStep != "build" || got.Vars[StartKeysVar] != "repo" {
			t.Fatalf("after refused outputs: %+v", got)
		}
		_, err = alice.Start(ctx, api.StartRequest{Definition: "change", Vars: map[string]string{"workflow.x": "1"}})
		code(t, err, 400)
		if k := protectedOutput(map[string]string{StartKeysVar: "repo\nreminded", "repo": "magi", "reminded": "1"}, map[string]string{"reminded": "1", "new": "x"}); k != "" {
			t.Fatalf("an output with the same value was refused: %s", k)
		}
		if k := protectedOutput(map[string]string{"repo": "magi"}, map[string]string{"repo": "other"}); k != "" {
			t.Fatalf("a run from before the start keys is protected: %s", k)
		}
		r := must[api.Run](t)(w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: "ok", Outputs: map[string]string{"artifact": "art_1"}}))
		if r.Status != RunWaiting || r.CurrentStep != "review" || r.History[1].Status != StepWaiting {
			t.Fatalf("after build: %+v", r)
		}
		select {
		case got := <-watched:
			if got.UpdatedMs <= before.UpdatedMs || got.Status != RunWaiting {
				t.Fatalf("watch-run: %+v", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("watch-run did not return after a change")
		}
		_, err = w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: "ok"})
		code(t, err, 409) // the claim is finished

		// Decisions.
		_, err = bob.Decide(ctx, api.DecideRequest{Run: a.Run, Step: "review", Outcome: "approve"})
		code(t, err, 403)
		_, err = alice.Decide(ctx, api.DecideRequest{Run: a.Run, Step: "review", Outcome: "maybe"})
		code(t, err, 400)
		_, err = alice.Decide(ctx, api.DecideRequest{Run: a.Run, Step: "build", Outcome: "approve"})
		code(t, err, 409)
		decider := e.as(t, "user:dana@example.local", ScopeDecide)
		// The vars of a decision follow the rules of the outputs of a step.
		// The step stays waiting.
		for _, bad := range []map[string]string{{"repo": "other"}, {"workflow.x": "1"}} {
			_, err = decider.Decide(ctx, api.DecideRequest{Run: a.Run, Step: "review", Outcome: "approve", Vars: bad})
			code(t, err, 400)
			if !strings.Contains(err.Error(), "would change a variable that the run started with") {
				t.Fatalf("refused vars %v: %v", bad, err)
			}
		}
		r = must[api.Run](t)(decider.Decide(ctx, api.DecideRequest{Run: a.Run, Step: "review", Outcome: "approve", Comment: ptr("looks good"),
			Vars: map[string]string{"review.comments": `["looks good"]`, "repo": "magi"}}))
		if r.Status != RunRunning || r.CurrentStep != "deploy" || *r.History[1].DecidedBy != "user:dana@example.local" || r.Vars["review.comment"] != "looks good" ||
			r.Vars["review.comments"] != `["looks good"]` || r.Vars["repo"] != "magi" {
			t.Fatalf("after decide: %+v", r)
		}

		d := claim(t, w, "deploys", 60000)
		r = must[api.Run](t)(w.Complete(ctx, api.CompleteRequest{Run: d.Run, Step: d.Step, Claim: d.Claim, Outcome: "ok"}))
		if r.Status != RunSucceeded || len(r.History) != 3 || r.Vars["artifact"] != "art_1" || r.Revision != 1 {
			t.Fatalf("final: %+v", r)
		}
		for i, want := range []string{"build", "review", "deploy"} {
			if r.History[i].Step != want || r.History[i].EndedMs == nil {
				t.Fatalf("history %d: %+v", i, r.History[i])
			}
		}

		// Read access and listing.
		_, err = bob.GetRun(ctx, api.GetRunRequest{Id: r.Id})
		code(t, err, 404)
		if n := len(must[api.ListRunsResponse](t)(alice.ListRuns(ctx, api.ListRunsRequest{})).Runs); n != 1 {
			t.Fatalf("alice runs: %d", n)
		}
		if n := len(must[api.ListRunsResponse](t)(bob.ListRuns(ctx, api.ListRunsRequest{})).Runs); n != 0 {
			t.Fatalf("bob runs: %d", n)
		}
		if n := len(must[api.ListRunsResponse](t)(admin.ListRuns(ctx, api.ListRunsRequest{})).Runs); n != 2 {
			t.Fatalf("admin runs: %d", n)
		}
		if n := len(must[api.ListRunsResponse](t)(admin.ListRuns(ctx, api.ListRunsRequest{Status: ptr(RunSucceeded)})).Runs); n != 1 {
			t.Fatalf("admin succeeded runs: %d", n)
		}
		// Active: the run that is not done. Var: the runs with that value.
		if l := must[api.ListRunsResponse](t)(admin.ListRuns(ctx, api.ListRunsRequest{Active: ptr(true)})).Runs; len(l) != 1 || l[0].Id != other.Id {
			t.Fatalf("active runs: %+v", l)
		}
		for v, want := range map[string]int{"artifact=art_1": 1, "artifact=art_2": 0, "nothing=": 0} {
			if n := len(must[api.ListRunsResponse](t)(admin.ListRuns(ctx, api.ListRunsRequest{Var: ptr(v)})).Runs); n != want {
				t.Fatalf("runs with %s: %d, want %d", v, n, want)
			}
		}
		if n := len(must[api.ListRunsResponse](t)(admin.ListRuns(ctx, api.ListRunsRequest{Active: ptr(true), Var: ptr("artifact=art_1")})).Runs); n != 0 {
			t.Fatalf("active runs with artifact=art_1: %d", n)
		}
		_, err = admin.ListRuns(ctx, api.ListRunsRequest{Var: ptr("no-value")})
		code(t, err, 400)
		_, err = admin.ListRuns(ctx, api.ListRunsRequest{Var: ptr("")})
		code(t, err, 400)

		// Cancel the other run; its queued task is closed.
		_, err = bob.Cancel(ctx, api.CancelRequest{Id: other.Id})
		code(t, err, 404)
		c := must[api.Run](t)(admin.Cancel(ctx, api.CancelRequest{Id: other.Id, Reason: ptr("test")}))
		if c.Status != RunCancelled || c.History[0].Status != StepCancelled {
			t.Fatalf("cancel: %+v", c)
		}
		if got := must[api.ClaimResponse](t)(w.Claim(ctx, api.ClaimRequest{Queue: "builds", Worker: "w1", WaitMs: ptr(uint64(300))})); got.Assignment != nil {
			t.Fatalf("claimed a cancelled task: %+v", got.Assignment)
		}
		if n := openTasks(t, e); n != 0 {
			t.Fatalf("%d open tasks", n)
		}
	})
}

func TestRetryAndFail(t *testing.T) {
	backends(t, func(t *testing.T, q func(*testing.T) Queue) {
		ctx := context.Background()
		_, alice, w := setup(t, q(t))
		must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
		run := must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))

		a := claim(t, w, "builds", 60000)
		r := must[api.Run](t)(w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: "retry"}))
		if r.Status != RunRunning || len(r.History) != 2 || r.History[0].Status != StepFailed || r.History[1].Attempt != 2 {
			t.Fatalf("after retry: %+v", r)
		}
		a = claim(t, w, "builds", 60000)
		if a.Attempt != 2 {
			t.Fatalf("attempt %d", a.Attempt)
		}
		r = must[api.Run](t)(w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: "retry"}))
		if r.Status != RunFailed || r.Error == nil {
			t.Fatalf("retry past max_attempts: %+v", r)
		}

		run = must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))
		a = claim(t, w, "builds", 60000)
		if a.Run != run.Id {
			t.Fatalf("claimed %s, want %s", a.Run, run.Id)
		}
		r = must[api.Run](t)(w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: "fail", Error: ptr("compile error")}))
		if r.Status != RunFailed || *r.Error != "step build failed: compile error" {
			t.Fatalf("fail: %+v", r)
		}
	})
}

func TestLeaseExpiry(t *testing.T) {
	backends(t, func(t *testing.T, q func(*testing.T) Queue) {
		ctx := context.Background()
		e, alice, w := setup(t, q(t))
		old := MaxLost
		MaxLost = 1
		t.Cleanup(func() { MaxLost = old })
		must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
		must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))

		// A lease that is over is not a lost claim before the sweep ends it:
		// a worker that could not reach the service keeps its step with a
		// late heartbeat.
		a := claim(t, w, "builds", 1000)
		time.Sleep(1100 * time.Millisecond)
		must[api.Ack](t)(w.Heartbeat(ctx, api.HeartbeatRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, LeaseMs: ptr(uint64(1000))}))
		e.svc.SweepOnce(ctx)
		r := must[api.Run](t)(alice.GetRun(ctx, api.GetRunRequest{Id: a.Run}))
		if len(r.History) != 1 || r.History[0].Status != StepClaimed {
			t.Fatalf("after a late heartbeat: %+v", r.History)
		}

		time.Sleep(1100 * time.Millisecond)
		e.svc.SweepOnce(ctx)
		_, err := w.Heartbeat(ctx, api.HeartbeatRequest{Run: a.Run, Step: a.Step, Claim: a.Claim})
		code(t, err, 409)
		r = must[api.Run](t)(alice.GetRun(ctx, api.GetRunRequest{Id: a.Run}))
		if len(r.History) != 2 || *r.History[0].Outcome != "expired" || r.History[1].Attempt != 2 || r.History[1].Status != StepPending {
			t.Fatalf("after expiry: %+v", r.History)
		}

		b := claim(t, w, "builds", 1000)
		if b.Attempt != 2 || b.Claim == a.Claim {
			t.Fatalf("second claim: %+v", b)
		}
		_, err = w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: "ok"})
		code(t, err, 409) // stale claim of attempt 1

		time.Sleep(1100 * time.Millisecond)
		e.svc.SweepOnce(ctx)
		r = must[api.Run](t)(alice.GetRun(ctx, api.GetRunRequest{Id: a.Run}))
		if r.Status != RunFailed || len(r.History) != 2 || !strings.Contains(*r.Error, "lost its worker 2 times") {
			t.Fatalf("after more than MaxLost expiries: %+v", r)
		}
		if n := openTasks(t, e); n != 0 {
			t.Fatalf("%d open tasks", n)
		}
		_, err = w.Complete(ctx, api.CompleteRequest{Run: b.Run, Step: b.Step, Claim: b.Claim, Outcome: "ok"})
		code(t, err, 409)
	})
}

// A worker that is lost does not use the attempts of the step: a restart
// of a part of the system must not fail a run. The step in the test has 2
// attempts.
func TestLostWorkerKeepsTheAttempts(t *testing.T) {
	backends(t, func(t *testing.T, q func(*testing.T) Queue) {
		ctx := context.Background()
		e, alice, w := setup(t, q(t))
		must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
		run := must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))

		// Three leases expire, and the worker gives the step back two times.
		for i := 1; i <= 5; i++ {
			a := claim(t, w, "builds", 1000) // the shortest lease
			if a.Attempt != uint64(i) {
				t.Fatalf("attempt %d, want %d", a.Attempt, i)
			}
			if i%2 == 0 {
				r := must[api.Run](t)(w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: OutcomeLost}))
				if r.Status != RunRunning || r.History[i-1].Status != StepFailed || *r.History[i-1].Outcome != OutcomeLost {
					t.Fatalf("after the worker gave the step back: %+v", r)
				}
				continue
			}
			time.Sleep(1100 * time.Millisecond)
			e.svc.SweepOnce(ctx)
		}
		// The step has its 2 attempts still: one retry, then the result.
		a := claim(t, w, "builds", 60000)
		r := must[api.Run](t)(w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: "retry"}))
		if r.Status != RunRunning {
			t.Fatalf("the first retry after 5 lost workers: %+v", r)
		}
		a = claim(t, w, "builds", 60000)
		r = must[api.Run](t)(w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: "ok"}))
		if r.Id != run.Id || r.Status != RunWaiting || r.CurrentStep != "review" || len(r.History) != 8 {
			t.Fatalf("after the result: %+v", r)
		}
	})
}

// A definition cannot make "the worker gave the step back" a result of
// the step.
func TestLostIsNotAResultOfAStep(t *testing.T) {
	backends(t, func(t *testing.T, q func(*testing.T) Queue) {
		ctx := context.Background()
		_, alice, w := setup(t, q(t))
		d := testDef()
		d.Steps[0].Next[OutcomeLost] = ""
		must[api.Definition](t)(alice.PutDefinition(ctx, d))
		must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))
		a := claim(t, w, "builds", 60000)
		r := must[api.Run](t)(w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: OutcomeLost}))
		if r.Status != RunRunning || r.CurrentStep != "build" || len(r.History) != 2 || r.History[1].Attempt != 2 {
			t.Fatalf("after a step that was given back: %+v", r)
		}
	})
}

// The spend that a worker reports with its progress stays in the attempt,
// also after the worker gave the step back. A bad amount is refused.
func TestProgressKeepsTheCost(t *testing.T) {
	backends(t, func(t *testing.T, q func(*testing.T) Queue) {
		ctx := context.Background()
		_, alice, w := setup(t, q(t))
		must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
		must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))
		a := claim(t, w, "builds", 60000)
		must[api.Ack](t)(w.Progress(ctx, api.ProgressRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Note: "step 5", CostUsd: ptr(0.25)}))
		must[api.Ack](t)(w.Progress(ctx, api.ProgressRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Note: "step 10", CostUsd: ptr(0.5)}))
		for _, bad := range []float64{-0.1, math.NaN(), math.Inf(1)} {
			_, err := w.Progress(ctx, api.ProgressRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Note: "bad", CostUsd: ptr(bad)})
			code(t, err, 400)
		}
		r := must[api.Run](t)(w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: OutcomeLost}))
		p := r.History[0].Progress
		if *r.History[0].Outcome != OutcomeLost || len(p) != 2 || p[0].CostUsd == nil || *p[0].CostUsd != 0.25 || p[1].CostUsd == nil || *p[1].CostUsd != 0.5 {
			t.Fatalf("progress of the lost attempt: %+v", r.History[0])
		}
	})
}

// A database that answers the sweep after a long time was away for the
// workers too. The pass that waited ends no lease, and the grace time
// starts.
func TestSweepThatWaitedEndsNoLease(t *testing.T) {
	backends(t, func(t *testing.T, q func(*testing.T) Queue) {
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		e, alice, w := setup(t, q(t))
		oldEvery, oldGrace, oldBlind := sweepEvery, expireGrace, blindAfter
		sweepEvery, expireGrace, blindAfter = 20*time.Millisecond, 1500*time.Millisecond, 300*time.Millisecond
		var slow atomic.Bool
		sweepHook = func() {
			if slow.Load() {
				time.Sleep(400 * time.Millisecond)
			}
		}
		done := make(chan struct{})
		t.Cleanup(func() {
			stop()
			<-done
			sweepEvery, expireGrace, blindAfter, sweepHook = oldEvery, oldGrace, oldBlind, nil
		})
		must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
		must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))
		go func() { e.svc.Sweep(ctx); close(done) }()
		time.Sleep(1600 * time.Millisecond) // the grace time of the start is over
		a := claim(t, w, "builds", 1000)
		slow.Store(true)                    // the database is slow from now
		time.Sleep(1300 * time.Millisecond) // the lease is over, and each pass waited
		r := must[api.Run](t)(alice.GetRun(ctx, api.GetRunRequest{Id: a.Run}))
		if len(r.History) != 1 || r.History[0].Status != StepClaimed {
			t.Fatalf("a pass that waited ended a lease: %+v", r.History)
		}
		slow.Store(false) // the database is back; the grace time starts
		time.Sleep(500 * time.Millisecond)
		must[api.Ack](t)(w.Heartbeat(ctx, api.HeartbeatRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, LeaseMs: ptr(uint64(60000))}))
		time.Sleep(1500 * time.Millisecond)
		r = must[api.Run](t)(alice.GetRun(ctx, api.GetRunRequest{Id: a.Run}))
		if len(r.History) != 1 || r.History[0].Status != StepClaimed {
			t.Fatalf("after the database came back, with a heartbeat in the grace time: %+v", r.History)
		}
	})
}

// The database can also make the sweep wait at the lock of one run. The
// sweep then leaves that lease: the heartbeat of the worker waited too.
func TestExpireThatWaitedForTheRunEndsNoLease(t *testing.T) {
	backends(t, func(t *testing.T, q func(*testing.T) Queue) {
		ctx := context.Background()
		e, alice, w := setup(t, q(t))
		old := blindAfter
		blindAfter = 300 * time.Millisecond
		t.Cleanup(func() { blindAfter = old })
		must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
		must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))
		a := claim(t, w, "builds", 1000)
		time.Sleep(1100 * time.Millisecond)
		// A different connection holds the run for longer than blindAfter.
		tx, err := e.st.DB.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM workflow_runs WHERE id=$1 FOR UPDATE`, a.Run); err != nil {
			t.Fatal(err)
		}
		go func() {
			time.Sleep(600 * time.Millisecond)
			tx.Rollback(ctx)
		}()
		if e.svc.sweep(ctx, true) {
			t.Fatal("a pass that waited for the lock of a run is a good pass")
		}
		r := must[api.Run](t)(alice.GetRun(ctx, api.GetRunRequest{Id: a.Run}))
		if len(r.History) != 1 || r.History[0].Status != StepClaimed {
			t.Fatalf("an expiry that waited ended the lease: %+v", r.History)
		}
		// With no wait, the lease ends.
		if !e.svc.sweep(ctx, true) {
			t.Fatal("the next pass is not good")
		}
		r = must[api.Run](t)(alice.GetRun(ctx, api.GetRunRequest{Id: a.Run}))
		if len(r.History) != 2 || *r.History[0].Outcome != OutcomeExpired {
			t.Fatalf("the next pass did not end the lease: %+v", r.History)
		}
	})
}

// After a time in which the sweep could not work (a start of the service,
// a database that did not answer), the workers could not send heartbeats
// either. The sweep gives them time before it ends a lease.
func TestSweepGivesTimeAfterABlindTime(t *testing.T) {
	backends(t, func(t *testing.T, q func(*testing.T) Queue) {
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		e, alice, w := setup(t, q(t))
		oldEvery, oldGrace := sweepEvery, expireGrace
		sweepEvery, expireGrace = 20*time.Millisecond, 1500*time.Millisecond
		t.Cleanup(func() { sweepEvery, expireGrace = oldEvery, oldGrace })
		must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
		must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))
		a := claim(t, w, "builds", 1000)
		time.Sleep(1100 * time.Millisecond) // the lease is over; the service "starts" now
		done := make(chan struct{})
		go func() { e.svc.Sweep(ctx); close(done) }()
		time.Sleep(500 * time.Millisecond)
		r := must[api.Run](t)(alice.GetRun(ctx, api.GetRunRequest{Id: a.Run}))
		if len(r.History) != 1 || r.History[0].Status != StepClaimed {
			t.Fatalf("in the grace time: %+v", r.History)
		}
		// The worker is alive: its heartbeat keeps the step after the grace time.
		must[api.Ack](t)(w.Heartbeat(ctx, api.HeartbeatRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, LeaseMs: ptr(uint64(60000))}))
		time.Sleep(1500 * time.Millisecond)
		r = must[api.Run](t)(alice.GetRun(ctx, api.GetRunRequest{Id: a.Run}))
		if len(r.History) != 1 || r.History[0].Status != StepClaimed {
			t.Fatalf("after the grace time, with a heartbeat: %+v", r.History)
		}
		// A worker that is not alive loses the step after the grace time.
		must[api.Ack](t)(w.Heartbeat(ctx, api.HeartbeatRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, LeaseMs: ptr(uint64(1000))}))
		time.Sleep(1300 * time.Millisecond)
		r = must[api.Run](t)(alice.GetRun(ctx, api.GetRunRequest{Id: a.Run}))
		if len(r.History) != 2 || *r.History[0].Outcome != OutcomeExpired {
			t.Fatalf("with no heartbeat: %+v", r.History)
		}
		stop()
		<-done
	})
}

// TestReplicas runs two services on one database and queue. Each task is
// claimed exactly once.
func TestReplicas(t *testing.T) {
	backends(t, func(t *testing.T, q func(*testing.T) Queue) {
		ctx := context.Background()
		dbURL := testDB(t)
		queue := q(t)
		replicas := []*env{newEnv(t, dbURL, queue), newEnv(t, dbURL, queue)}
		alice := replicas[0].as(t, "user:alice@example.local")
		def := api.Definition{Name: "one", Start: "s", Steps: []api.Step{{Id: "s", Kind: "task", Queue: ptr("q"), Next: map[string]string{}}}}
		must[api.Definition](t)(alice.PutDefinition(ctx, def))
		const runs = 12
		for i := range runs {
			must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "one", Key: ptr(fmt.Sprint(i))}))
		}
		var mu sync.Mutex
		seen := map[string]int{}
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				w := replicas[i%2].as(t, "service:apprentice", ScopeWorker)
				for {
					r, err := w.Claim(ctx, api.ClaimRequest{Queue: "q", Worker: fmt.Sprint("w", i), WaitMs: ptr(uint64(500))})
					if err != nil {
						t.Error(err)
						return
					}
					a := r.Assignment
					if a == nil {
						return
					}
					mu.Lock()
					seen[a.Run]++
					mu.Unlock()
					if _, err := w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: "ok"}); err != nil {
						t.Error(err)
					}
				}
			}()
		}
		wg.Wait()
		if len(seen) != runs {
			t.Fatalf("claimed %d runs, want %d", len(seen), runs)
		}
		for id, n := range seen {
			if n != 1 {
				t.Errorf("run %s claimed %d times", id, n)
			}
		}
	})
}

func openTasks(t *testing.T, e *env) int {
	var n int
	if err := e.st.DB.QueryRow(context.Background(), `SELECT count(*) FROM workflow_tasks WHERE state <> 'done'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// flakyQueue fails the first submit, as a lost reply would.
type flakyQueue struct {
	Queue
	failed bool
}

func (f *flakyQueue) Submit(ctx context.Context, queue, key string) (Ticket, error) {
	if !f.failed {
		f.failed = true
		f.Queue.Submit(ctx, queue, key) // the task exists, but the reply is lost
		return Ticket{}, fmt.Errorf("lost reply")
	}
	return f.Queue.Submit(ctx, queue, key)
}

// TestRecovery covers a lost submit reply and a claim that reached the
// queue but not the database.
func TestRecovery(t *testing.T) {
	backends(t, func(t *testing.T, q func(*testing.T) Queue) {
		ctx := context.Background()
		oldSettle, oldStale := settleMs, staleMs
		settleMs, staleMs = 0, 0
		t.Cleanup(func() { settleMs, staleMs = oldSettle, oldStale })
		inner := q(t)
		e, alice, w := setup(t, &flakyQueue{Queue: inner})
		must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
		run := must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))
		e.svc.SweepOnce(ctx) // submit again with the same key: no second task

		// Lose a claim: take the task from the queue directly.
		if d, err := inner.Claim(ctx, "builds"); err != nil || d == nil || d.Key != run.Id+"/0" {
			t.Fatalf("direct claim: %+v %v", d, err)
		}
		e.svc.SweepOnce(ctx) // returns the held task to pending
		a := claim(t, w, "builds", 60000)
		if a.Run != run.Id || a.Attempt != 1 {
			t.Fatalf("recovered claim: %+v", a)
		}
		must[api.Run](t)(w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: "ok"}))
		if got := must[api.ClaimResponse](t)(w.Claim(ctx, api.ClaimRequest{Queue: "builds", Worker: "w1", WaitMs: ptr(uint64(200))})); got.Assignment != nil {
			t.Fatalf("duplicate task: %+v", got.Assignment)
		}
		if n := openTasks(t, e); n != 0 {
			t.Fatalf("%d open tasks", n)
		}
	})
}

// TestDeciders checks a human step that names who decides, and its wait.
func TestDeciders(t *testing.T) {
	ctx := context.Background()
	e, alice, _ := setup(t, &MemQueue{})
	bob, carol := e.as(t, "user:bob@example.local"), e.as(t, "user:carol@example.local")
	def := api.Definition{Name: "ask", Start: "ask", Steps: []api.Step{
		{Id: "ask", Kind: "human", Prompt: ptr("How many guests?"), Deciders: []string{"${lead}"}, WaitMs: ptr(uint64(60_000)),
			TimeoutOutcome: ptr("no-answer"), Outcomes: []string{"answered", "no-answer"}, Next: map[string]string{"answered": "", "no-answer": ""}},
	}}
	must[api.Definition](t)(alice.PutDefinition(ctx, def))
	bad := def
	bad.Name, bad.Steps = "bad", []api.Step{{Id: "ask", Kind: "human", Deciders: []string{"bob"}, Next: map[string]string{}}}
	_, err := alice.PutDefinition(ctx, bad)
	code(t, err, 400)
	bad.Steps = []api.Step{{Id: "ask", Kind: "human", TimeoutOutcome: ptr("x"), Next: map[string]string{}}}
	_, err = alice.PutDefinition(ctx, bad)
	code(t, err, 400)

	run := must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "ask", Vars: map[string]string{"lead": "user:bob@example.local"}}))
	if run.Status != RunWaiting || len(run.WaitingFor) != 1 || run.WaitingFor[0] != "user:bob@example.local" || run.WaitUntilMs == nil {
		t.Fatalf("waiting run: %+v", run)
	}
	if l := must[api.ListRunsResponse](t)(bob.ListRuns(ctx, api.ListRunsRequest{WaitingForMe: ptr(true)})); len(l.Runs) != 1 {
		t.Fatalf("bob's waiting runs: %d", len(l.Runs))
	}
	if l := must[api.ListRunsResponse](t)(carol.ListRuns(ctx, api.ListRunsRequest{WaitingForMe: ptr(true)})); len(l.Runs) != 0 {
		t.Fatal("carol sees a run that does not wait for her")
	}
	must[api.Run](t)(bob.GetRun(ctx, api.GetRunRequest{Id: run.Id}))
	_, err = carol.GetRun(ctx, api.GetRunRequest{Id: run.Id})
	code(t, err, 404)
	_, err = carol.Decide(ctx, api.DecideRequest{Run: run.Id, Step: "ask", Outcome: "answered"})
	code(t, err, 403)
	done := must[api.Run](t)(bob.Decide(ctx, api.DecideRequest{Run: run.Id, Step: "ask", Outcome: "answered", Comment: ptr("17")}))
	if done.Status != RunSucceeded || *done.History[0].DecidedBy != "user:bob@example.local" || done.Vars["ask.comment"] != "17" || len(done.WaitingFor) != 0 {
		t.Fatalf("decided: %+v", done)
	}
	// After the decision, bob cannot read the run of alice.
	_, err = bob.GetRun(ctx, api.GetRunRequest{Id: run.Id})
	code(t, err, 404)

	// The wait ends: the sweep decides the timeout outcome.
	run = must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "ask", Vars: map[string]string{"lead": "user:bob@example.local"}}))
	e.st.DB.Exec(ctx, `UPDATE workflow_runs SET wait_until = 1 WHERE id = $1`, run.Id)
	r, _, err := e.st.UpdateRun(ctx, run.Id, func(_ *store.RunTx, r *api.Run) error { r.WaitUntilMs = ptr(uint64(1)); return nil })
	if err != nil {
		t.Fatal(err)
	}
	e.svc.SweepOnce(ctx)
	r = must[api.Run](t)(alice.GetRun(ctx, api.GetRunRequest{Id: run.Id}))
	if r.Status != RunSucceeded || *r.History[0].Outcome != "no-answer" || *r.History[0].DecidedBy != "workflow:timeout" {
		t.Fatalf("timeout: %+v", r)
	}
}

// An exclusive completion passes only when no other active run has the
// var value, also when two completions with the same pair come at once.
func TestExclusiveCompletion(t *testing.T) {
	backends(t, func(t *testing.T, q func(*testing.T) Queue) {
		ctx := context.Background()
		_, alice, w := setup(t, q(t))
		must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
		held := func(a *api.Assignment, pair string) error {
			k, v, _ := strings.Cut(pair, "=")
			_, err := w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: "ok", Outputs: map[string]string{k: v}, Exclusive: ptr(pair)})
			return err
		}
		for range 4 {
			must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change"}))
		}
		a1, a2 := claim(t, w, "builds", 60000), claim(t, w, "builds", 60000)
		if err := held(a1, "turn.held=x"); err != nil {
			t.Fatal(err)
		}
		// The first run waits at review with the value: the second is
		// refused, and its step is still claimed.
		code(t, held(a2, "turn.held=x"), 409)
		// The output must set the value, and the pair needs a value.
		_, err := w.Complete(ctx, api.CompleteRequest{Run: a2.Run, Step: a2.Step, Claim: a2.Claim, Outcome: "ok", Exclusive: ptr("turn.held=x")})
		code(t, err, 400)
		code(t, held(a2, "turn.held="), 400)
		// A different value passes.
		if err := held(a2, "turn.held=y"); err != nil {
			t.Fatal(err)
		}
		// The first run ends: its value holds no more.
		must[api.Run](t)(alice.Decide(ctx, api.DecideRequest{Run: a1.Run, Step: "review", Outcome: "reject"}))
		// Two completions at the same time: one passes.
		b1, b2 := claim(t, w, "builds", 60000), claim(t, w, "builds", 60000)
		errs := make(chan error, 2)
		for _, b := range []*api.Assignment{b1, b2} {
			go func() { errs <- held(b, "turn.held=x") }()
		}
		var passed, refused int
		for range 2 {
			switch err := <-errs; {
			case err == nil:
				passed++
			case rpc.CodeOf(err) == 409:
				refused++
			default:
				t.Fatal(err)
			}
		}
		if passed != 1 || refused != 1 {
			t.Fatalf("at the same time: %d passed, %d refused", passed, refused)
		}
	})
}

// claimFails is a queue whose client cannot reach its server.
type claimFails struct{ MemQueue }

func (*claimFails) Claim(context.Context, string) (*Delivery, error) {
	return nil, errors.New("dial tcp db.example.local:5432: connect: connection refused")
}

// syncBuffer is the log of a service; the rpc server writes from other
// goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// An error of the queue client goes to the log, not into the answer.
func TestClaimHidesTheQueueError(t *testing.T) {
	var logs syncBuffer
	svc := &Service{Queue: &claimFails{}, Log: slog.New(slog.NewTextHandler(&logs, nil))}
	rs := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": testPub}}}
	rs.Register("WorkflowService", api.WorkflowServiceOps(svc))
	hs := httptest.NewServer(rpc.Mux(rs, nil))
	t.Cleanup(hs.Close)
	e := &env{url: hs.URL, issuer: &authn.Issuer{Name: "test", KeyID: "k1", Key: testPriv}}
	w := e.as(t, "service:apprentice", ScopeWorker)
	_, err := w.Claim(context.Background(), api.ClaimRequest{Queue: "builds", Worker: "w1"})
	var re *rpc.Error
	if !errors.As(err, &re) || re.Code != 503 || re.Message != "the queue did not answer" {
		t.Fatalf("claim: got %v, want 503 the queue did not answer", err)
	}
	if !strings.Contains(logs.String(), "db.example.local:5432") {
		t.Fatalf("the log does not have the queue error:\n%s", logs.String())
	}
}

// An ended run starts again at a step of the newest revision of its
// definition, with new vars. A run that did not end, a cancelled run, a
// start variable, and a caller without act-as are refused. Of two reopens
// at the same time, one passes.
func TestReopen(t *testing.T) {
	backends(t, func(t *testing.T, q func(*testing.T) Queue) {
		ctx := context.Background()
		e, alice, w := setup(t, q(t))
		magi := e.as(t, "service:magi", ScopeActAs)
		must[api.Definition](t)(alice.PutDefinition(ctx, testDef()))
		run := must[api.Run](t)(alice.Start(ctx, api.StartRequest{Definition: "change", Vars: map[string]string{"repo": "magi"}}))

		// A running run is refused.
		_, err := magi.Reopen(ctx, api.ReopenRequest{Id: run.Id, Step: "build"})
		code(t, err, 409)
		a := claim(t, w, "builds", 60000)
		must[api.Run](t)(w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: "ok", Outputs: map[string]string{"result": "rolled-back"}}))
		ended := must[api.Run](t)(alice.Decide(ctx, api.DecideRequest{Run: run.Id, Step: "review", Outcome: "reject"}))
		if ended.Status != RunSucceeded {
			t.Fatalf("ended run: %+v", ended)
		}

		// A newer revision adds the step of the retry.
		d2 := testDef()
		d2.Steps = append(d2.Steps, api.Step{Id: "retry", Kind: "task", Queue: ptr("retries"), Next: map[string]string{"ok": "review"}})
		must[api.Definition](t)(alice.PutDefinition(ctx, d2))

		_, err = alice.Reopen(ctx, api.ReopenRequest{Id: run.Id, Step: "retry"})
		code(t, err, 403) // the owner has no act-as
		_, err = magi.Reopen(ctx, api.ReopenRequest{Id: run.Id, Step: "nope"})
		code(t, err, 400)
		_, err = magi.Reopen(ctx, api.ReopenRequest{Id: run.Id, Step: "retry", Vars: map[string]string{"repo": "other"}})
		code(t, err, 400) // a start variable
		_, err = magi.Reopen(ctx, api.ReopenRequest{Id: run.Id, Step: "retry", Vars: map[string]string{StartKeysVar: ""}})
		code(t, err, 400)

		// Two reopens at the same time: one passes.
		errs := make(chan error, 2)
		for range 2 {
			go func() {
				_, err := magi.Reopen(ctx, api.ReopenRequest{Id: run.Id, Step: "retry", Vars: map[string]string{"result": "", "tries": "1"}, Reason: ptr("retry for user:op")})
				errs <- err
			}()
		}
		var passed, refused int
		for range 2 {
			switch err := <-errs; {
			case err == nil:
				passed++
			case rpc.CodeOf(err) == 409:
				refused++
			default:
				t.Fatal(err)
			}
		}
		if passed != 1 || refused != 1 {
			t.Fatalf("at the same time: %d passed, %d refused", passed, refused)
		}
		r := must[api.Run](t)(alice.GetRun(ctx, api.GetRunRequest{Id: run.Id}))
		cur := r.History[len(r.History)-1]
		if r.Status != RunRunning || r.CurrentStep != "retry" || r.Revision != 2 || r.Vars["result"] != "" || r.Vars["tries"] != "1" ||
			r.Vars["repo"] != "magi" || cur.Status != StepPending || len(cur.Progress) != 1 || cur.Progress[0].Note != "retry for user:op" {
			t.Fatalf("reopened run: %+v", r)
		}
		// The step goes to its queue, and the run goes on with the new revision.
		a = claim(t, w, "retries", 60000)
		if a.Run != run.Id || a.Step != "retry" || a.Vars["tries"] != "1" {
			t.Fatalf("assignment: %+v", a)
		}
		r = must[api.Run](t)(w.Complete(ctx, api.CompleteRequest{Run: a.Run, Step: a.Step, Claim: a.Claim, Outcome: "ok"}))
		if r.Status != RunWaiting || r.CurrentStep != "review" {
			t.Fatalf("after the retry: %+v", r)
		}

		// A cancelled run stays cancelled.
		must[api.Run](t)(alice.Cancel(ctx, api.CancelRequest{Id: run.Id}))
		_, err = magi.Reopen(ctx, api.ReopenRequest{Id: run.Id, Step: "retry"})
		code(t, err, 409)
		_, err = magi.Reopen(ctx, api.ReopenRequest{Id: "run_none", Step: "retry"})
		code(t, err, 404)
	})
}
