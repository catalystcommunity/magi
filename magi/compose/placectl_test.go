package compose

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	inferenceapi "github.com/catalystcommunity/magi/primitives/inference/api"
	modelsapi "github.com/catalystcommunity/magi/primitives/models/api"
	modelsserver "github.com/catalystcommunity/magi/primitives/models/server"
	releaseapi "github.com/catalystcommunity/magi/primitives/release/goapi"
)

// roleCatalog is a model catalog with tasks: a select for a task gives the
// models of its route in order. Measure is the measure of the models
// server (primitives/models) on the models of the fake.
type roleCatalog struct {
	modelsapi.ModelService
	mu       sync.Mutex
	models   map[string]modelsapi.Model
	tasks    []modelsapi.TaskDefault
	routes   map[string][]string
	measures []modelsapi.MeasureRequest
	// puts counts the measures that changed a model.
	puts int
	// now is the clock of the measures; the clock of the catalog is skew
	// behind it. deny: measure refuses the token.
	now  func() time.Time
	skew time.Duration
	deny bool
}

// roleStore is the storage of the models server on the models of a
// roleCatalog.
type roleStore struct {
	modelsserver.Catalog
	c *roleCatalog
}

func (s roleStore) GetModel(_ context.Context, name string) (modelsapi.Model, error) {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	// A copy, as from the database: the server changes its answer.
	b, _ := json.Marshal(s.c.models[name])
	var out modelsapi.Model
	return out, json.Unmarshal(b, &out)
}

func (s roleStore) PutModel(_ context.Context, m modelsapi.Model) error {
	s.c.mu.Lock()
	defer s.c.mu.Unlock()
	s.c.models[m.Name] = m
	s.c.puts++
	return nil
}

func newRoleCatalog(models ...modelsapi.Model) *roleCatalog {
	c := &roleCatalog{models: map[string]modelsapi.Model{}, routes: map[string][]string{}}
	for _, m := range models {
		c.models[m.Name] = m
	}
	return c
}

// role adds a task with its route.
func (c *roleCatalog) role(task string, route ...string) *roleCatalog {
	c.tasks = append(c.tasks, modelsapi.TaskDefault{Task: task})
	c.routes[task] = route
	return c
}

func (c *roleCatalog) ListModels(context.Context, modelsapi.ListModelsRequest) (modelsapi.ListModelsResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := modelsapi.ListModelsResponse{Models: []modelsapi.Model{}}
	for _, n := range slices.Sorted(maps.Keys(c.models)) {
		out.Models = append(out.Models, c.models[n])
	}
	return out, nil
}

func (c *roleCatalog) ListTasks(context.Context, modelsapi.ListTasksRequest) (modelsapi.ListTasksResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return modelsapi.ListTasksResponse{Tasks: append([]modelsapi.TaskDefault{}, c.tasks...)}, nil
}

func (c *roleCatalog) Select(_ context.Context, r modelsapi.SelectRequest) (modelsapi.SelectResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := modelsapi.SelectResponse{Candidates: []modelsapi.Candidate{}}
	for _, n := range c.routes[deref(r.Task)] {
		out.Candidates = append(out.Candidates, modelsapi.Candidate{Model: c.models[n], Reason: "test"})
	}
	return out, nil
}

func (c *roleCatalog) Measure(ctx context.Context, r modelsapi.MeasureRequest) (modelsapi.Model, error) {
	c.mu.Lock()
	c.measures = append(c.measures, r)
	deny := c.deny
	c.mu.Unlock()
	if deny {
		return modelsapi.Model{}, rpc.Denied("measure needs models:measure")
	}
	svc := &modelsserver.Service{DB: roleStore{c: c}, Now: func() time.Time {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.now().Add(-c.skew)
	}}
	return svc.Measure(ctx, r)
}

// ResetNeed is reset_need of the models server on the models of the fake.
func (c *roleCatalog) ResetNeed(ctx context.Context, r modelsapi.ResetNeedRequest) (modelsapi.ResetNeedResponse, error) {
	svc := &modelsserver.Service{DB: roleStore{c: c}, Now: c.now}
	return svc.ResetNeed(ctx, r)
}

func (c *roleCatalog) seen() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, m := range c.measures {
		out = append(out, fmt.Sprintf("%s %d", m.Name, m.Mib))
	}
	return out
}

// ctlTest is a Magi with a placement controller: fake hosts that connect
// out through lib/revconn, a model catalog through HTTP, and a clock of
// the reports that the test moves.
type ctlTest struct {
	sys   *System
	mc    *magiapi.MagiClient
	admin context.Context
	// user is a person who is not an operator.
	user    context.Context
	ih      *InferenceHosts
	cat     *roleCatalog
	hosts   map[string]*engineHost
	mu      sync.Mutex
	now     time.Time
	notices []callNotice
}

func ctlEnv(t *testing.T, hosts map[string]*engineHost, cat *roleCatalog) *ctlTest {
	t.Helper()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := &ctlTest{cat: cat, hosts: hosts, now: time.UnixMilli(1_800_000_000_000)}
	cat.now = c.clock
	pool, key, _ := connectHosts(t, slices.Collect(maps.Keys(hosts)), func(name string, ver *authn.Verifier) http.Handler {
		rs := &rpc.Server{Verifier: ver, Log: quiet}
		rs.Register("InferenceService", inferenceapi.InferenceServiceOps(hosts[name]))
		return rpc.Mux(rs, nil)
	})
	c.ih = &InferenceHosts{Pool: pool, Key: key, Now: c.clock, place: &placer{Hold: 20 * time.Minute, Wait: 5 * time.Second, Poll: 5 * time.Millisecond}}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	ver := &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}
	tok, _ := iss.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{"models:measure"}}, time.Hour)
	cs := &rpc.Server{Verifier: ver, Log: quiet}
	cs.Register("ModelService", modelsapi.ModelServiceOps(cat))
	srv := httptest.NewServer(rpc.Mux(cs, nil))
	t.Cleanup(srv.Close)
	router := &ModelRouter{Catalog: modelsapi.NewModelClient(rpc.NewClient(srv.URL, rpc.StaticToken(tok))), Token: tokens.Static(tok),
		Keys: map[string]string{"inference": key}, Transport: pool.Transport(nil), Hosts: c.ih, Log: quiet}
	// A release controller for the lookup of the health.
	rel := &healthRelease{workloads: []releaseapi.Workload{{Name: "web", Kind: "service", Ready: true}}}
	sys, mc, as := adminEnv(t, Config{Admins: []string{"user:admin@example.local"}}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ReleaseService": releaseapi.ReleaseServiceOps(rel)})
	sys.InferenceHosts, sys.Router = c.ih, router
	c.sys, c.mc, c.admin, c.user = sys, mc, as("user:admin@example.local"), as("user:other@example.local")
	return c
}

func (c *ctlTest) clock() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// round moves the clock by d and runs one round of the controller.
func (c *ctlTest) round(d time.Duration) magiapi.AdminPlacement {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	c.sys.placeRound(context.Background(), func(_ context.Context, admin string, n callNotice) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.notices = append(c.notices, n)
		return nil
	})
	return c.sys.placing.view()
}

// loads gives the models of the loads of each host, by host name.
func (c *ctlTest) loads() string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(c.hosts)) {
		ls, _, _ := c.hosts[name].seen()
		var ms []string
		for _, l := range ls {
			ms = append(ms, l.Model)
		}
		out = append(out, name+": "+strings.Join(ms, ","))
	}
	return strings.Join(out, "; ")
}

// rolesText gives the state, the model, and the host of each role, in the
// order of the view.
func rolesText(p magiapi.AdminPlacement) string {
	var out []string
	for _, r := range p.Roles {
		out = append(out, fmt.Sprintf("%s(%d) %s %s@%s", r.Role, r.Importance, r.State, deref(r.Model), deref(r.Host)))
	}
	return strings.Join(out, "; ")
}

// ctlModel is a model of the inference hosts with no host; need 0: the
// catalog has no need.
func ctlModel(name string, need uint64) modelsapi.Model {
	m := modelsapi.Model{Name: name, Endpoint: modelsapi.Endpoint{Model: name, KeyRef: ptr("inference")}, Inference: &modelsapi.Inference{}, Enabled: true}
	if need > 0 {
		m.Inference.NeedMib = ptr(need)
	}
	return m
}

// The first placement loads the model of each role in the order of
// importance: decide, then the persona turn, then the note taker. A
// background role that the persona model serves gets no load of its own.
// A host gets one load at a time: no second load while an engine starts,
// or while a load of a request runs.
func TestPlacementControllerFirstPlacement(t *testing.T) {
	a := newEngineHost(24000, eng("gemma", "off", 9000), eng("dec", "off", 4000), eng("notes", "off", 6000))
	a.polls = 1000
	cat := newRoleCatalog(ctlModel("gemma", 9000), ctlModel("dec", 4000), ctlModel("notes", 6000)).
		role("librarian", "gemma").role("note-taker", "notes").role("persona-turn", "gemma").role("decide", "dec")
	c := ctlEnv(t, map[string]*engineHost{"a": a}, cat)
	p := c.round(0)
	if got := c.loads(); got != "a: dec" {
		t.Fatalf("first round: loads %s, want only the decision model", got)
	}
	if got := rolesText(p); got != "decide(100) loading dec@a; persona-turn(80) waiting gemma@a; note-taker(60) waiting notes@a; librarian(20) waiting gemma@a" {
		t.Fatalf("roles after the first round: %s", got)
	}
	if ls, _, _ := a.seen(); deref(ls[0].HoldSeconds) != 3600 {
		t.Fatalf("hold of the load: %d", deref(ls[0].HoldSeconds))
	}
	if len(p.Moves) != 1 || p.Moves[0].Role != "decide" || p.Moves[0].Reason != "first placement" || p.Moves[0].Error != nil || p.AtMs == nil {
		t.Fatalf("moves %+v", p.Moves)
	}
	// The engine starts: one load at a time.
	if c.round(time.Minute); c.loads() != "a: dec" {
		t.Fatalf("a second load while an engine starts: %s", c.loads())
	}
	a.set("dec", "ready")
	// A load of a request runs on the host: the controller waits.
	lock := c.ih.placer().hostLock("a")
	lock.Lock()
	p = c.round(time.Minute)
	lock.Unlock()
	if c.loads() != "a: dec" || !strings.Contains(rolesText(p), "persona-turn(80) waiting gemma@a") {
		t.Fatalf("a load while a load of a request runs: %s; %s", c.loads(), rolesText(p))
	}
	c.round(time.Minute)
	a.set("gemma", "ready")
	c.round(time.Minute)
	a.set("notes", "ready")
	p = c.round(time.Minute)
	if got := c.loads(); got != "a: dec,gemma,notes" {
		t.Fatalf("loads %s, want decide, then the persona turn, then the note taker", got)
	}
	if got := rolesText(p); got != "decide(100) ready dec@a; persona-turn(80) ready gemma@a; note-taker(60) ready notes@a; librarian(20) ready gemma@a" {
		t.Fatalf("roles at the end: %s", got)
	}
	if len(p.Moves) != 3 || p.Moves[0].Role != "note-taker" || p.Moves[2].Role != "decide" {
		t.Fatalf("moves, the newest first: %+v", p.Moves)
	}
	if len(p.Incidents) != 0 || len(c.notices) != 0 {
		t.Fatalf("incidents %+v, notices %+v", p.Incidents, c.notices)
	}
}

