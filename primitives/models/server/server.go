// Package server implements ModelService.
package server

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/models/api"
	"github.com/catalystcommunity/magi/primitives/models/store"
)

// ScopeAdmin permits the changes of the catalog.
const ScopeAdmin = "models:admin"

// ScopeMeasure permits measure only: Magi records the GPU memory that the
// inference hosts measure, and it changes nothing else.
const ScopeMeasure = "models:measure"

// The GPU memory need of a model from the measures of the hosts (measure).
const (
	// needWindow: a measure of this age gives way to a lower one, so that
	// the need follows a smaller context or a new engine version.
	needWindow = 7 * 24 * time.Hour
	// needMarginMib is added to the highest measure: an engine takes more
	// memory under load than at the measure.
	needMarginMib = 512
)

// Catalog is the storage of the service (store.DB, or a memory store in
// tests).
type Catalog interface {
	PutModel(ctx context.Context, m api.Model) error
	GetModel(ctx context.Context, name string) (api.Model, error)
	DeleteModel(ctx context.Context, name string) (bool, error)
	Models(ctx context.Context) ([]api.Model, error)
	PutTask(ctx context.Context, t api.TaskDefault) error
	GetTask(ctx context.Context, task string) (api.TaskDefault, error)
	Tasks(ctx context.Context) ([]api.TaskDefault, error)
}

type Service struct {
	DB  Catalog
	Now func() time.Time
}

var _ api.ModelService = (*Service)(nil)

// Register adds the service operations to s.
func Register(s *rpc.Server, svc *Service) {
	s.Register("ModelService", api.ModelServiceOps(svc))
}

// StaleCost is the age after which select tells that a price can be old.
const StaleCost = 90 * 24 * time.Hour

// costAge tells the age of a price that is not 0: no date, or older than
// StaleCost. A free model has no price to get old.
func costAge(c api.Cost, now uint64) string {
	if c.InputPerMtok+c.OutputPerMtok == 0 {
		return ""
	}
	if c.AsOfMs == nil || *c.AsOfMs == 0 {
		return "; cost date unknown"
	}
	if age := time.Duration(now-min(now, *c.AsOfMs)) * time.Millisecond; age > StaleCost {
		return fmt.Sprintf("; cost stale (%s)", time.UnixMilli(int64(*c.AsOfMs)).UTC().Format("2006-01-02"))
	}
	return ""
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)

func (s *Service) now() uint64 {
	if s.Now != nil {
		return uint64(s.Now().UnixMilli())
	}
	return uint64(time.Now().UnixMilli())
}

func admin(ctx context.Context) error {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return err
	}
	if !p.Has(ScopeAdmin) {
		return rpc.Denied("changes need %s", ScopeAdmin)
	}
	return nil
}

func reader(ctx context.Context) error {
	_, err := rpc.Caller(ctx)
	return err
}

func notFound(err error, what, name string) error {
	if errors.Is(err, store.ErrNotFound) {
		return rpc.NotFound("%s %s", what, name)
	}
	return err
}

func (s *Service) PutModel(ctx context.Context, req api.PutModelRequest) (api.Model, error) {
	if err := admin(ctx); err != nil {
		return api.Model{}, err
	}
	m := req.Model
	if !nameRE.MatchString(m.Name) {
		return api.Model{}, rpc.Invalid("name must be 1-100 of a-z 0-9 . _ - and start with a letter or digit")
	}
	if err := checkEndpoint(m); err != nil {
		return api.Model{}, err
	}
	if len(m.Tags) > 64 || len(m.Attributes) > 64 || len(m.Scores) > 256 || len(m.Calibration) > 256 {
		return api.Model{}, rpc.Invalid("too many tags, attributes, scores, or calibrations")
	}
	for _, t := range m.Tags {
		if !nameRE.MatchString(t) {
			return api.Model{}, rpc.Invalid("tag %q: use a-z 0-9 . _ -", t)
		}
	}
	if m.Cost.AsOfMs != nil && *m.Cost.AsOfMs > s.now()+24*3600*1000 {
		return api.Model{}, rpc.Invalid("cost as_of_ms is in the future")
	}
	if m.Cost.Source != nil && len(*m.Cost.Source) > 500 {
		return api.Model{}, rpc.Invalid("cost source is too long")
	}
	// No limit is an absent field: a limit of 0 would stop each run before
	// its first call.
	if v := m.Cost.MaxRunUsd; v != nil && (!(*v > 0) || math.IsInf(*v, 1)) {
		return api.Model{}, rpc.Invalid("cost max_run_usd must be a number of dollars above 0")
	}
	for k, v := range m.Calibration {
		if v <= 0 {
			return api.Model{}, rpc.Invalid("calibration %s must be more than 0", k)
		}
	}
	if m.Tags == nil {
		m.Tags = []string{}
	}
	if m.Attributes == nil {
		m.Attributes = map[string]string{}
	}
	if m.Scores == nil {
		m.Scores = map[string]float64{}
	}
	if m.Calibration == nil {
		m.Calibration = map[string]float64{}
	}
	m.UpdatedMs = s.now()
	return m, s.DB.PutModel(ctx, m)
}

