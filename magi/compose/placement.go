package compose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	inferenceapi "github.com/catalystcommunity/magi/primitives/inference/api"
	modelsapi "github.com/catalystcommunity/magi/primitives/models/api"
)

// Placement of the models of the inference hosts (decision record 0016).
// A model of the catalog with inference has no host: Magi selects the
// host of each request from the last status reports of the hosts
// (InferenceHosts). A host that has the model loaded and ready takes the
// request; of two such hosts, the one with fewer requests in flight. When
// no host has it, Magi loads it on a host whose configuration has an
// engine for it and that has room, and waits until it is ready. When that
// is not possible, the request fails, and the route goes on to its next
// model. A host that is busy with the work of its owner gets no load, and
// no request for a model of its engines. It still gets the requests for
// its agents: an agent uses no GPU.

// placedModel is a model of the inference hosts.
type placedModel struct {
	// Name is the name in the catalog; Model the model name of the engine.
	Name, Model string
	// Pin is the one host that can run the model, or "".
	Pin string
	// NeedMib is the GPU memory of the engine; 0 when the catalog does not
	// tell it (then the report of the host can).
	NeedMib uint64
	// File is the model file of a load, or nil.
	File *inferenceapi.LoadFile
	// Wait is the timeout of the route: a load waits at most this long.
	Wait time.Duration
	// GPU: only a host with a GPU takes the model. A decision must be
	// fast, and a model on a CPU takes seconds (decision record 0016).
	GPU bool
}

// placedOf gives the placement facts of m, or nil for a model with a
// base URL.
func placedOf(m modelsapi.Model) *placedModel {
	in := m.Inference
	if in == nil {
		return nil
	}
	pm := &placedModel{Name: m.Name, Model: m.Endpoint.Model, Pin: deref(in.Host), Wait: 10 * time.Minute}
	if in.NeedMib != nil {
		pm.NeedMib = *in.NeedMib
	}
	if f := in.File; f != nil {
		pm.File = &inferenceapi.LoadFile{Artifact: f.Artifact, Sha256: f.Sha256, Size: f.Size}
	}
	if t := m.Endpoint.TimeoutS; t != nil && *t > 0 {
		pm.Wait = time.Duration(*t) * time.Second
	}
	return pm
}

// The states of a host for one model (AdminModelHost of the admin view).
const (
	fitReady    = "ready"    // the engine is loaded and ready
	fitStarting = "starting" // a load runs
	fitRoom     = "room"     // the host has an engine for it, and room
	fitNoRoom   = "no_room"  // the host has an engine for it, but no room now
	fitBusy     = "busy"     // the host is busy with the work of its owner
)

// hostFit is what the report of one host tells about one model. state is
// "" when the host has no engine for the model.
type hostFit struct {
	host     string
	state    string
	inFlight uint64
	free     *uint64
}

// freeMib gives the free GPU memory of a host: the sum over the GPUs that
// report both values.
func freeMib(st inferenceapi.Status) (uint64, bool) {
	var free uint64
	known := false
	for _, g := range st.Gpus {
		if g.TotalMib != nil && g.UsedMib != nil {
			free += *g.TotalMib - min(*g.TotalMib, *g.UsedMib)
			known = true
		}
	}
	return free, known
}

// totalMib is the memory of the GPUs of a host: the most that an engine
// with no engine next to it can take (an engine can use more than one GPU).
func totalMib(st inferenceapi.Status) uint64 {
	var total uint64
	for _, g := range st.Gpus {
		total += deref(g.TotalMib)
	}
	return total
}

// hasGPU tells if the host reports a GPU with its memory.
func hasGPU(st inferenceapi.Status) bool {
	return slices.ContainsFunc(st.Gpus, func(g inferenceapi.Gpu) bool { return deref(g.TotalMib) > 0 })
}

// hostBusy tells if the owner of the machine uses it. A busy host has the
// state "busy" at once, also while an engine still has requests in flight:
// it refuses new requests then. A stop reason "machine busy" on a host
// that is not busy is from earlier: the owner's work ended. Such a host
// must stay in the placement, because only a load starts its engines
// again.
func hostBusy(st inferenceapi.Status) bool {
	return st.State == "busy"
}

// engineMib is the GPU memory of an engine that the host reports.
func engineMib(e inferenceapi.EngineStatus) uint64 {
	if e.UsedMib != nil {
		return *e.UsedMib
	}
	return deref(e.NeedMib)
}

// evictBelow: a load of a request makes a host stop idle engines only when
// each role of each such engine has a lower importance. The decision,
// persona and note-taker roles keep their models; a background role, such
// as the work of a code change, gives its model up. The placement
// controller then places that role again by its own rules.
const evictBelow = importanceNotes

