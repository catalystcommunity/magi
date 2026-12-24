// Package host runs model engines on demand on a machine that also has
// other work, and gives them to callers only while the machine is quiet.
package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/inference/api"
)

// Scope is needed for every request.
const Scope = "inference:use"

// Caller is the only subject that the host serves: Magi. Magi selects the
// models and sends the requests of the people, the runners, and the
// apprentice, so no other token gets to the engines.
const Caller = "service:magi"

// Engine is the model server that the host starts. Command must serve the
// OpenAI API on 127.0.0.1:Port, with GET /health.
type Engine struct {
	Command []string `json:"command"`
	Port    int      `json:"port"`
	Model   string   `json:"model"`
	// Description tells what the base model is for (GET /v1/models).
	Description string `json:"description,omitempty"`
	// Decide is how the engine answers decide. "" reads the probabilities
	// of the answer labels of a language model. "head" is for a decision
	// model: a model with a scoring head in place of the language head
	// (llama-server /v1/systemone). Such a model answers only the
	// questions that it was trained on, and it has no chat.
	Decide string `json:"decide,omitempty"`
	// Models are more model names of the engine: the base model with an
	// adapter (llama-server per-request LoRA; start the engine with
	// --lora FILE --lora-init-without-apply).
	Models map[string]Variant `json:"models,omitempty"`
	// NeedMiB is the GPU memory that the engine needs. After the engine
	// was ready, the host uses the memory that it measured. With neither,
	// the engine runs alone.
	NeedMiB int `json:"need_mib,omitempty"`
	// File is the model file of the engine: a load with a file writes it
	// there. Default: the file after -m or --model in Command.
	File string `json:"file,omitempty"`
}

// Variant is a model name of the engine with an adapter.
type Variant struct {
	// Lora is the "lora" field of a llama-server request: the adapter ids
	// (in the order of --lora) and their scales.
	Lora        []LoraScale `json:"lora"`
	Description string      `json:"description,omitempty"`
}

type LoraScale struct {
	Id    int     `json:"id"`
	Scale float64 `json:"scale"`
}

type Config struct {
	Engine Engine
	// Engines are more engines of the host. Engine starts for a request or
	// a load; an engine of Engines starts only for a load (Load). An engine
	// that a load started stops when its hold ends. More than one engine
	// runs at the same time when the GPU memory permits.
	Engines []Engine
	// Agents are model names that a command-line coding agent answers
	// (agent.go). They run next to the engine, and use no GPU.
	Agents     []Agent
	Rules      Rules
	IdleStop   time.Duration // stop an engine with no hold after this time without requests
	StartWait  time.Duration // a request waits this long for a cold engine; 0 refuses at once
	Interval   time.Duration // how often to sample the machine
	StartLimit time.Duration // the engine must be ready in this time
	MaxBody    int64
	LogFile    string // engine output; empty discards it
	// GPUMarginMiB is the GPU memory that stays free when the host starts
	// an engine.
	GPUMarginMiB int
	// MinFreeDiskMiB is the free disk that a download of a model file must
	// leave.
	MinFreeDiskMiB int
	// Artifacts gives the model files of loads (InferenceReleaseService of
	// Magi). Without it, the host cannot get a file that it does not have.
	Artifacts ModelFileSource
	// ModelDirs are more model directories. The host reports the model
	// files in these directories and in the directories of the files that
	// the engines name (status with detail).
	ModelDirs []string
	// HashCache is the file that keeps the sha256 of the model files; with
	// "", the host keeps them in memory only and hashes again after a
	// start.
	HashCache string
	// Version is the release of the host program, and UpdateError tells
	// why its last update failed (nil: none). The status has both.
	Version     string
	UpdateError func() string
}

// slot is the state of one engine. h.mu protects it.
type slot struct {
	cmd *exec.Cmd // the process; nil when it does not run or it stops
	pid int
	// stopped is the exit of the process that the host stopped last. A new
	// engine starts after it ended, because the old process holds GPU
	// memory and its port until then. stopPid is the pid of the last
	// process that stopped or ended: a sample from before its end still
	// counts its memory as used.
	stopped chan struct{}
	stopPid int
	// The process of stopPid: if it was ready, the sample number (Host.seq)
	// when it became ready and when it ended, and the memory that the host
	// counted for it. Without a per-process value in a sample (nvidia-smi
	// on Windows WDDM), these tell if GPUUsedMiB of the sample holds it.
	stopReady    bool
	stopReadySeq uint64
	stopEnded    bool
	stopEndSeq   uint64
	stopMiB      int
	exited       chan struct{}
	ready        bool
	// readySeq is Host.seq when the process became ready: a sample with a
	// greater number began after that, and holds all its memory.
	readySeq uint64
	readyCh  chan struct{} // closed when ready or when the start failed
	// pending: the engine starts as soon as the engines that stop ended.
	pending  bool
	inFlight int
	lastUsed time.Time
	started  time.Time
	// held: a load started or kept the engine. It stops when holdUntil
	// passed, not for IdleStop; each request moves holdUntil to holdFor
	// after the request.
	held      bool
	holdFor   time.Duration
	holdUntil time.Time
	usedMiB   int // the measured GPU memory; 0 when not measured
	// usedAt is when the host measured usedMiB. usedMiB stays after a stop
	// (the need of the next start): Magi tells a measure of an earlier
	// start by its time.
	usedAt time.Time
	reason string // the last reason the engine stopped or did not start
	ec     *engineClient

	// usedMeasure tells how the host measured usedMiB: "process" (the GPU
	// report has the memory of the process) or "gpu_used" (the used memory
	// of all GPUs less baseMiB).
	usedMeasure string
	// baseMiB is the used memory of all GPUs in the last sample before the
	// start of the process (of check, or of startAfter after a stop). It
	// is -1 when that sample did not hold all the
	// memory of the other engines, or when the memory of an other engine
	// changed after the start: then the difference is not of this engine.
	// It is also -1 after the first sample after ready: later samples also
	// hold the memory that other work takes after that (a game), so the
	// host takes the gpu_used measure one time.
	baseMiB int
}

