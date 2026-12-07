package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// ProbePath is the path of the write probe.
const ProbePath = "/healthz/write"

// WriteProbe answers the readiness probe of the queue pod. A queue can
// accept connections and still fail each write, for example when its
// volume has an input/output error. The probe writes one task and closes
// it. When the write fails, the pod is not ready, and the watch of the
// release controller restarts the pod (docs/decisions/0015-health.md).
type WriteProbe struct {
	// Queue gets a prefix that no workflow uses, so no worker claims a
	// probe task.
	Queue Queue
	// Timeout bounds one probe. A write that does not end in this time
	// counts as failed: a hung volume does not return an error.
	Timeout time.Duration
	Log     *slog.Logger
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
	// A new key each time: a repeated key gives the first task back, and
	// the queue does not write.
	t, err := p.Queue.Submit(ctx, "write", newID("probe_"))
	if err != nil {
		return fmt.Errorf("submit: %w", err)
	}
	if err := p.Queue.Finish(ctx, "write", t); err != nil {
		return fmt.Errorf("finish: %w", err)
	}
	return nil
}
