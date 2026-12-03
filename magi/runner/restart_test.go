package runner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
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
	put       func() error
	// completeErr, when set, can refuse a result.
	completeErr func(magiapi.RunnerCompleteRequest) error
	claiming    chan struct{}
	claim       func(context.Context) *magiapi.RunnerAssignment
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

func (f *restartMagi) Heartbeat(context.Context, magiapi.RunnerStep) (magiapi.RunnerAck, error) {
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

func (f *restartMagi) Claim(ctx context.Context, _ magiapi.RunnerClaimRequest) (magiapi.RunnerClaimResponse, error) {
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
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	fake := &restartMagi{fakeMagi: &fakeMagi{artifacts: map[string][]byte{}}, away: map[string]int{}, done: make(chan magiapi.RunnerCompleteRequest, 8), refusals: make(chan string, 64)}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}, MaxBody: 64 << 20}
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
	tok, _ := iss.Issue(authn.Principal{Subject: "runner:test", Kind: authn.KindService, Scopes: []string{"magi:runner"}}, time.Hour)
	r := &Runner{Cfg: Config{StateDir: t.TempDir(), Name: "test"}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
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

// A claim in flight when an update starts can give a step. The runner
// gives that step back at once: a step that starts holds the update back
// until it ends (an hour for a work step), and each other step of the
// runner waits for the update in that time. The update does not wait.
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
