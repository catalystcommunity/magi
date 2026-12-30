package runner

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/authntest"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/primitives/execution/sandbox"
	sourceserver "github.com/catalystcommunity/magi/primitives/source/server"
)

// restartMagi is a Magi behind a gateway. While away is set for an
// operation, the gateway answers in the place of Magi, as it does while
// Magi starts again.
type restartMagi struct {
	*fakeMagi
	mu        sync.Mutex
	away      map[string]int // operation: the status of the gateway
	refusals  chan string    // each answer of the gateway, by operation
	completes []magiapi.RunnerCompleteRequest
	done      chan magiapi.RunnerCompleteRequest
	beat      func() error
	beats     map[string]int // the heartbeats, by claim
	put       func() error
	// completeErr, when set, can refuse a result.
	completeErr func(magiapi.RunnerCompleteRequest) error
	claiming    chan struct{}
	claim       func(context.Context) *magiapi.RunnerAssignment
	// claimQueue, when set, answers a claim in the place of claim, with
	// the queue of the claim.
	claimQueue func(ctx context.Context, queue string) *magiapi.RunnerAssignment
}

func (f *restartMagi) setAway(op string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if status == 0 {
		delete(f.away, op)
	} else {
		f.away[op] = status
	}
}

func (f *restartMagi) Heartbeat(_ context.Context, st magiapi.RunnerStep) (magiapi.RunnerAck, error) {
	f.mu.Lock()
	if f.beats == nil {
		f.beats = map[string]int{}
	}
	f.beats[st.Claim]++
	f.mu.Unlock()
	if f.beat != nil {
		if err := f.beat(); err != nil {
			return magiapi.RunnerAck{}, err
		}
	}
	return magiapi.RunnerAck{Ok: true}, nil
}

func (f *restartMagi) Complete(_ context.Context, req magiapi.RunnerCompleteRequest) (magiapi.RunnerAck, error) {
	if f.completeErr != nil {
		if err := f.completeErr(req); err != nil {
			return magiapi.RunnerAck{}, err
		}
	}
	f.mu.Lock()
	f.completes = append(f.completes, req)
	f.mu.Unlock()
	f.done <- req
	return magiapi.RunnerAck{Ok: true}, nil
}

func (f *restartMagi) Claim(ctx context.Context, req magiapi.RunnerClaimRequest) (magiapi.RunnerClaimResponse, error) {
	if f.claimQueue != nil {
		return magiapi.RunnerClaimResponse{Assignment: f.claimQueue(ctx, req.Queue)}, nil
	}
	if f.claim == nil {
		return magiapi.RunnerClaimResponse{}, nil
	}
	return magiapi.RunnerClaimResponse{Assignment: f.claim(ctx)}, nil
}

func (f *restartMagi) PutArtifact(ctx context.Context, req magiapi.RunnerPutArtifactRequest) (magiapi.RunnerPutArtifactResponse, error) {
	if f.put != nil {
		if err := f.put(); err != nil {
			return magiapi.RunnerPutArtifactResponse{}, err
		}
	}
	return f.fakeMagi.PutArtifact(ctx, req)
}

func (f *restartMagi) GetPackage(context.Context, magiapi.RunnerGetPackageRequest) (magiapi.RunnerGetPackageResponse, error) {
	return magiapi.RunnerGetPackageResponse{}, rpc.NotFound("no package in this test")
}

// restartRunner gives a runner with a fake Magi behind a gateway.
func restartRunner(t *testing.T) (*Runner, *restartMagi) {
	t.Helper()
	iss := authntest.New(t)
	fake := &restartMagi{fakeMagi: &fakeMagi{artifacts: map[string][]byte{}}, away: map[string]int{}, done: make(chan magiapi.RunnerCompleteRequest, 8), refusals: make(chan string, 64)}
	srv := &rpc.Server{Verifier: iss.Verifier(t), MaxBody: 64 << 20}
	srv.Register("RunnerService", magiapi.RunnerServiceOps(fake))
	mux := rpc.Mux(srv, nil)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		op := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
		fake.mu.Lock()
		status := fake.away[op]
		fake.mu.Unlock()
		if status != 0 {
			http.Error(w, "no healthy upstream", status)
			select {
			case fake.refusals <- op:
			default:
			}
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	// An approved runner: it also claims the publish step.
	tok, _ := iss.Issue(authn.Principal{Subject: "runner:test", Kind: authn.KindService, Scopes: []string{"magi:runner", "magi:publish"}}, time.Hour)
	state := t.TempDir()
	r := &Runner{Cfg: Config{StateDir: state, Name: "test"}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Tokens: tokens.Static(tok),
		Magi: magiapi.NewRunnerClient(Transport{Client: rpc.NewClient(ts.URL, rpc.StaticToken(tok))})}
	r.heartbeatEvery = 20 * time.Millisecond
	return r, fake
}

func waitComplete(t *testing.T, f *restartMagi) magiapi.RunnerCompleteRequest {
	t.Helper()
	select {
	case req := <-f.done:
		return req
	case <-time.After(20 * time.Second):
		t.Fatal("no result of the step came to Magi")
		return magiapi.RunnerCompleteRequest{}
	}
}

var testStep = magiapi.RunnerAssignment{Run: "run_r", Step: "check", Claim: "c", Attempt: 1}

// The result of a step is not thrown away when Magi is away at that
// moment: the runner sends it until Magi has it.
func TestStepResultWaitsForMagi(t *testing.T) {
	r, fake := restartRunner(t)
	fake.setAway("complete", http.StatusServiceUnavailable)
	go func() {
		time.Sleep(1500 * time.Millisecond)
		fake.setAway("complete", 0)
	}()
	go r.handle(context.Background(), testStep, func(context.Context, magiapi.RunnerAssignment, magiapi.RunnerStep) (Result, error) {
		return Result{Outcome: "pass", Outputs: map[string]string{"check.output": "sha256:1"}}, nil
	})
	req := waitComplete(t, fake)
	if req.Outcome != "pass" || req.Outputs["check.output"] != "sha256:1" || len(fake.completes) != 1 {
		t.Fatalf("result %+v, %d results", req, len(fake.completes))
	}
}

// A runner that stops gives its step back: the step runs again at once
// and does not use one of its attempts.
func TestRunnerThatStopsGivesTheStepBack(t *testing.T) {
	r, fake := restartRunner(t)
	ctx, stop := context.WithCancel(context.Background())
	started := make(chan struct{})
	go r.handle(ctx, testStep, func(ctx context.Context, _ magiapi.RunnerAssignment, _ magiapi.RunnerStep) (Result, error) {
		close(started)
		<-ctx.Done()
		return Result{}, ctx.Err()
	})
	<-started
	stop()
	if req := waitComplete(t, fake); req.Outcome != gaveBack || req.Error != nil {
		t.Fatalf("result of a step of a runner that stops: %+v", req)
	}
}

// The 404 of a gateway does not end a step; only Magi can say that a
// claim is gone.
func TestOnlyMagiEndsAClaim(t *testing.T) {
	r, fake := restartRunner(t)
	fake.setAway("heartbeat", http.StatusNotFound)
	go r.handle(context.Background(), testStep, func(ctx context.Context, _ magiapi.RunnerAssignment, _ magiapi.RunnerStep) (Result, error) {
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(300 * time.Millisecond): // more than 10 heartbeats
			return Result{Outcome: "done"}, nil
		}
	})
	if req := waitComplete(t, fake); req.Outcome != "done" {
		t.Fatalf("with a gateway that answers 404 to heartbeats: %+v", req)
	}

	// Magi says that the claim is not current: the step stops, with no result.
	fake.setAway("heartbeat", 0)
	fake.beat = func() error { return rpc.Conflict("the claim of run_r/check is not held") }
	stopped := make(chan error, 1)
	go r.handle(context.Background(), testStep, func(ctx context.Context, _ magiapi.RunnerAssignment, _ magiapi.RunnerStep) (Result, error) {
		select {
		case <-ctx.Done():
			stopped <- nil
		case <-time.After(10 * time.Second):
			stopped <- fmt.Errorf("the step went on after Magi said that the claim is not held")
		}
		return Result{Outcome: "done"}, nil
	})
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	select {
	case req := <-fake.done:
		t.Fatalf("a result for a claim that is lost: %+v", req)
	case <-time.After(200 * time.Millisecond):
	}
}

