package compose

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	inferenceapi "github.com/catalystcommunity/magi/primitives/inference/api"
)

// placer tells an inference host to load a model (decision record 0016).
// A host with more than one engine starts an engine for a load, next to
// the engines that run when the GPU memory permits. It refuses a request
// for a model of an engine that it did not load with the error type
// "not_loaded".
type placer struct {
	// Hold is how long the host keeps the model after its last request.
	// A code change has no model call while its checks run, so the hold is
	// longer than a check.
	Hold time.Duration
	// Wait is the limit of one load; Poll is the time between two looks at
	// the host.
	Wait, Poll time.Duration

	mu    sync.Mutex
	hosts map[string]*sync.Mutex
}

func newPlacer() *placer {
	return &placer{Hold: 20 * time.Minute, Wait: 5 * time.Minute, Poll: 2 * time.Second}
}

// notLoaded tells if the body of a 503 answer has the error type
// "not_loaded".
func notLoaded(body []byte) bool {
	var e struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &e) == nil && e.Error.Type == "not_loaded"
}

// engineFor gives the status of the engine of the host that serves model.
func engineFor(st inferenceapi.Status, model string) (inferenceapi.EngineStatus, bool) {
	for _, e := range st.Engines {
		if slices.Contains(e.Models, model) {
			return e, true
		}
	}
	return inferenceapi.EngineStatus{}, false
}

