package compose

import (
	"cmp"
	"context"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	inferenceapi "github.com/catalystcommunity/magi/primitives/inference/api"
	modelsapi "github.com/catalystcommunity/magi/primitives/models/api"
)

// The placement controller (decision record 0016). Code, not a model,
// decides which host runs which model. A role is a task of the model
// catalog; its route is the models of the task in order. In each round,
// for each role in the order of importance, the controller keeps the
// first model of the route that a host has loaded, or it loads one on a
// host with room:
//
//   - It keeps each engine that serves a role. It makes a host stop an
//     engine only for a more important role (the host stops idle engines,
//     the least recently used first, so a load that needs a stop must
//     find only engines of less important roles). It does not stop an
//     engine that served a request in the hold of a request load.
//   - It sends one load at a time to each host. The memory of a load that
//     waits for a host is not free for a less important role.
//   - A host that is busy with the work of its owner gets no load, and the
//     models of its engines do not serve a role. Its agents still serve:
//     they use no GPU.
//   - A model of a decision role runs on a GPU: no provider, no agent, no
//     host without a GPU.
//
// A host that leaves while it served a role that then has no loaded model
// is an incident (decision record 0015); so is a decision role with no GPU
// model. A decision role that has no GPU model because its host left is a
// part of the incident of the host, with the reason: one event gives one
// notice. When that incident ends and the role still has no model, the
// role gets its own incident. The loads of the controller are the repair.
// The first notice of an incident waits while the repair runs, at most
// repairWait: a repair that ends in time is one low entry of the system
// feed. A repair that fails, no repair, or the end of the wait gives the
// notice with the loss class of the incident (loss.go).
//
// A role on a later model of its route goes back to an earlier one: the
// controller loads the earliest model before it that a host can load with
// no stop of an engine, by the rules of a first placement. The role stays
// on its model until the earlier one is ready; the controller does not
// stop the later model, and its hold ends. When such a load fails, or its
// host leaves or becomes busy, the controller does not try that model on
// that host for backPause.
//
// A role that goes to a later model of its route is a move, also when that
// model was loaded and the controller sends no load: "Last moves" tells
// it. This is not an incident: the role has a loaded model. When a role of
// importance laterImportance or more runs on a later model for more than
// laterAfter, the admins get one notice with urgency low, and one more
// when the role is back on its first model. A fallback can last hours when
// no host can load the first model.
//
// A role that a repair moved goes back to its home host: the host that
// served it before that host left. A repair model can hold GPU memory
// that the models of its host need, and a hold keeps it there. When the
// home host returns and can load the model of the role with no stop of an
// engine, the controller loads it there, with the rules and the pause of a
// load back to an earlier model. The role stays on the repair host until
// the model is ready at home. Then the controller releases the repair
// engine on the repair host (InferenceService release): else its hold
// keeps the memory for up to placeHold, and the first engine of that host
// has no room. When a different role uses the same engine there, the
// hold stays for that role. A further repair load does not change the
// home host. A role that moved for a different reason (a busy host, a
// route move) keeps its host.

const (
	// placeEvery is the time between two rounds when no host changes.
	placeEvery = time.Minute
	// hostGone: a host with no report for this long left.
	hostGone = 2 * time.Minute
	// placeHold is the hold of a load of the controller. The controller
	// loads the engine again when less than placeRefresh of its hold is
	// left, so that a role with no requests keeps its model.
	placeHold    = time.Hour
	placeRefresh = 30 * time.Minute
	// A model with no need in the catalog gets its first placement only on
	// a GPU that uses at most emptyGPUMib (a screen uses some memory), with
	// room for its file and fileMarginMib.
	emptyGPUMib   = 1024
	fileMarginMib = 2048
	// measureAgain: Magi sends the measure of the catalog again after this
	// time, so that the catalog keeps a recent one.
	measureAgain = 24 * time.Hour
	// measureWindow is the window of the catalog (the contract of measure):
	// a lower measure replaces the measure of the catalog only when that
	// one is this old. Before, the catalog changes nothing.
	measureWindow = 7 * 24 * time.Hour
	// measureJumpPct: a gpu_used measure of a host (the used memory of the
	// GPU, not of the engine process) can hold the memory of other work.
	// Magi sends it only when the need that the catalog makes of it (the
	// measure and needMarginMib) is at most this percent above the need of
	// the catalog. A per-process measure has no limit.
	measureJumpPct = 25
	// needMarginMib is the margin that the catalog adds to a measure
	// (measure in contracts/models.csil).
	needMarginMib = 512
	// placeKeep is the number of moves and incidents that the admin view
	// shows.
	placeKeep = 20
	// backPause: after a load back to an earlier model of a route, or to
	// the home host of a role, failed on a host, the controller does not
	// try that model there again for this time. Else a role goes back and
	// forth.
	backPause = 15 * time.Minute
	// A role of importance laterImportance or more that runs on a later
	// model of its route for more than laterAfter gets a notice. A short
	// fallback, for example while a host restarts, gets none.
	laterImportance = 60
	laterAfter      = 5 * time.Minute
)

// The default importance of the roles (TaskDefault importance).
const (
	importanceDecide     = 100
	importancePersona    = 80
	importanceNotes      = 60
	importanceBackground = 20
)

// roleImportance gives the importance of a task: its own, or the default
// for its name. The backup model of a code change runs for one round
// after a failure: a request loads it, and it holds no GPU before.
func roleImportance(t modelsapi.TaskDefault) uint64 {
	switch {
	case t.Importance != nil:
		return *t.Importance
	case decisionRole(t.Task):
		return importanceDecide
	case t.Task == "persona-turn" || strings.HasPrefix(t.Task, "persona."):
		return importancePersona
	case t.Task == "note-taker":
		return importanceNotes
	case t.Task == "step."+CodeChange+".backup":
		return 0
	}
	return importanceBackground
}

// decisionRole tells if task is a decision task ("decide",
// "decide.host"): its model must run on a GPU.
func decisionRole(task string) bool {
	return task == DecisionTask || strings.HasPrefix(task, DecisionTask+".")
}

// placeRole is a role with its route.
type placeRole struct {
	task       string
	importance uint64
	route      []modelsapi.Model
}

// routeItem is a model of a route that the controller can use: a model of
// the inference hosts (pm), or a provider (pm nil).
type routeItem struct {
	name  string
	pm    *placedModel
	agent bool
}

// items gives the models of the route of r that the controller considers.
// A decision role uses only the models of the inference hosts that are not
// agents, and only on a GPU. Another role ends its list at its first
// provider: the models after it get no request while it answers.
func (r placeRole) items() []routeItem {
	var out []routeItem
	for _, m := range r.route {
		pm := placedOf(m)
		agent := slices.Contains(m.Tags, "agent")
		if decisionRole(r.task) {
			if pm == nil || agent {
				continue
			}
			pm.GPU = true
		}
		out = append(out, routeItem{name: m.Name, pm: pm, agent: agent})
		if pm == nil {
			break
		}
	}
	return out
}

// placeAt is where a role was served.
type placeAt struct{ model, host string }

// placeHome is the home host of a role that a repair moved. sent: a load
// of the controller on the home host runs or ended ready; that load is
// the record of the move.
type placeHome struct {
	host string
	sent bool
}

// placeIncident is a health incident of the placement.
type placeIncident struct {
	subject, message string
	since, ended     time.Time
	// roles had no loaded model at the start of the incident.
	roles  []string
	repair []string
	// repairing: in the last round, each role of the incident with no
	// loaded model had a load that runs or waits for its host, and no load
	// for it failed. The first notice waits for the repair (repairWait).
	repairing bool
	// told: the admins got the notice; toldEnd: the notice of its end.
	told, toldEnd bool
}

