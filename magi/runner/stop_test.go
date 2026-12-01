package runner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// stopMagi is a Magi whose stall check found the task: after the apprentice
// wrote its status line, the answer to each heartbeat asks for the end of
// the step.
type stopMagi struct {
	*fakeMagi
	why  string
	done chan magiapi.RunnerCompleteRequest
}

func (f *stopMagi) Heartbeat(context.Context, magiapi.RunnerStep) (magiapi.RunnerAck, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, n := range f.notes {
		if strings.HasPrefix(n, "step 7, ") {
			return magiapi.RunnerAck{Ok: true, Stop: &f.why}, nil
		}
	}
	return magiapi.RunnerAck{Ok: true}, nil
}

func (f *stopMagi) Complete(_ context.Context, req magiapi.RunnerCompleteRequest) (magiapi.RunnerAck, error) {
	f.done <- req
	return magiapi.RunnerAck{Ok: true}, nil
}

// hungApprentice writes a Python package that stands in for an apprentice
// that makes no progress: it writes one status line and a transcript line,
// and then it does not end.
func hungApprentice(t *testing.T) (python, path string) {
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
	script := `import sys, time
a = sys.argv
open(a[a.index("--transcript") + 1], "w").write('{"type": "start"}\n')
print("progress: step 7, 35 tool calls: bash go test ./... (failed)", file=sys.stderr, flush=True)
time.sleep(600)
`
	if err := os.WriteFile(filepath.Join(pkg, "__main__.py"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return python, d
}

// Magi asks for the end of a work step in the answer to a heartbeat (the
// stall check). The runner stops the apprentice and completes the step
// with the status of a stop of a guard, so the work stays: with a change
// in the environment the checks decide, and with no change the step is
// blocked, which the backup step of Magi gets. Before, Magi cancelled the
// run, and the runner threw the step away.
func TestStopRequestEndsTheApprenticeAndCompletesTheStep(t *testing.T) {
	for _, c := range []struct {
		name, changed, outcome string
	}{
		{"with a change", "true", "done"},
		{"with no change", "false", "blocked"},
	} {
		t.Run(c.name, func(t *testing.T) {
			python, path := hungApprentice(t)
			pub, priv, _ := ed25519.GenerateKey(rand.Reader)
			iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
			fake := &stopMagi{fakeMagi: &fakeMagi{artifacts: map[string][]byte{}},
				why: "the last 6 status lines of the apprentice have the same actions: bash go test ./... (failed)", done: make(chan magiapi.RunnerCompleteRequest, 1)}
			srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}, MaxBody: 64 << 20}
			srv.Register("RunnerService", magiapi.RunnerServiceOps(fake))
			ts := httptest.NewServer(rpc.Mux(srv, nil))
			defer ts.Close()
			tok, _ := iss.Issue(authn.Principal{Subject: "runner:test", Kind: authn.KindService, Scopes: []string{"magi:runner"}}, time.Hour)
			r := &Runner{Cfg: Config{StateDir: t.TempDir()}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
				Magi: magiapi.NewRunnerClient(rpc.NewClient(ts.URL, rpc.StaticToken(tok)))}
			r.Cfg.Apprentice.Python, r.Cfg.Apprentice.Path = python, path
			r.changedHook = func(a magiapi.RunnerAssignment) bool { return a.Vars["test.changed"] == "true" }
			r.heartbeatEvery = 20 * time.Millisecond

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go r.handle(ctx, magiapi.RunnerAssignment{Run: "run_s", Step: "work", Claim: "c", Vars: map[string]string{
				"environment": "e", "workdir": "/work/repo", "instructions": "do it", "test.changed": c.changed}}, r.work)
			var req magiapi.RunnerCompleteRequest
			select {
			case req = <-fake.done:
			case <-time.After(30 * time.Second):
				t.Fatal("the runner did not complete the step after the stop request")
			}
			out := req.Outputs
			if req.Outcome != c.outcome || req.Error != nil {
				t.Fatalf("outcome %q, error %v, outputs %v", req.Outcome, req.Error, out)
			}
			if out["apprentice.status"] != "stalled" || out["apprentice.steps"] != "7" || out["apprentice.tool_calls"] != "35" {
				t.Fatalf("status %q after %s steps, %s tool calls", out["apprentice.status"], out["apprentice.steps"], out["apprentice.tool_calls"])
			}
			if s := out["apprentice.summary"]; !strings.Contains(s, "Magi stopped the apprentice") || !strings.Contains(s, "same actions") {
				t.Fatalf("summary %q", s)
			}
			if (out["apprentice.guard_stop"] == "true") != (c.changed == "true") || (out["apprentice.blocked"] == "true") != (c.changed != "true") {
				t.Fatalf("guard_stop %q, blocked %q", out["apprentice.guard_stop"], out["apprentice.blocked"])
			}
			// The transcript of the stopped apprentice is kept.
			if out["apprentice.transcript"] == "" || !strings.Contains(string(fake.artifacts[out["apprentice.transcript"]]), `"start"`) {
				t.Fatalf("transcript %q", out["apprentice.transcript"])
			}
			fake.mu.Lock()
			notes := strings.Join(fake.notes, "\n")
			fake.mu.Unlock()
			if !strings.Contains(notes, "apprentice stalled after 7 steps, 35 tool calls: Magi stopped the apprentice") {
				t.Fatalf("notes:\n%s", notes)
			}
		})
	}
}