// load makes the host of m run the engine of m, and waits until the engine
// is ready. One load runs at a time for each host: a second call for the
// same model finds it ready.
func (p *placer) load(ctx context.Context, m *runnerModel) error {
	// The host root: the base URL without /v1.
	root := strings.TrimSuffix(strings.TrimRight(m.BaseURL, "/"), "/v1")
	p.mu.Lock()
	if p.hosts == nil {
		p.hosts = map[string]*sync.Mutex{}
	}
	l, ok := p.hosts[root]
	if !ok {
		l = &sync.Mutex{}
		p.hosts[root] = l
	}
	p.mu.Unlock()
	l.Lock()
	defer l.Unlock()

	c := rpc.NewClient(root, rpc.StaticToken(m.APIKey))
	c.HTTP = &http.Client{Timeout: 30 * time.Second}
	if m.HTTP != nil {
		c.HTTP.Transport = m.HTTP.Transport
	}
	// The key of the model, never a token of the context.
	ctx = rpc.WithToken(ctx, m.APIKey)
	req, err := inferenceapi.EncodeLoadRequest(inferenceapi.LoadRequest{Model: m.Model, HoldSeconds: ptr(uint64(p.Hold.Seconds()))})
	if err != nil {
		return fmt.Errorf("load %s: %w", m.Model, err)
	}
	st, err := hostCall(ctx, c, "load", req)
	if err != nil {
		return fmt.Errorf("load %s: %w", m.Model, err)
	}
	poll, err := inferenceapi.EncodeStatusRequest(inferenceapi.StatusRequest{Detail: ptr(true)})
	if err != nil {
		return fmt.Errorf("load %s: %w", m.Model, err)
	}
	deadline := time.Now().Add(p.Wait)
	for {
		done, err := st.loaded(m.Model)
		switch {
		case err != nil:
			return fmt.Errorf("load %s: %w", m.Model, err)
		case done:
			return nil
		case time.Now().After(deadline):
			return fmt.Errorf("load %s: not ready after %s", m.Model, p.Wait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(p.Poll):
		}
		if st, err = hostCall(ctx, c, "status", poll); err != nil {
			return fmt.Errorf("load %s: %w", m.Model, err)
		}
	}
}

// hostStatus is the status of a host. A host that still runs the earlier
// program (one engine at a time: during the roll-out of a release, or
// after its update went back) sends no engines. Its status has "loadable"
// instead, which the contract of today does not have, so the placer reads
// it from the raw answer.
type hostStatus struct {
	inferenceapi.Status
	// earlier: the status has no engines. loadable: the engines of an
	// earlier host with more than one engine; absent on a host with one
	// engine.
	earlier  bool
	loadable []string
	hasLoad  bool
}

// hostCall calls an operation of the inference service that answers a
// status.
func hostCall(ctx context.Context, c *rpc.Client, op string, req []byte) (hostStatus, error) {
	b, err := c.Call(ctx, "InferenceService", op, req)
	if err != nil {
		return hostStatus{}, err
	}
	return hostStatusOf(b)
}

// hostStatusOf decodes a status answer of a host of either program.
func hostStatusOf(b []byte) (hostStatus, error) {
	st, err := inferenceapi.DecodeStatus(b)
	if err != nil {
		return hostStatus{}, err
	}
	hs := hostStatus{Status: st, earlier: st.Engines == nil}
	if hs.earlier {
		hs.loadable, hs.hasLoad = cborTextList(b, "loadable")
	}
	return hs, nil
}

// loaded tells if the engine of model is ready, or the error that ends the
// wait.
func (st hostStatus) loaded(model string) (bool, error) {
	if st.earlier {
		return st.loadedEarlier(model)
	}
	e, ok := engineFor(st.Status, model)
	switch {
	case !ok:
		return false, fmt.Errorf("the host has no engine for it")
	case e.State == "ready":
		return true, nil
	case st.State == "busy":
		// The machine became busy with the work of its owner.
		return false, fmt.Errorf("the host is busy: %s", deref(st.Reason))
	case e.State == "off" || e.State == "stopping":
		// The engine did not start, or a later load stopped it to make
		// room.
		return false, fmt.Errorf("the engine is %s: %s", e.State, deref(e.Reason))
	}
	return false, nil
}

// loadedEarlier reads the status of the earlier host program: it runs one
// engine; model is the base model of the engine that it runs or starts
// next, and models are the names of that engine. A host with one engine
// (no loadable) sends each model name to its engine.
func (st hostStatus) loadedEarlier(model string) (bool, error) {
	serves := !st.hasLoad || st.Model == model || slices.Contains(st.Models, model)
	switch {
	case st.State == "busy":
		return false, fmt.Errorf("the host is busy: %s", deref(st.Reason))
	case !serves && slices.Contains(st.loadable, model):
		return false, fmt.Errorf("the host changed to %s: a later load", st.Model)
	case !serves:
		return false, fmt.Errorf("the host has no engine for it")
	case st.State == "ready":
		return true, nil
	case st.State == "off":
		// The earlier host starts its first engine with the next request
		// when it has no keep_warm.
		return true, nil
	}
	return false, nil
}

// cborTextList reads the list of texts at key of the CBOR map b. It tells
// false when the map has no such key, or when b is not of that form.
func cborTextList(b []byte, key string) ([]string, bool) {
	r := &cborReader{b: b}
	major, n, ok := r.head()
	if !ok || major != 5 {
		return nil, false
	}
	for range n {
		k, ok := r.text()
		if !ok {
			return nil, false
		}
		if k != key {
			if !r.skip(0) {
				return nil, false
			}
			continue
		}
		major, n, ok := r.head()
		if !ok || major != 4 || n > uint64(len(b)) {
			return nil, false
		}
		out := make([]string, 0, n)
		for range n {
			t, ok := r.text()
			if !ok {
				return nil, false
			}
			out = append(out, t)
		}
		return out, true
	}
	return nil, false
}

// cborReader reads the definite-length CBOR that the rpc transport sends.
type cborReader struct {
	b []byte
	i int
}

// head reads the major type and the argument of the next item.
func (r *cborReader) head() (byte, uint64, bool) {
	if r.i >= len(r.b) {
		return 0, 0, false
	}
	major, ai := r.b[r.i]>>5, r.b[r.i]&31
	r.i++
	if ai < 24 {
		return major, uint64(ai), true
	}
	if ai > 27 {
		return 0, 0, false
	}
	size := 1 << (ai - 24)
	if len(r.b)-r.i < size {
		return 0, 0, false
	}
	var n uint64
	for _, c := range r.b[r.i : r.i+size] {
		n = n<<8 | uint64(c)
	}
	r.i += size
	return major, n, true
}

func (r *cborReader) text() (string, bool) {
	major, n, ok := r.head()
	if !ok || major != 3 || n > uint64(len(r.b)-r.i) {
		return "", false
	}
	t := string(r.b[r.i : r.i+int(n)])
	r.i += int(n)
	return t, true
}

// skip reads past the next item.
func (r *cborReader) skip(depth int) bool {
	if depth > 32 {
		return false
	}
	major, n, ok := r.head()
	if !ok {
		return false
	}
	switch major {
	case 2, 3:
		if n > uint64(len(r.b)-r.i) {
			return false
		}
		r.i += int(n)
	case 4, 5:
		if n > uint64(len(r.b)) {
			return false
		}
		if major == 5 {
			n *= 2
		}
		for range n {
			if !r.skip(depth + 1) {
				return false
			}
		}
	case 6:
		return r.skip(depth + 1)
	}
	return true
}