// placeLater is a role on a later model of its route: model. first is the
// first model of the route, and why tells why the role does not use it.
// In the state of the controller, it is a period with its notices.
type placeLater struct {
	role, model, first, why string
	importance              uint64
	since, ended            time.Time
	// told: the admins got the notice; toldEnd: the notice that the role
	// is back on its first model.
	told, toldEnd bool
}

// placeState is the state of the placement controller. Its zero value is
// ready for use.
type placeState struct {
	mu sync.Mutex
	// first and at are the times of the first and of the last round.
	first, at time.Time
	roles     []magiapi.AdminRolePlacement
	// served is the model and the host of each role that had a model
	// loaded or loading in the last round.
	served map[string]placeAt
	// hosts are the hosts that reported, and did not leave since.
	hosts     map[string]bool
	moves     []magiapi.AdminPlacementMove
	incidents []*placeIncident
	// measureDenied: the catalog refused a measure (the token of Magi has
	// no models:measure); the log told it one time.
	measureDenied bool
	// sent is the last measure that Magi sent for each model.
	sent map[string]sentMeasure
	// jumps is the last gpu_used measure of each model that Magi did not
	// send because it was too far above the need; the log told it.
	jumps map[string]uint64
	// learned: the catalog had a learned need of the model in the last
	// round. ready: the engines (host@started_ms) of the model that were ready
	// in the last round. stale: the engines of the model that were ready
	// when its learned need was reset. Their gpu_used measure can be the
	// wrong one, so Magi does not send it until the engine stops.
	learned map[string]bool
	ready   map[string][]string
	stale   map[string][]string
	// back are the loads back to an earlier model of the route or to the
	// home host that run, by role. paused: the controller does not load the
	// model on the host for a role that goes back before this time.
	back   map[string]placeLoad
	paused map[placeAt]time.Time
	// home is the home host of each role that a repair moved, until the
	// role is ready there again.
	home map[string]placeHome
	// later are the periods of the roles on a later model of their route,
	// the oldest first, until the admins got the notice of the end.
	later []*placeLater
}

// sentMeasure is a measure that Magi sent: mib, when (at), and the time of
// the measure of the catalog in its answer (storedMs).
type sentMeasure struct {
	mib, storedMs uint64
	at            time.Time
}

// placeHost is a host in the plan of one round.
type placeHost struct {
	name string
	st   hostStatus
	// free is the free GPU memory, less the memory of the engines that
	// start and of the loads of this round or that wait for the host.
	free  uint64
	known bool
	// loading: a load runs on the host, or the round sends one.
	loading bool
	// uses is the importance of the most important role of each engine,
	// by its base model.
	uses map[string]uint64
	// planned are the engines of the loads of this round ("loading") and
	// of the loads that wait for the host ("waiting"), by base model. A
	// second role of the same engine needs no more memory.
	planned map[string]string
	// recent are the model names that served a request of Magi in the
	// hold of a request load.
	recent []string
}

// placeLoad is a load that the round sends.
type placeLoad struct {
	role, host, reason string
	pm                 placedModel
	// refresh: the engine is ready; the load renews its hold. back: the
	// role goes back to an earlier model of its route, or to its home host
	// (home). repair: the host of the role left. moved: the model is ready
	// on the home host, or the role goes to a later model of its route that
	// is loaded; the round sends no load and only records the move.
	// release: the role went home; the round ends the hold of pm on host,
	// the repair host, and sends no load.
	refresh, back, home, repair, moved, release bool
}

// placePlan is the result of the plan of one round. later are the ready
// roles on a later model of their route.
type placePlan struct {
	roles []magiapi.AdminRolePlacement
	loads []placeLoad
	later []placeLater
}

// planner makes the plan of one round.
type planner struct {
	hosts map[string]*placeHost
	names []string
	// last is where each role was served in the last round, and left the
	// hosts that left with the reason.
	last map[string]placeAt
	left map[string]string
	now  time.Time
	// paused: no load back to the model on the host before this time.
	paused map[placeAt]time.Time
	// home is the home host of each role that a repair moved.
	home map[string]placeHome
}

func newPlanner(reports map[string]hostStatus, last map[string]placeAt, left map[string]string, recent map[string][]string, loadRuns func(string) bool, now time.Time) *planner {
	p := &planner{hosts: map[string]*placeHost{}, last: last, left: left, now: now}
	for name, st := range reports {
		h := &placeHost{name: name, st: st, uses: map[string]uint64{}, planned: map[string]string{}, recent: recent[name]}
		h.free, h.known = freeMib(st.Status)
		for _, e := range st.Engines {
			if e.State == "starting" {
				h.loading = true
				h.free -= min(h.free, deref(e.NeedMib))
			}
		}
		h.loading = h.loading || len(st.Downloads) > 0 || loadRuns(name)
		p.hosts[name] = h
	}
	p.names = slices.Sorted(maps.Keys(p.hosts))
	return p
}

// loaded tells the state of pm on h: "ready", "loading", or "" when the
// host does not serve it. A host of the earlier program (one engine at a
// time) gets no placement. The engines of a busy host serve no role, but
// its agents do: an agent uses no GPU, and the host answers it also while
// the owner uses the machine.
func (h *placeHost) loaded(pm placedModel) string {
	if h.st.earlier || (pm.Pin != "" && pm.Pin != h.name) || (pm.GPU && !hasGPU(h.st.Status)) {
		return ""
	}
	e, ok := engineFor(h.st.Status, pm.Model)
	switch {
	case !ok && slices.Contains(h.st.Models, pm.Model):
		// An agent: a model name of the host with no engine.
		return "ready"
	case !ok || hostBusy(h.st.Status):
		return ""
	}
	switch e.State {
	case "ready":
		return "ready"
	case "starting":
		return "loading"
	}
	return ""
}

// room tells if h can start the engine e of pm for a role of importance,
// and if the host must stop idle engines for it; else why not.
func (h *placeHost) room(pm placedModel, e inferenceapi.EngineStatus, importance uint64) (stops, ok bool, why string) {
	if pm.NeedMib == 0 {
		why := h.empty(pm, e)
		return false, why == "", why
	}
	if !h.known {
		return false, false, "the host reports no GPU memory"
	}
	if total := totalMib(h.st.Status); pm.NeedMib > total {
		return false, false, fmt.Sprintf("the need of %d MiB is more than the %d MiB of the GPU", pm.NeedMib, total)
	}
	if h.free >= pm.NeedMib {
		return false, true, ""
	}
	// The host stops idle engines, the least recently used first, and
	// never one with a request in flight. Each engine that it can stop
	// must serve only less important roles. It must also have served no
	// request in the hold of a request load: else, in the gaps between
	// the model calls of a code change, the role and the code change take
	// the GPU from each other.
	var spare uint64
	// alone: no engine starts or stays next to e (an engine that starts
	// or a load of this round makes h loading). Then e needs only the total
	// memory of the GPU, as on the host (hasRoom).
	alone, idle := !h.loading, false
	for _, o := range h.st.Engines {
		if o.Model == e.Model || o.State != "ready" {
			continue
		}
		if o.InFlight > 0 {
			alone = false
			continue
		}
		if h.uses[o.Model] >= importance {
			return false, false, fmt.Sprintf("%d MiB free of %d MiB, and %s serves a role of the same or more importance", h.free, pm.NeedMib, o.Model)
		}
		if slices.ContainsFunc(o.Models, func(m string) bool { return slices.Contains(h.recent, m) }) {
			return false, false, fmt.Sprintf("%d MiB free of %d MiB, and %s served a request in the hold of a request load", h.free, pm.NeedMib, o.Model)
		}
		spare += engineMib(o)
		idle = true
	}
	if alone {
		return idle, true, ""
	}
	if h.free+spare >= pm.NeedMib {
		return true, true, ""
	}
	return false, false, fmt.Sprintf("%d MiB free of %d MiB", h.free+spare, pm.NeedMib)
}

