package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// ProbePath is the path of the write probe.
const ProbePath = "/healthz/write"

// probeKey is the submission key of the one live probe task.
const probeKey = "probe"

// ProbeQueue is the part of a queue that WriteProbe uses.
type ProbeQueue interface {
	Submit(ctx context.Context, queue, key string) (Ticket, error)
	Touch(ctx context.Context, queue string, t Ticket) (Ticket, error)
}

// WriteProbe answers the readiness probe of the queue pod. A queue can
// accept connections and still fail each write, for example when its
// volume has an input/output error. Each probe writes one live task again
// in its place. When the write fails, the pod is not ready, and the watch
// of the release controller restarts the pod
// (docs/decisions/0015-health.md).
//
// The probe does not submit and close a task each time: the file store of
// Corndogs keeps each closed task, and its volume would fill.
type WriteProbe struct {
	// Queue gets a prefix that no workflow uses, so no worker claims the
	// probe task.
	Queue ProbeQueue
	// Timeout bounds one probe. A write that does not end in this time
	// counts as failed: a hung volume does not return an error.
	Timeout time.Duration
	Log     *slog.Logger

	// mu keeps one probe at a time on task.
	mu   sync.Mutex
	task Ticket
}

func (p *WriteProbe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != ProbePath {
		http.NotFound(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), p.Timeout)
	defer cancel()
	if err := p.write(ctx); err != nil {
		if p.Log != nil {
			p.Log.Warn("queue write probe failed", "err", err)
		}
		http.Error(w, "queue write failed: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte("ok\n"))
}

func (p *WriteProbe) write(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.task.UUID != "" {
		t, err := p.Queue.Touch(ctx, "write", p.task)
		if err == nil {
			p.task = t
			return nil
		}
		if !errors.Is(err, ErrTaskGone) {
			return fmt.Errorf("update: %w", err)
		}
	}
	// The first probe of this process, or the task is gone (a restore of
	// the queue). The fixed key gives the live task back, so a restart of
	// this container adds no task. A replayed submit does not write, thus
	// the update follows.
	t, err := p.Queue.Submit(ctx, "write", probeKey)
	if err != nil {
		return fmt.Errorf("submit: %w", err)
	}
	if p.task, err = p.Queue.Touch(ctx, "write", t); err != nil {
		return fmt.Errorf("update: %w", err)
	}
	return nil
}