// A call of a step waits while Magi is away, and the step goes on. Magi
// away for longer than the wait: the step did not fail, it is given back
// and runs again. A step with its own error fails as before.
func TestStepWaitsForMagiAndIsGivenBackWhenMagiStaysAway(t *testing.T) {
	r, fake := restartRunner(t)
	old := magiWait
	t.Cleanup(func() { magiWait = old })
	upload := func(ctx context.Context, _ magiapi.RunnerAssignment, st magiapi.RunnerStep) (Result, error) {
		if _, err := r.Magi.PutArtifact(ctx, magiapi.RunnerPutArtifactRequest{Step: st, MediaType: "text/plain", Body: []byte("x")}); err != nil {
			return Result{}, fmt.Errorf("upload: %w", err)
		}
		return Result{Outcome: "pass"}, nil
	}
	// A gateway answers for 1.2 seconds, then Magi is back.
	fake.setAway("put-artifact", http.StatusBadGateway)
	go func() {
		time.Sleep(1200 * time.Millisecond)
		fake.setAway("put-artifact", 0)
	}()
	go r.handle(context.Background(), testStep, upload)
	if req := waitComplete(t, fake); req.Outcome != "pass" {
		t.Fatalf("a step with a call while Magi was away for a moment: %+v", req)
	}
	// An error of Magi that is not about the request is the same case.
	var calls atomic.Int32
	fake.put = func() error {
		if calls.Add(1) < 3 {
			return fmt.Errorf("dial tcp: connect: connection refused") // the artifacts service starts again
		}
		return nil
	}
	go r.handle(context.Background(), testStep, upload)
	if req := waitComplete(t, fake); req.Outcome != "pass" || calls.Load() != 3 {
		t.Fatalf("a step with a call while a part behind Magi was away: %+v after %d calls", req, calls.Load())
	}
	fake.put = nil

	// Magi stays away.
	magiWait = 800 * time.Millisecond
	fake.setAway("put-artifact", http.StatusServiceUnavailable)
	go r.handle(context.Background(), testStep, upload)
	if req := waitComplete(t, fake); req.Outcome != gaveBack || req.Error == nil || !strings.Contains(*req.Error, "upload") {
		t.Fatalf("a step that could not reach Magi: %+v", req)
	}
	// Magi refuses the request: that is an error of the step, at once.
	fake.setAway("put-artifact", 0)
	fake.put = func() error { return rpc.Invalid("the media type is not known") }
	go r.handle(context.Background(), testStep, upload)
	if req := waitComplete(t, fake); req.Outcome != "fail" {
		t.Fatalf("a step that Magi refused: %+v", req)
	}
	go r.handle(context.Background(), testStep, func(context.Context, magiapi.RunnerAssignment, magiapi.RunnerStep) (Result, error) {
		return Result{}, fmt.Errorf("git: the merge has conflicts")
	})
	if req := waitComplete(t, fake); req.Outcome != "fail" {
		t.Fatalf("a step with its own error: %+v", req)
	}
}

// A runner that stops while it sends a result sends it one more time with
// its own time. Without that the next worker does the step again.
func TestRunnerThatStopsStillSendsItsResult(t *testing.T) {
	r, fake := restartRunner(t)
	fake.setAway("complete", http.StatusServiceUnavailable)
	ctx, stop := context.WithCancel(context.Background())
	go r.handle(ctx, testStep, func(context.Context, magiapi.RunnerAssignment, magiapi.RunnerStep) (Result, error) {
		return Result{Outcome: "pass"}, nil
	})
	// The first try failed: the runner waits a second before the next one.
	// Magi is back, and the runner stops in that second.
	select {
	case <-fake.refusals:
	case <-time.After(10 * time.Second):
		t.Fatal("the runner did not send the result")
	}
	fake.setAway("complete", 0)
	stop()
	if req := waitComplete(t, fake); req.Outcome != "pass" {
		t.Fatalf("the result of a runner that stops: %+v", req)
	}
}