// empty tells why the host cannot start e of a model with no known need,
// or "" when it can: one GPU is empty with room for the model file and a
// margin. Engines on the other GPUs of the host do not matter. The free
// memory of the host must also have that room after the engines that
// start and the loads of this round: a GPU that such a load can take is
// not empty.
func (h *placeHost) empty(pm placedModel, e inferenceapi.EngineStatus) string {
	var size uint64
	if pm.File != nil {
		size = pm.File.Size
	}
	for _, f := range h.st.ModelFiles {
		if size == 0 && slices.Contains(f.Engines, e.Model) {
			size = f.Size
		}
	}
	if size == 0 {
		return "the need of the model is not known, and the host reports no size of its model file"
	}
	want := (size+1<<20-1)>>20 + fileMarginMib
	var gpus []string
	room := false
	for i, g := range h.st.Gpus {
		if g.UsedMib == nil || g.TotalMib == nil {
			gpus = append(gpus, fmt.Sprintf("GPU %d reports no memory", i))
			continue
		}
		if *g.UsedMib <= emptyGPUMib && *g.TotalMib >= want {
			room = true
			break
		}
		gpus = append(gpus, fmt.Sprintf("GPU %d uses %d of %d MiB", i, *g.UsedMib, *g.TotalMib))
	}
	switch {
	case len(h.st.Gpus) == 0:
		return "the need of the model is not known, and the host reports no GPU"
	case !room:
		return fmt.Sprintf("the need of the model is not known, and no GPU is empty with %d MiB for its file and a margin: %s", want, strings.Join(gpus, ", "))
	case h.free < want:
		return fmt.Sprintf("the need of the model is not known; its file and a margin need %d MiB, and %d MiB are free after the engines that start and the loads of this round", want, h.free)
	}
	return ""
}

// reason tells why role needs a load.
func (p *planner) reason(role string) string {
	was, ok := p.last[role]
	if !ok {
		return "first placement"
	}
	if why := p.left[was.host]; why != "" {
		return fmt.Sprintf("host %s left: %s", was.host, why)
	}
	if h, ok := p.hosts[was.host]; ok && hostBusy(h.st.Status) {
		return fmt.Sprintf("host %s is busy with the work of its owner", was.host)
	}
	return fmt.Sprintf("%s stopped on %s", was.model, was.host)
}

// plan places the roles, the most important first.
func (p *planner) plan(roles []placeRole) placePlan {
	var out placePlan
	views := make([]magiapi.AdminRolePlacement, len(roles))
	served := make([]bool, len(roles))
	// at is the place in the route of the model that serves a ready role;
	// starts: an earlier model of the route starts on a host.
	at := make([]int, len(roles))
	starts := make([]bool, len(roles))
	// First the roles that a loaded model serves: they keep it. A ready
	// model comes before an earlier model that starts: the role goes back
	// to that one when it is ready.
	for i, r := range roles {
		views[i] = magiapi.AdminRolePlacement{Role: r.task, Importance: r.importance, State: "none"}
		if r.importance == 0 {
			views[i].State = "on_demand"
			served[i] = true
			continue
		}
		var name, host, state, early, earlyHost string
		var pm *placedModel
		for k, it := range r.items() {
			if it.pm == nil {
				break
			}
			h, st := p.loadedOn(r.task, *it.pm)
			if st == "" || (st == "loading" && state != "") {
				continue
			}
			if st == "loading" {
				early, earlyHost = it.name, h
			}
			name, host, state, pm, at[i] = it.name, h, st, it.pm, k
			if st == "ready" {
				break
			}
		}
		if state == "" {
			continue
		}
		views[i].State, views[i].Model, views[i].Host = state, ptr(name), ptr(host)
		if state == "ready" && early != "" {
			starts[i] = true
			views[i].Reason = ptr(fmt.Sprintf("%s loads on %s: the role goes back to it when it is ready", early, earlyHost))
		}
		// The model of the last round is earlier in the route: the role goes
		// to a later model with no load, and the moves record it.
		if was, ok := p.last[r.task]; ok && slices.ContainsFunc(r.items()[:at[i]], func(it routeItem) bool { return it.name == was.model }) {
			out.loads = append(out.loads, placeLoad{role: r.task, host: host, pm: *pm, moved: true,
				reason: fmt.Sprintf("%s is not loaded on a host (%s): the role uses %s, a later model of its route", was.model, p.reason(r.task), name)})
		}
		h := p.hosts[host]
		if e, ok := engineFor(h.st.Status, pm.Model); ok {
			h.uses[e.Model] = max(h.uses[e.Model], r.importance)
		}
		served[i] = true
	}
	// Then a load for each other role, in the order of importance.
	for i, r := range roles {
		if served[i] {
			continue
		}
		var whys []string
		for _, it := range r.items() {
			if it.pm == nil {
				views[i].State, views[i].Model = "provider", ptr(it.name)
				break
			}
			if it.agent {
				whys = append(whys, it.name+": its host does not serve it")
				continue
			}
			host, state, l, why := p.place(r, *it.pm, false)
			if why != "" {
				whys = append(whys, it.name+": "+why)
				continue
			}
			views[i].State, views[i].Model, views[i].Host = state, ptr(it.name), ptr(host)
			if state == "waiting" {
				views[i].Reason = ptr("the host loads a different model now")
			}
			if l != nil {
				views[i].Reason = ptr(l.reason)
				out.loads = append(out.loads, *l)
			}
			break
		}
		if views[i].State == "none" {
			if len(whys) == 0 {
				whys = []string{"the route has no model of the inference hosts"}
				if decisionRole(r.task) {
					whys = []string{"the route has no GPU model"}
				}
			}
			views[i].Reason = ptr(strings.Join(whys, "; "))
		}
	}
	// Then a role on a later model of its route goes back to the earliest
	// model before it that a host can load with no stop (decision record
	// 0016): else a fallback never ends. The roles with no model come
	// first: this load does not take their memory. The role stays on its
	// model until the earlier one is ready. The plan keeps why the role is
	// not on its first model, for the notice of a long fallback.
	for i, r := range roles {
		if views[i].State != "ready" || at[i] == 0 {
			continue
		}
		var whys []string
		for _, it := range r.items()[:at[i]] {
			if starts[i] {
				break
			}
			if it.agent {
				whys = append(whys, it.name+": its host does not serve it")
				continue
			}
			host, _, l, why := p.place(r, *it.pm, true)
			if why != "" {
				whys = append(whys, it.name+": "+why)
				continue
			}
			if l != nil {
				l.back = true
				l.reason = fmt.Sprintf("back to an earlier model of the route; the role stays on %s until it is ready", deref(views[i].Model))
				out.loads = append(out.loads, *l)
			}
			views[i].Reason = ptr(fmt.Sprintf("%s loads on %s: the role goes back to it when it is ready", it.name, host))
			starts[i] = true
			break
		}
		if starts[i] {
			whys = []string{deref(views[i].Reason)}
		}
		out.later = append(out.later, placeLater{role: r.task, importance: r.importance, model: deref(views[i].Model), first: r.items()[0].name, why: strings.Join(whys, "; ")})
	}
	// Then a role that a repair moved goes back to its home host with its
	// model, by the same rules: a repair model can hold GPU memory that the
	// models of its host need. A role that goes back to an earlier model
	// does not also go home. loadedOn moves the role when its model is ready
	// at home.
	for i, r := range roles {
		home, ok := p.home[r.task]
		if !ok || views[i].State != "ready" || starts[i] {
			continue
		}
		on, name, pm := deref(views[i].Host), deref(views[i].Model), r.items()[at[i]].pm
		h := p.hosts[home.host]
		going := ptr(fmt.Sprintf("%s loads on %s: the role goes back to its host when it is ready", name, home.host))
		switch {
		case on == home.host:
			// The role is home in this round. A model that was still ready at
			// home needed no load of the controller: the move gets a record.
			was := p.last[r.task]
			if was.host != on && !home.sent {
				out.loads = append(out.loads, placeLoad{role: r.task, host: on, pm: *pm, reason: fmt.Sprintf("back to its host %s after the repair", on), moved: true})
			}
			// The repair engine serves no role now: its hold ends. uses has
			// each role of this round, also those that a load places.
			rh, rpm := p.hosts[was.host], p.routeModel(roles, magiapi.AdminRolePlacement{Role: r.task, Model: ptr(was.model)})
			if was.host == on || rh == nil || rpm == nil {
				continue
			}
			if e, ok := engineFor(rh.st.Status, rpm.Model); ok && e.HoldUntilMs != nil && rh.uses[e.Model] == 0 {
				out.loads = append(out.loads, placeLoad{role: r.task, host: was.host, pm: *rpm, reason: fmt.Sprintf("the role went back to its host %s", on), release: true})
			}
			continue
		case h == nil || (pm.Pin != "" && pm.Pin != home.host):
			continue
		case h.loaded(*pm) == "loading":
			views[i].Reason = going
			continue
		}
		pinned := *pm
		pinned.Pin = home.host
		_, _, l, why := p.place(r, pinned, true)
		if why != "" {
			continue
		}
		if l != nil {
			l.pm, l.back, l.home = *pm, true, true
			l.reason = fmt.Sprintf("back to its host %s after the repair; the role stays on %s until it is ready", home.host, on)
			out.loads = append(out.loads, *l)
		}
		views[i].Reason = going
	}
	// A ready engine of a role keeps its hold.
	for _, v := range views {
		if v.State != "ready" || v.Host == nil {
			continue
		}
		h := p.hosts[*v.Host]
		pm := p.routeModel(roles, v)
		if pm == nil || h.loading || h.st.earlier {
			continue
		}
		e, ok := engineFor(h.st.Status, pm.Model)
		if !ok || e.HoldUntilMs == nil || time.UnixMilli(int64(*e.HoldUntilMs)).Sub(p.now) >= placeRefresh {
			continue
		}
		h.loading = true
		out.loads = append(out.loads, placeLoad{role: v.Role, host: h.name, pm: *pm, reason: "hold", refresh: true})
	}
	out.roles = views
	return out
}