// A host leaves (no report for 2 minutes): its roles have no loaded model,
// which is an incident. The controller loads the models on the other host
// at once, one load at a time, and the incident records the repair. When
// each role has a loaded model, the incident ends. The first notice waits
// for the repair: the repair ends in repairWait, so the admin gets one low
// entry that tells the incident and the repair, and no high notice (dev,
// 2026-12-12: lab-nas left, the repair was ready 22 s later). The host
// comes back with the models loaded: the roles go back to their home host
// with no load.
func TestPlacementControllerHostLeavesAndComesBack(t *testing.T) {
	a := newEngineHost(48000, eng("dec", "ready", 4000), eng("gemma", "ready", 9000))
	b := newEngineHost(24000, eng("dec", "off", 4000), eng("gemma", "off", 9000))
	b.polls = 1000
	cat := newRoleCatalog(ctlModel("dec", 4000), ctlModel("gemma", 9000)).role("decide", "dec").role("persona-turn", "gemma")
	c := ctlEnv(t, map[string]*engineHost{"a": a, "b": b}, cat)
	if p := c.round(0); rolesText(p) != "decide(100) ready dec@a; persona-turn(80) ready gemma@a" {
		t.Fatalf("roles: %s", rolesText(p))
	}
	a.mu.Lock()
	a.down = true
	a.mu.Unlock()
	// A short break moves nothing.
	if p := c.round(time.Minute); c.loads() != "a: ; b: " || rolesText(p) != "decide(100) ready dec@a; persona-turn(80) ready gemma@a" {
		t.Fatalf("after one minute: loads %s, roles %s", c.loads(), rolesText(p))
	}
	p := c.round(61 * time.Second)
	if c.loads() != "a: ; b: dec" {
		t.Fatalf("loads %s, want the decision model on b first", c.loads())
	}
	if rolesText(p) != "decide(100) loading dec@b; persona-turn(80) waiting gemma@b" {
		t.Fatalf("roles: %s", rolesText(p))
	}
	if len(p.Moves) != 1 || p.Moves[0].Reason != "host a left: no report for 2 minutes" {
		t.Fatalf("moves %+v", p.Moves)
	}
	if len(p.Incidents) != 1 {
		t.Fatalf("incidents %+v", p.Incidents)
	}
	inc := p.Incidents[0]
	if inc.Subject != "inference/a" || inc.EndedMs != nil || !strings.Contains(inc.Message, "Roles with no loaded model: decide, persona-turn") ||
		strings.Join(inc.Repair, "|") != "load dec on b for decide" {
		t.Fatalf("incident %+v", inc)
	}
	if len(c.notices) != 0 {
		t.Fatalf("a notice while the repair runs: %+v", c.notices)
	}
	b.set("dec", "ready")
	p = c.round(time.Minute)
	if c.loads() != "a: ; b: dec,gemma" || p.Moves[0].Reason != "host a left: no report for 2 minutes" {
		t.Fatalf("loads %s, moves %+v", c.loads(), p.Moves)
	}
	if len(c.notices) != 0 {
		t.Fatalf("a notice while the repair runs: %+v", c.notices)
	}
	b.set("gemma", "ready")
	p = c.round(time.Minute)
	inc = p.Incidents[0]
	if inc.EndedMs == nil || strings.Join(inc.Repair, "|") != "load dec on b for decide|load gemma on b for persona-turn" {
		t.Fatalf("incident after the repair %+v", inc)
	}
	if len(c.notices) != 1 || c.notices[0].urgency != "low" || c.notices[0].title != "Magi repaired a part of itself" ||
		!strings.Contains(c.notices[0].text, "Inference host a left (no report for 2 minutes)") ||
		!strings.Contains(c.notices[0].text, "Repair: load dec on b for decide; load gemma on b for persona-turn.") ||
		!strings.HasSuffix(c.notices[0].key, "/user:admin@example.local") {
		t.Fatalf("notices %+v", c.notices)
	}
	// The host comes back with its models loaded: the roles go back to it
	// with no load, and the moves record it.
	a.mu.Lock()
	a.down = false
	a.mu.Unlock()
	for range 3 {
		p = c.round(time.Minute)
	}
	if c.loads() != "a: ; b: dec,gemma" || rolesText(p) != "decide(100) ready dec@a; persona-turn(80) ready gemma@a" || len(p.Moves) != 4 {
		t.Fatalf("after the return of a: loads %s, roles %s, moves %d", c.loads(), rolesText(p), len(p.Moves))
	}
	for _, mv := range p.Moves[:2] {
		if mv.Host != "a" || mv.Reason != "back to its host a after the repair" || mv.Error != nil {
			t.Fatalf("moves %+v", p.Moves)
		}
	}
	if len(p.Incidents) != 1 || len(c.notices) != 1 {
		t.Fatalf("incidents %+v, notices %d", p.Incidents, len(c.notices))
	}
}

// A repair that fails, or that does not end in repairWait, is a loss: the
// first notice has the loss class of the incident. A role with the class
// "page" pages at once, here with a repair that failed.
func TestPlacementControllerLossAfterTheRepair(t *testing.T) {
	// leave lets host a leave, and runs the rounds until the incident opens.
	leave := func(c *ctlTest, a *engineHost) magiapi.AdminPlacement {
		t.Helper()
		if p := c.round(0); rolesText(p) != "decide(100) ready dec@a" {
			t.Fatalf("roles: %s", rolesText(p))
		}
		a.setDown(true)
		c.round(time.Minute)
		p := c.round(61 * time.Second)
		if len(p.Incidents) != 1 || p.Incidents[0].Subject != "inference/a" {
			t.Fatalf("incidents %+v", p.Incidents)
		}
		return p
	}

	// The load of the repair fails: the page goes at once.
	withLossClass(t, "role/decide", "page")
	a := newEngineHost(24000, eng("dec", "ready", 4000))
	b := newEngineHost(24000, eng("dec", "off", 4000))
	b.fail = "disk full on /models"
	c := ctlEnv(t, map[string]*engineHost{"a": a, "b": b}, newRoleCatalog(ctlModel("dec", 4000)).role("decide", "dec"))
	leave(c, a)
	if len(c.notices) != 1 || c.notices[0].urgency != "page" || c.notices[0].title != "A part of Magi is not healthy" ||
		!strings.Contains(c.notices[0].text, "Repair: load dec on b for decide failed: ") {
		t.Fatalf("notices after a failed repair: %+v", c.notices)
	}

	// The load of the repair does not end in repairWait: the notice has the
	// class of the role when the wait ends. The end of the incident is a low
	// entry.
	delete(lossClasses, "role/decide")
	a = newEngineHost(24000, eng("dec", "ready", 4000))
	b = newEngineHost(24000, eng("dec", "off", 4000))
	b.polls = 1000
	c = ctlEnv(t, map[string]*engineHost{"a": a, "b": b}, newRoleCatalog(ctlModel("dec", 4000)).role("decide", "dec"))
	if p := leave(c, a); rolesText(p) != "decide(100) loading dec@b" || len(c.notices) != 0 {
		t.Fatalf("roles %s, notices %+v", rolesText(p), c.notices)
	}
	if c.round(repairWait - time.Second); len(c.notices) != 0 {
		t.Fatalf("a notice before the end of the wait: %+v", c.notices)
	}
	c.round(time.Second)
	if len(c.notices) != 1 || c.notices[0].urgency != "high" || !strings.Contains(c.notices[0].text, "Repair: load dec on b for decide.") {
		t.Fatalf("notices at the end of the wait: %+v", c.notices)
	}
	b.set("dec", "ready")
	c.round(time.Minute)
	if len(c.notices) != 2 || c.notices[1].urgency != "low" || c.notices[1].title != "A part of Magi is healthy again" {
		t.Fatalf("notices after the end: %+v", c.notices)
	}
}

// A "high" loss sends its notice only when it lasted repairWait, with a
// repair or with none. A loss that ends before is one low entry. A "page"
// goes at once, also while a repair runs.
func TestPlacementControllerShortLossIsAnEntry(t *testing.T) {
	// The host leaves, and no other host can load its model: no repair.
	// The host comes back 2 minutes later: one low entry, no high notice.
	a := newEngineHost(24000, eng("dec", "ready", 4000))
	c := ctlEnv(t, map[string]*engineHost{"a": a}, newRoleCatalog(ctlModel("dec", 4000)).role("decide", "dec"))
	c.round(0)
	a.setDown(true)
	c.round(time.Minute)
	if p := c.round(61 * time.Second); len(p.Incidents) != 1 || len(p.Incidents[0].Repair) != 0 || len(c.notices) != 0 {
		t.Fatalf("incidents %+v, notices %+v", p.Incidents, c.notices)
	}
	c.round(time.Minute)
	a.setDown(false)
	if p := c.round(time.Minute); len(p.Incidents) != 1 || p.Incidents[0].EndedMs == nil || *p.Incidents[0].EndedMs-p.Incidents[0].SinceMs != 120_000 {
		t.Fatalf("incidents %+v", p.Incidents)
	}
	if len(c.notices) != 1 || c.notices[0].urgency != "low" || c.notices[0].title != "A part of Magi was lost for a short time" ||
		!strings.Contains(c.notices[0].text, "The incident: Inference host a left (no report for 2 minutes).") ||
		!strings.Contains(c.notices[0].text, "Repair: none.") || !strings.Contains(c.notices[0].text, "It lasted from ") {
		t.Fatalf("notices after a short loss: %+v", c.notices)
	}
	if c.round(repairWait); len(c.notices) != 1 {
		t.Fatalf("notices after the entry: %+v", c.notices)
	}

	// The host stays away: one high notice when the loss lasted repairWait,
	// none before.
	a = newEngineHost(24000, eng("dec", "ready", 4000))
	c = ctlEnv(t, map[string]*engineHost{"a": a}, newRoleCatalog(ctlModel("dec", 4000)).role("decide", "dec"))
	c.round(0)
	a.setDown(true)
	c.round(time.Minute)
	c.round(61 * time.Second)
	if c.round(repairWait - time.Second); len(c.notices) != 0 {
		t.Fatalf("a notice before repairWait: %+v", c.notices)
	}
	c.round(time.Second)
	if len(c.notices) != 1 || c.notices[0].urgency != "high" || c.notices[0].title != "A part of Magi is not healthy" ||
		!strings.Contains(c.notices[0].text, "Repair: none yet.") {
		t.Fatalf("notices at repairWait: %+v", c.notices)
	}
	if c.round(time.Minute); len(c.notices) != 1 {
		t.Fatalf("a second notice: %+v", c.notices)
	}

	// A role with the class "page": the page goes at once, also while the
	// load of the repair runs.
	withLossClass(t, "role/decide", "page")
	a = newEngineHost(24000, eng("dec", "ready", 4000))
	b := newEngineHost(24000, eng("dec", "off", 4000))
	b.polls = 1000
	c = ctlEnv(t, map[string]*engineHost{"a": a, "b": b}, newRoleCatalog(ctlModel("dec", 4000)).role("decide", "dec"))
	c.round(0)
	a.setDown(true)
	c.round(time.Minute)
	p := c.round(61 * time.Second)
	if rolesText(p) != "decide(100) loading dec@b" || len(c.notices) != 1 || c.notices[0].urgency != "page" ||
		!strings.Contains(c.notices[0].text, "Repair: load dec on b for decide.") {
		t.Fatalf("roles %s, notices %+v", rolesText(p), c.notices)
	}
}

// Dev, 2026-12-12: the inference host lab-nas left, and the only other
// host was busy with a compile of its owner. No repair was possible at the
// start of the incident. One minute later the host was free, the
// controller loaded the model there, and the role was ready again. The
// admin gets one low entry that tells the incident and the repair, and no
// high notice.
func TestPlacementControllerRepairAfterABusyHost(t *testing.T) {
	nas := newEngineHost(24000, eng("dec", "ready", 4000))
	studio := newEngineHost(24000, eng("dec", "off", 4000))
	studio.busy = "process cc1plus"
	studio.polls = 1000
	c := ctlEnv(t, map[string]*engineHost{"lab-nas": nas, "studio": studio}, newRoleCatalog(ctlModel("dec", 4000)).role("decide", "dec"))
	if p := c.round(0); rolesText(p) != "decide(100) ready dec@lab-nas" {
		t.Fatalf("roles: %s", rolesText(p))
	}
	nas.setDown(true)
	c.round(time.Minute)
	p := c.round(61 * time.Second)
	if c.loads() != "lab-nas: ; studio: " || len(p.Incidents) != 1 || len(p.Incidents[0].Repair) != 0 || len(c.notices) != 0 {
		t.Fatalf("loads %s, incidents %+v, notices %+v", c.loads(), p.Incidents, c.notices)
	}
	studio.mu.Lock()
	studio.busy = ""
	studio.mu.Unlock()
	if p = c.round(time.Minute); c.loads() != "lab-nas: ; studio: dec" || len(c.notices) != 0 {
		t.Fatalf("loads %s, notices %+v", c.loads(), c.notices)
	}
	studio.set("dec", "ready")
	if p = c.round(time.Minute); p.Incidents[0].EndedMs == nil {
		t.Fatalf("incidents %+v", p.Incidents)
	}
	if len(c.notices) != 1 || c.notices[0].urgency != "low" || c.notices[0].title != "Magi repaired a part of itself" ||
		!strings.Contains(c.notices[0].text, "The incident: Inference host lab-nas left") ||
		!strings.Contains(c.notices[0].text, "Repair: load dec on studio for decide.") {
		t.Fatalf("notices %+v", c.notices)
	}
	for range 6 {
		c.round(time.Minute)
	}
	if len(c.notices) != 1 {
		t.Fatalf("notices after the entry: %+v", c.notices)
	}
}