var (
	hostRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	hexRE  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// checkEndpoint checks the endpoint and the inference record of m. A model
// of the inference hosts has no host in its endpoint (decision record
// 0016): Magi selects the host of each request, and a model that can run
// on one host only names it in inference.host.
func checkEndpoint(m api.Model) error {
	if m.Endpoint.Model == "" {
		return rpc.Invalid("endpoint model is required")
	}
	if e := m.Endpoint.ReasoningEffort; e != nil && *e != "low" && *e != "medium" && *e != "high" {
		return rpc.Invalid("endpoint reasoning_effort %q: use low, medium, or high", *e)
	}
	base := ""
	if m.Endpoint.BaseUrl != nil {
		base = *m.Endpoint.BaseUrl
	}
	in := m.Inference
	switch {
	case in == nil && base == "":
		return rpc.Invalid("endpoint base_url or inference is required")
	case in != nil && base != "":
		return rpc.Invalid("a model of the inference hosts has no endpoint base_url: Magi selects the host")
	case in == nil:
		u, err := url.Parse(base)
		if err != nil || u.Host == "" {
			return rpc.Invalid("endpoint base_url %q is not a URL", base)
		}
		if strings.HasSuffix(u.Hostname(), ".revconn") {
			return rpc.Invalid("endpoint base_url %q names an inference host: give inference, and inference.host for a model of one host only", base)
		}
		return nil
	}
	if in.Host != nil && !hostRE.MatchString(*in.Host) {
		return rpc.Invalid("inference host %q: use 1-63 of A-Z a-z 0-9 . _ -", *in.Host)
	}
	if f := in.File; f != nil && (f.Artifact == "" || !hexRE.MatchString(f.Sha256) || f.Size == 0) {
		return rpc.Invalid("inference file needs artifact, sha256 (64 lowercase hex digits), and size")
	}
	if len(in.Adapters) > 64 {
		return rpc.Invalid("too many adapters")
	}
	for _, a := range in.Adapters {
		if a == "" || len(a) > 200 {
			return rpc.Invalid("adapter %q: use 1-200 bytes", a)
		}
	}
	return nil
}

func (s *Service) GetModel(ctx context.Context, req api.GetModelRequest) (api.Model, error) {
	if err := reader(ctx); err != nil {
		return api.Model{}, err
	}
	m, err := s.DB.GetModel(ctx, req.Name)
	return m, notFound(err, "model", req.Name)
}

func (s *Service) DeleteModel(ctx context.Context, req api.DeleteModelRequest) (api.DeleteResponse, error) {
	if err := admin(ctx); err != nil {
		return api.DeleteResponse{}, err
	}
	ok, err := s.DB.DeleteModel(ctx, req.Name)
	return api.DeleteResponse{Deleted: ok}, err
}

func (s *Service) ListModels(ctx context.Context, req api.ListModelsRequest) (api.ListModelsResponse, error) {
	if err := reader(ctx); err != nil {
		return api.ListModelsResponse{}, err
	}
	all, err := s.DB.Models(ctx)
	if err != nil {
		return api.ListModelsResponse{}, err
	}
	out := []api.Model{}
	for _, m := range all {
		if !m.Enabled && (req.IncludeDisabled == nil || !*req.IncludeDisabled) {
			continue
		}
		if req.Tag != nil && *req.Tag != "" && mismatch(api.Model{Enabled: true, Tags: m.Tags}, api.Selector{All: []string{*req.Tag}}) != "" {
			continue
		}
		out = append(out, m)
	}
	return api.ListModelsResponse{Models: out}, nil
}

func (s *Service) Score(ctx context.Context, req api.ScoreRequest) (api.Model, error) {
	if err := admin(ctx); err != nil {
		return api.Model{}, err
	}
	m, err := s.DB.GetModel(ctx, req.Name)
	if err != nil {
		return m, notFound(err, "model", req.Name)
	}
	if m.Scores == nil {
		m.Scores = map[string]float64{}
	}
	if m.Calibration == nil {
		m.Calibration = map[string]float64{}
	}
	for k, v := range req.Scores {
		m.Scores[k] = v
	}
	for k, v := range req.Calibration {
		if v <= 0 {
			return api.Model{}, rpc.Invalid("calibration %s must be more than 0", k)
		}
		m.Calibration[k] = v
	}
	m.UpdatedMs = s.now()
	return m, s.DB.PutModel(ctx, m)
}

// Measure records a GPU memory measure of the engine of a model. It does
// not change a need that an operator set by hand. The read and the write
// are not one transaction: Magi sends the measures of one model from one
// loop, and a put of an operator at the same moment wins or loses as a
// whole.
func (s *Service) Measure(ctx context.Context, req api.MeasureRequest) (api.Model, error) {
	if err := measureCaller(ctx, "measure"); err != nil {
		return api.Model{}, err
	}
	if req.Mib == 0 {
		return api.Model{}, rpc.Invalid("mib must be more than 0")
	}
	m, err := s.DB.GetModel(ctx, req.Name)
	if err != nil {
		return m, notFound(err, "model", req.Name)
	}
	in := m.Inference
	if in == nil {
		return api.Model{}, rpc.Invalid("model %s is not a model of the inference hosts", req.Name)
	}
	if in.NeedMib != nil && in.NeedMeasured == nil {
		return m, nil
	}
	now := s.now()
	if old := in.NeedMeasured; old != nil && req.Mib < old.Mib && now-min(now, old.AtMs) < uint64(needWindow.Milliseconds()) {
		return m, nil
	}
	need := req.Mib + needMarginMib
	in.NeedMeasured, in.NeedMib = &api.NeedMeasure{Mib: req.Mib, AtMs: now}, &need
	m.UpdatedMs = now
	return m, s.DB.PutModel(ctx, m)
}

// measureCaller checks that the caller can change a learned need (op is
// measure or reset_need).
func measureCaller(ctx context.Context, op string) error {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return err
	}
	if !p.Has(ScopeMeasure) && !p.Has(ScopeAdmin) {
		return rpc.Denied("%s needs %s", op, ScopeMeasure)
	}
	return nil
}