// stoppingLocked tells if a stopped process of the slot did not end yet.
// h.mu is held.
func (s *slot) stoppingLocked() bool {
	if s.stopped == nil {
		return false
	}
	select {
	case <-s.stopped:
		s.stopped = nil
		return false
	default:
		return true
	}
}

// live tells if the engine runs or starts soon.
func (s *slot) live() bool { return s.cmd != nil || s.pending }

type Host struct {
	cfg     Config
	sampler Sampler
	// sample is the last look at the machine, for the detail of the status
	// and for the room of a start.
	sample Sample
	// seq counts the samples that began; sampleSeq is the number of sample.
	// h.mu protects both.
	seq, sampleSeq uint64
	ver            *authn.Verifier
	log            *slog.Logger
	now            func() time.Time
	// diskFree gives the free bytes of a directory; a test replaces it.
	diskFree func(dir string) (uint64, error)

	// engines is Engine and then Engines; proxies has the reverse proxy of
	// each one.
	engines []Engine
	proxies []*httputil.ReverseProxy
	// agents are the agents by model name.
	agents map[string]*agentRunner
	// files are the model files on the disk of the host (files.go).
	files *modelFiles
	// life ends when Run ends; it stops the downloads.
	life      context.Context
	endLife   context.CancelFunc
	fetchings sync.WaitGroup

	// checkMu protects the entire check operation so only one check runs at
	// a time. This ensures the sample that the host read last is stored last.
	// The host takes checkMu before mu, and never the other way.
	checkMu sync.Mutex
	mu      sync.Mutex
	slots   []*slot
	// downloads are the model files that the host gets now, by path.
	downloads map[string]*download
	// inFlight are the requests of all engines.
	inFlight int
	// agentsInFlight are the requests that agents answer now.
	agentsInFlight int
	// closed: the host takes no new request, because it ends for an update
	// (Drain). It is the reason.
	closed    string
	busy      string    // current busy reason, or ""
	quietFrom time.Time // when the machine became quiet
	changeSeq uint64    // seq when the GPU memory of an engine changed last (changedLocked)
	// startUsedMiB is the used memory of all GPUs in the last sample of
	// startAfter, and startUsedSeq is the number of that sample.
	startUsedMiB int
	startUsedSeq uint64
}

// engineEndWait is how long Run waits for the engines to end when the host
// stops.
const engineEndWait = 20 * time.Second

func New(cfg Config, s Sampler, v *authn.Verifier, log *slog.Logger) *Host {
	if cfg.Interval == 0 {
		cfg.Interval = 5 * time.Second
	}
	if cfg.StartLimit == 0 {
		cfg.StartLimit = 3 * time.Minute
	}
	if cfg.MaxBody == 0 {
		cfg.MaxBody = 16 << 20
	}
	h := &Host{cfg: cfg, sampler: s, ver: v, log: log, now: time.Now, diskFree: freeDisk, downloads: map[string]*download{}}
	h.life, h.endLife = context.WithCancel(context.Background())
	h.engines = append([]Engine{cfg.Engine}, cfg.Engines...)
	h.agents = map[string]*agentRunner{}
	for _, a := range cfg.Agents {
		h.agents[a.Model] = newAgentRunner(a)
	}
	h.files = newModelFiles(h.engines, cfg.ModelDirs, cfg.HashCache, log)
	for _, e := range h.engines {
		h.slots = append(h.slots, &slot{baseMiB: -1})
		target, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", e.Port))
		proxy := httputil.NewSingleHostReverseProxy(target)
		proxy.FlushInterval = -1
		proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
			h.log.Warn("engine request", "err", err)
			refuse(w, "engine_error", "the engine did not answer", 0)
		}
		h.proxies = append(h.proxies, proxy)
	}
	return h
}

// Hold limits of Load.
const (
	defaultHold = 15 * time.Minute
	maxHold     = 4 * time.Hour
)

// engineOf gives the engine that serves the model name: a base model or a
// name of Models. An empty name is the first engine.
func (h *Host) engineOf(model string) (int, bool) {
	if model == "" {
		return 0, true
	}
	for i, e := range h.engines {
		if e.Model == model {
			return i, true
		}
		if _, ok := e.Models[model]; ok {
			return i, true
		}
	}
	return 0, false
}

// CheckEngines tells what is wrong with the engines of a configuration:
// the first engine and the others. With more than one engine, a request
// finds its engine by the model name, so each name must be there one time,
// and engines that run at the same time need their own ports.
func CheckEngines(first Engine, more []Engine) error {
	if len(more) == 0 {
		return nil
	}
	seen, ports := map[string]bool{}, map[int]bool{}
	for i, e := range append([]Engine{first}, more...) {
		if len(e.Command) == 0 || e.Port == 0 || e.Model == "" {
			return fmt.Errorf("engine %d: command, port, and model are required when the host has more than one engine", i)
		}
		if ports[e.Port] {
			return fmt.Errorf("engine %d: port %d is the port of a different engine", i, e.Port)
		}
		ports[e.Port] = true
		for _, n := range e.names() {
			if seen[n] {
				return fmt.Errorf("model name %q is in more than one engine", n)
			}
			seen[n] = true
		}
	}
	return nil
}

// noRoom is the error of a start with not enough free GPU memory.
type noRoom struct{ msg string }

func (e *noRoom) Error() string { return "no_room: " + e.msg }

// needLocked gives the GPU memory that engine i needs: the measured use,
// else the configured need, else -1 (unknown). h.mu is held.
func (h *Host) needLocked(i int) int {
	if n := h.slots[i].usedMiB; n > 0 {
		return n
	}
	if n := h.engines[i].NeedMiB; n > 0 {
		return n
	}
	return -1
}

