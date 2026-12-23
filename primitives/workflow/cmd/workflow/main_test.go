package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corndogs "github.com/CatalystCommunity/corndogs/clients/corndogs"
	"github.com/jackc/pgx/v5"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/workflow/api"
	"github.com/catalystcommunity/magi/primitives/workflow/server"
	"github.com/catalystcommunity/magi/primitives/workflow/store"
)

func TestMain(m *testing.M) {
	// A server of a test stops at once. A server can still run after
	// its test (serve returns a missing feature at once), so the value
	// stays.
	rpc.DrainDelay = 0
	os.Exit(m.Run())
}

// fakeCorndogs is the address of a queue. Until answer is set, it closes
// each connection, as a queue that restarts. Then it answers
// GetServerInfo with features, on the wire of the Corndogs client.
type fakeCorndogs struct {
	l        net.Listener
	features []string
	answer   atomic.Bool
}

func newFakeCorndogs(t *testing.T, features ...string) *fakeCorndogs {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	f := &fakeCorndogs{l: l, features: features}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			if !f.answer.Load() {
				c.Close()
				continue
			}
			go f.handle(c)
		}
	}()
	return f
}

func (f *fakeCorndogs) handle(c net.Conn) {
	defer c.Close()
	for {
		var n [4]byte
		if _, err := io.ReadFull(c, n[:]); err != nil {
			return
		}
		frame := make([]byte, binary.BigEndian.Uint32(n[:]))
		if _, err := io.ReadFull(c, frame); err != nil {
			return
		}
		v, _, err := cborItem(frame)
		env, _ := v.(map[string]any)
		id, _ := env["id"].(uint64)
		if err != nil || env["op"] != "GetServerInfo" {
			return
		}
		variant, payload, err := corndogs.EncodeCorndogsGetServerInfoReply(corndogs.GetServerInfoResponse{ServerVersion: "0.9.1", Features: f.features}, nil)
		if err != nil {
			return
		}
		r := cborHead(nil, 5, 3)
		r = cborHead(cborText(r, "id"), 0, id)
		r = cborText(cborText(r, "variant"), variant)
		r = cborHead(cborText(r, "payload"), 6, 24) // tag 24: encoded CBOR
		r = append(cborHead(r, 2, uint64(len(payload))), payload...)
		if _, err := c.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(r))), r...)); err != nil {
			return
		}
	}
}

// cborItem decodes one CBOR item of the kinds in a request envelope:
// unsigned integers, byte and text strings, maps, and tags.
func cborItem(b []byte) (any, []byte, error) {
	if len(b) == 0 {
		return nil, nil, io.ErrUnexpectedEOF
	}
	major, info := b[0]>>5, b[0]&31
	b = b[1:]
	var n uint64
	switch {
	case info < 24:
		n = uint64(info)
	case info <= 27:
		k := 1 << (info - 24)
		if len(b) < k {
			return nil, nil, io.ErrUnexpectedEOF
		}
		for _, c := range b[:k] {
			n = n<<8 | uint64(c)
		}
		b = b[k:]
	default:
		return nil, nil, fmt.Errorf("cbor: additional information %d", info)
	}
	switch major {
	case 0:
		return n, b, nil
	case 2, 3:
		if uint64(len(b)) < n {
			return nil, nil, io.ErrUnexpectedEOF
		}
		if major == 3 {
			return string(b[:n]), b[n:], nil
		}
		return b[:n], b[n:], nil
	case 5:
		m := map[string]any{}
		for range n {
			k, rest, err := cborItem(b)
			if err != nil {
				return nil, nil, err
			}
			v, rest, err := cborItem(rest)
			if err != nil {
				return nil, nil, err
			}
			ks, _ := k.(string)
			m[ks], b = v, rest
		}
		return m, b, nil
	case 6:
		return cborItem(b)
	}
	return nil, nil, fmt.Errorf("cbor: major type %d", major)
}

