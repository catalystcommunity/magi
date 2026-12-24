package compose

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/revconn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	inferenceapi "github.com/catalystcommunity/magi/primitives/inference/api"
	modelsapi "github.com/catalystcommunity/magi/primitives/models/api"
)

// RoleAdminInference is the role that reads the reports of the inference
// hosts.
const RoleAdminInference = "admin.inference"

// inferenceHostWait is how long the admin view waits for the report of one
// host. A host that does not answer must not hold the view.
const inferenceHostWait = 3 * time.Second

// inferenceReportEvery is the time between two status reports of each
// host (Watch). The placement of a request uses the last report, so that
// it needs no round trip to a host.
const inferenceReportEvery = 15 * time.Second

// InferenceHosts are the inference hosts that connect out to Magi
// (/inference/connect, lib/revconn). It keeps the last status report of
// each host for the placement of the models (placement.go).
type InferenceHosts struct {
	Pool *revconn.Pool
	// Token gives the token that Magi sends to a host: the own linkchain
	// token of Magi (service:magi with the scope inference:use). Nil: no
	// token, and each host refuses the calls.
	Token tokens.Source
	// Wait replaces inferenceHostWait in a test.
	Wait time.Duration
	// Every replaces inferenceReportEvery in a test.
	Every time.Duration
	// Now replaces the clock of the reports in a test.
	Now func() time.Time

	mu sync.Mutex
	// reports are the last status reports with detail, by host name.
	reports map[string]hostReport
	// last is the last report of each host. A refusal of a request drops
	// the report of the host (take), but not this one: the placement
	// controller tells from it when a host left.
	last map[string]hostReport
	// changed gets a value when a host connects, leaves, or reports a
	// change: then the placement controller runs (placectl.go).
	changed chan struct{}
	// inFlight are the requests that this Magi sent to each host and that
	// did not end.
	inFlight map[string]int
	// uses is the importance of the most important role of each engine, by
	// host and base model, from the last round of the placement
	// controller. served is the time of the last request of Magi for each
	// model name, by host.
	uses   map[string]map[string]uint64
	served map[string]map[string]time.Time
	place  *placer
}

// hostReport is the last status report of a host, and when Magi got it.
type hostReport struct {
	at time.Time
	st hostStatus
}

func (ih *InferenceHosts) wait() time.Duration {
	if ih.Wait > 0 {
		return ih.Wait
	}
	return inferenceHostWait
}

func (ih *InferenceHosts) every() time.Duration {
	if ih.Every > 0 {
		return ih.Every
	}
	return inferenceReportEvery
}

func (ih *InferenceHosts) clock() time.Time {
	if ih.Now != nil {
		return ih.Now()
	}
	return time.Now()
}

// changes gives the channel of the changes of the hosts.
func (ih *InferenceHosts) changes() <-chan struct{} {
	ih.mu.Lock()
	defer ih.mu.Unlock()
	return ih.changedLocked()
}

func (ih *InferenceHosts) changedLocked() chan struct{} {
	if ih.changed == nil {
		ih.changed = make(chan struct{}, 1)
	}
	return ih.changed
}

// poke tells the placement controller that the hosts changed. A change
// that waits already covers this one. ih.mu is held.
func (ih *InferenceHosts) pokeLocked() {
	select {
	case ih.changedLocked() <- struct{}{}:
	default:
	}
}

// reportSig is the part of a report that the placement uses: the state of
// the host and of each engine.
func reportSig(st hostStatus) string {
	var b strings.Builder
	b.WriteString(st.State)
	for _, e := range st.Engines {
		b.WriteString(";" + e.Model + "=" + e.State)
	}
	return b.String()
}

func (ih *InferenceHosts) placer() *placer {
	ih.mu.Lock()
	defer ih.mu.Unlock()
	if ih.place == nil {
		ih.place = newPlacer()
	}
	return ih.place
}

// hostRoot is the root URL of a host that connects out: the base URL of
// its models is the root with /v1.
func hostRoot(host string) string { return "http://" + host + revconn.Suffix }