// stoppedMiBLocked gives the memory of the stopped process of sl that the
// last sample counts in GPUUsedMiB. h.mu is held.
func (h *Host) stoppedMiBLocked(sl *slot) int {
	if got := h.sample.EngineMiB[sl.stopPid]; got > 0 {
		return got
	}
	// No per-process value: the sample holds all the memory of a process
	// that was ready when the sample began and that ended after that.
	if sl.stopReady && h.sampleSeq > sl.stopReadySeq && (!sl.stopEnded || h.sampleSeq <= sl.stopEndSeq) {
		return sl.stopMiB
	}
	return 0
}

// roomLocked tells which engines must stop so that engine i fits on the
// GPU next to the engines that run. With evict false, a start that needs a
// stop is an error. An engine whose need is more than the memory of the
// GPUs never starts. Else an engine with no engine next to it, also after
// the stops, always starts, with no margin and no check of the free
// memory: the busy rules of the owner cover the desktop and the other
// programs, as on a host with one engine. Such an engine takes what is
// free (with mmap, WDDM moves the rest to shared memory), so its measure is
// near the size of the GPU and never fits a free-memory check again. Its
// own earlier process gives the memory back before the start (startLocked
// waits for it). The free memory is that of the last sample,
// less the margin, less the memory that engines will take which were not
// ready when the sample began. The GPU report has the memory of each
// engine process, else GPUUsedMiB holds an engine that was ready. A
// process that stops gives its memory back before the start. An engine
// whose need is unknown runs alone. h.mu is held.
func (h *Host) roomLocked(i int, evict bool) ([]int, error) {
	var others []int
	for j, sl := range h.slots {
		if j != i && sl.live() {
			others = append(others, j)
		}
	}
	s := h.sample
	need := h.needLocked(i)
	if total := s.allTotalMiB(); need > 0 && total > 0 && need > total {
		return nil, &noRoom{fmt.Sprintf("%s needs %d MiB of GPU memory, more than the %d MiB of the GPU", h.engines[i].Model, need, total)}
	}
	if len(others) == 0 {
		return nil, nil
	}
	known := s.GPUTotalMiB > 0 && s.GPUUsedMiB >= 0 && need > 0
	free := s.GPUTotalMiB - s.GPUUsedMiB - h.cfg.GPUMarginMiB
	charge := map[int]int{}   // the memory of each other engine in free
	unknown := map[int]bool{} // the other engines with a use that the host cannot count
	for _, sl := range h.slots {
		if sl.stopPid != 0 && (sl.cmd == nil || sl.stopPid != sl.pid) {
			free += h.stoppedMiBLocked(sl)
		}
	}
	for _, j := range others {
		sl := h.slots[j]
		got, inSample := 0, false
		if sl.cmd != nil {
			got = s.EngineMiB[sl.pid]
			inSample = got == 0 && sl.ready && h.sampleSeq > sl.readySeq
		}
		// got is in GPUUsedMiB; an engine that starts takes up to its need.
		switch n := h.needLocked(j); {
		case n > 0:
			if !inSample {
				free -= max(n-got, 0)
			}
			charge[j] = max(n, got)
		case got > 0 && sl.ready:
			charge[j] = got
		default:
			unknown[j], charge[j] = true, got
		}
	}
	// The margin and the free memory apply only next to other engines.
	fits := func(left int) bool {
		return left == 0 || (known && len(unknown) == 0 && free >= need)
	}
	if fits(len(others)) {
		return nil, nil
	}
	var stops, kept []int
	for _, j := range others {
		sl := h.slots[j]
		if sl.inFlight > 0 {
			kept = append(kept, j)
		} else {
			stops = append(stops, j)
		}
	}
	// The least recently used first.
	sort.SliceStable(stops, func(a, b int) bool { return h.slots[stops[a]].lastUsed.Before(h.slots[stops[b]].lastUsed) })
	left := len(others)
	var out []int
	for _, j := range stops {
		if !evict {
			break
		}
		out = append(out, j)
		free += charge[j]
		delete(unknown, j)
		left--
		if fits(left) {
			return out, nil
		}
	}
	var why []string
	for _, j := range kept {
		why = append(why, fmt.Sprintf("%s has %d requests in flight", h.engines[j].Model, h.slots[j].inFlight))
	}
	if !evict {
		for _, j := range stops {
			why = append(why, h.engines[j].Model+" runs")
		}
	}
	msg := ""
	if known {
		msg = fmt.Sprintf("%s needs %d MiB of GPU memory, and %d MiB are free (margin %d MiB)", h.engines[i].Model, need, max(free, 0), h.cfg.GPUMarginMiB)
	} else {
		msg = fmt.Sprintf("%s runs alone, because the host does not know the GPU memory that it needs (need_mib) or the free GPU memory", h.engines[i].Model)
	}
	if len(why) > 0 {
		msg += "; " + strings.Join(why, "; ")
	}
	return nil, &noRoom{msg}
}

// placeLocked starts engine i next to the engines that run. It stops the
// engines that must make room, and fails when there is no room. h.mu is
// held.
func (h *Host) placeLocked(i int) error {
	if h.slots[i].live() {
		return nil
	}
	stops, err := h.roomLocked(i, true)
	if err != nil {
		return err
	}
	for _, j := range stops {
		h.stopLocked(j, "stopped to make room for "+h.engines[i].Model)
		h.slots[j].held = false
	}
	h.startLocked(i)
	return nil
}