// fitOf tells the state of the host for pm. evict: the host can stop the
// engines with no request in flight to make room. Only the first model of
// a route may do that: a later model must not take the GPU from the models
// that the host runs. uses is the importance of the most important role
// of each engine of the host, by base model (the last round of the
// placement controller).
func fitOf(host string, st hostStatus, pm placedModel, evict bool, uses map[string]uint64) hostFit {
	f := hostFit{host: host, inFlight: st.InFlight}
	if free, ok := freeMib(st.Status); ok {
		f.free = &free
	}
	if st.earlier {
		f.state = st.fitEarlier(pm.Model)
		return f
	}
	e, ok := engineFor(st.Status, pm.Model)
	if !ok {
		// An agent: a model name of the host with no engine. It needs no
		// GPU, and the host serves it also while the machine is busy.
		if slices.Contains(st.Models, pm.Model) {
			f.state = fitReady
		}
		return f
	}
	switch {
	case hostBusy(st.Status):
		f.state = fitBusy
	case e.State == "ready":
		f.state = fitReady
	case e.State == "starting":
		f.state = fitStarting
	case hasRoom(st.Status, e, pm.NeedMib, evict, uses):
		f.state = fitRoom
	default:
		f.state = fitNoRoom
	}
	return f
}

// fitEarlier is fitOf for a host of the earlier program (one engine at a
// time).
func (st hostStatus) fitEarlier(model string) string {
	serves := !st.hasLoad || st.Model == model || slices.Contains(st.Models, model)
	switch {
	case !serves && !slices.Contains(st.loadable, model):
		return ""
	case st.State == "busy":
		return fitBusy
	case !serves:
		return fitRoom
	case st.State == "starting":
		return fitStarting
	}
	// "off": the host starts its engine with the next request.
	return fitReady
}

// hasRoom tells if the host can start the engine e now. need is the
// memory of the catalog; without it, the memory that the host counts for
// e. With no known memory, the engine runs alone. The place of an engine
// in the configuration of the host gives it no protection. The host stops
// idle engines the least recently used first, so a load that needs a stop
// must find no idle engine of a role with the importance evictBelow or
// more. An engine with no engine next to it (also after the stops) needs
// only the total memory of the GPUs, with no margin, as on the host
// (roomLocked): it takes what is free, and the busy rules of the owner
// cover the desktop and the other programs.
func hasRoom(st inferenceapi.Status, e inferenceapi.EngineStatus, need uint64, evict bool, uses map[string]uint64) bool {
	if need == 0 {
		need = deref(e.NeedMib)
	}
	// spare is the memory of the engines that the host can stop for a load.
	var spare uint64
	alone, kept := true, false
	for _, o := range st.Engines {
		if o.Model == e.Model || (o.State != "ready" && o.State != "starting") {
			continue
		}
		if evict && o.State == "ready" && o.InFlight == 0 {
			if uses[o.Model] < evictBelow {
				spare += engineMib(o)
				continue
			}
			kept = true
		}
		alone = false
	}
	free, known := freeMib(st)
	if need == 0 || !known {
		return alone
	}
	if alone {
		return need <= totalMib(st)
	}
	return free >= need || (evict && !kept && free+spare >= need)
}

// route gives the host of one request of pm: the root URL of the host
// (http://<host>.revconn), and done, which ends the request with its HTTP
// status. evict: the first model of a route can make the host stop idle
// engines for its load.
func (ih *InferenceHosts) route(ctx context.Context, pm placedModel, evict bool) (string, func(int), error) {
	if ih == nil || ih.Pool == nil {
		return "", nil, fmt.Errorf("%s: this Magi has no inference hosts", pm.Name)
	}
	fits := ih.fits(ctx, pm, evict)
	var ready, load []hostFit
	for _, f := range fits {
		switch f.state {
		case fitReady:
			ready = append(ready, f)
		case fitStarting, fitRoom:
			load = append(load, f)
		}
	}
	if len(ready) > 0 {
		sort.SliceStable(ready, func(a, b int) bool { return ready[a].inFlight < ready[b].inFlight })
		return ih.take(ready[0].host, pm.Model)
	}
	if len(load) == 0 {
		return "", nil, fmt.Errorf("%s: no host has it loaded or room to load it (%s)", pm.Name, fitsText(fits))
	}
	// A load that runs first, then the host with the most free memory.
	sort.SliceStable(load, func(a, b int) bool {
		if (load[a].state == fitStarting) != (load[b].state == fitStarting) {
			return load[a].state == fitStarting
		}
		return deref(load[a].free) > deref(load[b].free)
	})
	p := ih.placer()
	// One deadline for all loads of the request, from the monotonic clock.
	deadline := time.Now().Add(min(pm.Wait, p.Wait))
	var errs []string
	for _, f := range load {
		err := p.load(ctx, ih, f.host, pm, deadline)
		if err == nil {
			return ih.take(f.host, pm.Model)
		}
		errs = append(errs, err.Error())
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			break
		}
	}
	return "", nil, fmt.Errorf("%s: %s", pm.Name, strings.Join(errs, "; "))
}