// A gateway that answers 404 or 409 to a result does not make the runner
// throw the result away: only Magi can refuse it.
func TestGatewayDoesNotRefuseAResult(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusConflict, http.StatusTooManyRequests} {
		r, fake := restartRunner(t)
		fake.setAway("complete", status)
		go r.handle(context.Background(), testStep, func(context.Context, magiapi.RunnerAssignment, magiapi.RunnerStep) (Result, error) {
			return Result{Outcome: "pass"}, nil
		})
		select {
		case <-fake.refusals:
		case <-time.After(10 * time.Second):
			t.Fatal("the runner did not send the result")
		}
		fake.setAway("complete", 0)
		if req := waitComplete(t, fake); req.Outcome != "pass" {
			t.Fatalf("after a gateway answered %d: %+v", status, req)
		}
	}
}

// A result that a gateway refuses each time (too large) does not keep the
// runner for all time: the step ends, and the update gate is free.
func TestResultThatIsRefusedEndsTheStep(t *testing.T) {
	r, fake := restartRunner(t)
	fake.setAway("complete", http.StatusRequestEntityTooLarge)
	done := make(chan struct{})
	go func() {
		r.handle(context.Background(), testStep, func(context.Context, magiapi.RunnerAssignment, magiapi.RunnerStep) (Result, error) {
			return Result{Outcome: "pass"}, nil
		})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the runner sends a result that is refused each time")
	}
}

// A claim in flight when an update starts can give a step of a run that
// has no environment on this runner. The step does not run: it starts a
// run, and the run holds the update back until it ends. No step runs, so
// the update starts at once and gives the step back. The update does not
// wait.
func TestUpdateGivesBackAStepOfAClaimInFlight(t *testing.T) {
	r, fake := restartRunner(t)
	release := make(chan struct{})
	fake.claiming = make(chan struct{})
	fake.claim = func(ctx context.Context) *magiapi.RunnerAssignment {
		close(fake.claiming)
		select {
		case <-release:
			a := testStep
			return &a
		case <-ctx.Done():
			return nil
		}
	}
	ran := make(chan struct{}, 1)
	loopDone := make(chan bool, 1)
	go func() {
		loopDone <- r.claimAndRun(context.Background(), "runner.test.check", func(context.Context, magiapi.RunnerAssignment, magiapi.RunnerStep) (Result, error) {
			ran <- struct{}{}
			return Result{Outcome: "pass"}, nil
		})
	}()
	<-fake.claiming // the long poll is open
	r.updating.Store(true)
	updated := make(chan struct{})
	go func() {
		r.update(context.Background(), magiapi.RunnerUpdate{Version: "v2"}) // fails at the download, after the gate
		close(updated)
	}()
	close(release) // the claim gives a step now
	if req := waitComplete(t, fake); req.Outcome != gaveBack {
		t.Fatalf("the step of a claim in flight: %+v, want it given back", req)
	}
	select {
	case <-updated:
	case <-time.After(10 * time.Second):
		t.Fatal("the update waits")
	}
	select {
	case <-ran:
		t.Fatal("the step ran")
	default:
	}
	if more := <-loopDone; more {
		t.Fatal("the loop goes on with no wait during an update")
	}
	// While the update is in work, a loop claims nothing.
	if r.claimAndRun(context.Background(), "runner.test.check", nil) {
		t.Fatal("a claim during an update")
	}
}

