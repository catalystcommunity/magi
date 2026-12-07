package server

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	corndogs "github.com/CatalystCommunity/corndogs/clients/corndogs"
)

// ioError is the error of the dev queue on 2026-12-07.
var ioError = errors.New("write /data/corndogs.bolt: input/output error")

// brokenQueue is a queue that answers, but its writes fail or hang.
type brokenQueue struct {
	MemQueue
	submit, finish error
	// hang makes Submit wait until the probe gives up.
	hang bool
}

func (q *brokenQueue) Submit(ctx context.Context, queue, key string) (Ticket, error) {
	if q.hang {
		<-ctx.Done()
		return Ticket{}, ctx.Err()
	}
	if q.submit != nil {
		return Ticket{}, q.submit
	}
	return q.MemQueue.Submit(ctx, queue, key)
}

func (q *brokenQueue) Finish(ctx context.Context, queue string, t Ticket) error {
	if q.finish != nil {
		return q.finish
	}
	return q.MemQueue.Finish(ctx, queue, t)
}

// probeGet calls the probe through HTTP, as the kubelet does.
func probeGet(t *testing.T, p *WriteProbe, path string) (int, string) {
	t.Helper()
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	resp, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestWriteProbeWritesAndClosesATask(t *testing.T) {
	q := &MemQueue{}
	code, body := probeGet(t, &WriteProbe{Queue: q, Timeout: time.Second}, ProbePath)
	if code != http.StatusOK || body != "ok\n" {
		t.Fatalf("got %d %q", code, body)
	}
	if len(q.tasks) != 1 {
		t.Fatalf("got %d tasks, want 1", len(q.tasks))
	}
	if tk := q.tasks[0]; tk.queue != "write" || tk.state != "completed" {
		t.Fatalf("task %+v: want a completed task in queue write", *tk)
	}
	// Each probe writes: a repeated key would give the first task back.
	probeGet(t, &WriteProbe{Queue: q, Timeout: time.Second}, ProbePath)
	if len(q.tasks) != 2 {
		t.Fatalf("got %d tasks after two probes, want 2", len(q.tasks))
	}
}

func TestWriteProbeFailsWhenTheQueueCannotWrite(t *testing.T) {
	for _, c := range []struct {
		name string
		q    *brokenQueue
		want string
	}{
		{"submit", &brokenQueue{submit: ioError}, "queue write failed: submit: write /data/corndogs.bolt: input/output error"},
		{"finish", &brokenQueue{finish: ioError}, "queue write failed: finish: write /data/corndogs.bolt: input/output error"},
		{"hang", &brokenQueue{hang: true}, "queue write failed: submit: context deadline exceeded"},
	} {
		t.Run(c.name, func(t *testing.T) {
			start := time.Now()
			code, body := probeGet(t, &WriteProbe{Queue: c.q, Timeout: 200 * time.Millisecond}, ProbePath)
			if code != http.StatusServiceUnavailable || strings.TrimSpace(body) != c.want {
				t.Fatalf("got %d %q, want 503 %q", code, body, c.want)
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Fatalf("the probe took %s: it must end at its timeout", d)
			}
		})
	}
}

func TestWriteProbeAnswersOnlyItsPath(t *testing.T) {
	q := &MemQueue{}
	code, _ := probeGet(t, &WriteProbe{Queue: q, Timeout: time.Second}, "/healthz")
	if code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", code)
	}
	if len(q.tasks) != 0 {
		t.Fatalf("a request of another path wrote %d tasks", len(q.tasks))
	}
}

// The Corndogs client against a server that accepts the connection and
// never answers: a queue with a hung volume.
func TestWriteProbeCorndogsThatHangs(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go io.Copy(io.Discard, c)
		}
	}()
	q := &Corndogs{Client: corndogs.NewCluster(l.Addr().String()), Prefix: "magi.probe."}
	code, body := probeGet(t, &WriteProbe{Queue: q, Timeout: 300 * time.Millisecond}, ProbePath)
	if code != http.StatusServiceUnavailable || !strings.HasPrefix(body, "queue write failed: submit: ") ||
		!strings.Contains(body, "context deadline exceeded") {
		t.Fatalf("got %d %q, want 503: the submit did not end in the time of the probe", code, body)
	}
}

func TestWriteProbeCorndogs(t *testing.T) {
	addr := os.Getenv("MAGI_TEST_CORNDOGS_URL")
	if addr == "" {
		t.Skip("MAGI_TEST_CORNDOGS_URL is not set")
	}
	q := &Corndogs{Client: corndogs.NewCluster(addr), Prefix: "test." + newID("") + "."}
	code, body := probeGet(t, &WriteProbe{Queue: q, Timeout: 5 * time.Second}, ProbePath)
	if code != http.StatusOK {
		t.Fatalf("got %d %q", code, body)
	}
	// The probe closed its task: no worker can claim it.
	d, err := q.Claim(context.Background(), "write")
	if err != nil || d != nil {
		t.Fatalf("claim after the probe: %+v, %v", d, err)
	}
}