// routeModel gives the placed model of the view of a role.
func (p *planner) routeModel(roles []placeRole, v magiapi.AdminRolePlacement) *placedModel {
	for _, r := range roles {
		if r.task != v.Role {
			continue
		}
		for _, it := range r.items() {
			if it.pm != nil && it.name == deref(v.Model) {
				return it.pm
			}
		}
	}
	return nil
}

// loadedOn gives the host that serves pm for role, and the state there:
// the home host of a role that a repair moved when pm is ready there, so
// that the role goes home; then the host of the last round when pm is
// still ready there, so that a role that moved for a different reason does
// not move back to a host that returns; else a ready host first.
func (p *planner) loadedOn(role string, pm placedModel) (string, string) {
	for _, host := range []string{p.home[role].host, p.last[role].host} {
		if h := p.hosts[host]; h != nil && h.loaded(pm) == "ready" {
			return host, "ready"
		}
	}
	host, state := "", ""
	for _, name := range p.names {
		switch p.hosts[name].loaded(pm) {
		case "ready":
			return name, "ready"
		case "loading":
			if host == "" {
				host, state = name, "loading"
			}
		}
	}
	return host, state
}

// place finds a host for a load of pm for role r, and the state of the
// role: "loading" (l is the load, or nil when the load of a more
// important role starts the same engine) or "waiting" (the best host
// loads a different model now; the memory stays for this role). why: no
// host can load it. back: the role goes back to an earlier model of its
// route. Then only a host that loads nothing now and stops no engine for
// pm can load it, as for a model of the route after the first, and not a
// host where such a load of pm failed in the last backPause.
func (p *planner) place(r placeRole, pm placedModel, back bool) (host, state string, l *placeLoad, why string) {
	type cand struct {
		h     *placeHost
		stops bool
	}
	var cands []cand
	var whys []string
	for _, name := range p.names {
		h := p.hosts[name]
		if pm.Pin != "" && name != pm.Pin {
			continue
		}
		e, ok := engineFor(h.st.Status, pm.Model)
		if ok && h.planned[e.Model] != "" && (!pm.GPU || hasGPU(h.st.Status)) {
			return name, h.planned[e.Model], nil, ""
		}
	}
	for _, name := range p.names {
		h := p.hosts[name]
		if pm.Pin != "" && name != pm.Pin {
			continue
		}
		e, ok := engineFor(h.st.Status, pm.Model)
		switch {
		case h.st.earlier || !ok:
			continue
		case hostBusy(h.st.Status):
			whys = append(whys, name+" is busy")
			continue
		case pm.GPU && !hasGPU(h.st.Status):
			whys = append(whys, name+" has no GPU")
			continue
		case e.State != "off":
			whys = append(whys, fmt.Sprintf("the engine on %s is %s", name, e.State))
			continue
		case back && h.loading:
			whys = append(whys, name+" loads a different model now")
			continue
		case back && p.now.Before(p.paused[placeAt{pm.Name, name}]):
			whys = append(whys, fmt.Sprintf("a load of it on %s did not end ready in the last %d minutes", name, int(backPause.Minutes())))
			continue
		}
		stops, ok, why := h.room(pm, e, r.importance)
		if !ok {
			whys = append(whys, name+": "+why)
			continue
		}
		if back && stops {
			whys = append(whys, name+" must stop an engine for it")
			continue
		}
		cands = append(cands, cand{h, stops})
	}
	if len(cands) == 0 {
		if len(whys) == 0 {
			return "", "", nil, "no host has an engine for it"
		}
		return "", "", nil, strings.Join(whys, ", ")
	}
	sort.SliceStable(cands, func(a, b int) bool {
		ca, cb := cands[a], cands[b]
		if ca.h.loading != cb.h.loading {
			return !ca.h.loading
		}
		if ca.stops != cb.stops {
			return !ca.stops
		}
		return ca.h.free > cb.h.free
	})
	c := cands[0]
	// The memory of the load, or of the load that waits, is not free for
	// a less important role. A model with no known need takes all free
	// memory of the host in this round: the next rounds see what it uses.
	if pm.NeedMib == 0 {
		c.h.free = 0
	} else {
		c.h.free -= min(c.h.free, pm.NeedMib)
	}
	e, _ := engineFor(c.h.st.Status, pm.Model)
	c.h.uses[e.Model] = max(c.h.uses[e.Model], r.importance)
	if c.h.loading {
		c.h.planned[e.Model] = "waiting"
		return c.h.name, "waiting", nil, ""
	}
	c.h.loading, c.h.planned[e.Model] = true, "loading"
	load := &placeLoad{role: r.task, host: c.h.name, pm: pm, reason: p.reason(r.task), repair: !back && p.left[p.last[r.task].host] != ""}
	if c.stops {
		load.reason += "; the host stops idle engines of less important roles"
	}
	return c.h.name, "loading", load, ""
}

// placeReports gives the reports of the hosts for the placement, and the
// hosts that left with the reason. A host that did not answer the last
// call keeps its last report for hostGone: a short break moves nothing.
func (ih *InferenceHosts) placeReports(ctx context.Context) (map[string]hostStatus, map[string]string) {
	cur := ih.current(ctx)
	now := ih.clock()
	connected := map[string]bool{}
	for _, a := range ih.Pool.Agents() {
		connected[a.Name] = a.Connected
	}
	ih.mu.Lock()
	defer ih.mu.Unlock()
	left := map[string]string{}
	for h, r := range ih.last {
		_, ok := cur[h]
		switch {
		case !connected[h]:
			left[h] = "the connection ended"
			delete(cur, h)
		case !ok && now.Sub(r.at) >= hostGone:
			left[h] = "no report for 2 minutes"
		case !ok:
			cur[h] = r.st
		}
	}
	return cur, left
}