// client gives an rpc client for host. The context of each call limits
// its time.
func (ih *InferenceHosts) client(host string) *rpc.Client {
	c := rpc.NewClient(hostRoot(host), func() string { return ih.key(context.Background()) })
	c.HTTP = &http.Client{Transport: ih.Pool.Transport(nil)}
	return c
}

// key gives the token of a call to a host: the own token of Magi, asked at
// each call so that a renewed token is used. A failure gives "" and a log
// line, and the host refuses the call.
func (ih *InferenceHosts) key(ctx context.Context) string {
	return sourceToken(ctx, ih.Token, nil)
}

// note keeps st as the report of host. A new host or a change of the
// state of the host or of an engine starts the placement controller.
func (ih *InferenceHosts) note(host string, st hostStatus) {
	ih.mu.Lock()
	defer ih.mu.Unlock()
	if ih.reports == nil {
		ih.reports, ih.last = map[string]hostReport{}, map[string]hostReport{}
	}
	if old, ok := ih.last[host]; !ok || reportSig(old.st) != reportSig(st) {
		ih.pokeLocked()
	}
	r := hostReport{at: ih.clock(), st: st}
	ih.reports[host], ih.last[host] = r, r
}

// refresh asks host for its status with detail, and keeps it.
func (ih *InferenceHosts) refresh(ctx context.Context, host string) (hostStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, ih.wait())
	defer cancel()
	req, err := inferenceapi.EncodeStatusRequest(inferenceapi.StatusRequest{Detail: ptr(true)})
	if err != nil {
		return hostStatus{}, err
	}
	// The key of the hosts, never a token of the context: a host must not
	// get the token of the admin.
	st, err := hostCall(rpc.WithToken(ctx, ih.key(ctx)), ih.client(host), "status", req)
	if err != nil {
		return hostStatus{}, err
	}
	ih.note(host, st)
	return st, nil
}