// A host that is busy with the work of its owner gets no load, and its
// loaded models do not serve a role: the controller loads the model on a
// different host, and the move tells why.
func TestPlacementControllerSkipsABusyHost(t *testing.T) {
	a := newEngineHost(24000, eng("dec", "off", 4000))
	b := newEngineHost(24000, eng("dec", "off", 4000))
	a.busy = "process vrserver"
	cat := newRoleCatalog(ctlModel("dec", 4000)).role("decide", "dec")
	c := ctlEnv(t, map[string]*engineHost{"a": a, "b": b}, cat)
	if p := c.round(0); c.loads() != "a: ; b: dec" || rolesText(p) != "decide(100) loading dec@b" {
		t.Fatalf("loads %s, roles %s", c.loads(), rolesText(p))
	}
	// Now b is busy with dec ready, and a is free.
	a.mu.Lock()
	a.busy = ""
	a.mu.Unlock()
	b.mu.Lock()
	b.busy = "CPU load is 0.95 per CPU"
	b.mu.Unlock()
	p := c.round(time.Minute)
	if c.loads() != "a: dec; b: dec" || rolesText(p) != "decide(100) loading dec@a" {
		t.Fatalf("loads %s, roles %s", c.loads(), rolesText(p))
	}
	if p.Moves[0].Reason != "host b is busy with the work of its owner" {
		t.Fatalf("move %+v", p.Moves[0])
	}
}

// The incident of 2026-12-08: the owner of the host of an agent plays a
// game. The host is busy, and it still serves its agent: the roles of the
// agent keep it, and get no load on a different host. The busy host gets
// no load of a GPU model, and its ready engine serves no role: decide
// moves to the other host.
func TestPlacementControllerBusyHostKeepsItsAgent(t *testing.T) {
	studio := newEngineHost(48000, eng("dec", "off", 4000))
	studio.agents = []string{"claude-opus-5-5"}
	tower := newEngineHost(24000, eng("dec", "off", 4000), eng("qwen", "off", 14000))
	agent := ctlModel("claude-opus-5-5-cli", 0)
	agent.Endpoint.Model, agent.Tags, agent.Inference.Host = "claude-opus-5-5", []string{"agent"}, ptr("studio")
	cat := newRoleCatalog(agent, ctlModel("dec", 4000), ctlModel("qwen", 14000)).
		role("decide", "dec").role("persona-turn", "claude-opus-5-5-cli", "qwen").role("note-taker", "claude-opus-5-5-cli", "qwen")
	c := ctlEnv(t, map[string]*engineHost{"studio": studio, "tower": tower}, cat)
	agentRoles := "persona-turn(80) ready claude-opus-5-5-cli@studio; note-taker(60) ready claude-opus-5-5-cli@studio"
	if p := c.round(0); c.loads() != "studio: dec; tower: " || rolesText(p) != "decide(100) loading dec@studio; "+agentRoles {
		t.Fatalf("before the game: loads %s, roles %s", c.loads(), rolesText(p))
	}
	studio.mu.Lock()
	studio.busy = "GPU use is 100%"
	studio.mu.Unlock()
	p := c.round(time.Minute)
	if c.loads() != "studio: dec; tower: dec" || rolesText(p) != "decide(100) loading dec@tower; "+agentRoles {
		t.Fatalf("busy: loads %s, roles %s", c.loads(), rolesText(p))
	}
	if len(p.Moves) != 2 || p.Moves[0].Role != "decide" || p.Moves[0].Host != "tower" || p.Moves[0].Reason != "host studio is busy with the work of its owner" {
		t.Fatalf("moves %+v", p.Moves)
	}
	// The game goes on: nothing moves.
	if p = c.round(time.Minute); c.loads() != "studio: dec; tower: dec" || rolesText(p) != "decide(100) ready dec@tower; "+agentRoles || len(p.Moves) != 2 {
		t.Fatalf("still busy: loads %s, roles %s, moves %+v", c.loads(), rolesText(p), p.Moves)
	}
}

// The memory that a more important role needs is not room for a less
// important one: a load that waits for the host keeps its memory, and an
// idle engine of a role of the same or more importance never stops for
// a load. A more important role makes the host stop the idle engine of a
// less important one.
func TestPlacementControllerImportanceOfTheMemory(t *testing.T) {
	// A load runs on a: decide waits for it, and its memory is not room
	// for the note taker.
	a := newEngineHost(24000, eng("chat", "starting", 0), eng("dec", "off", 14000), eng("notes", "off", 12000))
	cat := newRoleCatalog(ctlModel("chat", 1000), ctlModel("dec", 14000), ctlModel("notes", 12000)).
		role("persona-turn", "chat").role("decide", "dec").role("note-taker", "notes")
	c := ctlEnv(t, map[string]*engineHost{"a": a}, cat)
	p := c.round(0)
	if c.loads() != "a: " {
		t.Fatalf("loads %s while a load runs", c.loads())
	}
	if got := rolesText(p); got != "decide(100) waiting dec@a; persona-turn(80) loading chat@a; note-taker(60) none @" {
		t.Fatalf("roles: %s", got)
	}
	if r := p.Roles[2]; !strings.Contains(deref(r.Reason), "notes: a: 10000 MiB free of 12000 MiB") {
		t.Fatalf("reason of the note taker: %q", deref(r.Reason))
	}
	a.set("chat", "ready")
	if p = c.round(time.Minute); c.loads() != "a: dec" || rolesText(p) != "decide(100) loading dec@a; persona-turn(80) ready chat@a; note-taker(60) none @" {
		t.Fatalf("loads %s, roles %s", c.loads(), rolesText(p))
	}

	// The idle engine of decide does not stop for the note taker.
	h := newEngineHost(24000, eng("big", "ready", 4000), eng("dec", "ready", 12000), eng("notes", "off", 12000))
	cat = newRoleCatalog(ctlModel("big", 4000), ctlModel("dec", 12000), ctlModel("notes", 12000)).
		role("decide", "dec").role("note-taker", "notes")
	c = ctlEnv(t, map[string]*engineHost{"h": h}, cat)
	p = c.round(0)
	if c.loads() != "h: " || !strings.Contains(deref(p.Roles[1].Reason), "dec serves a role of the same or more importance") {
		t.Fatalf("loads %s, roles %s, reason %q", c.loads(), rolesText(p), deref(p.Roles[1].Reason))
	}

	// The idle engine of the note taker stops for decide.
	h = newEngineHost(24000, eng("big", "ready", 4000), eng("notes", "ready", 12000), eng("dec", "off", 12000))
	cat = newRoleCatalog(ctlModel("big", 4000), ctlModel("dec", 12000), ctlModel("notes", 12000)).
		role("decide", "dec").role("note-taker", "notes")
	c = ctlEnv(t, map[string]*engineHost{"h": h}, cat)
	p = c.round(0)
	if c.loads() != "h: dec" || p.Moves[0].Reason != "first placement; the host stops idle engines of less important roles" {
		t.Fatalf("loads %s, moves %+v", c.loads(), p.Moves)
	}
	if p = c.round(time.Minute); rolesText(p) != "decide(100) ready dec@h; note-taker(60) none @" || c.loads() != "h: dec" {
		t.Fatalf("after the stop: loads %s, roles %s", c.loads(), rolesText(p))
	}
}

// The controller does not stop an engine that served a request in the
// hold of a request load (20 minutes) to make room for a role: else the
// role and a code change that runs take the GPU from each other. After
// the hold, the controller stops it. The engine of the request is the
// first engine of the host.
func TestPlacementControllerKeepsTheEngineOfARecentRequest(t *testing.T) {
	a := newEngineHost(24000, eng("coder", "ready", 20000), eng("notes", "off", 12000))
	cat := newRoleCatalog(ctlModel("coder", 20000), ctlModel("notes", 12000)).role("note-taker", "notes")
	c := ctlEnv(t, map[string]*engineHost{"a": a}, cat)
	_, done, err := c.ih.route(context.Background(), *placedOf(cat.models["coder"]), true)
	if err != nil {
		t.Fatal(err)
	}
	done(200)
	p := c.round(5 * time.Minute)
	if c.loads() != "a: " || rolesText(p) != "note-taker(60) none @" ||
		!strings.Contains(deref(p.Roles[0].Reason), "notes: a: 4000 MiB free of 12000 MiB, and coder served a request in the hold of a request load") {
		t.Fatalf("5 minutes after the request: loads %s, roles %s, reason %q", c.loads(), rolesText(p), deref(p.Roles[0].Reason))
	}
	if p = c.round(15 * time.Minute); c.loads() != "a: notes" || rolesText(p) != "note-taker(60) loading notes@a" || a.engines[0].State != "off" {
		t.Fatalf("20 minutes after the request: loads %s, roles %s, engines %+v", c.loads(), rolesText(p), a.engines)
	}
}