// PlaceWatch runs the placement controller each minute, and when a host
// connects, leaves, or reports a change, until ctx ends.
func (s *System) PlaceWatch(ctx context.Context) {
	ih := s.InferenceHosts
	if ih == nil || ih.Pool == nil || s.Router == nil || s.Router.Catalog == nil {
		return
	}
	t := time.NewTicker(placeEvery)
	defer t.Stop()
	for {
		s.placeRound(ctx, s.callNotice)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-ih.changes():
		}
	}
}

// placeRound is one round of the placement controller: it learns the
// memory needs, places the roles, sends the loads, and tells the admins
// the incidents and their ends.
func (s *System) placeRound(ctx context.Context, tell func(context.Context, string, callNotice) error) {
	ih, r := s.InferenceHosts, s.Router
	reports, left := ih.placeReports(ctx)
	if ctx.Err() != nil {
		return
	}
	now := ih.clock()
	cctx, cancel := r.ctx(ctx)
	ml, err := r.Catalog.ListModels(cctx, modelsapi.ListModelsRequest{IncludeDisabled: ptr(true)})
	cancel()
	if err != nil {
		s.Log.Warn("placement: model catalog", "err", err)
		return
	}
	s.learnNeeds(ctx, reports, ml.Models, now)
	roles, err := s.placeRoles(ctx)
	if err != nil {
		s.Log.Warn("placement: model catalog", "err", err)
		return
	}
	pc := &s.placing
	pc.mu.Lock()
	last := maps.Clone(pc.served)
	s.watchBack(reports, left, now)
	paused, home := maps.Clone(pc.paused), maps.Clone(pc.home)
	pc.mu.Unlock()
	p := ih.placer()
	pl := newPlanner(reports, last, left, ih.servedSince(now.Add(-p.Hold)), func(host string) bool {
		l := p.hostLock(host)
		if !l.TryLock() {
			return true
		}
		l.Unlock()
		return false
	}, now)
	pl.paused, pl.home = paused, home
	plan := pl.plan(roles)
	// A load of a request reads the roles of the engines (hasRoom). The
	// round makes a new map: a reader can keep the one that it has.
	uses := map[string]map[string]uint64{}
	for name, h := range pl.hosts {
		uses[name] = h.uses
	}
	ih.mu.Lock()
	ih.uses = uses
	ih.mu.Unlock()
	var moves []magiapi.AdminPlacementMove
	for _, l := range plan.loads {
		var err error
		if l.release {
			if err = ih.placeRelease(ctx, l); err != nil {
				// The hold ends at its time.
				s.Log.Warn("placement: release", "role", l.role, "model", l.pm.Name, "host", l.host, "reason", l.reason, "err", err)
			} else {
				s.Log.Info("placement: release", "role", l.role, "model", l.pm.Name, "host", l.host, "reason", l.reason)
			}
			continue
		}
		if !l.moved {
			err = ih.placeLoad(ctx, l)
		}
		if l.refresh {
			if err != nil {
				s.Log.Warn("placement: hold", "host", l.host, "model", l.pm.Name, "err", err)
			}
			continue
		}
		mv := magiapi.AdminPlacementMove{AtMs: uint64(now.UnixMilli()), Role: l.role, Model: l.pm.Name, Host: l.host, Reason: l.reason}
		if err != nil {
			mv.Error = ptr(err.Error())
			s.Log.Warn("placement: load", "role", l.role, "model", l.pm.Name, "host", l.host, "reason", l.reason, "err", err)
		} else if l.moved {
			s.Log.Info("placement: move", "role", l.role, "model", l.pm.Name, "host", l.host, "reason", l.reason)
		} else {
			s.Log.Info("placement: load", "role", l.role, "model", l.pm.Name, "host", l.host, "reason", l.reason)
		}
		pc.mu.Lock()
		switch {
		case l.back && err != nil:
			s.pauseBack(l, "the load failed: "+err.Error(), now)
		case l.back:
			if pc.back == nil {
				pc.back = map[string]placeLoad{}
			}
			pc.back[l.role] = l
			if h, ok := pc.home[l.role]; ok && l.home {
				h.sent = true
				pc.home[l.role] = h
			}
		case l.repair:
			// The host of the last round left: it is the home host. A
			// further repair load keeps the first home host.
			if _, ok := pc.home[l.role]; !ok {
				if pc.home == nil {
					pc.home = map[string]placeHome{}
				}
				pc.home[l.role] = placeHome{host: last[l.role].host}
			}
		}
		pc.mu.Unlock()
		moves = append(moves, mv)
	}
	s.notePlacement(now, reports, left, plan.roles, plan.later, moves)
	s.placeNotices(ctx, tell)
}

// watchBack follows the loads back to an earlier model of a route or to
// the home host. A load ends when its engine is ready: then the role is on
// it. A role on an earlier model of its route moved for the route: it has
// no home host now. When the engine does not start, or its host leaves or
// becomes busy, the controller does not try the model on that host again
// for backPause. pc.mu is held.
func (s *System) watchBack(reports map[string]hostStatus, left map[string]string, now time.Time) {
	pc := &s.placing
	maps.DeleteFunc(pc.paused, func(_ placeAt, until time.Time) bool { return !now.Before(until) })
	for _, role := range slices.Sorted(maps.Keys(pc.back)) {
		l := pc.back[role]
		st, ok := reports[l.host]
		var why string
		switch {
		case left[l.host] != "":
			why = fmt.Sprintf("host %s left: %s", l.host, left[l.host])
		case !ok:
			why = fmt.Sprintf("host %s sent no report", l.host)
		case hostBusy(st.Status):
			why = fmt.Sprintf("host %s is busy with the work of its owner", l.host)
		default:
			e, _ := engineFor(st.Status, l.pm.Model)
			switch e.State {
			case "starting":
				continue
			case "ready":
				delete(pc.back, role)
				if !l.home {
					delete(pc.home, role)
				}
				continue
			}
			why = fmt.Sprintf("the engine is %s", cmp.Or(e.State, "absent"))
			if e.Reason != nil {
				why += ": " + *e.Reason
			}
		}
		s.pauseBack(l, why, now)
	}
}

// pauseBack ends the load back of l: the controller does not try its model
// on its host again for backPause. pc.mu is held.
func (s *System) pauseBack(l placeLoad, why string, now time.Time) {
	pc := &s.placing
	delete(pc.back, l.role)
	if pc.paused == nil {
		pc.paused = map[placeAt]time.Time{}
	}
	pc.paused[placeAt{l.pm.Name, l.host}] = now.Add(backPause)
	what := "the load back to an earlier model of the route"
	if h, ok := pc.home[l.role]; ok && l.home {
		what = "the load back to the home host of the role"
		h.sent = false
		pc.home[l.role] = h
	}
	s.Log.Warn("placement: "+what+" did not end ready; the controller does not try the model on the host for 15 minutes",
		"role", l.role, "model", l.pm.Name, "host", l.host, "reason", why)
}

// servedSince gives the model names of each host that served a request of
// Magi after t.
func (ih *InferenceHosts) servedSince(t time.Time) map[string][]string {
	ih.mu.Lock()
	defer ih.mu.Unlock()
	out := map[string][]string{}
	for host, models := range ih.served {
		for m, at := range models {
			if at.After(t) {
				out[host] = append(out[host], m)
			}
		}
	}
	return out
}