// fits gives the state of each connected host for pm, by host name. A
// pinned model has only its host.
func (ih *InferenceHosts) fits(ctx context.Context, pm placedModel, evict bool) []hostFit {
	reports := ih.current(ctx)
	ih.mu.Lock()
	defer ih.mu.Unlock()
	var out []hostFit
	for _, name := range slices.Sorted(maps.Keys(reports)) {
		if (pm.Pin != "" && name != pm.Pin) || (pm.GPU && !hasGPU(reports[name].Status)) {
			continue
		}
		f := fitOf(name, reports[name], pm, evict, ih.uses[name])
		// The report can be some seconds old: the requests that this Magi
		// sent since then count too.
		f.inFlight = max(f.inFlight, uint64(ih.inFlight[name]))
		out = append(out, f)
	}
	return out
}

// fitsText tells why no host can take a model, for the log of the route.
func fitsText(fits []hostFit) string {
	if len(fits) == 0 {
		return "no host is connected"
	}
	var out []string
	for _, f := range fits {
		s := f.state
		if s == "" {
			s = "no engine"
		}
		out = append(out, f.host+": "+s)
	}
	return strings.Join(out, ", ")
}

// take counts a request for model on host until done. A refusal or a
// failed connection drops the report of the host: the next route reads the
// host again, and then loads the model or selects a different host.
func (ih *InferenceHosts) take(host, model string) (string, func(int), error) {
	ih.mu.Lock()
	if ih.inFlight == nil {
		ih.inFlight = map[string]int{}
	}
	ih.inFlight[host]++
	ih.servedLocked(host, model)
	ih.mu.Unlock()
	var once sync.Once
	return hostRoot(host), func(status int) {
		once.Do(func() {
			ih.mu.Lock()
			defer ih.mu.Unlock()
			if ih.inFlight[host]--; ih.inFlight[host] <= 0 {
				delete(ih.inFlight, host)
			}
			ih.servedLocked(host, model)
			if status == 0 || status == 503 {
				delete(ih.reports, host)
			}
		})
	}, nil
}

// servedLocked records a request for model on host now: at its start and
// at its end. ih.mu is held.
func (ih *InferenceHosts) servedLocked(host, model string) {
	if ih.served == nil {
		ih.served = map[string]map[string]time.Time{}
	}
	if ih.served[host] == nil {
		ih.served[host] = map[string]time.Time{}
	}
	ih.served[host][model] = ih.clock()
}

// placer tells an inference host to load a model. A host with more than
// one engine starts an engine for a load, next to the engines that run
// when the GPU memory permits. It refuses a request for a model of an
// engine that it did not load with the error type "not_loaded".
type placer struct {
	// Hold is how long the host keeps the model after its last request.
	// A code change has no model call while its checks run, so the hold is
	// longer than a check.
	Hold time.Duration
	// Wait is the longest wait for a load, also for a route with a longer
	// timeout; Poll is the time between two looks at the host.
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

// hostLock gives the lock of the loads on host: one load at a time on
// each host, from a request or from the placement controller.
func (p *placer) hostLock(host string) *sync.Mutex {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hosts == nil {
		p.hosts = map[string]*sync.Mutex{}
	}
	l, ok := p.hosts[host]
	if !ok {
		l = &sync.Mutex{}
		p.hosts[host] = l
	}
	return l
}

// load makes host run the engine of pm, and waits until the engine is
// ready, at most until deadline. Each call to the host has only the time
// that is left. One load runs at a time for each host: a second call for
// the same model finds it ready. Each answer of the host is its report.
func (p *placer) load(ctx context.Context, ih *InferenceHosts, host string, pm placedModel, deadline time.Time) error {
	l := p.hostLock(host)
	l.Lock()
	defer l.Unlock()

	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	wrap := func(err error) error {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("load on %s: not ready in the time of the route", host)
		}
		return fmt.Errorf("load on %s: %w", host, err)
	}
	c := ih.client(host)
	// The key of the hosts, never a token of the context.
	ctx = rpc.WithToken(ctx, ih.key(ctx))
	req, err := inferenceapi.EncodeLoadRequest(inferenceapi.LoadRequest{Model: pm.Model, HoldSeconds: ptr(uint64(p.Hold.Seconds())), File: pm.File})
	if err != nil {
		return wrap(err)
	}
	st, err := hostCall(ctx, c, "load", req)
	if err != nil {
		return wrap(err)
	}
	ih.note(host, st)
	poll, err := inferenceapi.EncodeStatusRequest(inferenceapi.StatusRequest{Detail: ptr(true)})
	if err != nil {
		return wrap(err)
	}
	for {
		done, err := st.loaded(pm.Model)
		switch {
		case err != nil:
			return wrap(err)
		case done:
			return nil
		}
		select {
		case <-ctx.Done():
			return wrap(ctx.Err())
		case <-time.After(p.Poll):
		}
		if st, err = hostCall(ctx, c, "status", poll); err != nil {
			return wrap(err)
		}
		ih.note(host, st)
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
		// The earlier host starts its first engine with the next request.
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