// Magi learns the GPU memory need of a model from the measure of a ready
// engine (measure), and it sends none for a need that an operator set by
// hand. A model with no need yet gets its first placement only on an
// empty GPU with room for its model file and a margin. The admin view
// shows the placement and the needs, through the generated client.
func TestPlacementControllerNeeds(t *testing.T) {
	a := newEngineHost(48000, eng("gemma", "ready", 9000), eng("qwen", "ready", 22000))
	a.engines[0].UsedMib, a.engines[1].UsedMib = ptr(uint64(8800)), ptr(uint64(21000))
	// fresh has no need: b runs an engine, c has an empty GPU that is too
	// small, d has an empty GPU with room.
	b := newEngineHost(24000, eng("other", "ready", 3000), eng("fresh", "off", 0))
	cc := newEngineHost(8000, eng("fresh", "off", 0))
	d := newEngineHost(16000, eng("fresh", "off", 0))
	fresh := ctlModel("fresh", 0)
	sha := strings.Repeat("ab", 32)
	fresh.Inference.File = &modelsapi.FileRef{Artifact: "sha256:" + sha, Sha256: sha, Size: 7 << 30}
	cat := newRoleCatalog(ctlModel("gemma", 0), ctlModel("qwen", 23000), fresh, ctlModel("other", 3000)).
		role("persona-turn", "gemma").role("step.code-change.work", "qwen").role("thing-notes", "fresh")
	c := ctlEnv(t, map[string]*engineHost{"a": a, "b": b, "c": cc, "d": d}, cat)
	p := c.round(0)
	if got := strings.Join(c.cat.seen(), "|"); got != "gemma 8800" {
		t.Fatalf("measures %q, want only the model with no need set by hand", got)
	}
	if c.loads() != "a: ; b: ; c: ; d: fresh" {
		t.Fatalf("loads %s, want fresh on the empty GPU with room", c.loads())
	}
	if ls, _, _ := d.seen(); ls[0].File == nil || ls[0].File.Sha256 != sha {
		t.Fatalf("the load has no model file: %+v", ls)
	}
	// The same measure again is not news; a higher one is.
	c.round(time.Minute)
	a.mu.Lock()
	a.engines[0].UsedMib = ptr(uint64(9100))
	a.mu.Unlock()
	c.round(time.Minute)
	if got := strings.Join(c.cat.seen(), "|"); got != "gemma 8800|gemma 9100" {
		t.Fatalf("measures %q", got)
	}
	r, err := c.mc.AdminInferenceHosts(c.admin, magiapi.AdminInferenceHostsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	needs := map[string]string{}
	for _, m := range r.Models {
		needs[m.Name] = fmt.Sprintf("%d %v", deref(m.NeedMib), deref(m.NeedMeasured))
	}
	if needs["gemma"] != "9612 true" || needs["qwen"] != "23000 false" || needs["fresh"] != "0 false" {
		t.Fatalf("needs %v", needs)
	}
	p = r.Placement
	if p.AtMs == nil || rolesText(p) != "persona-turn(80) ready gemma@a; step.code-change.work(20) ready qwen@a; thing-notes(20) ready fresh@d" {
		t.Fatalf("placement of the admin view: %s", rolesText(p))
	}
	if len(p.Moves) != 1 || p.Moves[0].Host != "d" || p.Moves[0].Model != "fresh" || p.Moves[0].Role != "thing-notes" {
		t.Fatalf("moves %+v", p.Moves)
	}
}

// A token with no models:measure: the catalog refuses each measure. The
// log tells it one time, not one time for each model in each round.
func TestPlacementControllerMeasureDenied(t *testing.T) {
	a := newEngineHost(48000, eng("gemma", "ready", 9000), eng("qwen", "ready", 22000))
	a.engines[0].UsedMib, a.engines[1].UsedMib = ptr(uint64(8800)), ptr(uint64(21000))
	cat := newRoleCatalog(ctlModel("gemma", 0), ctlModel("qwen", 0)).role("persona-turn", "gemma")
	cat.deny = true
	c := ctlEnv(t, map[string]*engineHost{"a": a}, cat)
	var log strings.Builder
	var mu sync.Mutex
	c.sys.Log = slog.New(slog.NewTextHandler(lockedWriter{&mu, &log}, nil))
	c.round(0)
	c.round(time.Minute)
	if got := strings.Join(c.cat.seen(), "|"); got != "gemma 8800|gemma 8800" {
		t.Fatalf("measures %q, want one for each round", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if n := strings.Count(log.String(), "the catalog refuses the measures"); n != 1 {
		t.Fatalf("%d warnings about the scope in the log:\n%s", n, log.String())
	}
}

// Magi sends a measure only when it changes the catalog (the models
// server): a higher one at once, the same one after a day, a lower one
// after the window of 7 days. A measure that the catalog refused (its
// clock is behind) goes again after a day, not in each round.
func TestPlacementControllerMeasureRounds(t *testing.T) {
	a := newEngineHost(48000, eng("gemma", "ready", 9000))
	cat := newRoleCatalog(ctlModel("gemma", 0)).role("persona-turn", "gemma")
	c := ctlEnv(t, map[string]*engineHost{"a": a}, cat)
	steps := []struct {
		what           string
		after          time.Duration
		mib            uint64
		skew           time.Duration
		measures, puts int
	}{
		{"the first measure", 0, 8800, 0, 1, 1},
		{"the same measure", time.Minute, 8800, 0, 1, 1},
		{"a lower measure in the window", time.Minute, 8000, 0, 1, 1},
		{"a lower measure after a day", 25 * time.Hour, 8000, 0, 1, 1},
		{"a lower measure after 3 days", 48 * time.Hour, 8000, 0, 1, 1},
		{"the same measure after 3 days", time.Minute, 8800, 0, 2, 2},
		{"the same measure again", time.Minute, 8800, 0, 2, 2},
		{"a lower measure a minute before the end of the window", 7*24*time.Hour - 2*time.Minute, 8000, 0, 2, 2},
		{"a lower measure at the end of the window", time.Minute, 8000, 0, 3, 3},
		{"the lower measure again", time.Minute, 8000, 0, 3, 3},
		{"a higher measure", time.Minute, 9100, 0, 4, 4},
		{"the clock of the catalog is behind: it refuses", 7 * 24 * time.Hour, 8000, time.Hour, 5, 4},
		{"the refused measure in the next round", time.Minute, 8000, time.Hour, 5, 4},
		{"the refused measure after 2 hours", 2 * time.Hour, 8000, time.Hour, 5, 4},
		{"the refused measure after a day", 22 * time.Hour, 8000, time.Hour, 6, 5},
		{"the same measure in the next round", time.Minute, 8000, time.Hour, 6, 5},
	}
	for _, st := range steps {
		a.mu.Lock()
		a.engines[0].UsedMib = ptr(st.mib)
		a.mu.Unlock()
		cat.mu.Lock()
		cat.skew = st.skew
		cat.mu.Unlock()
		c.round(st.after)
		cat.mu.Lock()
		measures, puts := len(cat.measures), cat.puts
		cat.mu.Unlock()
		if measures != st.measures || puts != st.puts {
			t.Fatalf("%s: %d measures, %d changed the catalog; want %d, %d", st.what, measures, puts, st.measures, st.puts)
		}
	}
	if got := strings.Join(cat.seen(), "|"); got != "gemma 8800|gemma 8800|gemma 8000|gemma 9100|gemma 8000|gemma 8000" {
		t.Fatalf("measures %q", got)
	}
	cat.mu.Lock()
	defer cat.mu.Unlock()
	if in := cat.models["gemma"].Inference; deref(in.NeedMib) != 8512 || in.NeedMeasured.Mib != 8000 {
		t.Fatalf("need of the catalog %d, measure %+v", deref(in.NeedMib), in.NeedMeasured)
	}
}

// A gpu_used measure (the used memory of the GPU) can hold the memory of
// other work: Magi sends it only when the need that the catalog makes of
// it (the measure and 512 MiB) is at most 25% above the need of the
// catalog, and the log tells a larger jump one time. A per-process
// measure has no limit. An operator resets a wrong need through the
// generated client (admin-reset-need), and then the measure of a new
// engine start sets the need again, also a lower one in the window.
func TestPlacementControllerGPUUsedJump(t *testing.T) {
	a := newEngineHost(48000, eng("gemma", "ready", 8000))
	gemma := ctlModel("gemma", 8000)
	gemma.Inference.NeedMeasured = &modelsapi.NeedMeasure{Mib: 7488, AtMs: 1_800_000_000_000}
	cat := newRoleCatalog(gemma, ctlModel("qwen", 23000)).role("persona-turn", "gemma")
	c := ctlEnv(t, map[string]*engineHost{"a": a}, cat)
	var log strings.Builder
	var mu sync.Mutex
	c.sys.Log = slog.New(slog.NewTextHandler(lockedWriter{&mu, &log}, nil))
	// The host measures the engine after its start.
	measure := func(mib uint64, by string) {
		a.mu.Lock()
		e := &a.engines[0]
		e.UsedMib, e.UsedMeasure, e.MeasuredMs = ptr(mib), ptr(by), ptr(deref(e.StartedMs)+60_000)
		a.mu.Unlock()
	}
	needOf := func() string {
		cat.mu.Lock()
		defer cat.mu.Unlock()
		in := cat.models["gemma"].Inference
		if in.NeedMeasured == nil {
			return fmt.Sprintf("%d", deref(in.NeedMib))
		}
		return fmt.Sprintf("%d (measured %d)", deref(in.NeedMib), in.NeedMeasured.Mib)
	}
	jumps := func() int {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(log.String(), "a gpu_used measure is too far above the need")
	}
	// The need is 8000 MiB: the limit of the new need is 10000 MiB, a
	// measure of 9488 MiB.
	measure(9489, "gpu_used")
	c.round(time.Minute)
	c.round(time.Minute)
	if got := c.cat.seen(); len(got) != 0 || needOf() != "8000 (measured 7488)" {
		t.Fatalf("measures %q, need %s; want no measure above the limit", got, needOf())
	}
	if n := jumps(); n != 1 {
		t.Fatalf("%d warnings about the jump, want 1:\n%s", n, log.String())
	}
	mu.Lock()
	logged := strings.Contains(log.String(), "model=gemma mib=9489 need_mib=8000 limit_pct=25")
	mu.Unlock()
	if !logged {
		t.Fatalf("the warning does not tell the measure and the need:\n%s", log.String())
	}
	measure(9488, "gpu_used")
	c.round(time.Minute)
	if got := strings.Join(c.cat.seen(), "|"); got != "gemma 9488" || needOf() != "10000 (measured 9488)" {
		t.Fatalf("measures %q, need %s; want the measure at the limit", got, needOf())
	}
	// A per-process measure is the memory of the engine: no limit.
	measure(20000, "process")
	c.round(time.Minute)
	if got := strings.Join(c.cat.seen(), "|"); got != "gemma 9488|gemma 20000" || needOf() != "20512 (measured 20000)" {
		t.Fatalf("measures %q, need %s; want the per-process measure", got, needOf())
	}
	// A correct measure is lower: in the window, the wrong need stays.
	measure(9000, "gpu_used")
	c.round(time.Minute)
	if got := len(c.cat.seen()); got != 2 || needOf() != "20512 (measured 20000)" {
		t.Fatalf("%d measures, need %s; want no change in the window", got, needOf())
	}
	// Only an operator resets the need.
	if _, err := c.mc.AdminResetNeed(c.user, magiapi.AdminResetNeedRequest{Name: "gemma"}); rpc.CodeOf(err) != 403 {
		t.Fatalf("reset of a person who is not an operator: %v, want 403", err)
	}
	res, err := c.mc.AdminResetNeed(c.admin, magiapi.AdminResetNeedRequest{Name: "gemma"})
	if err != nil || res.Name != "gemma" || deref(res.WasMib) != 20000 || needOf() != "0" {
		t.Fatalf("reset = %+v, %v; need %s", res, err, needOf())
	}
	a.mu.Lock()
	a.engines[0].StartedMs = ptr(uint64(1_800_000_600_000))
	a.mu.Unlock()
	measure(9000, "gpu_used")
	c.round(time.Minute)
	if got := strings.Join(c.cat.seen(), "|"); got != "gemma 9488|gemma 20000|gemma 9000" || needOf() != "9512 (measured 9000)" {
		t.Fatalf("measures %q, need %s; want the measure after the reset", got, needOf())
	}
	// A need that an operator set by hand: the error of the catalog.
	if _, err := c.mc.AdminResetNeed(c.admin, magiapi.AdminResetNeedRequest{Name: "qwen"}); rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), "an operator set the need of model qwen by hand (23000 MiB)") {
		t.Fatalf("reset of a need set by hand: %v, want 400", err)
	}
	if _, err := c.mc.AdminResetNeed(c.admin, magiapi.AdminResetNeedRequest{}); rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), "name is required") {
		t.Fatalf("reset with no name: %v, want 400", err)
	}
}

// A reset holds while the engine with the wrong gpu_used measure still
// runs: Magi does not send the gpu_used measure of an engine that was
// ready before the reset, through Magi (admin-reset-need) or through the
// catalog (reset_need, as tools/models.py), and waits for a new engine
// start. A new start that the host reports with the measure of the
// earlier start (measured_ms before started_ms) does not send it. A
// per-process measure of that engine goes as before.
func TestPlacementControllerResetHoldsForRunningEngine(t *testing.T) {
	a := newEngineHost(48000, eng("gemma", "ready", 0))
	cat := newRoleCatalog(ctlModel("gemma", 0)).role("persona-turn", "gemma")
	c := ctlEnv(t, map[string]*engineHost{"a": a}, cat)
	// The host measures the engine one minute after its start.
	engine := func(startedMs, mib uint64, by string) {
		a.mu.Lock()
		e := &a.engines[0]
		e.StartedMs, e.UsedMib, e.UsedMeasure, e.MeasuredMs = ptr(startedMs), ptr(mib), ptr(by), ptr(startedMs+60_000)
		a.mu.Unlock()
	}
	needOf := func() string {
		cat.mu.Lock()
		defer cat.mu.Unlock()
		in := cat.models["gemma"].Inference
		if in.NeedMeasured == nil {
			return fmt.Sprintf("%d", deref(in.NeedMib))
		}
		return fmt.Sprintf("%d (measured %d)", deref(in.NeedMib), in.NeedMeasured.Mib)
	}
	// With no need in the catalog, a gpu_used measure has no limit. Other
	// work was in it: it is too high.
	engine(1_799_999_000_000, 20000, "gpu_used")
	c.round(time.Minute)
	if got := strings.Join(c.cat.seen(), "|"); got != "gemma 20000" || needOf() != "20512 (measured 20000)" {
		t.Fatalf("measures %q, need %s", got, needOf())
	}
	res, err := c.mc.AdminResetNeed(c.admin, magiapi.AdminResetNeedRequest{Name: "gemma"})
	if err != nil || deref(res.WasMib) != 20000 || needOf() != "0" {
		t.Fatalf("reset = %+v, %v; need %s", res, err, needOf())
	}
	// The engine still runs with its measure of 20000 MiB.
	c.round(time.Minute)
	c.round(time.Minute)
	if got := strings.Join(c.cat.seen(), "|"); got != "gemma 20000" || needOf() != "0" {
		t.Fatalf("measures %q, need %s; want no measure of the engine that was ready before the reset", got, needOf())
	}
	// The host leaves, and comes back with the same engine.
	a.mu.Lock()
	a.down = true
	a.mu.Unlock()
	c.round(3 * time.Minute)
	a.mu.Lock()
	a.down = false
	a.mu.Unlock()
	c.round(time.Minute)
	if got := strings.Join(c.cat.seen(), "|"); got != "gemma 20000" || needOf() != "0" {
		t.Fatalf("measures %q, need %s; want no measure of the engine after its host came back", got, needOf())
	}
	// An idle stop and a new start of the engine. Until the new start takes
	// its own measure, the host reports the wrong measure of the earlier
	// start: it does not go.
	a.mu.Lock()
	a.engines[0].StartedMs = ptr(uint64(1_800_000_200_000))
	a.mu.Unlock()
	c.round(time.Minute)
	c.round(time.Minute)
	if got := strings.Join(c.cat.seen(), "|"); got != "gemma 20000" || needOf() != "0" {
		t.Fatalf("measures %q, need %s; want no measure of the earlier start after a restart", got, needOf())
	}
	// The new start takes its gpu_used measure: it sets the need.
	engine(1_800_000_200_000, 9000, "gpu_used")
	c.round(time.Minute)
	if got := strings.Join(c.cat.seen(), "|"); got != "gemma 20000|gemma 9000" || needOf() != "9512 (measured 9000)" {
		t.Fatalf("measures %q, need %s; want the measure of the new start", got, needOf())
	}
	// A reset through the catalog, not through Magi, holds too.
	if _, err := c.sys.Router.Catalog.ResetNeed(context.Background(), modelsapi.ResetNeedRequest{Name: "gemma"}); err != nil {
		t.Fatal(err)
	}
	c.round(time.Minute)
	if got := strings.Join(c.cat.seen(), "|"); got != "gemma 20000|gemma 9000" || needOf() != "0" {
		t.Fatalf("measures %q, need %s; want no measure after the reset of the catalog", got, needOf())
	}
	// A per-process measure is the memory of the engine: it goes.
	engine(1_800_000_200_000, 8800, "process")
	c.round(time.Minute)
	if got := strings.Join(c.cat.seen(), "|"); got != "gemma 20000|gemma 9000|gemma 8800" || needOf() != "9312 (measured 8800)" {
		t.Fatalf("measures %q, need %s; want the per-process measure", got, needOf())
	}
}