// placeLoad sends one load of the controller. It does not wait for the
// engine: the next rounds see it. A load of a request on the same host
// at this moment makes it skip this one.
func (ih *InferenceHosts) placeLoad(ctx context.Context, l placeLoad) error {
	lock := ih.placer().hostLock(l.host)
	if !lock.TryLock() {
		return fmt.Errorf("a different load runs on %s", l.host)
	}
	defer lock.Unlock()
	req, err := inferenceapi.EncodeLoadRequest(inferenceapi.LoadRequest{Model: l.pm.Model, HoldSeconds: ptr(uint64(placeHold.Seconds())), File: l.pm.File})
	if err != nil {
		return err
	}
	return ih.placeCall(ctx, l.host, "load", req)
}

// placeRelease ends the hold of the engine of l.pm on l.host. The host
// stops the engine when no request is in flight.
func (ih *InferenceHosts) placeRelease(ctx context.Context, l placeLoad) error {
	req, err := inferenceapi.EncodeReleaseRequest(inferenceapi.ReleaseRequest{Model: l.pm.Model})
	if err != nil {
		return err
	}
	return ih.placeCall(ctx, l.host, "release", req)
}

// placeCall calls op of the controller on host, and keeps the status of
// the answer.
func (ih *InferenceHosts) placeCall(ctx context.Context, host, op string, req []byte) error {
	ctx, cancel := context.WithTimeout(ctx, ih.wait())
	defer cancel()
	// The key of the hosts, never a token of the context.
	st, err := hostCall(rpc.WithToken(ctx, ih.Key), ih.client(host), op, req)
	if err != nil {
		return err
	}
	ih.note(host, st)
	return nil
}

// placeRoles gives the roles with their routes: the tasks of the catalog,
// the most important first, then by name.
func (s *System) placeRoles(ctx context.Context) ([]placeRole, error) {
	r := s.Router
	cctx, cancel := r.ctx(ctx)
	ts, err := r.Catalog.ListTasks(cctx, modelsapi.ListTasksRequest{})
	cancel()
	if err != nil {
		return nil, err
	}
	var roles []placeRole
	for _, t := range ts.Tasks {
		role := placeRole{task: t.Task, importance: roleImportance(t)}
		if role.importance > 0 {
			cctx, cancel := r.ctx(ctx)
			res, err := r.Catalog.Select(cctx, modelsapi.SelectRequest{Task: ptr(t.Task)})
			cancel()
			if err != nil {
				return nil, err
			}
			for _, c := range res.Candidates {
				role.route = append(role.route, c.Model)
			}
		}
		roles = append(roles, role)
	}
	sort.SliceStable(roles, func(a, b int) bool {
		if roles[a].importance != roles[b].importance {
			return roles[a].importance > roles[b].importance
		}
		return roles[a].task < roles[b].task
	})
	return roles, nil
}

// learnNeeds records the GPU memory of each ready engine for the models
// of the catalog that the engine serves (measure). Magi sends only a
// measure that changes the catalog: a higher one, the same one when the
// measure of the catalog is measureAgain old, and a lower one when it is
// measureWindow old. The catalog does not change a need that an operator
// set by hand: Magi does not send a measure for such a model. The clocks
// of Magi and of the catalog can differ: Magi does not send a measure
// that the catalog refused again before measureAgain, while the measure
// of the catalog stays the same. A gpu_used measure that would make the
// need more than measureJumpPct higher is not sent: the log tells it, and
// an operator can reset the need (admin-reset-need, or reset_need of the
// catalog). After a reset, the gpu_used measure of an engine that was
// ready before it is not sent: it can be the wrong measure. A gpu_used
// measure that the host took before the start of the engine (measured_ms)
// is of an earlier start: it is not sent.
func (s *System) learnNeeds(ctx context.Context, reports map[string]hostStatus, models []modelsapi.Model, now time.Time) {
	// The ready engines of each model, with their measures. key names one
	// start of an engine: a new start has a new started_ms.
	type engineMeasure struct {
		key     string
		mib     uint64
		gpuUsed bool
	}
	ready := map[string][]engineMeasure{}
	for host, st := range reports {
		for _, e := range st.Engines {
			if e.State != "ready" {
				continue
			}
			em := engineMeasure{key: fmt.Sprintf("%s@%d", host, deref(e.StartedMs)), mib: deref(e.UsedMib), gpuUsed: deref(e.UsedMeasure) == "gpu_used"}
			// The host keeps the measure of an earlier start until this
			// start takes its own one time after ready: the earlier
			// measure is not one of this engine, and can be the wrong one
			// that a reset removed.
			if em.gpuUsed && deref(e.MeasuredMs) <= deref(e.StartedMs) {
				em.mib = 0
			}
			for _, n := range e.Models {
				ready[n] = append(ready[n], em)
			}
		}
	}
	r, pc := s.Router, &s.placing
	for _, m := range models {
		in := m.Inference
		if in == nil || (in.NeedMib != nil && in.NeedMeasured == nil) {
			continue
		}
		var keys []string
		for _, em := range ready[m.Endpoint.Model] {
			keys = append(keys, em.key)
		}
		pc.mu.Lock()
		if pc.learned == nil {
			pc.learned, pc.ready, pc.stale = map[string]bool{}, map[string][]string{}, map[string][]string{}
		}
		if pc.learned[m.Name] && in.NeedMeasured == nil && len(pc.ready[m.Name]) > 0 {
			// The need was reset since the last round (through Magi or
			// the catalog).
			pc.stale[m.Name] = slices.Clone(pc.ready[m.Name])
			s.Log.Info("placement: the learned need was reset; Magi waits for a new engine start for a gpu_used measure", "model", m.Name, "engines", strings.Join(pc.ready[m.Name], ","))
		}
		// An engine stopped when its host reports it no more. A host with
		// no report in this round (a short break of its connection) can
		// still run it.
		pc.stale[m.Name] = slices.DeleteFunc(pc.stale[m.Name], func(k string) bool {
			host, _, _ := strings.Cut(k, "@")
			_, reported := reports[host]
			return reported && !slices.Contains(keys, k)
		})
		if len(pc.stale[m.Name]) == 0 {
			delete(pc.stale, m.Name)
		}
		stale := pc.stale[m.Name]
		pc.learned[m.Name], pc.ready[m.Name] = in.NeedMeasured != nil, keys
		pc.mu.Unlock()
		// The highest per-process measure (also of a host that does not
		// tell how it measured), and the highest gpu_used measure.
		var mib, g uint64
		for _, em := range ready[m.Endpoint.Model] {
			switch {
			case !em.gpuUsed:
				mib = max(mib, em.mib)
			case !slices.Contains(stale, em.key):
				g = max(g, em.mib)
			}
		}
		if g > mib {
			if need := deref(in.NeedMib); need > 0 && (g+needMarginMib)*100 > need*(100+measureJumpPct) {
				pc.mu.Lock()
				told := pc.jumps[m.Name] == g
				if pc.jumps == nil {
					pc.jumps = map[string]uint64{}
				}
				pc.jumps[m.Name] = g
				pc.mu.Unlock()
				if !told {
					s.Log.Warn("placement: a gpu_used measure is too far above the need; Magi does not send it (magi admin reset-need resets the need)",
						"model", m.Name, "mib", g, "need_mib", need, "limit_pct", measureJumpPct)
				}
			} else {
				mib = g
			}
		}
		if mib == 0 {
			continue
		}
		if mm := in.NeedMeasured; mm != nil {
			age := now.Sub(time.UnixMilli(int64(mm.AtMs)))
			if mib < mm.Mib && age < measureWindow || mib == mm.Mib && age < measureAgain {
				continue
			}
			pc.mu.Lock()
			was, ok := pc.sent[m.Name]
			pc.mu.Unlock()
			if ok && mib == was.mib && mm.AtMs == was.storedMs && now.Sub(was.at) < measureAgain {
				continue
			}
		}
		cctx, cancel := r.ctx(ctx)
		got, err := r.Catalog.Measure(cctx, modelsapi.MeasureRequest{Name: m.Name, Mib: mib})
		cancel()
		if rpc.CodeOf(err) == 403 {
			// The same refusal for each model: one line in the log.
			pc.mu.Lock()
			told := pc.measureDenied
			pc.measureDenied = true
			pc.mu.Unlock()
			if !told {
				s.Log.Warn("placement: the catalog refuses the measures; the service token of Magi needs models:measure", "err", err)
			}
			return
		}
		if err != nil {
			s.Log.Warn("placement: measure", "model", m.Name, "err", err)
			continue
		}
		var stored uint64
		if got.Inference != nil {
			if mm := got.Inference.NeedMeasured; mm != nil {
				stored = mm.AtMs
			}
			s.Log.Info("placement: measure", "model", m.Name, "mib", mib, "need_mib", deref(got.Inference.NeedMib))
		}
		pc.mu.Lock()
		if pc.sent == nil {
			pc.sent = map[string]sentMeasure{}
		}
		pc.sent[m.Name] = sentMeasure{mib: mib, storedMs: stored, at: now}
		// A reset before the next round must find the need that this
		// measure made.
		pc.learned[m.Name] = stored > 0
		pc.mu.Unlock()
	}
}