// Load implements InferenceService: it starts the engine of req.Model next
// to the engines that run. It does not wait for the engine to be ready.
func (h *Host) Load(ctx context.Context, req api.LoadRequest) (api.Status, error) {
	if err := h.allowed(ctx); err != nil {
		return api.Status{}, err
	}
	hold := defaultHold
	if req.HoldSeconds != nil && *req.HoldSeconds > 0 {
		hold = min(time.Duration(*req.HoldSeconds)*time.Second, maxHold)
	}
	if req.File != nil {
		if err := checkLoadFile(*req.File); err != nil {
			return api.Status{}, err
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.agents[req.Model]; ok {
		// An agent is always there: no engine changes.
		st := h.statusLocked()
		h.detailLocked(&st)
		return st, nil
	}
	i, ok := h.engineOf(req.Model)
	if !ok || req.Model == "" {
		return api.Status{}, rpc.NotFound("no model %q on this host", req.Model)
	}
	// The rules of the owner come first.
	if h.closed != "" {
		return api.Status{}, rpc.Unavailable("warming: the host updates itself")
	}
	if h.busy != "" {
		return api.Status{}, rpc.Unavailable("host_busy: the host is busy: %s", h.busy)
	}
	sl := h.slots[i]
	var get *download
	if req.File != nil {
		var err error
		if get, err = h.fileLocked(i, *req.File); err != nil {
			return api.Status{}, err
		}
	}
	if get != nil {
		// The engine starts after the download; it fails now when it can
		// never fit.
		if _, err := h.roomLocked(i, true); err != nil && !sl.live() {
			sl.reason = err.Error()
			return api.Status{}, rpc.Unavailable("%s", err.Error())
		}
		h.joinLocked(get, i)
	} else if err := h.placeLocked(i); err != nil {
		sl.reason = err.Error()
		return api.Status{}, rpc.Unavailable("%s", err.Error())
	}
	sl.held, sl.holdFor, sl.holdUntil = true, hold, h.now().Add(hold)
	sl.lastUsed = h.now()
	h.log.Info("load", "model", req.Model, "download", get != nil)
	st := h.statusLocked()
	h.detailLocked(&st)
	return st, nil
}

// Release implements InferenceService: it ends the hold of the load of
// req.Model now. Magi releases a repair engine when its role went back to
// its home host: else the engine keeps its memory for the rest of the
// hold, and the first engine has no room.
func (h *Host) Release(ctx context.Context, req api.ReleaseRequest) (api.Status, error) {
	if err := h.allowed(ctx); err != nil {
		return api.Status{}, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	i, ok := h.engineOf(req.Model)
	_, agent := h.agents[req.Model]
	switch {
	case agent:
		// An agent has no engine and no hold.
	case !ok || req.Model == "":
		return api.Status{}, rpc.NotFound("no model %q on this host", req.Model)
	case h.slots[i].held && h.downloadOfLocked(i) != nil:
		// The engine does not start after the download (joinLocked).
		h.slots[i].held = false
		h.log.Info("release", "model", req.Model)
	case h.slots[i].held:
		// A request in flight moves the end of the hold to its own end
		// (touchLocked), and the last one stops the engine (release).
		sl := h.slots[i]
		sl.holdFor, sl.holdUntil = 0, h.now()
		h.endHoldLocked(i, "released")
		h.log.Info("release", "model", req.Model, "in_flight", sl.inFlight)
	}
	st := h.statusLocked()
	h.detailLocked(&st)
	return st, nil
}

// Run samples the machine until ctx ends, then stops the engines. It also
// hashes the model files in the background.
func (h *Host) Run(ctx context.Context) {
	files := make(chan struct{})
	go func() { h.files.run(ctx); close(files) }()
	defer func() { <-files }()
	h.check(ctx)
	t := time.NewTicker(h.cfg.Interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			// A download ends and removes its temporary file.
			h.endLife()
			h.fetchings.Wait()
			h.mu.Lock()
			var stopped []chan struct{}
			for i, sl := range h.slots {
				h.stopLocked(i, "host stopped")
				if sl.stoppingLocked() {
					stopped = append(stopped, sl.stopped)
				}
			}
			h.mu.Unlock()
			// The next host process (an update) starts its own engines: the
			// old engines must have given the GPU memory and the ports back.
			// stopLocked kills an engine after 15 s.
			end := time.After(engineEndWait)
			for _, c := range stopped {
				select {
				case <-c:
				case <-end:
					return
				}
			}
			return
		case <-t.C:
			h.check(ctx)
		}
	}
}

func (h *Host) check(ctx context.Context) {
	h.checkMu.Lock()
	defer h.checkMu.Unlock()
	h.mu.Lock()
	h.seq++
	seq := h.seq
	pids := h.samplePIDsLocked()
	running, active := false, h.inFlight > 0
	for _, sl := range h.slots {
		if sl.cmd == nil {
			continue
		}
		// GPU use is the engine's own while it loads, while it answers,
		// and for a short time after an answer (the utilization sample
		// lags).
		running = true
		active = active || !sl.ready || h.now().Sub(sl.lastUsed) < ownUseGrace
	}
	h.mu.Unlock()
	s := h.sampler.Sample(ctx, pids)
	why := h.cfg.Rules.busyReason(s, running, active)

	h.mu.Lock()
	defer h.mu.Unlock()
	h.sample, h.sampleSeq = s, seq
	now := h.now()
	for _, sl := range h.slots {
		// A sample that began before the engine was ready has a part of
		// its memory only.
		if sl.cmd == nil || !sl.ready || seq <= sl.readySeq {
			continue
		}
		if n := s.EngineMiB[sl.pid]; n > 0 {
			sl.usedMiB, sl.usedMeasure, sl.usedAt = n, "process", now
		} else if all := s.allUsedMiB(); sl.baseMiB >= 0 && all > sl.baseMiB {
			// No memory of the process in the GPU report (nvidia-smi on
			// Windows, a GPU of AMD). No other engine changed its memory
			// since the start (changedLocked), so the GPUs use the
			// difference for this engine.
			sl.usedMiB, sl.usedMeasure, sl.usedAt = all-sl.baseMiB, "gpu_used", now
		}
		// Only the first sample after ready: later samples also hold the
		// memory that other work takes after that (a game, a VR app).
		sl.baseMiB = -1
	}
	switch {
	case why != "":
		if h.busy == "" {
			h.log.Info("machine busy", "reason", why)
		}
		h.busy, h.quietFrom = why, time.Time{}
		// Give the GPU back while no request uses an engine.
		for i, sl := range h.slots {
			if sl.live() && sl.inFlight == 0 {
				h.stopLocked(i, "machine busy: "+why)
			}
		}
	case h.busy != "":
		if h.quietFrom.IsZero() {
			h.quietFrom = now
		}
		if now.Sub(h.quietFrom) >= time.Duration(h.cfg.Rules.QuietFor) {
			h.log.Info("machine quiet")
			h.busy = ""
			// Magi skips a host with an engine that stopped for the
			// owner. A reason that stays after the owner's work ended
			// keeps the host out of the placement for good.
			for _, sl := range h.slots {
				if strings.HasPrefix(sl.reason, "machine busy: ") {
					sl.reason = ""
				}
			}
		}
	}
	for i, sl := range h.slots {
		switch {
		case sl.held:
			h.endHoldLocked(i, "the hold ended")
		case sl.cmd != nil && sl.inFlight == 0 && h.cfg.IdleStop > 0 && now.Sub(sl.lastUsed) >= h.cfg.IdleStop:
			// A request started the engine with no load.
			h.stopLocked(i, "idle")
		}
	}
}

// endHoldLocked stops engine i when the hold of its load ended and no
// request is in flight: its memory is free for the other engines again.
// An engine that waits for its file keeps its hold until the download
// ends. h.mu is held.
func (h *Host) endHoldLocked(i int, why string) {
	sl := h.slots[i]
	if sl.held && sl.inFlight == 0 && !h.now().Before(sl.holdUntil) && h.downloadOfLocked(i) == nil {
		sl.held = false
		h.stopLocked(i, why)
	}
}

// samplePIDsLocked gives the engine processes for a sample: the processes
// that run and those that stop. h.mu is held.
func (h *Host) samplePIDsLocked() []int {
	var pids []int
	for _, sl := range h.slots {
		if sl.stoppingLocked() {
			pids = append(pids, sl.stopPid)
		}
		if sl.cmd != nil {
			pids = append(pids, sl.pid)
		}
	}
	return pids
}

// stoppingLocked gives the exits of the processes that stop. h.mu is held.
func (h *Host) stoppingLocked() []chan struct{} {
	var out []chan struct{}
	for _, sl := range h.slots {
		if sl.stoppingLocked() {
			out = append(out, sl.stopped)
		}
	}
	return out
}

// startLocked starts engine i if it does not run. While a stopped engine
// did not end, the start waits for it. h.mu is held.
func (h *Host) startLocked(i int) {
	sl := h.slots[i]
	if sl.live() || h.busy != "" {
		return
	}
	if waits := h.stoppingLocked(); len(waits) > 0 {
		sl.pending = true
		go h.startAfter(i, waits)
		return
	}
	e := h.engines[i]
	c := e.Command
	cmd := exec.Command(c[0], c[1:]...)
	setGroup(cmd)
	if h.cfg.LogFile != "" {
		if f, err := os.OpenFile(h.cfg.LogFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			cmd.Stdout, cmd.Stderr = f, f
			defer f.Close()
		}
	}
	if err := cmd.Start(); err != nil {
		sl.reason = "engine did not start: " + err.Error()
		h.log.Error("engine start", "model", e.Model, "err", err)
		return
	}
	// The base of a measure with no memory of each process: the newest
	// sample (of check, or of startAfter after a stop) must have begun after
	// the last change of the memory of an engine, and no other engine loads
	// now.
	base, seq := h.sample.allUsedMiB(), h.sampleSeq
	if h.startUsedSeq > seq {
		base, seq = h.startUsedMiB, h.startUsedSeq
	}
	if seq <= h.changeSeq {
		base = -1
	}
	for _, o := range h.slots {
		if o.cmd != nil && !o.ready {
			base = -1
		}
	}
	sl.cmd, sl.pid, sl.ready, sl.readyCh, sl.exited = cmd, cmd.Process.Pid, false, make(chan struct{}), make(chan struct{})
	h.changedLocked(sl)
	sl.baseMiB = base
	sl.started, sl.lastUsed = h.now(), h.now()
	h.log.Info("engine starting", "pid", cmd.Process.Pid, "model", e.Model)
	exited, readyCh := sl.exited, sl.readyCh
	pid := cmd.Process.Pid
	go func() {
		err := cmd.Wait()
		h.mu.Lock()
		defer h.mu.Unlock()
		// A start that waits for this exit (startAfter) samples after the
		// change of the memory below, not before it.
		defer close(exited)
		// The process gave its memory back. Also a new process of this
		// engine that started before this line cannot use a sample from
		// before as its base.
		h.changedLocked(nil)
		if sl.cmd == cmd {
			sl.reason = fmt.Sprintf("engine exited: %v", err)
			h.log.Warn("engine exited", "model", e.Model, "err", err)
			h.markStopLocked(i)
			sl.cmd, sl.ready = nil, false
			closeOnce(readyCh)
		}
		if sl.stopPid == pid {
			sl.stopEnded, sl.stopEndSeq = true, h.seq
		}
	}()
	go h.waitReady(i, cmd, e.Port, readyCh, exited)
}

// startAfter starts engine i when the processes that stop ended. Before
// the start it takes a new sample of the machine: the last sample of check
// began before the stop, so it cannot be the base of a measure with no
// memory of each process (startLocked). The new sample does not have the
// memory of the processes that ended.
func (h *Host) startAfter(i int, waits []chan struct{}) {
	for _, c := range waits {
		<-c
	}
	h.mu.Lock()
	if !h.slots[i].pending {
		h.mu.Unlock()
		return
	}
	h.seq++
	seq := h.seq
	pids := h.samplePIDsLocked()
	h.mu.Unlock()
	s := h.sampler.Sample(h.life, pids)
	h.mu.Lock()
	defer h.mu.Unlock()
	// The busy rules and the room of a start use the samples of check
	// (h.sample) only: this sample is for the base.
	h.startUsedMiB, h.startUsedSeq = s.allUsedMiB(), seq
	sl := h.slots[i]
	if !sl.pending {
		// The engine stopped while it waited.
		return
	}
	sl.pending = false
	h.startLocked(i)
}

func (h *Host) waitReady(i int, cmd *exec.Cmd, port int, readyCh, exited chan struct{}) {
	sl := h.slots[i]
	deadline := time.Now().Add(h.cfg.StartLimit)
	hc := &http.Client{Timeout: 2 * time.Second}
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			return
		case <-time.After(500 * time.Millisecond):
		}
		resp, err := hc.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				h.mu.Lock()
				if sl.cmd == cmd {
					sl.ready, sl.readySeq = true, h.seq
					h.changedLocked(sl)
					h.log.Info("engine ready", "model", h.engines[i].Model, "after_ms", time.Since(sl.started).Milliseconds())
				}
				h.mu.Unlock()
				closeOnce(readyCh)
				return
			}
		}
	}
	h.mu.Lock()
	if sl.cmd == cmd {
		h.stopLocked(i, "engine was not ready in time")
	}
	h.mu.Unlock()
}