// While an update waits, the runs in flight still get their steps: a
// check of a run with an environment on this runner starts. A prepare of a
// new run does not: the runner opens no claim for it. When the last step
// ends, the update starts. The hello and the log tell why the update
// waits. Before, the update stopped all claims, and the check steps of
// the runs in flight waited behind the work steps of other runs.
func TestUpdateWaitClaimsTheStepsOfRunsInFlight(t *testing.T) {
	r, fake := restartRunner(t)
	logs := &lockedLog{}
	r.Log = slog.New(slog.NewTextHandler(logs, nil))
	root := t.TempDir()
	r.Boxes = &sandbox.Sandboxes{Cfg: sandbox.Config{Root: root}}
	for _, run := range []string{"run_a", "run_b"} { // environments of runs in flight
		if err := os.Mkdir(filepath.Join(root, run), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	offers := make(chan *magiapi.RunnerAssignment, 4)
	fake.claim = func(ctx context.Context) *magiapi.RunnerAssignment {
		select {
		case a := <-offers:
			return a
		case <-time.After(20 * time.Millisecond):
			return nil
		case <-ctx.Done():
			return nil
		}
	}
	// The long work step of run_a runs when the update comes.
	working, endWork := make(chan struct{}), make(chan struct{})
	offers <- &magiapi.RunnerAssignment{Run: "run_a", Step: "work", Claim: "c-work", Attempt: 1}
	go r.claimAndRun(context.Background(), "runner.test.work", func(context.Context, magiapi.RunnerAssignment, magiapi.RunnerStep) (Result, error) {
		close(working)
		<-endWork
		return Result{Outcome: "done"}, nil
	})
	<-working
	r.updating.Store(true)
	updated := make(chan error, 1)
	go func() { updated <- r.update(context.Background(), magiapi.RunnerUpdate{Version: "v2"}) }()

	// A prepare of a new run: no claim, and the offer stays.
	offers <- &magiapi.RunnerAssignment{Run: "run_new", Step: "prepare", Claim: "c-prep", Attempt: 1}
	if r.claimAndRun(context.Background(), "runner.test.prepare", nil) {
		t.Fatal("a claim of prepare while an update waits")
	}
	select {
	case a := <-offers:
		if a.Run != "run_new" {
			t.Fatalf("the offer of the prepare: %+v", a)
		}
	default:
		t.Fatal("the runner claimed the prepare of a new run while an update waits")
	}
	// A check of a different run in flight starts and ends.
	offers <- &magiapi.RunnerAssignment{Run: "run_b", Step: "check", Claim: "c-check", Attempt: 1}
	checked := false
	if !r.claimAndRun(context.Background(), "runner.test.check", func(context.Context, magiapi.RunnerAssignment, magiapi.RunnerStep) (Result, error) {
		checked = true
		return Result{Outcome: "pass"}, nil
	}) || !checked {
		t.Fatal("the check of a run in flight did not run while the update waits")
	}
	if req := waitComplete(t, fake); req.Step.Run != "run_b" || req.Outcome != "pass" {
		t.Fatalf("the check of the run in flight: %+v", req)
	}
	// The update waits for the work step, and tells why.
	if _, err := r.hello(context.Background()); err != nil {
		t.Fatal(err)
	}
	fake.fakeMagi.mu.Lock()
	status := deref(fake.fakeMagi.hello.Status)
	fake.fakeMagi.mu.Unlock()
	if status != "update waiting: 1 runs in flight" {
		t.Fatalf("the status in the hello: %q", status)
	}
	select {
	case err := <-updated:
		t.Fatalf("the update started while a step runs: %v", err)
	case <-time.After(1500 * time.Millisecond):
	}
	if !strings.Contains(logs.String(), `msg="update waiting: 1 runs in flight"`) {
		t.Fatalf("the log does not tell why the update waits:\n%s", logs)
	}
	// The last step ends: the update starts (and fails at the download of
	// this test), and no claim opens in that time.
	close(endWork)
	if req := waitComplete(t, fake); req.Step.Run != "run_a" || req.Outcome != "done" {
		t.Fatalf("the work step: %+v", req)
	}
	select {
	case err := <-updated:
		if err == nil || !strings.HasPrefix(err.Error(), "download: ") {
			t.Fatalf("the update: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the update did not start after the last step ended")
	}
	if r.claimAndRun(context.Background(), "runner.test.check", nil) {
		t.Fatal("a claim after the update started")
	}
	if s := r.status(); s != "" {
		t.Fatalf("the status after the update started: %q", s)
	}
}

// The steps of runs in flight overlap on a busy runner: before one ends,
// the next one starts. After updateGrace, no claim opens, also not for a
// run in flight; the update waits only for the steps that run, and then
// starts. Before, the update waited, and each new run waited behind it,
// for hours (dev, 2026-12-13).
func TestUpdateWaitEndsAfterGraceWhenStepsOverlap(t *testing.T) {
	old := updateGrace
	updateGrace = 300 * time.Millisecond
	t.Cleanup(func() { updateGrace = old })
	r, fake := restartRunner(t)
	root := t.TempDir()
	r.Boxes = &sandbox.Sandboxes{Cfg: sandbox.Config{Root: root}}
	for _, run := range []string{"run_a", "run_b"} {
		if err := os.Mkdir(filepath.Join(root, run), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	offers := make(chan *magiapi.RunnerAssignment, 4)
	fake.claim = func(ctx context.Context) *magiapi.RunnerAssignment {
		select {
		case a := <-offers:
			return a
		case <-time.After(20 * time.Millisecond):
			return nil
		case <-ctx.Done():
			return nil
		}
	}
	// step runs a step of a run in flight until its end channel closes.
	step := func(run, name string) (claimed bool, end chan struct{}) {
		started, end := make(chan struct{}), make(chan struct{})
		offers <- &magiapi.RunnerAssignment{Run: run, Step: name, Claim: "c-" + run + "-" + name, Attempt: 1}
		got := make(chan bool, 1)
		go func() {
			got <- r.claimAndRun(context.Background(), "runner.test."+name, func(context.Context, magiapi.RunnerAssignment, magiapi.RunnerStep) (Result, error) {
				close(started)
				<-end
				return Result{Outcome: "done"}, nil
			})
		}()
		select {
		case <-started:
			return true, end
		case ok := <-got:
			if ok {
				t.Fatalf("%s %s: claimed, but it did not start", run, name)
			}
			<-offers // the offer stays with Magi
			return false, end
		}
	}
	claimed, endA := step("run_a", "work")
	if !claimed {
		t.Fatal("the first step did not run")
	}
	r.updateSince.Store(time.Now().UnixNano())
	r.updating.Store(true)
	updated := make(chan error, 1)
	go func() { updated <- r.update(context.Background(), magiapi.RunnerUpdate{Version: "v2"}) }()
	// In the grace time, a step of a different run in flight starts, and
	// then the first step ends: one step runs at each moment.
	claimed, endB := step("run_b", "check")
	if !claimed {
		t.Fatal("a step of a run in flight did not start in the grace time")
	}
	close(endA)
	waitComplete(t, fake)
	time.Sleep(updateGrace + 100*time.Millisecond)
	if s := r.status(); s != "update waiting: 1 runs in flight, no new steps" {
		t.Fatalf("the status after the grace time: %q", s)
	}
	// After the grace time, the next step of run_a does not start.
	if claimed, _ := step("run_a", "check"); claimed {
		t.Fatal("a step started after the grace time")
	}
	select {
	case err := <-updated:
		t.Fatalf("the update started while a step runs: %v", err)
	default:
	}
	// The last step ends: the update starts.
	close(endB)
	waitComplete(t, fake)
	select {
	case err := <-updated:
		if err == nil || !strings.HasPrefix(err.Error(), "download: ") {
			t.Fatalf("the update: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the update did not start after the grace time and the last step")
	}
}

// updateApprentice writes a Python package that stands in for the
// apprentice. It keeps the instructions of each round in the work
// directory. The first round writes a change and then works on with no
// end, as a long work round does. A round that finds the change there
// finishes.
func updateApprentice(t *testing.T) (python, path string) {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is not installed")
	}
	d := t.TempDir()
	pkg := filepath.Join(d, "magi_apprentice")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	script := `import os, sys, time
a = sys.argv
wd = a[a.index("--workdir") + 1]
text = open(a[a.index("--instructions") + 1][1:]).read()
n = len([f for f in os.listdir(wd) if f.startswith("instructions-")]) + 1
open(os.path.join(wd, "instructions-%d" % n), "w").write(text)
change = os.path.join(wd, "change.txt")
if not os.path.exists(change):
    open(change, "w").write("the change so far\n")
    time.sleep(600)
print('{"status": "done", "outcome": "done", "summary": "Finished the change."}')
`
	if err := os.WriteFile(filepath.Join(pkg, "__main__.py"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return python, d
}

// A work step runs for longer than updateGrace and updateStepWait, and a
// check runs too. The update gives back both and starts; the status and
// the log tell it. The environment and the work tree of the work step stay,
// and its next round gets the continue note. Before, the update waited an
// hour for the work step of an outside worker, and no other step started
// (dev, 2026-12-14).
func TestUpdateGivesBackLongStepsAfterTheStepWait(t *testing.T) {
	oldGrace, oldWait := updateGrace, updateStepWait
	updateGrace, updateStepWait = 200*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { updateGrace, updateStepWait = oldGrace, oldWait })
	python, path := updateApprentice(t)
	r, fake := restartRunner(t)
	logs := &lockedLog{}
	r.Log = slog.New(slog.NewTextHandler(logs, nil))
	r.Cfg.Apprentice.Python, r.Cfg.Apprentice.Path = python, path
	r.changedHook = func(magiapi.RunnerAssignment) bool { return true }
	root := t.TempDir()
	r.Boxes = &sandbox.Sandboxes{Cfg: sandbox.Config{Root: root}}
	workdir := filepath.Join(root, "run_a", "repo") // the work tree in the environment of run_a
	for _, d := range []string{workdir, filepath.Join(root, "run_b")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	offers := make(chan *magiapi.RunnerAssignment, 4)
	fake.claim = func(ctx context.Context) *magiapi.RunnerAssignment {
		select {
		case a := <-offers:
			return a
		case <-time.After(20 * time.Millisecond):
			return nil
		case <-ctx.Done():
			return nil
		}
	}
	work := magiapi.RunnerAssignment{Run: "run_a", Step: "work", Claim: "c-work", Attempt: 1,
		Vars: map[string]string{"environment": "run_a", "workdir": workdir, "instructions": "Write the change."}}
	offers <- &work
	go r.claimAndRun(context.Background(), "runner.test.work", r.work)
	waitForFile(t, filepath.Join(workdir, "change.txt"))
	checking := make(chan struct{})
	offers <- &magiapi.RunnerAssignment{Run: "run_b", Step: "check", Claim: "c-check", Attempt: 1, Vars: map[string]string{"environment": "run_b"}}
	go r.claimAndRun(context.Background(), "runner.test.check", func(ctx context.Context, _ magiapi.RunnerAssignment, _ magiapi.RunnerStep) (Result, error) {
		close(checking)
		<-ctx.Done()
		return Result{}, ctx.Err()
	})
	<-checking
	start := time.Now()
	r.updateSince.Store(start.UnixNano())
	r.updating.Store(true)
	updated := make(chan error, 1)
	go func() { updated <- r.update(context.Background(), magiapi.RunnerUpdate{Version: "v2"}) }()

	given := map[string]string{}
	for range 2 {
		req := waitComplete(t, fake)
		given[req.Step.Step] = req.Outcome
	}
	if given["work"] != gaveBack || given["check"] != gaveBack {
		t.Fatalf("the results of the long steps: %v, want both given back", given)
	}
	if d := time.Since(start); d < updateGrace+updateStepWait {
		t.Fatalf("the steps were given back after %s, before updateGrace and updateStepWait", d)
	}
	select {
	case err := <-updated:
		if err == nil || !strings.HasPrefix(err.Error(), "download: ") {
			t.Fatalf("the update: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the update did not start after it gave back the long steps")
	}
	want := "update: gave back 2 long steps after 0 minutes"
	if s := r.status(); s != want {
		t.Fatalf("the status: %q, want %q", s, want)
	}
	if !strings.Contains(logs.String(), `msg="`+want+`"`) {
		t.Fatalf("the log does not tell the give-back:\n%s", logs)
	}
	// The environment and the work tree stay.
	if !r.Boxes.Exists("run_a") {
		t.Fatal("the environment of the given-back work step is gone")
	}
	if b, err := os.ReadFile(filepath.Join(workdir, "change.txt")); err != nil || string(b) != "the change so far\n" {
		t.Fatalf("the change of the given-back work step: %q, %v", b, err)
	}

	// The next claim of the step (a new runner process) goes on from the
	// work tree, and the worker gets the continue note first.
	work.Claim, work.Attempt = "c-work2", 2
	if res, err := r.work(context.Background(), work, magiapi.RunnerStep{Run: "run_a", Step: "work", Claim: "c-work2"}); err != nil || res.Outcome != "done" {
		t.Fatalf("the next round: %+v, %v", res, err)
	}
	note := "Your earlier round stopped for an update of the runner after 0 minutes. The work tree has your changes so far; continue from them.\n\n"
	b, err := os.ReadFile(filepath.Join(workdir, "instructions-2"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(b), note+resumeNote) {
		t.Fatalf("the instructions of the next round:\n%s", b)
	}
	// A later attempt did not follow a give-back of an update: no such note.
	work.Claim, work.Attempt = "c-work3", 3
	if _, err := r.work(context.Background(), work, magiapi.RunnerStep{Run: "run_a", Step: "work", Claim: "c-work3"}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(workdir, "instructions-3")); err != nil || !strings.HasPrefix(string(b), resumeNote) {
		t.Fatalf("the instructions of attempt 3: %q, %v", b, err)
	}
}

// A merge step that runs longer than updateGrace and updateStepWait is not
// given back: a stop in its middle is a risk. The update waits for it.
func TestUpdateWaitsForAMergeStep(t *testing.T) {
	oldGrace, oldWait := updateGrace, updateStepWait
	updateGrace, updateStepWait = 100*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { updateGrace, updateStepWait = oldGrace, oldWait })
	r, fake := restartRunner(t)
	root := t.TempDir()
	r.Boxes = &sandbox.Sandboxes{Cfg: sandbox.Config{Root: root}}
	if err := os.Mkdir(filepath.Join(root, "run_a"), 0o700); err != nil {
		t.Fatal(err)
	}
	offers := make(chan *magiapi.RunnerAssignment, 1)
	offers <- &magiapi.RunnerAssignment{Run: "run_a", Step: "merge", Claim: "c-merge", Attempt: 1}
	fake.claim = func(ctx context.Context) *magiapi.RunnerAssignment {
		select {
		case a := <-offers:
			return a
		case <-ctx.Done():
			return nil
		}
	}
	merging, endMerge := make(chan struct{}), make(chan struct{})
	go r.claimAndRun(context.Background(), "runner.test.merge", func(ctx context.Context, _ magiapi.RunnerAssignment, _ magiapi.RunnerStep) (Result, error) {
		close(merging)
		select {
		case <-endMerge:
			return Result{Outcome: "merged"}, nil
		case <-ctx.Done():
			return Result{}, ctx.Err()
		}
	})
	<-merging
	r.updateSince.Store(time.Now().UnixNano())
	r.updating.Store(true)
	updated := make(chan error, 1)
	go func() { updated <- r.update(context.Background(), magiapi.RunnerUpdate{Version: "v2"}) }()
	// Some looks of the update after updateGrace and updateStepWait.
	select {
	case req := <-fake.done:
		t.Fatalf("a result of the merge while it runs: %+v", req)
	case err := <-updated:
		t.Fatalf("the update started while the merge runs: %v", err)
	case <-time.After(updateGrace + updateStepWait + 2500*time.Millisecond):
	}
	if s := r.status(); s != "update waiting: 1 runs in flight, no new steps" {
		t.Fatalf("the status: %q", s)
	}
	close(endMerge)
	if req := waitComplete(t, fake); req.Outcome != "merged" {
		t.Fatalf("the merge: %+v, want it merged", req)
	}
	select {
	case err := <-updated:
		if err == nil || !strings.HasPrefix(err.Error(), "download: ") {
			t.Fatalf("the update: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the update did not start after the merge ended")
	}
}

// A check of run_a runs for longer than the limit of an update: a check
// takes 20 to 40 minutes. The prepare of a new run run_b waits: the runner
// opens no claim of prepare while the update waits. At the limit the update
// gives the check back and starts. The new release (a new runner on the
// same state directory) gets the prepare of run_b at once, before the
// check would end, and then the check of run_a again, in the environment of
// run_a. Before, the update waited 25 minutes for such a check, and Magi
// stopped an investigation that waited for its prepare (2026-12-30).
func TestUpdateDoesNotHoldANewRunForALongStep(t *testing.T) {
	if limit := updateGrace + updateStepWait; limit != 2*time.Minute {
		t.Fatalf("the limit of an update: %s, want 2m0s", limit)
	}
	oldGrace, oldWait := updateGrace, updateStepWait
	updateGrace, updateStepWait = 200*time.Millisecond, 300*time.Millisecond
	t.Cleanup(func() { updateGrace, updateStepWait = oldGrace, oldWait })
	r, fake := restartRunner(t)
	root := t.TempDir()
	r.Boxes = &sandbox.Sandboxes{Cfg: sandbox.Config{Root: root}}
	if err := os.Mkdir(filepath.Join(root, "run_a"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The queues as the workflow service has them: a step that the runner
	// gives back is offered again at once, with a new claim.
	var qmu sync.Mutex
	queues := map[string][]magiapi.RunnerAssignment{}
	push := func(a magiapi.RunnerAssignment) {
		qmu.Lock()
		queues["runner.test."+a.Step] = append(queues["runner.test."+a.Step], a)
		qmu.Unlock()
	}
	fake.claimQueue = func(ctx context.Context, queue string) *magiapi.RunnerAssignment {
		qmu.Lock()
		defer qmu.Unlock()
		if len(queues[queue]) == 0 {
			return nil
		}
		a := queues[queue][0]
		queues[queue] = queues[queue][1:]
		return &a
	}
	check := magiapi.RunnerAssignment{Run: "run_a", Step: "check", Claim: "c-check", Attempt: 1, Vars: map[string]string{"environment": "run_a"}}
	fake.completeErr = func(req magiapi.RunnerCompleteRequest) error {
		if req.Outcome == gaveBack && req.Step.Claim == "c-check" {
			again := check
			again.Claim, again.Attempt = "c-check-2", 2
			push(again)
		}
		return nil
	}
	push(check)
	checking, checkEnd := make(chan struct{}), make(chan string, 1)
	go r.claimAndRun(context.Background(), "runner.test.check", func(ctx context.Context, _ magiapi.RunnerAssignment, _ magiapi.RunnerStep) (Result, error) {
		close(checking)
		select {
		case <-time.After(30 * time.Minute):
			checkEnd <- "done"
			return Result{Outcome: "pass"}, nil
		case <-ctx.Done():
			checkEnd <- "stopped"
			return Result{}, ctx.Err()
		}
	})
	<-checking
	start := time.Now()
	r.updateSince.Store(start.UnixNano())
	r.updating.Store(true)
	updated := make(chan error, 1)
	go func() { updated <- r.update(context.Background(), magiapi.RunnerUpdate{Version: "v2"}) }()

	push(magiapi.RunnerAssignment{Run: "run_b", Step: "prepare", Claim: "c-prep", Attempt: 1})
	if r.claimAndRun(context.Background(), "runner.test.prepare", nil) {
		t.Fatal("the old release claimed the prepare of a new run while the update waits")
	}
	// The check is given back at the limit, not before.
	req := waitComplete(t, fake)
	if req.Step.Claim != "c-check" || req.Outcome != gaveBack {
		t.Fatalf("the result of the long check: %+v, want it given back", req)
	}
	if d := time.Since(start); d < updateGrace+updateStepWait {
		t.Fatalf("the check was given back after %s, before the limit", d)
	}
	if why := <-checkEnd; why != "stopped" {
		t.Fatalf("the end of the check: %s, want stopped by the update", why)
	}
	select {
	case err := <-updated:
		if err == nil || !strings.HasPrefix(err.Error(), "download: ") {
			t.Fatalf("the update: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the update did not start after it gave back the long check")
	}
	// No claim file stays: the new process does not give the check back a
	// second time (giveBackOld).
	if left, _ := filepath.Glob(filepath.Join(r.claimsDir(), "claim-*.json")); len(left) != 0 {
		t.Fatalf("claim files stay: %v", left)
	}

	// The new release.
	next := &Runner{Cfg: r.Cfg, Log: r.Log, Tokens: r.Tokens, Magi: r.Magi, Boxes: &sandbox.Sandboxes{Cfg: r.Boxes.Cfg}, heartbeatEvery: r.heartbeatEvery}
	var prepared string
	if !next.claimAndRun(context.Background(), "runner.test.prepare", func(_ context.Context, a magiapi.RunnerAssignment, _ magiapi.RunnerStep) (Result, error) {
		prepared = a.Run
		return Result{Outcome: "ready"}, nil
	}) || prepared != "run_b" {
		t.Fatalf("the new release prepared %q, want run_b", prepared)
	}
	if req := waitComplete(t, fake); req.Step.Run != "run_b" || req.Outcome != "ready" {
		t.Fatalf("the prepare of the new run: %+v", req)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("the prepare of the new run started after %s", d)
	}
	var again magiapi.RunnerAssignment
	if !next.claimAndRun(context.Background(), "runner.test.check", func(_ context.Context, a magiapi.RunnerAssignment, _ magiapi.RunnerStep) (Result, error) {
		again = a
		if !next.Boxes.Exists(a.Vars["environment"]) {
			return Result{}, fmt.Errorf("the environment %s is gone", a.Vars["environment"])
		}
		return Result{Outcome: "pass"}, nil
	}) || again.Claim != "c-check-2" || again.Attempt != 2 {
		t.Fatalf("the check in the new release: %+v", again)
	}
	if req := waitComplete(t, fake); req.Step.Claim != "c-check-2" || req.Outcome != "pass" {
		t.Fatalf("the check of run_a in the new release: %+v", req)
	}
}

// While an update waits and a step runs, a claim can give a step of a run
// with no environment on this runner: for example a publish, when this
// runner publishes a run that a different runner worked on. The runner
// holds that step with heartbeats and does not run it. It does not give
// the step back at each claim: the workflow service fails a run whose step
// lost its worker more than MaxLost times. The publish of a run in flight
// behind it runs. The update gives the held step back once when it starts.
func TestUpdateWaitHoldsAStepOfARunNotInFlight(t *testing.T) {
	r, fake := restartRunner(t)
	root := t.TempDir()
	r.Boxes = &sandbox.Sandboxes{Cfg: sandbox.Config{Root: root}}
	for _, run := range []string{"run_a", "run_b"} { // environments of runs in flight
		if err := os.Mkdir(filepath.Join(root, run), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// A queue as the workflow service has it: a step that the runner gives
	// back is offered again at once.
	var qmu sync.Mutex
	var queue []magiapi.RunnerAssignment
	push := func(a magiapi.RunnerAssignment) {
		qmu.Lock()
		queue = append(queue, a)
		qmu.Unlock()
	}
	fake.claim = func(ctx context.Context) *magiapi.RunnerAssignment {
		qmu.Lock()
		defer qmu.Unlock()
		if len(queue) == 0 {
			return nil
		}
		a := queue[0]
		queue = queue[1:]
		return &a
	}
	gaveBackX := 0
	fake.completeErr = func(req magiapi.RunnerCompleteRequest) error {
		if req.Outcome == gaveBack && req.Step.Run == "run_x" {
			gaveBackX++
			push(magiapi.RunnerAssignment{Run: "run_x", Step: "publish", Claim: fmt.Sprintf("c-x%d", gaveBackX), Attempt: 1})
		}
		return nil
	}
	// The long work step of run_a runs when the update comes.
	working, endWork := make(chan struct{}), make(chan struct{})
	push(magiapi.RunnerAssignment{Run: "run_a", Step: "work", Claim: "c-work", Attempt: 1})
	go r.claimAndRun(context.Background(), "runner.test.work", func(context.Context, magiapi.RunnerAssignment, magiapi.RunnerStep) (Result, error) {
		close(working)
		<-endWork
		return Result{Outcome: "done"}, nil
	})
	<-working
	r.updating.Store(true)
	updated := make(chan error, 1)
	go func() { updated <- r.update(context.Background(), magiapi.RunnerUpdate{Version: "v2"}) }()

	push(magiapi.RunnerAssignment{Run: "run_x", Step: "publish", Claim: "c-x0", Attempt: 1})
	push(magiapi.RunnerAssignment{Run: "run_b", Step: "publish", Claim: "c-b", Attempt: 1})
	var ran []string
	for range 15 { // more claims than MaxLost of the workflow service
		r.claimAndRun(context.Background(), "runner.test.publish", func(_ context.Context, a magiapi.RunnerAssignment, _ magiapi.RunnerStep) (Result, error) {
			ran = append(ran, a.Run)
			return Result{Outcome: "published"}, nil
		})
	}
	if len(ran) != 1 || ran[0] != "run_b" {
		t.Fatalf("the publish steps that ran while the update waits: %v, want only run_b", ran)
	}
	if req := waitComplete(t, fake); req.Step.Run != "run_b" || req.Outcome != "published" {
		t.Fatalf("the publish of the run in flight: %+v", req)
	}
	time.Sleep(100 * time.Millisecond) // some heartbeats of the held step
	select {
	case req := <-fake.done:
		t.Fatalf("a result while the update waits: %+v", req)
	default:
	}
	fake.mu.Lock()
	beats := fake.beats["c-x0"]
	fake.mu.Unlock()
	if beats == 0 {
		t.Fatal("no heartbeat of the held step: its lease expires")
	}
	select {
	case err := <-updated:
		t.Fatalf("the update started while a step runs: %v", err)
	default:
	}
	// The last step ends: the update starts and gives the held step back.
	close(endWork)
	if req := waitComplete(t, fake); req.Step.Run != "run_a" || req.Outcome != "done" {
		t.Fatalf("the work step: %+v", req)
	}
	if req := waitComplete(t, fake); req.Step.Run != "run_x" || req.Step.Claim != "c-x0" || req.Outcome != gaveBack {
		t.Fatalf("the held step when the update starts: %+v, want it given back", req)
	}
	select {
	case err := <-updated:
		if err == nil || !strings.HasPrefix(err.Error(), "download: ") {
			t.Fatalf("the update: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the update did not start after the last step ended")
	}
	if gaveBackX != 1 {
		t.Fatalf("the publish of run_x was given back %d times, want 1", gaveBackX)
	}
	if r.claimAndRun(context.Background(), "runner.test.publish", nil) {
		t.Fatal("a claim after the update started")
	}
	r.loops.Wait() // the end of the hold
	if left, _ := filepath.Glob(filepath.Join(r.claimsDir(), "claim-*.json")); len(left) != 0 {
		t.Fatalf("claim files stay: %v", left)
	}
}

// A runner that stops gives back a step that it holds for an update: the
// next start of the runner gets the step at once.
func TestStopGivesBackAHeldStep(t *testing.T) {
	r, fake := restartRunner(t)
	ctx, stop := context.WithCancel(context.Background())
	r.hold(ctx, magiapi.RunnerAssignment{Run: "run_x", Step: "publish", Claim: "c-x", Attempt: 1})
	stop()
	if req := waitComplete(t, fake); req.Step.Claim != "c-x" || req.Outcome != gaveBack {
		t.Fatalf("the held step when the runner stops: %+v, want it given back", req)
	}
	r.loops.Wait()
	if left, _ := filepath.Glob(filepath.Join(r.claimsDir(), "claim-*.json")); len(left) != 0 {
		t.Fatalf("claim files stay: %v", left)
	}
}

// openClaims runs a runner with loops and gives the claims of its loops by
// queue. Magi holds each claim open until the runner stops, so each loop
// makes one claim. Want is the number of claims to wait for.
func openClaims(t *testing.T, loops map[string]int, updating bool, want int, setup ...func(*Runner)) map[string]int {
	t.Helper()
	r, fake := restartRunner(t)
	for _, f := range setup {
		f(r)
	}
	r.Cfg.Loops = loops
	r.Boxes = &sandbox.Sandboxes{Cfg: sandbox.Config{Root: filepath.Join(r.Cfg.StateDir, "envs")}}
	r.Source = &sourceserver.Service{Dir: filepath.Join(r.Cfg.StateDir, "repos")}
	r.updating.Store(updating)
	var mu sync.Mutex
	claims := map[string]int{}
	count := func() (map[string]int, int) {
		mu.Lock()
		defer mu.Unlock()
		n := 0
		for _, c := range claims {
			n += c
		}
		return maps.Clone(claims), n
	}
	fake.claimQueue = func(ctx context.Context, queue string) *magiapi.RunnerAssignment {
		mu.Lock()
		claims[queue]++
		mu.Unlock()
		<-ctx.Done()
		return nil
	}
	ctx, stop := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- r.Run(ctx) }()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, n := count(); n >= want {
			break
		}
	}
	// A loop too many would claim in this time.
	time.Sleep(300 * time.Millisecond)
	got, _ := count()
	stop()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the runner did not stop")
	}
	return got
}

// loops gives each step its number of claim loops, and each loop claims
// at the same time: two check loops hold two check claims while the
// machine has free cores.
func TestLoopsOfEachStep(t *testing.T) {
	queues := func(more map[string]int) map[string]int {
		want := map[string]int{}
		for _, step := range Steps {
			want["runner.test."+step] = 1
		}
		for step, n := range more {
			want["runner.test."+step] = n
		}
		return want
	}
	for _, c := range []struct {
		name  string
		loops map[string]int
		want  map[string]int
	}{
		{"two check loops", map[string]int{"check": 2}, queues(map[string]int{"check": 2})},
		{"default", nil, queues(nil)},
		{"three work loops", map[string]int{"work": 3}, queues(map[string]int{"work": 3})},
		{"work and check", map[string]int{"work": 3, "check": 2}, queues(map[string]int{"work": 3, "check": 2})},
	} {
		want := 0
		for _, n := range c.want {
			want += n
		}
		if got := openClaims(t, c.loops, false, want); !maps.Equal(got, c.want) {
			t.Errorf("%s: claims %v, want %v", c.name, got, c.want)
		}
	}
	// The rule before a claim holds for each loop: during an update no
	// loop claims, also not the second check loop.
	if got := openClaims(t, map[string]int{"check": 2}, true, 0); len(got) != 0 {
		t.Errorf("claims during an update: %v", got)
	}
}

// A runner that ends with no word (a kill, a power loss) leaves the claims
// of its steps on the disk. The next process gives those steps back at
// once: they do not wait for the end of their leases. A step that ends in
// the normal way leaves no file.
func TestNewProcessGivesBackTheStepsOfTheOldOne(t *testing.T) {
	r, fake := restartRunner(t)
	// The old process: a step that runs when the process is killed.
	forget := r.keepClaim(magiapi.RunnerStep{Run: "run_old", Step: "work", Claim: "c-old"})
	_ = forget // a killed process does not call it
	// A claim that is not current: Magi refuses it.
	r.keepClaim(magiapi.RunnerStep{Run: "run_done", Step: "check", Claim: "c-done"})
	fake.completeErr = func(req magiapi.RunnerCompleteRequest) error {
		if req.Step.Claim == "c-done" {
			return rpc.Conflict("claim is not current")
		}
		return nil
	}
	// Magi is away at the start of the new process, then it is back.
	fake.setAway("complete", http.StatusServiceUnavailable)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan struct{})
	old, _ := filepath.Glob(filepath.Join(r.claimsDir(), "claim-*.json"))
	if len(old) != 2 {
		t.Fatalf("%d claim files of the old process", len(old))
	}
	go func() { r.giveBackOld(ctx, old); close(done) }()
	select {
	case <-fake.refusals:
	case <-time.After(10 * time.Second):
		t.Fatal("the new process did not try to give the step back")
	}
	fake.setAway("complete", 0)
	if req := waitComplete(t, fake); req.Step.Run != "run_old" || req.Step.Claim != "c-old" || req.Outcome != gaveBack {
		t.Fatalf("the step that the new process gave back: %+v", req)
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("giveBackOld did not end")
	}
	if left, _ := filepath.Glob(filepath.Join(r.claimsDir(), "*")); len(left) != 0 {
		t.Fatalf("claim files stay: %v", left)
	}
	// A step that ends in the normal way leaves no file.
	fake.completeErr = nil
	r.handle(context.Background(), testStep, func(context.Context, magiapi.RunnerAssignment, magiapi.RunnerStep) (Result, error) {
		if files, _ := filepath.Glob(filepath.Join(r.claimsDir(), "*")); len(files) != 1 {
			t.Errorf("%d claim files while the step runs", len(files))
		}
		return Result{Outcome: "pass"}, nil
	})
	if left, _ := filepath.Glob(filepath.Join(r.claimsDir(), "*")); len(left) != 0 {
		t.Fatalf("a claim file stays after the step: %v", left)
	}
}

// A new Magi process knows a runner only after its hello. A hello that
// does not reach Magi (Magi is away during its own release) is sent again
// in seconds, not after the usual wait.
func TestHelloAgainSoonWhenMagiIsAway(t *testing.T) {
	r, fake := restartRunner(t)
	every, retry := helloEvery, helloRetry
	helloEvery, helloRetry = time.Hour, 50*time.Millisecond
	fake.mu.Lock()
	fake.away["hello"] = http.StatusBadGateway
	fake.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		r.helloLoop(ctx, func() {})
		close(ended)
	}()
	defer func() {
		cancel()
		<-ended
		helloEvery, helloRetry = every, retry
	}()
	select {
	case op := <-fake.refusals:
		if op != "hello" {
			t.Fatalf("refused %s", op)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no hello")
	}
	fake.mu.Lock()
	delete(fake.away, "hello")
	fake.mu.Unlock()
	for i := 0; i < 200; i++ {
		fake.fakeMagi.mu.Lock()
		n := fake.fakeMagi.hellos
		fake.fakeMagi.mu.Unlock()
		if n > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the runner did not say hello again soon after Magi was back")
}
