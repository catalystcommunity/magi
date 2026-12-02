package rpc

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// refuseDials gives an HTTP client whose first n connections do not open,
// as when the service has no open port.
func refuseDials(n int32) (*http.Client, *atomic.Int32) {
	var dials atomic.Int32
	d := &net.Dialer{}
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dials.Add(1) <= n {
			return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("connect: connection refused")}
		}
		return d.DialContext(ctx, network, addr)
	}}}, &dials
}

// A client with Retry sends the request again while the service has no
// open port.
func TestClientRetriesWhileTheServiceIsAway(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Write([]byte("late"))
	}))
	defer srv.Close()
	c := NewClient(srv.URL, nil)
	c.HTTP, _ = refuseDials(2)
	c.Retry = 10 * time.Second
	if body, err := c.Call(context.Background(), "S", "op", nil); err != nil || string(body) != "late" || calls.Load() != 1 {
		t.Fatalf("a port that opens later: %q %v, %d calls got to the service", body, err, calls.Load())
	}
	// With no Retry the first error is the answer.
	c = NewClient(srv.URL, nil)
	c.HTTP, _ = refuseDials(1)
	if _, err := c.Call(context.Background(), "S", "op", nil); err == nil {
		t.Fatal("a call with no Retry went on after a connection that did not open")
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
	cl := NewClient(srv.URL, nil)
	var dials *atomic.Int32
	cl.HTTP, dials = refuseDials(1 << 30)
	cl.Retry = 1200 * time.Millisecond
	start := time.Now()
	if _, err := cl.Call(context.Background(), "S", "op", nil); err == nil || dials.Load() < 2 || time.Since(start) > 3*time.Second {
		t.Errorf("a port that does not open: %v after %d tries in %s", err, dials.Load(), time.Since(start))
	}
}

// Refused tells the answers that a second try does not change.
func TestRefused(t *testing.T) {
	answer := func(status int, body string) error {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			w.Write([]byte(body))
		}))
		defer srv.Close()
		_, err := NewClient(srv.URL, nil).Call(context.Background(), "S", "op", nil)
		return err
	}
	for _, c := range []struct {
		name    string
		status  int
		body    string
		service bool
		refused bool
	}{
		{"the service: the claim is not current", 409, `{"code":409,"message":"claim is not current"}`, true, true},
		{"the service: no such run", 404, `{"code":404,"message":"no such run"}`, true, true},
		{"the service: an error of its own", 500, `{"code":500,"message":"internal error"}`, true, false},
		{"a gateway: no route", 404, "page not found", false, false},
		{"a gateway: no route, as JSON", 404, `{"message":"no Route matched"}`, false, false},
		{"a gateway: JSON with a code of its own", 503, `{"code":404,"message":"upstream not found"}`, false, false},
		{"a gateway: busy", 429, "too many requests", false, false},
		{"a gateway: conflict", 409, "conflict", false, false},
		{"a gateway: the body is too large", 413, "request entity too large", false, true},
		{"a gateway: the token is not good", 401, "unauthorized", false, true},
	} {
		err := answer(c.status, c.body)
		if CodeOf(err) != c.status || FromService(err) != c.service || Refused(err) != c.refused {
			t.Errorf("%s: code %d, from the service %v, refused %v; want %d, %v, %v", c.name, CodeOf(err), FromService(err), Refused(err), c.status, c.service, c.refused)
		}
	}
	if Refused(errors.New("connection reset by peer")) || Refused(nil) {
		t.Error("an error with no answer is not refused")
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
