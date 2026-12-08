package compose

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/catalystcommunity/magi/lib/revconn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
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
// host with one engine has no loadable list: its engine is its model.
func adminInferenceStatus(st inferenceapi.Status) magiapi.AdminInferenceStatus {
	out := magiapi.AdminInferenceStatus{State: st.State, Reason: st.Reason, Model: st.Model, InFlight: st.InFlight,
		LastUsedMs: st.LastUsedMs, StartedMs: st.StartedMs, EngineMib: st.EngineMib, HoldUntilMs: st.HoldUntilMs,
		Gpus: []magiapi.AdminInferenceGpu{}, Models: []string{}, Engines: st.Loadable, ModelFiles: []magiapi.AdminModelFile{}}
	if len(out.Engines) == 0 {
		out.Engines = []string{st.Model}
	}
	out.Models = append(out.Models, st.Models...)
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