// The defect of 2026-12-09 on ht0-vr1 (RTX 3090, 24576 MiB, 1093 MiB of
// desktop): a model with a need of 23851 MiB loads again when no other
// engine runs on the GPU. Next to an engine that runs, it needs the free
// memory. A need above the GPU never loads, and the reason tells why.
func TestPlacementControllerEngineThatFillsTheGPU(t *testing.T) {
	busy := eng("dec", "ready", 2000)
	busy.InFlight = 1
	cases := []struct {
		name  string
		need  uint64
		other *inferenceapi.EngineStatus
		loads string
		why   string
	}{
		{"alone, 23483 MiB free", 23851, nil, "a: big", "first placement"},
		{"alone, all the GPU", 24576, nil, "a: big", "first placement"},
		{"alone, above the GPU", 24577, nil, "a: ", "big: a: the need of 24577 MiB is more than the 24576 MiB of the GPU"},
		{"next to an engine that runs", 23851, &busy, "a: ", "big: a: 21483 MiB free of 23851 MiB"},
		{"the host stops the idle engine", 23851, ptr(eng("dec", "ready", 2000)), "a: big", "first placement; the host stops idle engines of less important roles"},
	}
	for _, tc := range cases {
		engines := []inferenceapi.EngineStatus{eng("big", "off", tc.need)}
		if tc.other != nil {
			engines = append(engines, *tc.other)
		}
		a := newEngineHost(24576, engines...)
		a.used += 1093
		c := ctlEnv(t, map[string]*engineHost{"a": a}, newRoleCatalog(ctlModel("big", tc.need)).role("persona-turn", "big"))
		p := c.round(0)
		if c.loads() != tc.loads || deref(p.Roles[0].Reason) != tc.why {
			t.Errorf("%s: loads %s, roles %s, reason %q", tc.name, c.loads(), rolesText(p), deref(p.Roles[0].Reason))
		}
	}
}

// A model with no need gets its first placement on one empty GPU with
// room for its file and a margin, also when an engine runs on the other
// GPU of the host. A GPU that a load of this round takes is not empty for
// the next model. When no GPU qualifies, the reason tells why.
func TestPlacementControllerEmptyGPU(t *testing.T) {
	sha := strings.Repeat("ab", 32)
	fresh := func(name string, size uint64) modelsapi.Model {
		m := ctlModel(name, 0)
		m.Inference.File = &modelsapi.FileRef{Artifact: "sha256:" + sha, Sha256: sha, Size: size}
		return m
	}
	gpus := func(used0, total0, used1, total1 uint64) []inferenceapi.Gpu {
		return []inferenceapi.Gpu{{Name: "GPU", TotalMib: ptr(total0), UsedMib: ptr(used0)}, {Name: "GPU", TotalMib: ptr(total1), UsedMib: ptr(used1)}}
	}
	// gemma runs on GPU 0; GPU 1 is empty.
	nas := newEngineHost(36000, eng("gemma", "ready", 9000), eng("fresh", "off", 0), eng("second", "off", 0))
	nas.gpus = gpus(9300, 24000, 300, 12000)
	cat := newRoleCatalog(ctlModel("gemma", 9000), fresh("fresh", 7<<30), fresh("second", 2<<30)).
		role("persona-turn", "gemma").role("note-taker", "fresh").role("librarian", "second")
	c := ctlEnv(t, map[string]*engineHost{"nas": nas}, cat)
	p := c.round(0)
	if c.loads() != "nas: fresh" || rolesText(p) != "persona-turn(80) ready gemma@nas; note-taker(60) loading fresh@nas; librarian(20) none @" {
		t.Fatalf("loads %s, roles %s", c.loads(), rolesText(p))
	}
	if r := deref(p.Roles[2].Reason); r != "second: nas: the need of the model is not known; its file and a margin need 4096 MiB, and 0 MiB are free after the engines that start and the loads of this round" {
		t.Fatalf("reason of the librarian: %q", r)
	}

	small := newEngineHost(32000, eng("fresh", "off", 0), eng("bare", "off", 0))
	small.gpus = gpus(5000, 24000, 200, 8000)
	c = ctlEnv(t, map[string]*engineHost{"small": small}, newRoleCatalog(fresh("fresh", 7<<30), ctlModel("bare", 0)).role("note-taker", "fresh").role("librarian", "bare"))
	p = c.round(0)
	if c.loads() != "small: " || rolesText(p) != "note-taker(60) none @; librarian(20) none @" {
		t.Fatalf("loads %s, roles %s", c.loads(), rolesText(p))
	}
	if r := deref(p.Roles[0].Reason); r != "fresh: small: the need of the model is not known, and no GPU is empty with 9216 MiB for its file and a margin: GPU 0 uses 5000 of 24000 MiB, GPU 1 uses 200 of 8000 MiB" {
		t.Fatalf("reason with no empty GPU: %q", r)
	}
	if r := deref(p.Roles[1].Reason); r != "bare: small: the need of the model is not known, and the host reports no size of its model file" {
		t.Fatalf("reason with no file: %q", r)
	}
}

// The lookup of the system state (magi_system, topic health and the
// overview) shows the open placement incidents with their repair. An
// admin reads the error of a failed load; a person does not. An incident
// that ended is not in the health.
func TestPlacementControllerIncidentInTheLookup(t *testing.T) {
	a := newEngineHost(24000, eng("dec", "ready", 4000))
	b := newEngineHost(24000, eng("dec", "off", 4000))
	b.fail = "disk full on /models"
	cat := newRoleCatalog(ctlModel("dec", 4000)).role("decide", "dec")
	c := ctlEnv(t, map[string]*engineHost{"a": a, "b": b}, cat)
	admin, person := "user:admin@example.local", "user:kim@example.local"
	ctx := context.Background()
	health := func(owner, topic string) (string, bool) {
		return c.sys.describeSystem(ctx, owner, topic, "", c.clock())
	}
	c.round(0)
	if out, _ := health(admin, "health"); !strings.Contains(out, "All 1 parts are ready.") || strings.Contains(out, "placement") {
		t.Fatalf("health with no incident = %q", out)
	}
	a.mu.Lock()
	a.down = true
	a.mu.Unlock()
	c.round(time.Minute)
	if p := c.round(61 * time.Second); len(p.Incidents) != 1 || len(p.Moves) != 1 || p.Moves[0].Error == nil {
		t.Fatalf("incidents %+v, moves %+v", p.Incidents, p.Moves)
	}
	open := "The placement of the models has open incidents (the placement controller tries a repair each minute):\n- since "
	what := "Inference host a left (no report for 2 minutes). Roles with no loaded model: decide. Repair: load dec on b for decide failed"
	out, sensitive := health(admin, "health")
	if !sensitive || !strings.Contains(out, "All 1 parts are ready.\n") || !strings.Contains(out, open) || !strings.Contains(out, what+": ") ||
		!strings.Contains(out, "disk full on /models") {
		t.Fatalf("health for an admin = %q (sensitive %v)", out, sensitive)
	}
	out, sensitive = health(person, "health")
	if sensitive || !strings.Contains(out, open) || !strings.Contains(out, what+".") || strings.Contains(out, "disk full") {
		t.Fatalf("health for a person = %q (sensitive %v)", out, sensitive)
	}
	if out, _ = health(person, "overview"); !strings.Contains(out, what+".") || strings.Contains(out, "disk full") {
		t.Fatalf("overview = %q", out)
	}
	// The next load succeeds: the incident ends.
	b.mu.Lock()
	b.fail = ""
	b.mu.Unlock()
	c.round(time.Minute)
	p := c.round(time.Minute)
	if p.Incidents[0].EndedMs == nil || !strings.Contains(strings.Join(p.Incidents[0].Repair, "|"), "|load dec on b for decide") {
		t.Fatalf("incident %+v", p.Incidents[0])
	}
	if out, _ = health(admin, "health"); strings.Contains(out, "placement") {
		t.Fatalf("health after the end of the incident = %q", out)
	}
}

// The event of 2026-12-10 in dev: host nas left while it served decide,
// and no other host has an engine of its model. That is one incident, the
// incident of the host with the reason of the role, and each admin gets
// one notice. A decision role that no host can load from the start keeps
// its own incident. When the incident of the host ends and decide then has
// no model, decide gets its own incident and notice.
func TestPlacementControllerHostLeavesIsOneIncident(t *testing.T) {
	nas := newEngineHost(24000, eng("dec", "ready", 4000))
	gpu := newEngineHost(24000, eng("gemma", "off", 9000))
	cat := newRoleCatalog(ctlModel("dec", 4000), ctlModel("gemma", 9000), ctlModel("adapter", 4000)).
		role("decide", "dec").role("decide.host", "adapter")
	c := ctlEnv(t, map[string]*engineHost{"nas": nas, "gpu": gpu}, cat)
	admins := []string{"user:admin@example.local", "user:kim@example.local", "user:lee@example.local"}
	c.sys.Cfg.Admins = admins
	// told checks that each admin got one notice of the new ones, with the
	// urgency and the text, and that no other notice came.
	seen := 0
	told := func(step, urgency, text string) {
		t.Helper()
		ns := c.notices[seen:]
		seen = len(c.notices)
		if len(ns) != len(admins) {
			t.Fatalf("%s: %d notices, want one for each of %d admins: %+v", step, len(ns), len(admins), ns)
		}
		for i, n := range ns {
			if n.urgency != urgency || !strings.Contains(n.text, text) || !strings.HasSuffix(n.key, "/"+admins[i]) {
				t.Fatalf("%s: notice %+v, want urgency %s and %q", step, n, urgency, text)
			}
		}
	}
	if p := c.round(0); rolesText(p) != "decide(100) ready dec@nas; decide.host(100) none @" || len(p.Incidents) != 0 {
		t.Fatalf("roles %s, incidents %+v", rolesText(p), p.Incidents)
	}
	// A different cause: no host can load the model of decide.host.
	p := c.round(3 * time.Minute)
	if len(p.Incidents) != 1 || p.Incidents[0].Subject != "role/decide.host" {
		t.Fatalf("incidents %+v", p.Incidents)
	}
	// A "high" notice goes when the incident is open for repairWait.
	if len(c.notices) != 0 {
		t.Fatalf("a notice before repairWait: %+v", c.notices)
	}
	c.round(repairWait)
	told("no model from the start", "high", "No GPU model of the decision role decide.host can be placed: adapter: no host has an engine for it.")

	nas.setDown(true)
	c.round(time.Minute)
	p = c.round(61 * time.Second)
	if rolesText(p) != "decide(100) none @; decide.host(100) none @" {
		t.Fatalf("roles after nas left: %s", rolesText(p))
	}
	hostMsg := "Inference host nas left (no report for 2 minutes). Roles with no loaded model: decide (dec: no host has an engine for it)."
	if len(p.Incidents) != 2 || p.Incidents[0].Subject != "inference/nas" || p.Incidents[0].Message != hostMsg || p.Incidents[1].Subject != "role/decide.host" {
		t.Fatalf("incidents after nas left: %+v", p.Incidents)
	}
	// The next round opens no incident of the role while the incident of
	// the host is open.
	if p = c.round(time.Minute); len(p.Incidents) != 2 || len(c.notices) != seen {
		t.Fatalf("incidents %+v, notices %+v", p.Incidents, c.notices[seen:])
	}
	c.round(repairWait - time.Minute)
	told("nas left", "high", hostMsg)

	// nas returns with its model ready: the incident of the host ends.
	nas.setDown(false)
	p = c.round(time.Minute)
	if rolesText(p) != "decide(100) ready dec@nas; decide.host(100) none @" || len(p.Incidents) != 2 ||
		p.Incidents[0].Subject != "inference/nas" || p.Incidents[0].EndedMs == nil || p.Incidents[1].EndedMs != nil {
		t.Fatalf("roles %s, incidents %+v", rolesText(p), p.Incidents)
	}
	told("nas returned", "low", "The incident: "+hostMsg)

	// The incident of the host ended, and decide has no model again: its
	// own incident opens, with its own notice.
	nas.mu.Lock()
	nas.busy = "process vrserver"
	nas.mu.Unlock()
	p = c.round(time.Minute)
	if len(p.Incidents) != 3 || p.Incidents[0].Subject != "role/decide" || p.Incidents[0].EndedMs != nil {
		t.Fatalf("incidents after the end of the host incident: %+v", p.Incidents)
	}
	if len(c.notices) != seen {
		t.Fatalf("a notice before repairWait: %+v", c.notices[seen:])
	}
	c.round(repairWait)
	told("decide has no model after the end", "high", "No GPU model of the decision role decide can be placed: dec: nas is busy.")
}

