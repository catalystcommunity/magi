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
	submit, touch error
	// hang makes Submit and Touch wait until the probe gives up.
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

func (q *brokenQueue) Touch(ctx context.Context, queue string, t Ticket) (Ticket, error) {
	if q.hang {
		<-ctx.Done()
		return t, ctx.Err()
	}
	if q.touch != nil {
		return t, q.touch
	}
	return q.MemQueue.Touch(ctx, queue, t)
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

func TestWriteProbeKeepsOneTask(t *testing.T) {
	q := &MemQueue{}
	p := &WriteProbe{Queue: q, Timeout: time.Second}
	const probes = 50
	for range probes {
		if code, body := probeGet(t, p, ProbePath); code != http.StatusOK || body != "ok\n" {
			t.Fatalf("got %d %q", code, body)
		}
	}
	if len(q.tasks) != 1 {
		t.Fatalf("got %d tasks after %d probes, want 1", len(q.tasks), probes)
	}
	tk := q.tasks[0]
	if tk.queue != "write" || tk.key != probeKey || tk.state != statePending {
		t.Fatalf("task %+v: want one open task in queue write", *tk)
	}
	// Each probe wrote the task: the submit gave revision 1.
	if tk.rev != 1+probes {
		t.Fatalf("revision %d after %d probes, want %d", tk.rev, probes, 1+probes)
	}
	// A new probe process (a restart of the container) finds the same
	// task by its key.
	if code, body := probeGet(t, &WriteProbe{Queue: q, Timeout: time.Second}, ProbePath); code != http.StatusOK {
		t.Fatalf("got %d %q", code, body)
	}
	if len(q.tasks) != 1 || q.tasks[0] != tk || tk.rev != 2+probes {
		t.Fatalf("after a restart of the probe: %d tasks, revision %d", len(q.tasks), tk.rev)
	}
}

// A restore of the queue from an older backup loses the probe task.
func TestWriteProbeSubmitsAgainWhenTheTaskIsGone(t *testing.T) {
	q := &MemQueue{}
	p := &WriteProbe{Queue: q, Timeout: time.Second}
	probeGet(t, p, ProbePath)
	old := q.tasks[0].uuid
	q.tasks = nil
	if code, body := probeGet(t, p, ProbePath); code != http.StatusOK {
		t.Fatalf("got %d %q", code, body)
	}
	if len(q.tasks) != 1 || q.tasks[0].uuid == old || q.tasks[0].rev != 2 {
		t.Fatalf("got %d tasks, want one new task that the probe wrote", len(q.tasks))
	}
	if p.task.UUID != q.tasks[0].uuid {
		t.Fatalf("the probe keeps task %s, want %s", p.task.UUID, q.tasks[0].uuid)
	}
}

func TestWriteProbeFailsWhenTheQueueCannotWrite(t *testing.T) {
	for _, c := range []struct {
		name string
		q    *brokenQueue
		want string
	}{
		{"submit", &brokenQueue{submit: ioError}, "queue write failed: submit: write /data/corndogs.bolt: input/output error"},
		{"update", &brokenQueue{touch: ioError}, "queue write failed: update: write /data/corndogs.bolt: input/output error"},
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

// The case of the dev queue: the probe passed for a long time, then the
// volume fails, and later it hangs. A new pod repairs it.
func TestWriteProbeFailsWhenTheWritesOfALiveTaskFail(t *testing.T) {
	q := &brokenQueue{}
	p := &WriteProbe{Queue: q, Timeout: 200 * time.Millisecond}
	if code, body := probeGet(t, p, ProbePath); code != http.StatusOK {
		t.Fatalf("got %d %q", code, body)
	}
	q.touch = ioError
	want := "queue write failed: update: write /data/corndogs.bolt: input/output error"
	if code, body := probeGet(t, p, ProbePath); code != http.StatusServiceUnavailable || strings.TrimSpace(body) != want {
		t.Fatalf("got %d %q, want 503 %q", code, body, want)
	}
	q.touch, q.hang = nil, true
	start := time.Now()
	want = "queue write failed: update: context deadline exceeded"
	if code, body := probeGet(t, p, ProbePath); code != http.StatusServiceUnavailable || strings.TrimSpace(body) != want {
		t.Fatalf("got %d %q, want 503 %q", code, body, want)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("the probe took %s: it must end at its timeout", d)
	}
	q.hang = false
	if code, body := probeGet(t, p, ProbePath); code != http.StatusOK {
		t.Fatalf("after the repair: got %d %q", code, body)
	}
	if len(q.tasks) != 1 {
		t.Fatalf("got %d tasks, want 1", len(q.tasks))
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
	ctx := context.Background()
	revision := func(p *WriteProbe) int64 {
		t.Helper()
		g, err := q.Client.GetGuardedTask(ctx, corndogs.GetGuardedTaskRequest{Uuid: p.task.UUID, Queue: q.Prefix + "write"})
		if err != nil || g.Task == nil || g.Task.Terminal {
			t.Fatalf("get the probe task: %+v, %v", g.Task, err)
		}
		return g.Task.Revision
	}
	p := &WriteProbe{Queue: q, Timeout: 5 * time.Second}
	if code, body := probeGet(t, p, ProbePath); code != http.StatusOK {
		t.Fatalf("got %d %q", code, body)
	}
	first := revision(p)
	const probes = 10
	for range probes {
		if code, body := probeGet(t, p, ProbePath); code != http.StatusOK {
			t.Fatalf("got %d %q", code, body)
		}
	}
	// Each probe is a write.
	if r := revision(p); r < first+probes {
		t.Fatalf("revision %d after %d probes, want at least %d", r, probes, first+probes)
	}
	// A new probe process finds the same task by its key.
	p2 := &WriteProbe{Queue: q, Timeout: 5 * time.Second}
	if code, body := probeGet(t, p2, ProbePath); code != http.StatusOK || p2.task.UUID != p.task.UUID {
		t.Fatalf("after a restart of the probe: %d %q, task %s, want %s", code, body, p2.task.UUID, p.task.UUID)
	}
	c, err := q.Client.GetQueueTaskCounts(ctx, corndogs.GetQueueTaskCountsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if n := c.QueueCounts[q.Prefix+"write"]; n != 1 {
		t.Fatalf("got %d tasks in %swrite, want 1", n, q.Prefix)
	}
}
