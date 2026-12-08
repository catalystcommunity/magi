package compose

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/catalystcommunity/magi/lib/revconn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	inferenceapi "github.com/catalystcommunity/magi/primitives/inference/api"
)

// RoleAdminInference is the role that reads the reports of the inference
// hosts.
const RoleAdminInference = "admin.inference"

// inferenceHostWait is how long the admin view waits for the report of one
// host. A host that does not answer must not hold the view.
const inferenceHostWait = 3 * time.Second

// InferenceHosts are the inference hosts that connect out to Magi
// (/inference/connect, lib/revconn).
type InferenceHosts struct {
	Pool *revconn.Pool
	// Key is the token that Magi sends to a host (scope inference:use).
	Key string
	// Wait replaces inferenceHostWait in a test.
	Wait time.Duration
}

// AdminInferenceHosts gives the report of each inference host that
// connected to this Magi process. Magi asks all hosts at the same time, so
// a host that does not answer delays the answer by its wait only.
func (m *Service) AdminInferenceHosts(ctx context.Context, _ magiapi.AdminInferenceHostsRequest) (magiapi.AdminInferenceHostsResponse, error) {
	if err := m.S.adminCall(ctx, RoleAdminInference, "admin-inference-hosts", ""); err != nil {
		return magiapi.AdminInferenceHostsResponse{}, err
	}
	out := magiapi.AdminInferenceHostsResponse{Hosts: []magiapi.AdminInferenceHost{}}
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
	var wg sync.WaitGroup
	for i, a := range agents {
		wg.Go(func() { out.Hosts[i] = ih.report(ctx, a) })
	}
	wg.Wait()
	return out, nil
}

// report asks one host for its status with detail.
func (ih *InferenceHosts) report(ctx context.Context, a revconn.AgentInfo) magiapi.AdminInferenceHost {
	h := magiapi.AdminInferenceHost{Name: a.Name, Connected: a.Connected, SeenMs: uint64(a.Seen.UnixMilli())}
	wait := ih.Wait
	if wait <= 0 {
		wait = inferenceHostWait
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	c := rpc.NewClient("http://"+a.Name+revconn.Suffix, rpc.StaticToken(ih.Key))
	// The context limits the call: then the error tells the wait.
	c.HTTP = &http.Client{Transport: ih.Pool.Transport(nil)}
	// The key of the hosts, never a token of the context: a host must not
	// get the token of the admin.
	st, err := inferenceapi.NewInferenceClient(c).Status(rpc.WithToken(ctx, ih.Key), inferenceapi.StatusRequest{Detail: ptr(true)})
	h.AtMs = uint64(time.Now().UnixMilli())
	if err != nil {
		h.Error = ptr(err.Error())
		return h
	}
	h.Status = ptr(adminInferenceStatus(st))
	return h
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
			Port: e.Port, InFlight: e.InFlight, LastUsedMs: e.LastUsedMs, StartedMs: e.StartedMs, UsedMib: e.UsedMib, NeedMib: e.NeedMib,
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