// current gives the reports of the connected hosts. Magi asks a host only
// when it has no report of it, or an old one (Watch did not run, or a
// request dropped it after a refusal); then all such hosts at the same
// time. A host that does not answer is not in the answer.
func (ih *InferenceHosts) current(ctx context.Context) map[string]hostStatus {
	out := map[string]hostStatus{}
	var ask []string
	ih.mu.Lock()
	for _, a := range ih.Pool.Agents() {
		if !a.Connected {
			continue
		}
		if r, ok := ih.reports[a.Name]; ok && ih.clock().Sub(r.at) < 2*ih.every() {
			out[a.Name] = r.st
		} else {
			ask = append(ask, a.Name)
		}
	}
	ih.mu.Unlock()
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, h := range ask {
		wg.Go(func() {
			if st, err := ih.refresh(ctx, h); err == nil {
				mu.Lock()
				out[h] = st
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return out
}

// anyConnected tells if at least one host is connected.
func (ih *InferenceHosts) anyConnected() bool {
	for _, a := range ih.Pool.Agents() {
		if a.Connected {
			return true
		}
	}
	return false
}

// Watch asks each connected host for its report until ctx ends, so that
// the placement of a request has a report of each host. A host that
// connects or whose connection ends starts the placement controller.
func (ih *InferenceHosts) Watch(ctx context.Context) {
	connected := ""
	for {
		var wg sync.WaitGroup
		var names []string
		for _, a := range ih.Pool.Agents() {
			if a.Connected {
				names = append(names, a.Name)
				wg.Go(func() { ih.refresh(ctx, a.Name) })
			}
		}
		wg.Wait()
		if now := strings.Join(names, ","); now != connected {
			connected = now
			ih.mu.Lock()
			ih.pokeLocked()
			ih.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(ih.every()):
		}
	}
}

// AdminInferenceHosts gives the report of each inference host that
// connected to this Magi process. Magi asks all hosts at the same time, so
// a host that does not answer delays the answer by its wait only.
func (m *Service) AdminInferenceHosts(ctx context.Context, _ magiapi.AdminInferenceHostsRequest) (magiapi.AdminInferenceHostsResponse, error) {
	if err := m.S.adminCall(ctx, RoleAdminInference, "admin-inference-hosts", ""); err != nil {
		return magiapi.AdminInferenceHostsResponse{}, err
	}
	out := magiapi.AdminInferenceHostsResponse{Hosts: []magiapi.AdminInferenceHost{}, Models: []magiapi.AdminPlacedModel{}, Placement: m.S.placing.view()}
	if m.S.Artifacts != nil {
		if rel, ok, err := m.S.fleetRelease(ctx, inferenceProgram); err == nil && ok {
			out.Release = ptr(rel.Version)
		}
	}
	ih := m.S.InferenceHosts
	if ih == nil || ih.Pool == nil {
		return out, nil
	}
	agents := ih.Pool.Agents()
	out.Hosts = make([]magiapi.AdminInferenceHost, len(agents))
	reports := map[string]hostStatus{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i, a := range agents {
		wg.Go(func() {
			h, st := ih.report(ctx, a)
			out.Hosts[i] = h
			if st != nil && a.Connected {
				mu.Lock()
				reports[a.Name] = *st
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	// The reports of the hosts are worth more than the catalog: a catalog
	// that does not answer gives no models, not an error.
	if models, err := m.S.placedModels(ctx, reports); err != nil {
		m.S.Log.Warn("admin inference hosts: model catalog", "err", err)
	} else {
		out.Models = models
	}
	return out, nil
}

// placedModels gives each model of the inference hosts in the catalog
// with its hosts: the hosts that have it loaded or that can load it.
func (s *System) placedModels(ctx context.Context, reports map[string]hostStatus) ([]magiapi.AdminPlacedModel, error) {
	out := []magiapi.AdminPlacedModel{}
	r := s.Router
	if r == nil || r.Catalog == nil {
		return out, nil
	}
	cctx, cancel := r.ctx(ctx)
	defer cancel()
	ml, err := r.Catalog.ListModels(cctx, modelsapi.ListModelsRequest{IncludeDisabled: ptr(true)})
	if err != nil {
		return nil, err
	}
	hosts := slices.Sorted(maps.Keys(reports))
	ih := s.InferenceHosts
	ih.mu.Lock()
	uses := ih.uses
	ih.mu.Unlock()
	for _, m := range ml.Models {
		pm := placedOf(m)
		if pm == nil {
			continue
		}
		pmv := magiapi.AdminPlacedModel{Name: m.Name, Model: pm.Model, Enabled: m.Enabled, Hosts: []magiapi.AdminModelHost{}}
		if pm.Pin != "" {
			pmv.Pin = ptr(pm.Pin)
		}
		if pm.NeedMib > 0 {
			pmv.NeedMib, pmv.NeedMeasured = ptr(pm.NeedMib), ptr(m.Inference.NeedMeasured != nil)
		}
		for _, h := range hosts {
			if pm.Pin != "" && h != pm.Pin {
				continue
			}
			// The view of the first model of a route: the host can stop
			// idle engines for it.
			f := fitOf(h, reports[h], *pm, true, uses[h])
			if f.state == "" {
				continue
			}
			pmv.Hosts = append(pmv.Hosts, magiapi.AdminModelHost{Name: h, State: f.state, InFlight: f.inFlight, FreeMib: f.free})
		}
		out = append(out, pmv)
	}
	return out, nil
}

// report asks one host for its status with detail. It is also the report
// of the host for the placement.
func (ih *InferenceHosts) report(ctx context.Context, a revconn.AgentInfo) (magiapi.AdminInferenceHost, *hostStatus) {
	h := magiapi.AdminInferenceHost{Name: a.Name, Connected: a.Connected, SeenMs: uint64(a.Seen.UnixMilli())}
	// The context limits the call: then the error tells the wait.
	st, err := ih.refresh(ctx, a.Name)
	h.AtMs = uint64(time.Now().UnixMilli())
	if err != nil {
		h.Error = ptr(err.Error())
		return h, nil
	}
	h.Status = ptr(adminInferenceStatus(st.Status))
	return h, &st
}

// adminInferenceStatus copies the status of a host to the admin view. A
// host program from before more engines at once has no engine list: its
// model is its one engine.
func adminInferenceStatus(st inferenceapi.Status) magiapi.AdminInferenceStatus {
	out := magiapi.AdminInferenceStatus{State: st.State, Reason: st.Reason, Model: st.Model, InFlight: st.InFlight, LastUsedMs: st.LastUsedMs,
		Gpus: []magiapi.AdminInferenceGpu{}, Models: []string{}, Engines: []magiapi.AdminInferenceEngine{}, Downloads: []magiapi.AdminInferenceDownload{},
		ModelFiles: []magiapi.AdminModelFile{}, Version: st.Version, UpdateError: st.UpdateError}
	out.Models = append(out.Models, st.Models...)
	for _, e := range st.Engines {
		out.Engines = append(out.Engines, magiapi.AdminInferenceEngine{Model: e.Model, Models: append([]string{}, e.Models...), State: e.State,
			Port: e.Port, InFlight: e.InFlight, LastUsedMs: e.LastUsedMs, StartedMs: e.StartedMs, UsedMib: e.UsedMib, UsedMeasure: e.UsedMeasure, NeedMib: e.NeedMib,
			HoldUntilMs: e.HoldUntilMs, Reason: e.Reason})
	}
	if len(out.Engines) == 0 {
		out.Engines = append(out.Engines, magiapi.AdminInferenceEngine{Model: st.Model, Models: []string{st.Model}, State: st.State, InFlight: st.InFlight})
	}
	for _, d := range st.Downloads {
		out.Downloads = append(out.Downloads, magiapi.AdminInferenceDownload{Artifact: d.Artifact, Sha256: d.Sha256, Path: d.Path,
			Done: d.Done, Total: d.Total, Models: append([]string{}, d.Models...)})
	}
	for _, g := range st.Gpus {
		out.Gpus = append(out.Gpus, magiapi.AdminInferenceGpu{Name: g.Name, TotalMib: g.TotalMib, UsedMib: g.UsedMib, Util: g.Util})
	}
	for _, f := range st.ModelFiles {
		engines := append([]string{}, f.Engines...)
		out.ModelFiles = append(out.ModelFiles, magiapi.AdminModelFile{Dir: f.Dir, Path: f.Path, Size: f.Size, Format: f.Format,
			State: f.State, Sha256: f.Sha256, Error: f.Error, Engines: engines})
	}
	return out
}

// InferenceReleases serves InferenceReleaseService to the inference hosts
// (contracts/inference.csil): a host learns the inference host release
// and downloads its package, with its host token.
type InferenceReleases struct{ S *System }

// inferenceHostCaller gives the name of the inference host that calls.
func inferenceHostCaller(ctx context.Context) (string, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return "", err
	}
	name, err := inferenceHost(p)
	if err != nil {
		return "", rpc.Denied("%s", err.Error())
	}
	return name, nil
}

func (r *InferenceReleases) Hello(ctx context.Context, req inferenceapi.HostHelloRequest) (inferenceapi.HostHelloResponse, error) {
	name, err := inferenceHostCaller(ctx)
	if err != nil {
		return inferenceapi.HostHelloResponse{}, err
	}
	u, err := r.S.fleetUpdate(ctx, inferenceProgram, req.Version, req.Os, req.Arch, deref(req.UpdateError))
	if err != nil || u == nil {
		return inferenceapi.HostHelloResponse{}, err
	}
	r.S.Log.Info("inference host update", "host", name, "from", req.Version, "to", u.version)
	return inferenceapi.HostHelloResponse{Update: &inferenceapi.HostUpdate{Version: u.version, Digest: u.digest, Size: u.size}}, nil
}

func (r *InferenceReleases) GetPackage(ctx context.Context, req inferenceapi.HostPackageRequest) (inferenceapi.HostPackageResponse, error) {
	if _, err := inferenceHostCaller(ctx); err != nil {
		return inferenceapi.HostPackageResponse{}, err
	}
	d, b, err := r.S.fleetPackage(ctx, inferenceProgram, req.Version, req.Os, req.Arch)
	return inferenceapi.HostPackageResponse{Digest: d, Body: b}, err
}

// Model files for the loads of the inference hosts.
const (
	// kindModelFile is the label "kind" of an artifact that an inference
	// host can read (get-model-file).
	kindModelFile = "model-file"
	// modelFilePart is the default and the largest part of get-model-file.
	modelFilePart = 8 << 20
	// labelModelFilePart marks an artifact of put-model-file-part. It is
	// not a "kind": a part with the body of a different artifact adds
	// this label to that record, and its kind stays.
	labelModelFilePart = "model-file-part"
	// modelFileParts is the media type of a model file in parts: the body
	// is modelFileList.
	modelFileParts = "application/vnd.magi.model-file-parts+json"
)

// modelFileList is the body of a model file in parts. The artifacts
// primitive keeps bodies up to 64 MiB, and a model file is larger.
type modelFileList struct {
	Name   string          `json:"name"`
	Sha256 string          `json:"sha256"`
	Size   uint64          `json:"size"`
	Parts  []modelFileItem `json:"parts"`
}

type modelFileItem struct {
	Digest string `json:"digest"`
	Size   uint64 `json:"size"`
}

// GetModelFile gives a part of a model file to an inference host, for a
// load that names a file that the host does not have. A host reads only
// an artifact with the label kind "model-file"; any other artifact is not
// found for it, so that a host cannot tell that the artifact is there.
// An answer ends at the end of an artifact part, so that one answer reads
// one part.
func (r *InferenceReleases) GetModelFile(ctx context.Context, req inferenceapi.HostModelFileRequest) (inferenceapi.HostModelFileResponse, error) {
	if _, err := inferenceHostCaller(ctx); err != nil {
		return inferenceapi.HostModelFileResponse{}, err
	}
	n := uint64(modelFilePart)
	if req.Length != nil && *req.Length > 0 {
		n = min(*req.Length, n)
	}
	sctx := r.S.AsService(ctx)
	a, err := r.S.Artifacts.Stat(sctx, artifactsapi.StatRequest{Digest: req.Artifact})
	if rpc.CodeOf(err) == 404 || (err == nil && a.Labels["kind"] != kindModelFile) {
		return inferenceapi.HostModelFileResponse{}, rpc.NotFound("no model file %s", req.Artifact)
	}
	if err != nil {
		return inferenceapi.HostModelFileResponse{}, err
	}
	if a.MediaType == modelFileParts {
		return r.modelFileFromParts(sctx, req, n)
	}
	if req.Offset >= a.Size {
		return inferenceapi.HostModelFileResponse{}, rpc.Invalid("offset %d is not in the %d bytes of %s", req.Offset, a.Size, req.Artifact)
	}
	g, err := r.S.Artifacts.Get(sctx, artifactsapi.GetRequest{Digest: req.Artifact})
	if err != nil {
		return inferenceapi.HostModelFileResponse{}, err
	}
	end := min(req.Offset+n, uint64(len(g.Body)))
	if req.Offset >= end {
		return inferenceapi.HostModelFileResponse{}, fmt.Errorf("the body of %s has %d bytes, and its record %d", req.Artifact, len(g.Body), a.Size)
	}
	return inferenceapi.HostModelFileResponse{Size: uint64(len(g.Body)), Body: g.Body[req.Offset:end]}, nil
}

// modelFileFromParts gives at most n bytes at req.Offset of a model file
// in parts, from the one part that has req.Offset.
func (r *InferenceReleases) modelFileFromParts(sctx context.Context, req inferenceapi.HostModelFileRequest, n uint64) (inferenceapi.HostModelFileResponse, error) {
	g, err := r.S.Artifacts.Get(sctx, artifactsapi.GetRequest{Digest: req.Artifact})
	if err != nil {
		return inferenceapi.HostModelFileResponse{}, err
	}
	var list modelFileList
	if err := json.Unmarshal(g.Body, &list); err != nil {
		return inferenceapi.HostModelFileResponse{}, fmt.Errorf("the part list of model file %s: %w", req.Artifact, err)
	}
	if req.Offset >= list.Size {
		return inferenceapi.HostModelFileResponse{}, rpc.Invalid("offset %d is not in the %d bytes of %s", req.Offset, list.Size, req.Artifact)
	}
	var start uint64
	for k, p := range list.Parts {
		if req.Offset >= start+p.Size {
			start += p.Size
			continue
		}
		pg, err := r.S.Artifacts.Get(sctx, artifactsapi.GetRequest{Digest: p.Digest})
		if err != nil {
			return inferenceapi.HostModelFileResponse{}, fmt.Errorf("part %d of model file %s: %w", k, req.Artifact, err)
		}
		if pg.Artifact.Labels[labelModelFilePart] == "" || uint64(len(pg.Body)) != p.Size {
			return inferenceapi.HostModelFileResponse{}, fmt.Errorf("part %d of model file %s (%s) is not a model file part of %d bytes", k, req.Artifact, p.Digest, p.Size)
		}
		from := req.Offset - start
		end := min(from+n, p.Size)
		return inferenceapi.HostModelFileResponse{Size: list.Size, Body: pg.Body[from:end]}, nil
	}
	return inferenceapi.HostModelFileResponse{}, fmt.Errorf("the parts of model file %s have fewer than its %d bytes", req.Artifact, list.Size)
}

// PutModelFilePart puts one part of a model file (put-model-file).
func (m *Service) PutModelFilePart(ctx context.Context, req magiapi.PutModelFilePartRequest) (magiapi.PutModelFilePartResponse, error) {
	if err := m.S.isOperator(ctx); err != nil {
		return magiapi.PutModelFilePartResponse{}, err
	}
	if len(req.Body) == 0 {
		return magiapi.PutModelFilePartResponse{}, rpc.Invalid("body is required")
	}
	a, err := m.S.Artifacts.Put(m.S.AsService(ctx), artifactsapi.PutRequest{MediaType: "application/octet-stream", Body: req.Body,
		Labels: map[string]string{labelModelFilePart: "yes"}})
	if err != nil {
		return magiapi.PutModelFilePartResponse{}, err
	}
	return magiapi.PutModelFilePartResponse{Digest: a.Digest, Size: a.Size}, nil
}

// PutModelFile puts a model file from its parts. The answer is the file
// that a load names (InferenceService load with file).
func (m *Service) PutModelFile(ctx context.Context, req magiapi.PutModelFileRequest) (magiapi.ModelFileRef, error) {
	if err := m.S.isOperator(ctx); err != nil {
		return magiapi.ModelFileRef{}, err
	}
	if req.Name == "" || len(req.Name) > 256 {
		return magiapi.ModelFileRef{}, rpc.Invalid("name must be 1-256 bytes")
	}
	if len(req.Sha256) != 64 || strings.Trim(req.Sha256, "0123456789abcdef") != "" {
		return magiapi.ModelFileRef{}, rpc.Invalid("sha256 must be 64 lowercase hex digits")
	}
	if len(req.Parts) == 0 {
		return magiapi.ModelFileRef{}, rpc.Invalid("parts are required")
	}
	sctx := m.S.AsService(ctx)
	list := modelFileList{Name: req.Name, Sha256: req.Sha256, Parts: make([]modelFileItem, 0, len(req.Parts))}
	for k, d := range req.Parts {
		a, err := m.S.Artifacts.Stat(sctx, artifactsapi.StatRequest{Digest: d})
		if rpc.CodeOf(err) == 404 || (err == nil && a.Labels[labelModelFilePart] == "") {
			return magiapi.ModelFileRef{}, rpc.Invalid("part %d (%s) is not a part from put-model-file-part", k, d)
		}
		if err != nil {
			return magiapi.ModelFileRef{}, err
		}
		list.Parts = append(list.Parts, modelFileItem{Digest: a.Digest, Size: a.Size})
		list.Size += a.Size
	}
	body, err := json.Marshal(list)
	if err != nil {
		return magiapi.ModelFileRef{}, err
	}
	a, err := m.S.Artifacts.Put(sctx, artifactsapi.PutRequest{MediaType: modelFileParts, Body: body,
		Labels: map[string]string{"kind": kindModelFile, "name": req.Name, "sha256": req.Sha256}})
	if err != nil {
		return magiapi.ModelFileRef{}, err
	}
	m.S.Log.Info("model file", "name", req.Name, "artifact", a.Digest, "size", list.Size, "parts", len(list.Parts))
	return magiapi.ModelFileRef{Artifact: a.Digest, Sha256: req.Sha256, Size: list.Size}, nil
}
