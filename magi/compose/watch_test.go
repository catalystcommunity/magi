package compose

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLoadWatches(t *testing.T) {
	write := func(text string) string {
		p := filepath.Join(t.TempDir(), "watches.json")
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ws, err := LoadWatches(write(`[{"name":"Shop","url":"https://shop.example.local/health"},
	  {"name":"Docs","url":"http://docs.example.local/","urgency":"normal","every_s":300,"failures":5,"contains":"ok","owners":["user:a@example.local"]}]`))
	if err != nil || len(ws) != 2 {
		t.Fatalf("%+v, %v", ws, err)
	}
	// The defaults: a look each minute, three looks that fail, a page.
	if w := ws[0]; w.EverySeconds != 60 || w.Failures != 3 || w.Urgency != "page" || len(w.Owners) != 0 {
		t.Fatalf("defaults = %+v", w)
	}
	if w := ws[1]; w.EverySeconds != 300 || w.Failures != 5 || w.Urgency != "normal" || w.Contains != "ok" {
		t.Fatalf("second = %+v", w)
	}
	for _, bad := range []string{
		`[{"name":"","url":"https://a.example.local/"}]`,
		`[{"name":"A","url":"ftp://a.example.local/"}]`,
		`[{"name":"A","url":"https://a.example.local/","urgency":"loud"}]`,
		`[{"name":"A","url":"https://a.example.local/","every_s":2}]`,
		`[{"name":"A","url":"https://a.example.local/"},{"name":"A","url":"https://b.example.local/"}]`,
		`{"name":"A"}`,
	} {
		if _, err := LoadWatches(write(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

// A site is down after the looks failed Failures times in a row: one
// notice with the urgency of the watch. It recovers at the first healthy
// look: one notice. One lost request gives no notice.
func TestWatchLook(t *testing.T) {
	w := Watch{Name: "Shop", URL: "https://shop.example.local/health", Failures: 3, Urgency: "page"}
	st := &watchState{}
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	look := func(ok bool, min int) (string, string, string, string) {
		return watchLook(w, st, ok, "the answer has the status 502", at.Add(time.Duration(min)*time.Minute))
	}
	if title, _, _, _ := look(true, 0); title != "" {
		t.Fatalf("a healthy look gave %q", title)
	}
	// One failure, then healthy: nothing.
	if title, _, _, _ := look(false, 1); title != "" {
		t.Fatalf("one failure gave %q", title)
	}
	if title, _, _, _ := look(true, 2); title != "" {
		t.Fatalf("a look after one failure gave %q", title)
	}
	look(false, 3)
	look(false, 4)
	title, text, urgency, key := look(false, 5)
	if title != "Down: Shop" || urgency != "page" || !strings.Contains(text, "the answer has the status 502, in 3 looks since 03:03") || !strings.Contains(text, w.URL) {
		t.Fatalf("down = %q %q %q", title, text, urgency)
	}
	if !strings.HasPrefix(key, "watch:Shop:down:") {
		t.Fatalf("key = %q", key)
	}
	// It stays down: no second notice.
	if title, _, _, _ := look(false, 6); title != "" {
		t.Fatalf("a site that stays down gave %q", title)
	}
	title, text, urgency, _ = look(true, 20)
	if title != "Recovered: Shop" || urgency != "normal" || !strings.Contains(text, "down for 17m") {
		t.Fatalf("recovered = %q %q %q", title, text, urgency)
	}
	// A new outage gives a new notice with a new key.
	look(false, 30)
	look(false, 31)
	if title, _, _, key2 := look(false, 32); title != "Down: Shop" || key2 == key {
		t.Fatalf("second outage = %q, key %q", title, key2)
	}
}

func TestProbe(t *testing.T) {
	var status atomic.Int32
	status.Store(200)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
		w.Write([]byte(`{"status":"ok"}`))
	}))
	defer h.Close()
	ctx := context.Background()
	if ok, why := probe(ctx, h.Client(), Watch{URL: h.URL, Contains: `"ok"`}); !ok {
		t.Fatalf("healthy: %s", why)
	}
	if ok, why := probe(ctx, h.Client(), Watch{URL: h.URL, Contains: "ready"}); ok || !strings.Contains(why, `does not have "ready"`) {
		t.Fatalf("contains: %v %s", ok, why)
	}
	status.Store(503)
	if ok, why := probe(ctx, h.Client(), Watch{URL: h.URL}); ok || why != "the answer has the status 503" {
		t.Fatalf("503: %v %s", ok, why)
	}
	h.Close()
	if ok, why := probe(ctx, http.DefaultClient, Watch{URL: h.URL}); ok || !strings.HasPrefix(why, "no answer: ") || strings.Contains(why, h.URL) {
		t.Fatalf("closed: %v %s", ok, why)
	}
}

// The owners of a watch get the notice as a page, in the conversation of
// the engineering persona, from the Magi system.
func TestWatchTellsTheOwners(t *testing.T) {
	sys, w, _ := turnEnv(t, "x", nil)
	sys.Cfg.Admins = []string{turnOwner}
	w.notices = &[]string{}
	watch := Watch{Name: "Shop", URL: "https://shop.example.local/health", Failures: 1, Urgency: "page"}
	st := &watchState{}
	sys.watchTell(context.Background(), watch, st, false, "no answer: connection refused", time.Now())
	if got := w.systemTexts(); len(got) != 1 || !strings.Contains(got[0], "Shop is down: no answer: connection refused") {
		t.Fatalf("texts = %q", got)
	}
	if n := w.noticeUrgencies(); len(n) != 1 || n[0] != "page" {
		t.Fatalf("urgencies = %v", n)
	}
	sys.watchTell(context.Background(), watch, st, true, "", time.Now())
	if n := w.noticeUrgencies(); len(n) != 2 || n[1] != "normal" {
		t.Fatalf("urgencies after the recovery = %v", n)
	}
}