// AdminResetNeed removes the need that the catalog learned for a model
// (reset_need of the catalog), for example after a wrong measure. Magi
// forgets what it sent and logged for the model, so that the next round
// sends a measure again. The next round finds the reset (learnNeeds): a
// gpu_used measure must come from an engine that starts after it.
func (m *Service) AdminResetNeed(ctx context.Context, req magiapi.AdminResetNeedRequest) (magiapi.AdminResetNeedResponse, error) {
	if err := m.S.isOperator(ctx); err != nil {
		return magiapi.AdminResetNeedResponse{}, err
	}
	if req.Name == "" {
		return magiapi.AdminResetNeedResponse{}, rpc.Invalid("name is required")
	}
	r := m.S.Router
	if r == nil || r.Catalog == nil {
		return magiapi.AdminResetNeedResponse{}, rpc.Unavailable("this Magi has no model catalog")
	}
	cctx, cancel := r.ctx(ctx)
	res, err := r.Catalog.ResetNeed(cctx, modelsapi.ResetNeedRequest{Name: req.Name})
	cancel()
	if err != nil {
		return magiapi.AdminResetNeedResponse{}, err
	}
	pc := &m.S.placing
	pc.mu.Lock()
	delete(pc.sent, req.Name)
	delete(pc.jumps, req.Name)
	pc.mu.Unlock()
	out := magiapi.AdminResetNeedResponse{Name: req.Name}
	if res.Was != nil {
		out.WasMib = ptr(res.Was.Mib)
	}
	m.S.Log.Info("placement: need reset", "model", req.Name, "was_mib", deref(out.WasMib))
	return out, nil
}

// notePlacement keeps the result of a round, opens and ends the
// incidents, and the periods of the roles on a later model of their route.
func (s *System) notePlacement(now time.Time, reports map[string]hostStatus, left map[string]string, roles []magiapi.AdminRolePlacement, later []placeLater, moves []magiapi.AdminPlacementMove) {
	pc := &s.placing
	pc.mu.Lock()
	defer pc.mu.Unlock()
	state := map[string]magiapi.AdminRolePlacement{}
	for _, v := range roles {
		state[v.Role] = v
	}
	if pc.hosts == nil {
		pc.hosts = map[string]bool{}
	}
	// A host that left while it served a role that has no loaded model now.
	for _, h := range slices.Sorted(maps.Keys(left)) {
		if !pc.hosts[h] {
			continue
		}
		delete(pc.hosts, h)
		var lost []string
		for role, at := range pc.served {
			if at.host == h && state[role].State != "ready" {
				lost = append(lost, role)
			}
		}
		if len(lost) == 0 {
			s.Log.Info("placement: inference host left; each of its roles has a loaded model", "host", h, "why", left[h])
			continue
		}
		slices.Sort(lost)
		// A decision role with no GPU model gets no incident of its own
		// while this one is open: one event, one notice. Its reason is here.
		named := slices.Clone(lost)
		for i, role := range lost {
			if v := state[role]; decisionRole(role) && v.State == "none" {
				named[i] += " (" + deref(v.Reason) + ")"
			}
		}
		pc.open(&placeIncident{subject: "inference/" + h, since: now, roles: lost,
			message: fmt.Sprintf("Inference host %s left (%s). Roles with no loaded model: %s.", h, left[h], strings.Join(named, ", "))})
	}
	for h := range reports {
		pc.hosts[h] = true
	}
	// A decision role with no GPU model. After a start, the hosts connect
	// in the first minutes. An open incident that has the role (its own,
	// or the incident of a host that left) tells it already. When that
	// incident ends and the role still has no model, the next round opens
	// the incident of the role.
	if pc.first.IsZero() {
		pc.first = now
	}
	if now.Sub(pc.first) >= claimOutage {
		for _, v := range roles {
			if !decisionRole(v.Role) || v.State != "none" || slices.ContainsFunc(pc.incidents, func(inc *placeIncident) bool {
				return inc.ended.IsZero() && slices.Contains(inc.roles, v.Role)
			}) {
				continue
			}
			pc.open(&placeIncident{subject: "role/" + v.Role, since: now, roles: []string{v.Role},
				message: fmt.Sprintf("No GPU model of the decision role %s can be placed: %s.", v.Role, deref(v.Reason))})
		}
	}
	// The loads of this round repair the open incidents; an incident ends
	// when each of its roles has a loaded model. A role that loads, or that
	// waits for a host that loads a different model, has a repair that
	// runs, unless its load of this round failed.
	for _, inc := range pc.incidents {
		if !inc.ended.IsZero() {
			continue
		}
		failed := map[string]bool{}
		for _, mv := range moves {
			if !slices.Contains(inc.roles, mv.Role) {
				continue
			}
			line := fmt.Sprintf("load %s on %s for %s", mv.Model, mv.Host, mv.Role)
			if mv.Error != nil {
				line += " failed: " + *mv.Error
				failed[mv.Role] = true
			}
			inc.repair = append(inc.repair, line)
		}
		if !slices.ContainsFunc(inc.roles, func(r string) bool { return state[r].State != "ready" }) {
			inc.ended = now
		}
		inc.repairing = !slices.ContainsFunc(inc.roles, func(r string) bool {
			st := state[r].State
			return failed[r] || (st != "ready" && st != "loading" && st != "waiting")
		})
	}
	// A role with no model now keeps the place where it was served last:
	// the reason of its next load names it.
	pc.at, pc.roles = now, roles
	served := map[string]placeAt{}
	for _, v := range roles {
		if h, ok := pc.home[v.Role]; ok && v.State == "ready" && deref(v.Host) == h.host {
			delete(pc.home, v.Role)
		}
		if (v.State == "ready" || v.State == "loading") && v.Host != nil {
			served[v.Role] = placeAt{model: deref(v.Model), host: *v.Host}
		} else if at, ok := pc.served[v.Role]; ok {
			served[v.Role] = at
		}
	}
	pc.served = served
	pc.moves = append(slices.Clone(moves), pc.moves...)
	pc.moves = pc.moves[:min(len(pc.moves), placeKeep)]
	pc.noteLater(now, state, later)
}