func cborHead(b []byte, major byte, n uint64) []byte {
	switch {
	case n < 24:
		return append(b, major<<5|byte(n))
	case n <= 0xff:
		return append(b, major<<5|24, byte(n))
	case n <= 0xffff:
		return binary.BigEndian.AppendUint16(append(b, major<<5|25), uint16(n))
	case n <= 0xffffffff:
		return binary.BigEndian.AppendUint32(append(b, major<<5|26), uint32(n))
	}
	return binary.BigEndian.AppendUint64(append(b, major<<5|27), n)
}

func cborText(b []byte, s string) []byte { return append(cborHead(b, 3, uint64(len(s))), s...) }

// syncBuffer is the log of the service; the HTTP server writes from other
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
	b := make([]byte, 8)
	rand.Read(b)
	name := fmt.Sprintf("wf_cmd_test_%x", b)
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

// start runs serve on a free port with the queue at cd. It returns the
// base URL, the log, and the result of serve.
func start(t *testing.T, st *store.Store, cd *fakeCorndogs, verifier *authn.Verifier) (string, *syncBuffer, <-chan error) {
	t.Helper()
	q := &server.Corndogs{Client: corndogs.NewCluster(cd.l.Addr().String()), Prefix: "test."}
	logs := &syncBuffer{}
	svc := &server.Service{Store: st, Queue: q, Log: slog.New(slog.NewTextHandler(logs, nil)),
		QueueCheck: q.CheckFeatures, QueueRetry: 10 * time.Millisecond}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	result := make(chan error, 1)
	go func() {
		err := serve(ctx, l, verifier, svc)
		done <- err
		result <- err
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return "http://" + l.Addr().String(), logs, result
}

func healthz(t *testing.T, base string) int {
	t.Helper()
	resp, err := http.Get(base + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

// The queue restarts at the start of workflow (2026-12-23). The server
// listens and is not ready, claim answers 503, and the service gets ready
// after the queue answers.
func TestServeWaitsForTheQueue(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, testDB(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	verifier := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	cd := newFakeCorndogs(t, corndogs.FeatureSubmissionKeys, corndogs.FeatureTaskGuards)
	base, logs, result := start(t, st, cd, verifier)

	waitFor(t, "two failed feature checks", func() bool { return strings.Count(logs.String(), "queue feature check failed") >= 2 })
	if code := healthz(t, base); code != http.StatusServiceUnavailable {
		t.Fatalf("/healthz before the queue answered: %d, want 503", code)
	}
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	tok, err := iss.Issue(authn.Principal{Subject: "service:apprentice", Kind: authn.KindService, Scopes: []string{server.ScopeWorker}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	w := api.NewWorkflowClient(rpc.NewClient(base, rpc.StaticToken(tok)))
	_, err = w.Claim(ctx, api.ClaimRequest{Queue: "builds", Worker: "w1"})
	var re *rpc.Error
	if !errors.As(err, &re) || re.Code != http.StatusServiceUnavailable || re.Message != "the queue is not ready" {
		t.Fatalf("claim before the queue answered: got %v, want 503 the queue is not ready", err)
	}

	cd.answer.Store(true)
	waitFor(t, "/healthz 200 after the queue answered", func() bool { return healthz(t, base) == http.StatusOK })
	select {
	case err := <-result:
		t.Fatalf("serve returned %v while the server should run", err)
	default:
	}
	if !strings.Contains(logs.String(), `msg="queue ready"`) {
		t.Fatalf("no log of the ready queue:\n%s", logs.String())
	}
}

// A queue that answers that it does not have a feature is not compatible:
// serve returns the error, and main exits.
func TestServeReturnsAMissingFeature(t *testing.T) {
	cd := newFakeCorndogs(t, corndogs.FeatureSubmissionKeys)
	cd.answer.Store(true)
	_, logs, result := start(t, nil, cd, &authn.Verifier{})
	select {
	case err := <-result:
		if !corndogs.IsUnsupported(err) || !strings.Contains(err.Error(), `feature "task-guards-v1"`) {
			t.Fatalf("got %v, want the missing feature task-guards-v1", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("serve did not return for a missing feature:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "queue feature check failed") {
		t.Fatalf("serve tried again after the answer of the queue:\n%s", logs.String())
	}
}