// stopLocked stops the process group of engine i, or its start that waits.
// h.mu is held.
func (h *Host) stopLocked(i int, why string) {
	sl := h.slots[i]
	if sl.pending {
		sl.pending, sl.reason = false, why
	}
	if sl.cmd == nil {
		return
	}
	cmd, exited := sl.cmd, sl.exited
	h.markStopLocked(i)
	sl.cmd, sl.ready, sl.reason, sl.stopped = nil, false, why, exited
	closeOnce(sl.readyCh)
	h.log.Info("engine stopping", "model", h.engines[i].Model, "reason", why)
	pid := cmd.Process.Pid
	stopGroup(pid, false)
	go func() {
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
			stopGroup(pid, true)
		}
	}()
}

// markStopLocked records the process of engine i as the process that
// stopped last, before the slot forgets it. h.mu is held.
func (h *Host) markStopLocked(i int) {
	sl := h.slots[i]
	sl.stopPid, sl.stopReady, sl.stopReadySeq, sl.stopEnded, sl.stopMiB = sl.pid, sl.ready, sl.readySeq, false, max(h.needLocked(i), 0)
	// The process gives its memory back from now until it ends.
	h.changedLocked(nil)
}

// changedLocked records that the GPU memory of an engine changes now. A
// sample that began before cannot be the base of a measure, and an engine
// that measures by the used memory of the GPUs cannot tell its part from
// that of the other engine: each engine but keep loses its base. h.mu is
// held.
func (h *Host) changedLocked(keep *slot) {
	h.changeSeq = h.seq
	for _, sl := range h.slots {
		if sl != keep {
			sl.baseMiB = -1
		}
	}
}

