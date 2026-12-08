package host

import (
	"context"
	"encoding/binary"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/inference/api"
)

func (e *env) slowChat(t *testing.T, tok string) int {
	req, _ := http.NewRequest("POST", e.srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"local","messages":"slow"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Error(err)
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

func (e *env) busyRequests() int {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	return e.h.inFlight + e.h.agentsInFlight
}

// An update switches to the new version only when no request is in
// flight: Drain waits for the request, and then the host refuses new
// requests with "warming", so that Magi uses a different provider.
func TestDrainWaitsForTheRequestInFlight(t *testing.T) {
	e := setup(t, 5*time.Second)
	tok := e.tok(Scope)
	if code, _, body := e.chat(t, tok); code != 200 {
		t.Fatalf("first chat: %d %s", code, body)
	}
	slow := make(chan int, 1)
	go func() { slow <- e.slowChat(t, tok) }()
	for i := 0; e.busyRequests() == 0; i++ {
		if i == 200 {
			t.Fatal("the slow request is not in flight")
		}
		time.Sleep(5 * time.Millisecond)
	}
	drained := make(chan error, 1)
	go func() { drained <- e.h.Drain(context.Background(), time.Hour, "update to v2") }()
	select {
	case err := <-drained:
		t.Fatalf("Drain returned while a request is in flight: %v", err)
	case code := <-slow:
		if code != 200 {
			t.Fatalf("the request in flight: %d", code)
		}
	}
	select {
	case err := <-drained:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Drain did not return after the request ended")
	}
	if code, kind, _ := e.chat(t, tok); code != 503 || kind != "warming" {
		t.Fatalf("a request after Drain: %d %s, want 503 warming", code, kind)
	}
	// The update failed: the host takes requests again.
	e.h.Reopen()
	if code, _, body := e.chat(t, tok); code != 200 {
		t.Fatalf("a request after Reopen: %d %s", code, body)
	}
}

// Requests that agents answer count too. With requests in flight for
// longer than the wait, the host takes no new request, and Drain returns
// when the requests in flight end.
func TestDrainCountsAgentsAndForcesAfterTheWait(t *testing.T) {
	e := setup(t, 5*time.Second)
	tok := e.tok(Scope)
	if !e.h.enterAgent() {
		t.Fatal("an agent request was refused")
	}
	drained := make(chan error, 1)
	go func() { drained <- e.h.Drain(context.Background(), 0, "update to v2") }()
	time.Sleep(300 * time.Millisecond)
	select {
	case err := <-drained:
		t.Fatalf("Drain returned while an agent answers: %v", err)
	default:
	}
	// The wait is over: new requests are refused while the old one runs.
	if code, kind, _ := e.chat(t, tok); code != 503 || kind != "warming" {
		t.Fatalf("a request during the forced drain: %d %s", code, kind)
	}
	if e.h.enterAgent() {
		t.Fatal("an agent request was taken during the forced drain")
	}
	e.h.leaveAgent()
	select {
	case err := <-drained:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Drain did not return after the agent request ended")
	}
}

// A Drain that its caller stops leaves the host open.
func TestDrainStopped(t *testing.T) {
	e := setup(t, 5*time.Second)
	e.h.enterAgent()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := e.h.Drain(ctx, 0, "update"); err == nil {
		t.Fatal("Drain returned no error at the end of its context")
	}
	e.h.leaveAgent()
	if !e.h.enterAgent() {
		t.Fatal("the host stays closed")
	}
}

// The status tells the release of the host and why its last update failed.
func TestStatusVersion(t *testing.T) {
	e := setup(t, 0, func(c *Config) {
		c.Version = "abc123"
		c.UpdateError = func() string {
			return "update to def456 failed: exited with code 3 before its first hello; back on abc123"
		}
	})
	s := &rpc.Server{Verifier: e.h.ver}
	s.Register("InferenceService", api.InferenceServiceOps(e.h))
	hs := httptest.NewServer(rpc.Mux(s, nil))
	t.Cleanup(hs.Close)
	st, err := api.NewInferenceClient(rpc.NewClient(hs.URL, rpc.StaticToken(e.tok(Scope)))).Status(context.Background(), api.StatusRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if deref(st.Version) != "abc123" || !strings.Contains(deref(st.UpdateError), "update to def456 failed") {
		t.Fatalf("status %+v", st)
	}
}

// kv is an entry of a CBOR map of cborOf.
type kv struct {
	k string
	v any
}

// cborOf encodes text, uint64, lists, and maps ([]kv) by hand: a status of
// an earlier host program must not come from the encoder of this contract.
func cborOf(v any) []byte {
	head := func(major byte, n uint64) []byte {
		switch {
		case n < 24:
			return []byte{major<<5 | byte(n)}
		case n < 1<<8:
			return []byte{major<<5 | 24, byte(n)}
		case n < 1<<16:
			return []byte{major<<5 | 25, byte(n >> 8), byte(n)}
		default:
			return binary.BigEndian.AppendUint64([]byte{major<<5 | 27}, n)
		}
	}
	switch x := v.(type) {
	case uint64:
		return head(0, x)
	case string:
		return append(head(3, uint64(len(x))), x...)
	case []any:
		out := head(4, uint64(len(x)))
		for _, e := range x {
			out = append(out, cborOf(e)...)
		}
		return out
	case []kv:
		out := head(5, uint64(len(x)))
		for _, e := range x {
			out = append(out, cborOf(e.k)...)
			out = append(out, cborOf(e.v)...)
		}
		return out
	}
	panic(fmt.Sprintf("cborOf: %T", v))
}

// earlierStatus is the status of a host program from before more engines
// at once: it has no engines and no downloads. A host whose update went
// back runs such a program for good.
var earlierStatus = []kv{
	{"state", "off"},
	{"reason", "idle"},
	{"model", "gemma"},
	{"in_flight", uint64(0)},
	{"last_used_ms", uint64(1770000000000)},
	{"gpus", []any{[]kv{{"name", "NVIDIA RTX 4080"}, {"total_mib", uint64(16376)}, {"used_mib", uint64(1200)}}}},
	{"models", []any{"gemma", "gemma-notes"}},
	{"model_files", []any{[]kv{{"dir", "C:/models"}, {"path", "gemma.gguf"}, {"size", uint64(8 << 30)}, {"format", "gguf"},
		{"state", "hashed"}, {"sha256", "ab12"}, {"engines", []any{"gemma"}}}}},
	{"version", "v41"},
	{"update_error", "update to v42 failed: exited with code 3 before its first hello; back on v41"},
}

// The new Magi reads the status of a host that runs the earlier program,
// so that the admin report shows its version and its update error.
func TestDecodeStatusOfTheEarlierForm(t *testing.T) {
	st, err := api.DecodeStatus(cborOf(earlierStatus))
	if err != nil {
		t.Fatalf("decode the status of an earlier host: %v", err)
	}
	if deref(st.Version) != "v41" || !strings.HasPrefix(deref(st.UpdateError), "update to v42 failed: ") || st.State != "off" || st.Model != "gemma" || deref(st.Reason) != "idle" {
		t.Fatalf("status %+v", st)
	}
	if st.Engines != nil || st.Downloads != nil || strings.Join(st.Models, ",") != "gemma,gemma-notes" || len(st.Gpus) != 1 || *st.Gpus[0].TotalMib != 16376 {
		t.Fatalf("lists of the status %+v", st)
	}
	if len(st.ModelFiles) != 1 || st.ModelFiles[0].Path != "gemma.gguf" || deref(st.ModelFiles[0].Sha256) != "ab12" || st.ModelFiles[0].Engines[0] != "gemma" {
		t.Fatalf("model files %+v", st.ModelFiles)
	}
	// A required field is still required: the decode fails for the field
	// that is not there, not for the form.
	if _, err := api.DecodeStatus(cborOf(earlierStatus[1:])); err == nil || !strings.Contains(err.Error(), `missing field "state"`) {
		t.Fatalf("a status without state: %v", err)
	}
}