// lockedWriter writes to w under mu.
type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}

// A decision role never ends on a CPU, on a provider, or on an agent. A
// decision role with no GPU model that a host can load is an incident. A
// decision request also loads its model only on a host with a GPU.
func TestPlacementControllerDecisionsOnAGPU(t *testing.T) {
	cpu := newEngineHost(0, eng("dec", "ready", 4000))
	cpu.noGPU = true
	gpu := newEngineHost(16000, eng("dec", "off", 4000))
	provider := modelsapi.Model{Name: "glm-5.3", Endpoint: modelsapi.Endpoint{BaseUrl: ptr("https://zen.example.local/v1"), Model: "glm-5.3"}, Enabled: true}
	agent := ctlModel("claude-cli", 0)
	agent.Tags = []string{"agent"}
	agent.Inference.Host = ptr("cpu")
	cpu.agents = []string{"claude-cli"}
	cat := newRoleCatalog(ctlModel("dec", 4000), provider, agent).role("decide", "glm-5.3", "claude-cli", "dec").role("decide.host", "glm-5.3", "claude-cli")
	c := ctlEnv(t, map[string]*engineHost{"cpu": cpu, "gpu": gpu}, cat)
	p := c.round(0)
	if c.loads() != "cpu: ; gpu: dec" || rolesText(p) != "decide(100) loading dec@gpu; decide.host(100) none @" {
		t.Fatalf("loads %s, roles %s", c.loads(), rolesText(p))
	}
	if r := deref(p.Roles[1].Reason); r != "the route has no GPU model" {
		t.Fatalf("reason %q", r)
	}
	// After a start, the hosts connect in the first minutes: no incident.
	if len(p.Incidents) != 0 {
		t.Fatalf("an incident in the first round: %+v", p.Incidents)
	}
	p = c.round(3 * time.Minute)
	if len(p.Incidents) != 1 || p.Incidents[0].Subject != "role/decide.host" || !strings.Contains(p.Incidents[0].Message, "No GPU model of the decision role decide.host can be placed") {
		t.Fatalf("incidents %+v", p.Incidents)
	}
	if len(c.notices) != 0 {
		t.Fatalf("a notice before repairWait: %+v", c.notices)
	}
	c.round(repairWait)
	if len(c.notices) != 1 || c.notices[0].urgency != "high" || !strings.Contains(c.notices[0].text, "Repair: none yet") {
		t.Fatalf("notices %+v", c.notices)
	}
	// One incident while the role stays without a model.
	if p = c.round(time.Minute); len(p.Incidents) != 1 || len(c.notices) != 1 {
		t.Fatalf("incidents %+v, notices %d", p.Incidents, len(c.notices))
	}

	// A decision request loads its model on the GPU host, not on the CPU
	// host that has it ready.
	cpu2 := newEngineHost(0, eng("dec", "ready", 4000))
	cpu2.noGPU = true
	gpu2 := newEngineHost(16000, eng("dec", "off", 4000))
	c = ctlEnv(t, map[string]*engineHost{"cpu": cpu2, "gpu": gpu2}, newRoleCatalog(ctlModel("dec", 4000)).role("decide", "dec"))
	res, err := c.sys.decideWith(context.Background(), ctlModel("dec", 4000), "a state", []magiapi.DecisionQuestion{{Id: "q", Type: "noul", Question: "Yes?"}})
	if err != nil || len(res.Answers) != 1 || res.Answers[0].Answer != "yes" {
		t.Fatalf("decision %+v, %v", res, err)
	}
	cpu2.mu.Lock()
	gpu2.mu.Lock()
	defer cpu2.mu.Unlock()
	defer gpu2.mu.Unlock()
	if cpu2.decides != 0 || gpu2.decides != 1 || len(gpu2.loads) != 1 {
		t.Fatalf("decisions: cpu %d, gpu %d; loads on gpu %d", cpu2.decides, gpu2.decides, len(gpu2.loads))
	}
}

// A ready engine of a role gets a load again before its hold ends, so that
// a role with no requests keeps its model. A role with importance 0 gets
// no placement.
func TestPlacementControllerHold(t *testing.T) {
	a := newEngineHost(24000, eng("first", "ready", 1000), eng("dec", "ready", 4000), eng("backup", "off", 9000))
	cat := newRoleCatalog(ctlModel("first", 1000), ctlModel("dec", 4000), ctlModel("backup", 9000)).
		role("decide", "dec").role("step.code-change.backup", "backup")
	c := ctlEnv(t, map[string]*engineHost{"a": a}, cat)
	a.mu.Lock()
	a.engines[1].HoldUntilMs = ptr(uint64(c.clock().Add(40 * time.Minute).UnixMilli()))
	a.mu.Unlock()
	p := c.round(0)
	if c.loads() != "a: " || rolesText(p) != "decide(100) ready dec@a; step.code-change.backup(0) on_demand @" {
		t.Fatalf("loads %s, roles %s", c.loads(), rolesText(p))
	}
	p = c.round(15 * time.Minute)
	if c.loads() != "a: dec" || len(p.Moves) != 0 {
		t.Fatalf("loads %s, moves %+v: want one load for the hold, and no move", c.loads(), p.Moves)
	}
	if ls, _, _ := a.seen(); deref(ls[0].HoldSeconds) != 3600 {
		t.Fatalf("hold %d", deref(ls[0].HoldSeconds))
	}
}

// The importance of a role: its own, else the default for its name.
func TestRoleImportance(t *testing.T) {
	for task, want := range map[string]uint64{"decide": 100, "decide.host": 100, "persona-turn": 80, "persona.engineering": 80,
		"note-taker": 60, "librarian": 20, "step.code-change.work": 20, "step.code-change.backup": 0} {
		if got := roleImportance(modelsapi.TaskDefault{Task: task}); got != want {
			t.Errorf("%s: %d, want %d", task, got, want)
		}
	}
	if got := roleImportance(modelsapi.TaskDefault{Task: "librarian", Importance: ptr(uint64(90))}); got != 90 {
		t.Errorf("own importance: %d", got)
	}
}

// A new host and a change of the state of a host or of an engine start
// the placement controller; the same report again does not.
func TestPlacementControllerStartsOnAChange(t *testing.T) {
	ih := &InferenceHosts{}
	poked := func() bool {
		select {
		case <-ih.changes():
			return true
		default:
			return false
		}
	}
	// Each report is a new value, as a decoded answer of a host is.
	report := func(host, engine string) hostStatus {
		return hostStatus{Status: inferenceapi.Status{State: host, Engines: []inferenceapi.EngineStatus{eng("dec", engine, 4000)}}}
	}
	steps := []struct {
		what  string
		state string
		want  bool
	}{
		{"a new host", "ready", true},
		{"the same report", "ready", false},
		{"an engine stops", "off", true},
		{"the same report again", "off", false},
	}
	for _, s := range steps {
		ih.note("a", report("ready", s.state))
		if got := poked(); got != s.want {
			t.Fatalf("%s: started %v, want %v", s.what, got, s.want)
		}
	}
	ih.note("a", report("busy", "off"))
	if !poked() {
		t.Fatal("a host that became busy did not start the controller")
	}
}

// The case of the dev installation: decide.host is on the second model of
// its route (the adapter on nas), and gamelt has an empty GPU with room for
// the first model (the scoring head). The controller loads the scoring
// head with no stop, and the role stays on the adapter until the scoring
// head is ready. Then the placement moves to it. The controller does not
// stop the adapter, and does not renew its hold.
func TestPlacementControllerGoesBackToAnEarlierModel(t *testing.T) {
	nas := newEngineHost(24000, eng("adapter", "ready", 4049))
	gamelt := newEngineHost(8188, eng("head", "off", 5045))
	gamelt.polls = 1000
	cat := newRoleCatalog(ctlModel("head", 5045), ctlModel("adapter", 4049)).role("decide.host", "head", "adapter")
	c := ctlEnv(t, map[string]*engineHost{"nas": nas, "gamelt": gamelt}, cat)
	nas.mu.Lock()
	nas.engines[0].HoldUntilMs = ptr(uint64(c.clock().Add(40 * time.Minute).UnixMilli()))
	nas.mu.Unlock()
	p := c.round(0)
	if c.loads() != "gamelt: head; nas: " || rolesText(p) != "decide.host(100) ready adapter@nas" {
		t.Fatalf("loads %s, roles %s; want a load of the scoring head, and the role on the adapter", c.loads(), rolesText(p))
	}
	if r := deref(p.Roles[0].Reason); r != "head loads on gamelt: the role goes back to it when it is ready" {
		t.Fatalf("reason %q", r)
	}
	if len(p.Moves) != 1 || p.Moves[0].Reason != "back to an earlier model of the route; the role stays on adapter until it is ready" || p.Moves[0].Error != nil {
		t.Fatalf("moves %+v", p.Moves)
	}
	// The engine starts: no second load, and the role stays.
	p = c.round(time.Minute)
	if c.loads() != "gamelt: head; nas: " || rolesText(p) != "decide.host(100) ready adapter@nas" ||
		deref(p.Roles[0].Reason) != "head loads on gamelt: the role goes back to it when it is ready" {
		t.Fatalf("while the engine starts: loads %s, roles %s, reason %q", c.loads(), rolesText(p), deref(p.Roles[0].Reason))
	}
	gamelt.set("head", "ready")
	// 15 minutes later, less than 30 minutes of the hold of the adapter
	// are left: it serves no role, so it gets no load.
	p = c.round(15 * time.Minute)
	if rolesText(p) != "decide.host(100) ready head@gamelt" || p.Roles[0].Reason != nil {
		t.Fatalf("after the scoring head is ready: roles %s, reason %q", rolesText(p), deref(p.Roles[0].Reason))
	}
	c.round(time.Minute)
	if c.loads() != "gamelt: head; nas: " || nas.engines[0].State != "ready" || len(c.sys.placing.view().Moves) != 1 {
		t.Fatalf("loads %s, adapter %s; want no stop and no new hold of the adapter", c.loads(), nas.engines[0].State)
	}
}

// A role does not go back to an earlier model when the host must stop an
// engine for it, also an engine that serves no role. When the engine stops
// at the end of its hold, the controller loads the earlier model.
func TestPlacementControllerGoesBackOnlyWithNoStop(t *testing.T) {
	nas := newEngineHost(24000, eng("adapter", "ready", 4049))
	gamelt := newEngineHost(8188, eng("other", "ready", 4000), eng("head", "off", 5045))
	cat := newRoleCatalog(ctlModel("head", 5045), ctlModel("adapter", 4049), ctlModel("other", 4000)).role("decide.host", "head", "adapter")
	c := ctlEnv(t, map[string]*engineHost{"nas": nas, "gamelt": gamelt}, cat)
	for range 3 {
		if p := c.round(time.Minute); c.loads() != "gamelt: ; nas: " || rolesText(p) != "decide.host(100) ready adapter@nas" || p.Roles[0].Reason != nil {
			t.Fatalf("loads %s, roles %s, reason %q; want no load that needs a stop", c.loads(), rolesText(p), deref(p.Roles[0].Reason))
		}
	}
	// The hold of the other engine ends.
	gamelt.mu.Lock()
	gamelt.engines[0].State = "off"
	gamelt.used -= 4000
	gamelt.mu.Unlock()
	c.round(time.Minute)
	if p := c.round(time.Minute); c.loads() != "gamelt: head; nas: " || rolesText(p) != "decide.host(100) ready head@gamelt" {
		t.Fatalf("after the stop of the other engine: loads %s, roles %s", c.loads(), rolesText(p))
	}
}