// ResetNeed removes the need that the catalog learned from the measures
// of a model. A wrong measure (for example GPU memory of other work)
// otherwise stays for needWindow.
func (s *Service) ResetNeed(ctx context.Context, req api.ResetNeedRequest) (api.ResetNeedResponse, error) {
	if err := measureCaller(ctx, "reset_need"); err != nil {
		return api.ResetNeedResponse{}, err
	}
	m, err := s.DB.GetModel(ctx, req.Name)
	if err != nil {
		return api.ResetNeedResponse{}, notFound(err, "model", req.Name)
	}
	in := m.Inference
	if in == nil {
		return api.ResetNeedResponse{}, rpc.Invalid("model %s is not a model of the inference hosts", req.Name)
	}
	if in.NeedMib != nil && in.NeedMeasured == nil {
		return api.ResetNeedResponse{}, rpc.Invalid("an operator set the need of model %s by hand (%d MiB); put the model to change it", req.Name, *in.NeedMib)
	}
	out := api.ResetNeedResponse{Was: in.NeedMeasured}
	if in.NeedMeasured == nil {
		// No learned need: nothing changes.
		out.Model = m
		return out, nil
	}
	in.NeedMeasured, in.NeedMib = nil, nil
	m.UpdatedMs = s.now()
	out.Model = m
	return out, s.DB.PutModel(ctx, m)
}

func (s *Service) PutTask(ctx context.Context, req api.PutTaskRequest) (api.TaskDefault, error) {
	if err := admin(ctx); err != nil {
		return api.TaskDefault{}, err
	}
	t := req.Task
	if !nameRE.MatchString(t.Task) {
		return api.TaskDefault{}, rpc.Invalid("task must be 1-100 of a-z 0-9 . _ -")
	}
	t.UpdatedMs = s.now()
	return t, s.DB.PutTask(ctx, t)
}

func (s *Service) GetTask(ctx context.Context, req api.GetTaskRequest) (api.TaskDefault, error) {
	if err := reader(ctx); err != nil {
		return api.TaskDefault{}, err
	}
	t, err := s.DB.GetTask(ctx, req.Task)
	return t, notFound(err, "task", req.Task)
}

func (s *Service) ListTasks(ctx context.Context, _ api.ListTasksRequest) (api.ListTasksResponse, error) {
	if err := reader(ctx); err != nil {
		return api.ListTasksResponse{}, err
	}
	ts, err := s.DB.Tasks(ctx)
	if ts == nil {
		ts = []api.TaskDefault{}
	}
	return api.ListTasksResponse{Tasks: ts}, err
}

// Select merges the task default (if any) with the selector of the request
// and orders the models. A task with no default uses only the selector.
func (s *Service) Select(ctx context.Context, req api.SelectRequest) (api.SelectResponse, error) {
	if err := reader(ctx); err != nil {
		return api.SelectResponse{}, err
	}
	var sel api.Selector
	if req.Task != nil && *req.Task != "" {
		t, err := s.DB.GetTask(ctx, *req.Task)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return api.SelectResponse{}, err
		}
		sel = t.Selector
	}
	if req.Selector != nil {
		sel = Merge(sel, *req.Selector)
	}
	all, err := s.DB.Models(ctx)
	if err != nil {
		return api.SelectResponse{}, err
	}
	c := Select(all, sel, req.Strict != nil && *req.Strict)
	if req.Limit != nil && *req.Limit > 0 && uint64(len(c)) > *req.Limit {
		c = c[:*req.Limit]
	}
	if c == nil {
		c = []api.Candidate{}
	}
	now := s.now()
	for i := range c {
		c[i].Reason += costAge(c[i].Model.Cost, now)
	}
	return api.SelectResponse{Candidates: c, Selector: sel}, nil
}
