package rpc

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// A client with Retry sends the request again while the service has no
// open port.
func TestClientRetriesWhileTheServiceIsAway(t *testing.T) {
	// A port that opens later.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	go func() {
		time.Sleep(700 * time.Millisecond)
		l, err := net.Listen("tcp", addr)
		if err != nil {
			return
		}
		http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("late")) }))
	}()
	c := NewClient("http://"+addr, nil)
	c.Retry = 10 * time.Second
	if body, err := c.Call(context.Background(), "S", "op", nil); err != nil || string(body) != "late" {
		t.Fatalf("a port that opens later: %q %v", body, err)
	}
}

// The client does not send a request again when the service can have done
// the work, when the service itself gave the error, or with no Retry.
func TestClientDoesNotRetryWhatTheServiceGot(t *testing.T) {
	var calls atomic.Int32
	status, body := 0, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	defer srv.Close()
	for _, c := range []struct {
		name   string
		status int
		body   string
		retry  time.Duration
	}{
		{"a service error 503", 503, `{"code":503,"message":"the engine is not configured"}`, 5 * time.Second},
		{"a gateway timeout", 504, "upstream request timeout", 5 * time.Second},
		{"a server error", 500, "boom", 5 * time.Second},
		// The service can have done the work before its connection broke.
		{"a gateway 502", 502, "upstream connect error or disconnect/reset before headers", 5 * time.Second},
		{"a gateway 503", 503, "no healthy upstream", 5 * time.Second},
	} {
		calls.Store(0)
		status, body = c.status, c.body
		cl := NewClient(srv.URL, nil)
		cl.Retry = c.retry
		if _, err := cl.Call(context.Background(), "S", "op", nil); CodeOf(err) != c.status || calls.Load() != 1 {
			t.Errorf("%s: %v after %d calls, want one call", c.name, err, calls.Load())
		}
	}
	// The time of Retry ends the tries for a port that does not open.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	cl := NewClient("http://"+addr, nil)
	cl.Retry = 1200 * time.Millisecond
	start := time.Now()
	if _, err := cl.Call(context.Background(), "S", "op", nil); err == nil || time.Since(start) < 500*time.Millisecond || time.Since(start) > 3*time.Second {
		t.Errorf("a port that does not open: %v after %s", err, time.Since(start))
	}
}

// A service that forwards the answer of a gateway does not pass the status
// of that gateway on as its own: a 404 of a gateway behind Magi must not
// tell a runner that a run is gone.
func TestGatewayAnswerIsNotTheAnswerOfTheService(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }))
	defer gateway.Close()
	_, err := NewClient(gateway.URL, nil).Call(context.Background(), "S", "op", nil)
	if CodeOf(err) != 404 || FromService(err) {
		t.Fatalf("the answer of a gateway: %v, from the service %v", err, FromService(err))
	}
	srv := &Server{Anonymous: map[string]bool{"Front/get": true, "Front/missing": true}}
	srv.Register("Front", map[string]Op{"get": func(ctx context.Context, _ []byte) ([]byte, error) {
		return NewClient(gateway.URL, nil).Call(ctx, "S", "op", nil)
	}, "missing": func(context.Context, []byte) ([]byte, error) { return nil, NotFound("no such run") }})
	front := httptest.NewServer(srv)
	defer front.Close()
	if _, err := NewClient(front.URL, nil).Call(context.Background(), "Front", "get", nil); CodeOf(err) != 502 || !FromService(err) {
		t.Fatalf("a forwarded gateway answer: %v", err)
	}
	if _, err := NewClient(front.URL, nil).Call(context.Background(), "Front", "missing", nil); CodeOf(err) != 404 || !FromService(err) {
		t.Fatalf("a real 404 of the service: %v", err)
	}
}