// When a load back to an earlier model fails, when its engine does not
// start, or when its host becomes busy during the load, the controller
// does not try that model on that host again for 15 minutes, and the log
// tells why.
func TestPlacementControllerGoBackPause(t *testing.T) {
	nas := newEngineHost(24000, eng("adapter", "ready", 4049))
	gamelt := newEngineHost(8188, eng("head", "off", 5045))
	gamelt.fail = "disk full on /models"
	gamelt.polls = 1000
	cat := newRoleCatalog(ctlModel("head", 5045), ctlModel("adapter", 4049)).role("decide.host", "head", "adapter")
	c := ctlEnv(t, map[string]*engineHost{"nas": nas, "gamelt": gamelt}, cat)
	var log strings.Builder
	var mu sync.Mutex
	c.sys.Log = slog.New(slog.NewTextHandler(lockedWriter{&mu, &log}, nil))
	logged := func(why string) bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(log.String(), "the controller does not try the model on the host for 15 minutes") &&
			strings.Contains(log.String(), why)
	}
	loads := func() int {
		ls, _, _ := gamelt.seen()
		return len(ls)
	}
	// The load fails.
	p := c.round(0)
	if loads() != 1 || len(p.Moves) != 1 || p.Moves[0].Error == nil || !logged("the load failed") || !logged("disk full on /models") {
		t.Fatalf("%d loads, moves %+v, log:\n%s", loads(), p.Moves, log.String())
	}
	gamelt.mu.Lock()
	gamelt.fail = ""
	gamelt.mu.Unlock()
	c.round(time.Minute)
	if p = c.round(13 * time.Minute); loads() != 1 || rolesText(p) != "decide.host(100) ready adapter@nas" {
		t.Fatalf("14 minutes after the failed load: %d loads, roles %s; want no new try", loads(), rolesText(p))
	}
	// 15 minutes after the failed load: the engine starts, and then stops
	// with no room.
	if c.round(time.Minute); loads() != 2 {
		t.Fatalf("15 minutes after the failed load: %d loads, want a new try", loads())
	}
	gamelt.mu.Lock()
	gamelt.engines[0].State, gamelt.engines[0].Reason = "off", ptr("no_room: head needs 5045 MiB")
	gamelt.used -= 5045
	gamelt.mu.Unlock()
	if p = c.round(time.Minute); loads() != 2 || rolesText(p) != "decide.host(100) ready adapter@nas" || !logged("the engine is off: no_room: head needs 5045 MiB") {
		t.Fatalf("after the engine did not start: %d loads, roles %s, log:\n%s", loads(), rolesText(p), log.String())
	}
	c.round(14 * time.Minute)
	if loads() != 2 {
		t.Fatalf("14 minutes after the engine did not start: %d loads", loads())
	}
	// The next try: the host becomes busy during the load.
	if c.round(time.Minute); loads() != 3 {
		t.Fatalf("15 minutes after the engine did not start: %d loads", loads())
	}
	gamelt.mu.Lock()
	gamelt.busy = "process vrserver"
	gamelt.mu.Unlock()
	c.round(time.Minute)
	if !logged("host gamelt is busy with the work of its owner") {
		t.Fatalf("log:\n%s", log.String())
	}
	gamelt.mu.Lock()
	gamelt.busy = ""
	gamelt.engines[0].State = "off"
	gamelt.used -= 5045
	gamelt.mu.Unlock()
	if p = c.round(14 * time.Minute); loads() != 3 || rolesText(p) != "decide.host(100) ready adapter@nas" {
		t.Fatalf("14 minutes after the host was busy: %d loads, roles %s", loads(), rolesText(p))
	}
	if c.round(time.Minute); loads() != 4 {
		t.Fatalf("15 minutes after the host was busy: %d loads", loads())
	}
}

// setDown makes f answer status and load, or not.
func (f *engineHost) setDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

// restart makes f answer again after a restart of the host: its engines
// are off.
func (f *engineHost) restart() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down, f.used = false, 0
	for i := range f.engines {
		f.engines[i].State = "off"
	}
}

// The defect of 2026-12-10 in dev: decide ran on host a, and a left. The
// repair loaded its model on b, next to the model of the librarian. When a
// returns and can load the model with no stop, the controller loads it
// there. The role stays on b, and b serves the decisions, until the model
// is ready on a. Then the role goes home. The defect of 2026-12-11 in
// dev: the hold of the repair model on b lasted up to one hour, and the
// first engine of b had no room. The controller releases the repair model
// on b when the role went home, and the log tells it.
func TestPlacementControllerGoesBackToItsHost(t *testing.T) {
	a := newEngineHost(24000, eng("dec", "ready", 4400))
	b := newEngineHost(16000, eng("gemma", "ready", 10400), eng("dec", "off", 4400))
	a.polls, b.polls = 1000, 1000
	cat := newRoleCatalog(ctlModel("dec", 4400), ctlModel("gemma", 10400)).role("decide", "dec").role("librarian", "gemma")
	c := ctlEnv(t, map[string]*engineHost{"a": a, "b": b}, cat)
	var log strings.Builder
	var mu sync.Mutex
	c.sys.Log = slog.New(slog.NewTextHandler(lockedWriter{&mu, &log}, nil))
	releases := func() string {
		b.mu.Lock()
		defer b.mu.Unlock()
		return strings.Join(b.releases, ",")
	}
	if p := c.round(0); rolesText(p) != "decide(100) ready dec@a; librarian(20) ready gemma@b" {
		t.Fatalf("roles: %s", rolesText(p))
	}
	a.setDown(true)
	c.round(time.Minute)
	p := c.round(61 * time.Second)
	if c.loads() != "a: ; b: dec" || rolesText(p) != "decide(100) loading dec@b; librarian(20) ready gemma@b" || p.Moves[0].Reason != "host a left: no report for 2 minutes" {
		t.Fatalf("the repair: loads %s, roles %s, moves %+v", c.loads(), rolesText(p), p.Moves)
	}
	b.set("dec", "ready")
	if p = c.round(time.Minute); rolesText(p) != "decide(100) ready dec@b; librarian(20) ready gemma@b" || p.Incidents[0].EndedMs == nil {
		t.Fatalf("after the repair: roles %s, incidents %+v", rolesText(p), p.Incidents)
	}
	// a returns after a restart, and has room for the model.
	a.restart()
	onB := "decide(100) ready dec@b; librarian(20) ready gemma@b"
	going := "dec loads on a: the role goes back to its host when it is ready"
	p = c.round(time.Minute)
	if c.loads() != "a: dec; b: dec" || rolesText(p) != onB || deref(p.Roles[0].Reason) != going {
		t.Fatalf("the return of a: loads %s, roles %s, reason %q", c.loads(), rolesText(p), deref(p.Roles[0].Reason))
	}
	if len(p.Moves) != 2 || p.Moves[0].Host != "a" || p.Moves[0].Model != "dec" || p.Moves[0].Error != nil ||
		p.Moves[0].Reason != "back to its host a after the repair; the role stays on b until it is ready" {
		t.Fatalf("moves %+v", p.Moves)
	}
	// The engine starts on a: no second load, and b serves the role.
	if p = c.round(time.Minute); c.loads() != "a: dec; b: dec" || rolesText(p) != onB || deref(p.Roles[0].Reason) != going || len(p.Moves) != 2 {
		t.Fatalf("while the engine starts: loads %s, roles %s, reason %q, moves %+v", c.loads(), rolesText(p), deref(p.Roles[0].Reason), p.Moves)
	}
	res, err := c.sys.decideWith(context.Background(), ctlModel("dec", 4400), "a state", []magiapi.DecisionQuestion{{Id: "q", Type: "noul", Question: "Yes?"}})
	if err != nil || len(res.Answers) != 1 {
		t.Fatalf("decision %+v, %v", res, err)
	}
	a.mu.Lock()
	b.mu.Lock()
	decidesA, decidesB := a.decides, b.decides
	b.mu.Unlock()
	a.mu.Unlock()
	if decidesA != 0 || decidesB != 1 {
		t.Fatalf("decisions: a %d, b %d; want b while the engine starts on a", decidesA, decidesB)
	}
	a.set("dec", "ready")
	b.mu.Lock()
	b.engines[1].HoldUntilMs = ptr(uint64(c.clock().Add(40 * time.Minute).UnixMilli()))
	b.mu.Unlock()
	p = c.round(time.Minute)
	if rolesText(p) != "decide(100) ready dec@a; librarian(20) ready gemma@b" || p.Roles[0].Reason != nil || len(p.Moves) != 2 {
		t.Fatalf("after the model is ready on a: roles %s, reason %q, moves %+v", rolesText(p), deref(p.Roles[0].Reason), p.Moves)
	}
	c.ih.mu.Lock()
	use := c.ih.uses["b"]["dec"]
	c.ih.mu.Unlock()
	if use != 0 {
		t.Fatalf("the repair model on b serves a role of importance %d", use)
	}
	b.mu.Lock()
	repair := b.engines[1]
	b.mu.Unlock()
	mu.Lock()
	text := log.String()
	mu.Unlock()
	if releases() != "dec" || repair.State != "off" || deref(repair.Reason) != "released" ||
		!strings.Contains(text, `msg="placement: release" role=decide model=dec host=b reason="the role went back to its host a"`) {
		t.Fatalf("after the role went home: releases %q, repair model %+v, log:\n%s", releases(), repair, text)
	}
	// The repair model gets no load and no second release.
	p = c.round(15 * time.Minute)
	if c.loads() != "a: dec; b: dec" || releases() != "dec" || rolesText(p) != "decide(100) ready dec@a; librarian(20) ready gemma@b" || len(p.Moves) != 2 {
		t.Fatalf("loads %s, releases %q, roles %s, moves %d", c.loads(), releases(), rolesText(p), len(p.Moves))
	}
}

// A different role that uses the repair model keeps its hold: when decide
// goes home, the librarian stays on the repair engine of b, and the
// controller does not release it.
func TestPlacementControllerKeepsTheHoldOfAnotherRole(t *testing.T) {
	a := newEngineHost(24000, eng("dec", "ready", 4400))
	b := newEngineHost(16000, eng("dec", "off", 4400))
	a.polls, b.polls = 1000, 1000
	cat := newRoleCatalog(ctlModel("dec", 4400)).role("decide", "dec").role("librarian", "dec")
	c := ctlEnv(t, map[string]*engineHost{"a": a, "b": b}, cat)
	if p := c.round(0); rolesText(p) != "decide(100) ready dec@a; librarian(20) ready dec@a" {
		t.Fatalf("roles: %s", rolesText(p))
	}
	a.setDown(true)
	c.round(time.Minute)
	c.round(61 * time.Second)
	b.set("dec", "ready")
	b.mu.Lock()
	b.engines[0].HoldUntilMs = ptr(uint64(c.clock().Add(time.Hour).UnixMilli()))
	b.mu.Unlock()
	if p := c.round(time.Minute); c.loads() != "a: ; b: dec" || rolesText(p) != "decide(100) ready dec@b; librarian(20) ready dec@b" {
		t.Fatalf("after the repair: loads %s, roles %s", c.loads(), rolesText(p))
	}
	a.restart()
	if c.round(time.Minute); c.loads() != "a: dec; b: dec" {
		t.Fatalf("the return of a: loads %s", c.loads())
	}
	a.set("dec", "ready")
	p := c.round(time.Minute)
	b.mu.Lock()
	released, repair := slices.Clone(b.releases), b.engines[0]
	b.mu.Unlock()
	if rolesText(p) != "decide(100) ready dec@a; librarian(20) ready dec@b" || len(released) != 0 || repair.State != "ready" || repair.HoldUntilMs == nil {
		t.Fatalf("after decide went home: roles %s, releases %v, repair model %+v", rolesText(p), released, repair)
	}
}