func closeOnce(c chan struct{}) {
	if c == nil {
		return
	}
	select {
	case <-c:
	default:
		close(c)
	}
}

func msOf(t time.Time) *uint64 {
	if t.IsZero() {
		return nil
	}
	return ptr(uint64(t.UnixMilli()))
}

// engineStatusLocked is the status of engine i. h.mu is held.
func (h *Host) engineStatusLocked(i int) api.EngineStatus {
	e, sl := h.engines[i], h.slots[i]
	es := api.EngineStatus{Model: e.Model, Models: e.names(), Port: uint64(e.Port), InFlight: uint64(sl.inFlight), LastUsedMs: msOf(sl.lastUsed)}
	switch {
	case sl.cmd != nil && sl.ready:
		es.State = "ready"
	case sl.live(), h.downloadOfLocked(i) != nil:
		es.State = "starting"
	case sl.stoppingLocked():
		es.State = "stopping"
	default:
		es.State = "off"
	}
	if sl.cmd != nil {
		es.StartedMs = msOf(sl.started)
	}
	if sl.usedMiB > 0 {
		es.UsedMib, es.UsedMeasure, es.MeasuredMs = ptr(uint64(sl.usedMiB)), ptr(sl.usedMeasure), msOf(sl.usedAt)
	}
	if n := h.needLocked(i); n > 0 {
		es.NeedMib = ptr(uint64(n))
	}
	if sl.held {
		es.HoldUntilMs = msOf(sl.holdUntil)
	}
	if sl.reason != "" && (es.State == "off" || es.State == "stopping") {
		es.Reason = ptr(sl.reason)
	}
	return es
}

func (h *Host) statusLocked() api.Status {
	st := api.Status{Model: h.engines[0].Model, InFlight: uint64(h.inFlight), Engines: []api.EngineStatus{}, Downloads: []api.Download{}}
	var last time.Time
	ready, starting := false, false
	for i, sl := range h.slots {
		es := h.engineStatusLocked(i)
		st.Engines = append(st.Engines, es)
		ready = ready || es.State == "ready"
		starting = starting || es.State == "starting"
		if sl.lastUsed.After(last) {
			last = sl.lastUsed
		}
	}
	switch {
	case h.busy != "":
		// Also while an engine finishes its requests in flight: the host
		// takes no new request, and Magi must skip it at once.
		st.State, st.Reason = "busy", ptr(h.busy)
	case ready:
		st.State = "ready"
	case starting:
		st.State = "starting"
	default:
		st.State = "off"
		if r := h.slots[0].reason; r != "" {
			st.Reason = ptr(r)
		}
	}
	st.LastUsedMs = msOf(last)
	for _, d := range h.downloads {
		st.Downloads = append(st.Downloads, d.statusLocked(h.engines))
	}
	sort.Slice(st.Downloads, func(a, b int) bool { return st.Downloads[a].Path < st.Downloads[b].Path })
	return st
}