// noteLater opens and ends the periods in which a role of importance
// laterImportance or more runs on a later model of its route. A period
// ends when the role is ready on its first model. A period that ends
// before its notice goes with no notice. A period with a notice stays
// open while the role has no ready model: its end has a notice. pc.mu is
// held.
func (pc *placeState) noteLater(now time.Time, state map[string]magiapi.AdminRolePlacement, later []placeLater) {
	on := map[string]placeLater{}
	for _, l := range later {
		on[l.role] = l
	}
	keep := pc.later[:0]
	for _, l := range pc.later {
		cur, ok := on[l.role]
		switch {
		case !l.ended.IsZero():
			if l.toldEnd {
				continue
			}
		case ok && cur.importance >= laterImportance:
			l.model, l.why = cur.model, cur.why
			delete(on, l.role)
		case !l.told:
			continue
		case !ok && state[l.role].State == "ready":
			l.ended = now
		}
		keep = append(keep, l)
	}
	pc.later = keep
	for _, l := range later {
		if _, ok := on[l.role]; ok && l.importance >= laterImportance {
			l.since = now
			pc.later = append(pc.later, &l)
		}
	}
}

// open adds an incident. pc.mu is held.
func (pc *placeState) open(inc *placeIncident) {
	pc.incidents = append([]*placeIncident{inc}, pc.incidents...)
	// After the newest placeKeep, only the incidents that ended and that
	// the admins heard about go.
	keep := pc.incidents[:0]
	for k, o := range pc.incidents {
		if k < placeKeep || o.ended.IsZero() || !o.toldEnd {
			keep = append(keep, o)
		}
	}
	pc.incidents = keep
}

// placeNotices tells the admins each new incident and each end (after
// the wait for a repair that runs, see placeIncident.repairing), and each
// role that runs on a later model of its route for more than laterAfter and
// its return to its first model, one notice for each. A notice that an
// admin did not get goes again in the next round; its key stops a second
// notice for the admins that got it.
func (s *System) placeNotices(ctx context.Context, tell func(context.Context, string, callNotice) error) {
	if ctx.Err() != nil || len(s.Cfg.Admins) == 0 {
		return
	}
	// what and id make the key. told records the notice; pc.mu is held.
	type notice struct {
		what, id       string
		title, urgency string
		text           string
		told           func()
	}
	pc := &s.placing
	pc.mu.Lock()
	var ns []notice
	for _, inc := range slices.Backward(pc.incidents) {
		repair := "Repair: none yet. The placement controller tries again each minute."
		if len(inc.repair) > 0 {
			repair = "Repair: " + strings.Join(inc.repair, "; ") + "."
		}
		id := fmt.Sprintf("%s@%d", inc.subject, inc.since.UnixMilli())
		switch {
		case !inc.told && inc.ended.IsZero() && inc.repairing && pc.at.Sub(inc.since) < repairWait:
			// A loss that the loads of the controller repair is not yet a
			// loss that needs the person: the first notice waits for the
			// repair.
		case !inc.told && !inc.ended.IsZero():
			// The repair ended before the first notice: it happened. This
			// one entry tells the incident and the repair, and no notice of
			// the end follows.
			ns = append(ns, notice{what: "health-placement", id: id, title: "Magi repaired a part of itself", urgency: happened,
				text: "Each role has a loaded model again. The incident: " + inc.message + "\n" + repair,
				told: func() { inc.told, inc.toldEnd = true, true }})
		case !inc.told:
			// A role with no model and no repair, a repair that failed, or a
			// repair that did not end in repairWait is a loss.
			subjects := []string{inc.subject}
			for _, r := range inc.roles {
				subjects = append(subjects, "role/"+r)
			}
			ns = append(ns, notice{what: "health-placement", id: id, title: incidentNotices["unhealthy"].title, urgency: lossUrgency(subjects...), text: inc.message + "\n" + repair,
				told: func() { inc.told = true }})
		case !inc.ended.IsZero() && !inc.toldEnd:
			ns = append(ns, notice{what: "health-placement-back", id: id, title: incidentNotices["recovered"].title, urgency: happened,
				text: "Each role has a loaded model again. The incident: " + inc.message + "\n" + repair, told: func() { inc.toldEnd = true }})
		}
	}
	// A role on a later model is not an incident: it has a loaded model.
	for _, l := range pc.later {
		id := fmt.Sprintf("%s@%d", l.role, l.since.UnixMilli())
		since := l.since.In(s.zone()).Format("2 January, 15:04")
		switch {
		case !l.told && l.ended.IsZero() && pc.at.Sub(l.since) > laterAfter:
			ns = append(ns, notice{what: "placement-later", id: id, title: "A role uses a later model of its route", urgency: happened,
				text: fmt.Sprintf("The role %s uses %s, a later model of its route, since %s. It does not have %s, the first model of its route. Why: %s. This is not an incident: the role has a loaded model.",
					l.role, l.model, since, l.first, l.why),
				told: func() { l.told = true }})
		case l.told && !l.ended.IsZero() && !l.toldEnd:
			ns = append(ns, notice{what: "placement-later-back", id: id, title: "A role uses its first model again", urgency: happened,
				text: fmt.Sprintf("The role %s uses %s, the first model of its route, again. From %s it used %s, a later model of its route.", l.role, l.first, since, l.model),
				told: func() { l.toldEnd = true }})
		}
	}
	pc.mu.Unlock()
	for _, n := range ns {
		h := fnv.New64a()
		h.Write([]byte(n.id))
		sent := true
		for _, admin := range s.Cfg.Admins {
			if err := tell(ctx, admin, callNotice{title: n.title, urgency: n.urgency, text: n.text, key: fmt.Sprintf("%s:%x/%s", n.what, h.Sum64(), admin)}); err != nil {
				s.Log.Warn("placement: notice", "err", err)
				sent = false
				break
			}
		}
		if !sent {
			continue
		}
		pc.mu.Lock()
		n.told()
		pc.mu.Unlock()
	}
}

// describePlacement is the open incidents of the placement with their
// repair, the oldest first, for the lookup of the system state, or ""
// when no incident is open. A person who is no admin does not read the
// error of a failed load. sensitive is true when the text has such an
// error: a host wrote it.
func (s *System) describePlacement(admin bool) (out string, sensitive bool) {
	pc := &s.placing
	pc.mu.Lock()
	defer pc.mu.Unlock()
	var b strings.Builder
	for _, inc := range slices.Backward(pc.incidents) {
		if !inc.ended.IsZero() {
			continue
		}
		if b.Len() == 0 {
			b.WriteString("The placement of the models has open incidents (the placement controller tries a repair each minute):")
		}
		var repair []string
		for _, line := range inc.repair {
			load, why, failed := strings.Cut(line, " failed: ")
			if failed {
				load += " failed"
				if admin {
					load += ": " + clip(neutralize(why), 300)
					sensitive = true
				}
			}
			repair = append(repair, load)
		}
		if len(repair) == 0 {
			repair = []string{"none yet"}
		}
		fmt.Fprintf(&b, "\n- since %s: %s Repair: %s.", inc.since.In(s.zone()).Format("2 January, 15:04"), inc.message, strings.Join(repair, "; "))
	}
	return b.String(), sensitive
}

// view gives the placement for the admin view.
func (pc *placeState) view() magiapi.AdminPlacement {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	out := magiapi.AdminPlacement{Roles: append([]magiapi.AdminRolePlacement{}, pc.roles...), Moves: append([]magiapi.AdminPlacementMove{}, pc.moves...),
		Incidents: []magiapi.AdminPlacementIncident{}}
	if !pc.at.IsZero() {
		out.AtMs = ptr(uint64(pc.at.UnixMilli()))
	}
	for _, inc := range pc.incidents {
		v := magiapi.AdminPlacementIncident{Subject: inc.subject, Message: inc.message, SinceMs: uint64(inc.since.UnixMilli()), Repair: append([]string{}, inc.repair...)}
		if !inc.ended.IsZero() {
			v.EndedMs = ptr(uint64(inc.ended.UnixMilli()))
		}
		out.Incidents = append(out.Incidents, v)
	}
	return out
}