// When the load at home fails, or the home host becomes busy during the
// load, the controller does not try the model on the home host again for
// 15 minutes, and the log tells why. The role stays on the repair host.
func TestPlacementControllerGoHomePause(t *testing.T) {
	a := newEngineHost(24000, eng("dec", "ready", 4400))
	b := newEngineHost(24000, eng("dec", "off", 4400))
	cat := newRoleCatalog(ctlModel("dec", 4400)).role("decide", "dec")
	c := ctlEnv(t, map[string]*engineHost{"a": a, "b": b}, cat)
	var log strings.Builder
	var mu sync.Mutex
	c.sys.Log = slog.New(slog.NewTextHandler(lockedWriter{&mu, &log}, nil))
	logged := func(why string) bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(log.String(), "the load back to the home host of the role did not end ready; the controller does not try the model on the host for 15 minutes") &&
			strings.Contains(log.String(), why)
	}
	loads := func() int {
		ls, _, _ := a.seen()
		return len(ls)
	}
	c.round(0)
	a.setDown(true)
	c.round(time.Minute)
	c.round(61 * time.Second)
	if p := c.round(time.Minute); c.loads() != "a: ; b: dec" || rolesText(p) != "decide(100) ready dec@b" {
		t.Fatalf("after the repair: loads %s, roles %s", c.loads(), rolesText(p))
	}
	a.restart()
	a.mu.Lock()
	a.fail = "disk full on /models"
	a.mu.Unlock()
	p := c.round(time.Minute)
	if loads() != 1 || p.Moves[0].Host != "a" || p.Moves[0].Error == nil || !strings.Contains(*p.Moves[0].Error, "disk full on /models") ||
		!logged("the load failed") || !logged("disk full on /models") {
		t.Fatalf("%d loads, moves %+v, log:\n%s", loads(), p.Moves, log.String())
	}
	a.mu.Lock()
	a.fail, a.polls = "", 1000
	a.mu.Unlock()
	c.round(time.Minute)
	if p = c.round(13 * time.Minute); loads() != 1 || rolesText(p) != "decide(100) ready dec@b" {
		t.Fatalf("14 minutes after the failed load: %d loads, roles %s; want no new try", loads(), rolesText(p))
	}
	if p = c.round(time.Minute); loads() != 2 || rolesText(p) != "decide(100) ready dec@b" || p.Moves[0].Error != nil {
		t.Fatalf("15 minutes after the failed load: %d loads, roles %s, moves %+v", loads(), rolesText(p), p.Moves)
	}
	// The host becomes busy while the engine starts.
	a.mu.Lock()
	a.busy = "process vrserver"
	a.mu.Unlock()
	if p = c.round(time.Minute); rolesText(p) != "decide(100) ready dec@b" || !logged("host a is busy with the work of its owner") {
		t.Fatalf("busy: roles %s, log:\n%s", rolesText(p), log.String())
	}
	a.mu.Lock()
	a.busy, a.polls, a.engines[0].State, a.used = "", 0, "off", 0
	a.mu.Unlock()
	if p = c.round(14 * time.Minute); loads() != 2 || rolesText(p) != "decide(100) ready dec@b" {
		t.Fatalf("14 minutes after the host was busy: %d loads, roles %s", loads(), rolesText(p))
	}
	if c.round(time.Minute); loads() != 3 {
		t.Fatalf("15 minutes after the host was busy: %d loads", loads())
	}
	if p = c.round(time.Minute); rolesText(p) != "decide(100) ready dec@a" {
		t.Fatalf("after the load at home: roles %s", rolesText(p))
	}
}

// A role that moved for a reason other than a host that left keeps its
// host: a busy host that is free again, or a host that returns after the
// role moved to an earlier model of its route, gets no load.
func TestPlacementControllerOtherMovesKeepTheHost(t *testing.T) {
	a := newEngineHost(24000, eng("dec", "ready", 4000))
	b := newEngineHost(24000, eng("dec", "off", 4000))
	c := ctlEnv(t, map[string]*engineHost{"a": a, "b": b}, newRoleCatalog(ctlModel("dec", 4000)).role("decide", "dec"))
	c.round(0)
	a.mu.Lock()
	a.busy = "process vrserver"
	a.mu.Unlock()
	if p := c.round(time.Minute); c.loads() != "a: ; b: dec" || p.Moves[0].Reason != "host a is busy with the work of its owner" {
		t.Fatalf("busy: loads %s, moves %+v", c.loads(), p.Moves)
	}
	a.mu.Lock()
	a.busy, a.engines[0].State, a.used = "", "off", 0
	a.mu.Unlock()
	for range 3 {
		if p := c.round(time.Minute); c.loads() != "a: ; b: dec" || rolesText(p) != "decide(100) ready dec@b" || len(p.Moves) != 1 {
			t.Fatalf("after the busy host is free: loads %s, roles %s, moves %+v", c.loads(), rolesText(p), p.Moves)
		}
	}

	// The scoring head runs on a, and a leaves. The repair loads the
	// adapter on b. Then gamelt connects: the role goes back to the scoring
	// head there, a move of the route. a returns and gets no load.
	a = newEngineHost(24000, eng("head", "ready", 5045))
	b = newEngineHost(24000, eng("adapter", "off", 4049))
	gamelt := newEngineHost(8188, eng("head", "off", 5045))
	gamelt.down = true
	cat := newRoleCatalog(ctlModel("head", 5045), ctlModel("adapter", 4049)).role("decide.host", "head", "adapter")
	c = ctlEnv(t, map[string]*engineHost{"a": a, "b": b, "gamelt": gamelt}, cat)
	c.round(0)
	a.setDown(true)
	c.round(time.Minute)
	if p := c.round(61 * time.Second); c.loads() != "a: ; b: adapter; gamelt: " || p.Moves[0].Reason != "host a left: no report for 2 minutes" {
		t.Fatalf("the repair: loads %s, moves %+v", c.loads(), p.Moves)
	}
	gamelt.setDown(false)
	if p := c.round(time.Minute); c.loads() != "a: ; b: adapter; gamelt: head" || rolesText(p) != "decide.host(100) ready adapter@b" {
		t.Fatalf("gamelt connects: loads %s, roles %s", c.loads(), rolesText(p))
	}
	if p := c.round(time.Minute); rolesText(p) != "decide.host(100) ready head@gamelt" {
		t.Fatalf("after the scoring head is ready: roles %s", rolesText(p))
	}
	a.restart()
	for range 3 {
		if p := c.round(time.Minute); c.loads() != "a: ; b: adapter; gamelt: head" || rolesText(p) != "decide.host(100) ready head@gamelt" {
			t.Fatalf("after the return of a: loads %s, roles %s", c.loads(), rolesText(p))
		}
	}
}

// The defect of 2026-12-09 in dev: host nas left while it served decide
// with its first model. The role went to a later model of its route that
// a different host had loaded, with no load. The moves record such a
// switch. A role of importance 60 or more that runs on a later model for
// more than 5 minutes gets one low notice to each admin, and one more when
// it is back on its first model. A notice that did not go goes again in
// the next round with the same key. A role under importance 60 gets no
// notice. This is not an incident.
func TestPlacementControllerLaterModelOfTheRoute(t *testing.T) {
	nas := newEngineHost(24000, eng("e4b", "ready", 4000), eng("notes", "ready", 6000), eng("lib", "ready", 4000))
	studio := newEngineHost(24000, eng("g12", "ready", 9000))
	cat := newRoleCatalog(ctlModel("e4b", 4000), ctlModel("notes", 6000), ctlModel("lib", 4000), ctlModel("g12", 9000)).
		role("decide", "e4b", "g12").role("note-taker", "notes", "g12")
	cat.tasks = append(cat.tasks, modelsapi.TaskDefault{Task: "librarian", Importance: ptr(uint64(59))})
	cat.routes["librarian"] = []string{"lib", "g12"}
	c := ctlEnv(t, map[string]*engineHost{"nas": nas, "studio": studio}, cat)
	admins := []string{"user:admin@example.local", "user:kim@example.local"}
	c.sys.Cfg.Admins = admins
	if p := c.round(0); rolesText(p) != "decide(100) ready e4b@nas; note-taker(60) ready notes@nas; librarian(59) ready lib@nas" || len(p.Moves) != 0 {
		t.Fatalf("roles %s, moves %+v", rolesText(p), p.Moves)
	}
	nas.setDown(true)
	c.round(time.Minute)
	p := c.round(61 * time.Second)
	since := c.clock().In(time.UTC).Format("2 January, 15:04")
	if c.loads() != "nas: ; studio: " || rolesText(p) != "decide(100) ready g12@studio; note-taker(60) ready g12@studio; librarian(59) ready g12@studio" {
		t.Fatalf("after nas left: loads %s, roles %s; want each role on g12 with no load", c.loads(), rolesText(p))
	}
	if len(p.Moves) != 3 {
		t.Fatalf("moves %+v, want the switch of each role", p.Moves)
	}
	for i, first := range []string{"e4b", "notes", "lib"} {
		mv := p.Moves[i]
		want := first + " is not loaded on a host (host nas left: no report for 2 minutes): the role uses g12, a later model of its route"
		if mv.Role != p.Roles[i].Role || mv.Model != "g12" || mv.Host != "studio" || mv.Reason != want || mv.Error != nil {
			t.Fatalf("move %d: %+v, want reason %q", i, mv, want)
		}
	}
	if len(p.Incidents) != 0 || len(c.notices) != 0 {
		t.Fatalf("incidents %+v, notices %+v", p.Incidents, c.notices)
	}
	// The next round records no second move.
	if p = c.round(time.Minute); len(p.Moves) != 3 {
		t.Fatalf("moves %+v", p.Moves)
	}
	// Exactly 5 minutes on the later model: no notice yet.
	if c.round(4 * time.Minute); len(c.notices) != 0 {
		t.Fatalf("notices after 5 minutes: %+v", c.notices)
	}
	// After 6 minutes: one low notice to each admin for decide and for the
	// note taker. The notice to the second admin fails.
	c.mu.Lock()
	c.now = c.now.Add(time.Minute)
	c.mu.Unlock()
	var got []callNotice
	c.sys.placeRound(context.Background(), func(_ context.Context, admin string, n callNotice) error {
		if admin == admins[1] {
			return errors.New("the chat service is down")
		}
		got = append(got, n)
		return nil
	})
	if len(got) != 2 || len(c.notices) != 0 {
		t.Fatalf("notices with a failure: %+v", got)
	}
	c.round(time.Minute)
	if len(c.notices) != 4 {
		t.Fatalf("notices after the failure: %+v, want one for each role and admin", c.notices)
	}
	texts := map[string]string{
		"decide":     "The role decide uses g12, a later model of its route, since " + since + ". It does not have e4b, the first model of its route. Why: e4b: no host has an engine for it. This is not an incident: the role has a loaded model.",
		"note-taker": "The role note-taker uses g12, a later model of its route, since " + since + ". It does not have notes, the first model of its route. Why: notes: no host has an engine for it. This is not an incident: the role has a loaded model.",
	}
	for i, n := range c.notices {
		role := []string{"decide", "note-taker"}[i/2]
		if n.urgency != "low" || n.title != "A role uses a later model of its route" || n.text != texts[role] || !strings.HasSuffix(n.key, "/"+admins[i%2]) {
			t.Fatalf("notice %d: %+v, want the text %q", i, n, texts[role])
		}
		if i%2 == 0 && n.key != got[i/2].key {
			t.Fatalf("the notice that went again has the key %s, before %s", n.key, got[i/2].key)
		}
	}
	if c.notices[0].key == c.notices[2].key {
		t.Fatalf("two roles with one key: %s", c.notices[0].key)
	}
	// One notice for each period.
	if p = c.round(time.Minute); len(c.notices) != 4 || len(p.Incidents) != 0 {
		t.Fatalf("notices %+v, incidents %+v", c.notices[4:], p.Incidents)
	}
	// nas returns with its models ready: each role is back on its first
	// model, and the admins get one low notice for each role.
	nas.setDown(false)
	p = c.round(time.Minute)
	if rolesText(p) != "decide(100) ready e4b@nas; note-taker(60) ready notes@nas; librarian(59) ready lib@nas" || len(c.notices) != 8 {
		t.Fatalf("roles %s, notices %+v", rolesText(p), c.notices[4:])
	}
	back := map[string]string{
		"decide":     "The role decide uses e4b, the first model of its route, again. From " + since + " it used g12, a later model of its route.",
		"note-taker": "The role note-taker uses notes, the first model of its route, again. From " + since + " it used g12, a later model of its route.",
	}
	for i, n := range c.notices[4:] {
		role := []string{"decide", "note-taker"}[i/2]
		if n.urgency != "low" || n.title != "A role uses its first model again" || n.text != back[role] || !strings.HasSuffix(n.key, "/"+admins[i%2]) ||
			!strings.HasPrefix(n.key, "placement-later-back:") {
			t.Fatalf("notice %d: %+v, want the text %q", i, n, back[role])
		}
	}
	if c.round(time.Minute); len(c.notices) != 8 {
		t.Fatalf("notices after the return: %+v", c.notices[8:])
	}
}

// A role that is back on its first model in 5 minutes or less gets no
// notice, also no notice of its return. The moves still record the switch.
func TestPlacementControllerShortLaterModel(t *testing.T) {
	nas := newEngineHost(24000, eng("e4b", "ready", 4000))
	studio := newEngineHost(24000, eng("g12", "ready", 9000))
	cat := newRoleCatalog(ctlModel("e4b", 4000), ctlModel("g12", 9000)).role("decide", "e4b", "g12")
	c := ctlEnv(t, map[string]*engineHost{"nas": nas, "studio": studio}, cat)
	c.round(0)
	nas.setDown(true)
	c.round(time.Minute)
	if p := c.round(61 * time.Second); rolesText(p) != "decide(100) ready g12@studio" || len(p.Moves) != 1 {
		t.Fatalf("roles %s, moves %+v", rolesText(p), p.Moves)
	}
	c.round(4 * time.Minute)
	nas.setDown(false)
	if p := c.round(time.Minute); rolesText(p) != "decide(100) ready e4b@nas" {
		t.Fatalf("roles %s", rolesText(p))
	}
	c.round(10 * time.Minute)
	if len(c.notices) != 0 {
		t.Fatalf("notices %+v", c.notices)
	}
}