// Status and Warm implement InferenceService.
func (h *Host) Status(ctx context.Context, req api.StatusRequest) (api.Status, error) {
	if err := h.allowed(ctx); err != nil {
		return api.Status{}, err
	}
	h.mu.Lock()
	st := h.statusLocked()
	if req.Detail != nil && *req.Detail {
		h.detailLocked(&st)
	}
	h.mu.Unlock()
	if h.cfg.Version != "" {
		st.Version = ptr(h.cfg.Version)
	}
	if h.cfg.UpdateError != nil {
		if e := h.cfg.UpdateError(); e != "" {
			st.UpdateError = ptr(e)
		}
	}
	return st, nil
}

// drainPoll is how often Drain looks at the requests in flight.
var drainPoll = 100 * time.Millisecond

// Drain closes the host for new requests when no request is in flight, so
// that the host can end for an update. A request that comes after that
// gets the type "warming", and the caller uses a different provider. When
// the host has requests in flight all the time for longer than wait,
// Drain closes the host at once and waits for those requests to end.
// Drain returns when the host is closed and no request is in flight. When
// ctx ends first, the host is open again.
func (h *Host) Drain(ctx context.Context, wait time.Duration, why string) error {
	force := time.Now().Add(wait)
	for {
		h.mu.Lock()
		idle := h.inFlight == 0 && h.agentsInFlight == 0
		if idle || !time.Now().Before(force) {
			if h.closed == "" {
				h.log.Info("closed for new requests", "reason", why, "in_flight", h.inFlight+h.agentsInFlight)
			}
			h.closed = why
		}
		h.mu.Unlock()
		if idle {
			return nil
		}
		select {
		case <-ctx.Done():
			h.Reopen()
			return ctx.Err()
		case <-time.After(drainPoll):
		}
	}
}

// Reopen takes new requests again after Drain (the update failed).
func (h *Host) Reopen() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = ""
}

// enterAgent counts a request of an agent in flight, unless the host is
// closed.
func (h *Host) enterAgent() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed != "" {
		return false
	}
	h.agentsInFlight++
	return true
}

func (h *Host) leaveAgent() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.agentsInFlight--
}

// detailLocked adds the facts for a placement: the GPUs, the model names
// that a request can use, and the model files.
func (h *Host) detailLocked(st *api.Status) {
	known := func(v int) *uint64 {
		if v < 0 {
			return nil
		}
		return ptr(uint64(v))
	}
	st.Gpus = []api.Gpu{}
	for _, g := range h.sample.GPUs {
		st.Gpus = append(st.Gpus, api.Gpu{Name: g.Name, TotalMib: known(g.TotalMiB), UsedMib: known(g.UsedMiB), Util: known(g.Util)})
	}
	// A request starts the first engine; an other engine serves while a
	// load holds it.
	st.Models = []string{}
	for i, e := range h.engines {
		sl := h.slots[i]
		if i == 0 || sl.held || sl.live() {
			st.Models = append(st.Models, e.names()...)
		}
	}
	for _, a := range h.cfg.Agents {
		st.Models = append(st.Models, a.Model)
	}
	// The last report: a hash runs in the background, never here.
	st.ModelFiles = h.files.Report()
}

// names gives the model names of the engine: the base model, then the
// names of Models in order.
func (e Engine) names() []string {
	names := make([]string, 0, len(e.Models))
	for n := range e.Models {
		names = append(names, n)
	}
	sort.Strings(names)
	return append([]string{e.Model}, names...)
}

// Warm starts the first engine when it fits next to the engines that run.
func (h *Host) Warm(ctx context.Context, _ api.WarmRequest) (api.Status, error) {
	if err := h.allowed(ctx); err != nil {
		return api.Status{}, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if stops, err := h.roomLocked(0, false); err == nil && len(stops) == 0 {
		h.startLocked(0)
	} else if err != nil && !h.slots[0].live() {
		h.slots[0].reason = err.Error()
	}
	h.slots[0].lastUsed = h.now()
	return h.statusLocked(), nil
}

func (h *Host) allowed(ctx context.Context) error {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return err
	}
	if p.Subject != Caller {
		return rpc.Denied("only %s calls the host", Caller)
	}
	if !p.Has(Scope) {
		return rpc.Denied("%s is required", Scope)
	}
	return nil
}

// OpenAI serves /v1/ by forwarding to the engine of the model that the
// request names.
func (h *Host) OpenAI() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		p, err := h.ver.Verify(tok)
		if !ok || err != nil {
			writeError(w, http.StatusUnauthorized, "unauthorized", "a valid linkchain token of Magi is required")
			return
		}
		if p.Subject != Caller {
			writeError(w, http.StatusForbidden, "forbidden", "only "+Caller+" calls the host")
			return
		}
		if !p.Has(Scope) {
			writeError(w, http.StatusForbidden, "forbidden", Scope+" is required")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, h.cfg.MaxBody)
		model := ""
		if r.Method == http.MethodPost {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				writeError(w, http.StatusBadRequest, "bad_request", err.Error())
				return
			}
			r.Body.Close()
			setBody(r, b)
			model = modelOf(b)
			if a, ok := h.agents[model]; ok {
				// An agent needs no engine: it answers also while the
				// machine is busy or a different engine runs.
				if !h.enterAgent() {
					refuse(w, "warming", "the host updates itself", 30)
					return
				}
				defer h.leaveAgent()
				r.Header.Del("Authorization")
				h.serveAgent(w, r, a, b)
				return
			}
		}
		i, err := h.acquire(r.Context(), model)
		if err != nil {
			var b *refusal
			if errors.As(err, &b) {
				refuse(w, b.kind, b.msg, b.retry)
				return
			}
			refuse(w, "engine_error", err.Error(), 0)
			return
		}
		defer h.release(i)
		e, proxy := h.engines[i], h.proxies[i]
		r.Header.Del("Authorization")
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			e.writeModels(w, h.cfg.Agents)
			return
		}
		if r.Method == http.MethodPost && len(e.Models) > 0 {
			name, err := e.applyVariant(r)
			if err != nil {
				writeError(w, http.StatusBadRequest, "bad_request", err.Error())
				return
			}
			if name != "" {
				// The answer names the variant, as the caller asked.
				rw := &renameWriter{ResponseWriter: w, from: e.Model, to: name}
				proxy.ServeHTTP(rw, r)
				rw.finish()
				return
			}
		}
		proxy.ServeHTTP(w, r)
	})
}

