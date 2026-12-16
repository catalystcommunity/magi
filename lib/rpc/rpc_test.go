package rpc

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
)

func TestRoundTrip(t *testing.T) {
	kf, _ := authn.GenerateKeyFile("test")
	iss, ver := keys(t, kf)
	s := &Server{Verifier: ver}
	s.Register("EchoService", map[string]func(context.Context, []byte) ([]byte, error){
		"echo": func(ctx context.Context, b []byte) ([]byte, error) {
			p, err := Caller(ctx)
			if err != nil {
				return nil, err
			}
			return append([]byte(p.Subject+":"), b...), nil
		},
		"fail": func(ctx context.Context, b []byte) ([]byte, error) { return nil, NotFound("no %s", "thing") },
	})
	srv := httptest.NewServer(Mux(s, nil))
	defer srv.Close()
	tok, _ := iss.Issue(authn.Principal{Subject: "user:a@x", Kind: authn.KindUser}, time.Minute)
	c := NewClient(srv.URL, StaticToken(tok))
	out, err := c.Call(context.Background(), "EchoService", "echo", []byte("hi"))
	if err != nil || string(out) != "user:a@x:hi" {
		t.Fatalf("echo: %q %v", out, err)
	}
	if _, err := c.Call(context.Background(), "EchoService", "fail", nil); CodeOf(err) != 404 {
		t.Fatalf("fail: %v", err)
	}
	if _, err := NewClient(srv.URL, nil).Call(context.Background(), "EchoService", "echo", nil); CodeOf(err) != 401 {
		t.Fatalf("anon: %v", err)
	}
	if _, err := c.Call(context.Background(), "EchoService", "nope", nil); CodeOf(err) != 404 {
		t.Fatalf("unknown: %v", err)
	}
}

// A failing ready function gives 503 with a fixed body; only the log gets
// the reason, which can name a host.
func TestHealthzHidesReason(t *testing.T) {
	var log bytes.Buffer
	ready := errors.New("dial db.example.local:5432")
	srv := httptest.NewServer(Mux(&Server{Log: slog.New(slog.NewTextHandler(&log, nil))}, func() error { return ready }))
	defer srv.Close()
	get := func() (int, string) {
		resp, err := http.Get(srv.URL + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := get(); code != 503 || body != "not ready\n" || strings.Contains(body, "example.local") {
		t.Fatalf("healthz = %d %q", code, body)
	}
	if !strings.Contains(log.String(), "dial db.example.local:5432") {
		t.Fatalf("log = %q", log.String())
	}
	ready = nil
	if code, body := get(); code != 200 || body != "ok\n" {
		t.Fatalf("ready healthz = %d %q", code, body)
	}
}

func keys(t *testing.T, kf authn.KeyFile) (*authn.Issuer, *authn.Verifier) {
	dir := t.TempDir()
	path := dir + "/k.json"
	writeJSON(t, path, kf)
	iss, err := authn.LoadIssuer(path)
	if err != nil {
		t.Fatal(err)
	}
	ver, err := authn.LoadVerifier(path)
	if err != nil {
		t.Fatal(err)
	}
	return iss, ver
}

// A context of WithTokenFunc asks the function at each request, so a
// context that lives long sends the current token. The latest of
// WithToken and WithTokenFunc wins.
func TestWithTokenFunc(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
		w.Write(nil)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, StaticToken("client"))
	n := 0
	ctx := WithTokenFunc(context.Background(), func(context.Context) string {
		n++
		return "t" + string(rune('0'+n))
	})
	for range 2 {
		if _, err := c.Call(ctx, "S", "op", nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Call(WithToken(ctx, "fixed"), "S", "op", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Call(WithTokenFunc(WithToken(ctx, "fixed"), func(context.Context) string { return "" }), "S", "op", nil); err != nil {
		t.Fatal(err)
	}
	want := []string{"Bearer t1", "Bearer t2", "Bearer fixed", "Bearer client"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("got %q, want %q", got, want)
	}
}
