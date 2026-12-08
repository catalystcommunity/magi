package compose

import (
	"context"
	"fmt"
	"net/http"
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
)

// GetModelFile gives a part of a model file to an inference host, for a
// load that names a file that the host does not have. A host reads only
// an artifact with the label kind "model-file"; any other artifact is not
// found for it, so that a host cannot tell that the artifact is there.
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