// modelOf gives the model name of a JSON request body, or "".
func modelOf(b []byte) string {
	var req struct {
		Model string `json:"model"`
	}
	json.Unmarshal(b, &req)
	return req.Model
}

func setBody(r *http.Request, b []byte) {
	r.Body = io.NopCloser(bytes.NewReader(b))
	r.ContentLength = int64(len(b))
	r.Header.Set("Content-Length", strconv.Itoa(len(b)))
}

type refusal struct {
	kind, msg string
	retry     int
}

func (r *refusal) Error() string { return r.msg }

// ownUseGrace is how long after a request the GPU use still counts as the
// engine's own.
const ownUseGrace = 20 * time.Second

// startPoll is how often a request that waits looks at an engine that
// waits for the end of a stopped engine.
const startPoll = 20 * time.Millisecond

// acquire counts a request for model in flight once the engine of the
// model is ready, and gives the index of that engine. A request starts the
// first engine when it fits next to the engines that run; it never stops
// an engine. A model of an other engine that no load holds is refused:
// Magi loads it first (Load), or it uses a different model.
func (h *Host) acquire(ctx context.Context, model string) (int, error) {
	h.mu.Lock()
	if h.closed != "" {
		h.mu.Unlock()
		return 0, &refusal{"warming", "the host updates itself", 30}
	}
	i, ok := h.engineOf(model)
	if !ok {
		// A host with one engine sends each name to it, as before. A host
		// with more engines cannot tell which engine a wrong name means.
		if len(h.engines) > 1 {
			h.mu.Unlock()
			return 0, &refusal{"not_loaded", fmt.Sprintf("no model %q on this host", model), 0}
		}
		i = 0
	}
	sl, name := h.slots[i], h.engines[i].Model
	// Also a running engine gets no new request: under steady traffic its
	// requests in flight never end, and it never gives the machine back.
	if h.busy != "" {
		why := h.busy
		h.mu.Unlock()
		return 0, &refusal{"host_busy", "the host is busy: " + why, 60}
	}
	if h.downloadOfLocked(i) != nil {
		h.mu.Unlock()
		return 0, &refusal{"warming", "the host gets the model file of " + name, 60}
	}
	if !sl.live() {
		if i != 0 && !sl.held {
			h.mu.Unlock()
			return 0, &refusal{"not_loaded", fmt.Sprintf("model %s is not loaded", name), 30}
		}
		if stops, err := h.roomLocked(i, false); err != nil || len(stops) > 0 {
			h.mu.Unlock()
			return 0, &refusal{"not_loaded", fmt.Sprintf("model %s is not loaded: %v", name, err), 30}
		}
		h.startLocked(i)
	}
	var deadline <-chan time.Time
	if h.cfg.StartWait > 0 {
		t := time.NewTimer(h.cfg.StartWait)
		defer t.Stop()
		deadline = t.C
	}
	for {
		switch {
		case h.closed != "":
			// Drain closed the host while this request waited.
			h.mu.Unlock()
			return 0, &refusal{"warming", "the host updates itself", 30}
		case h.busy != "":
			// The machine became busy while this request waited.
			why := h.busy
			h.mu.Unlock()
			return 0, &refusal{"host_busy", "the host is busy: " + why, 60}
		case sl.cmd != nil && sl.ready:
			sl.inFlight++
			h.inFlight++
			h.touchLocked(i)
			h.mu.Unlock()
			return i, nil
		case !sl.live():
			why, busy := sl.reason, h.busy
			h.mu.Unlock()
			if busy != "" {
				return 0, &refusal{"host_busy", "the host is busy: " + busy, 60}
			}
			return 0, &refusal{"engine_error", "the engine did not start: " + why, 30}
		}
		h.touchLocked(i)
		wake := sl.readyCh
		if sl.cmd == nil {
			// The start waits for an engine that stops.
			wake = nil
		}
		h.mu.Unlock()
		if deadline == nil {
			return 0, &refusal{"warming", "the engine is starting", 15}
		}
		select {
		case <-wake:
		case <-time.After(startPoll):
		case <-deadline:
			return 0, &refusal{"warming", "the engine is starting", 15}
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		h.mu.Lock()
	}
}

// touchLocked records a use of engine i. It also moves the end of the
// hold of an engine that a load holds. h.mu is held.
func (h *Host) touchLocked(i int) {
	sl := h.slots[i]
	sl.lastUsed = h.now()
	if sl.held {
		sl.holdUntil = sl.lastUsed.Add(sl.holdFor)
	}
}

func (h *Host) release(i int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.slots[i].inFlight--
	h.inFlight--
	h.touchLocked(i)
	// Only a released engine has a hold that ends with a request.
	h.endHoldLocked(i, "released")
}

func refuse(w http.ResponseWriter, kind, msg string, retry int) {
	if retry > 0 {
		w.Header().Set("Retry-After", fmt.Sprint(retry))
	}
	writeError(w, http.StatusServiceUnavailable, kind, msg)
}

func writeError(w http.ResponseWriter, status int, kind, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"type": kind, "message": msg}})
}

func ptr[T any](v T) *T { return &v }
