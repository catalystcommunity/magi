package compose

import (
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"sync"
	"time"

	releaseapi "github.com/catalystcommunity/magi/primitives/release/goapi"
)

// Magi watches its own calls to the services that it uses
// (docs/decisions/0015-health.md). The watch of the release controller sees
// only parts that are not ready, but a part can be ready and fail each
// call: on 7 December 2026 the queue failed each write for 1 h 45 min, the
// workers logged "claim failed" the whole time, and nobody was told.
//
// The notices go to the conversation service directly, not through a
// workflow step: the queue can be the part that fails.

// depEvery is the time between two dependency checks (CheckDeps).
var depEvery = time.Minute

const (
	// depFailLimit failed dependency checks in a row are an incident.
	depFailLimit = 3
	// claimOutage: claims of a queue that fail without a break for this
	// long are an incident. It is also the time after a start of Magi in
	// which Magi tells nobody: an outage from before the start must still
	// be there after it.
	claimOutage = 3 * time.Minute
)

// callOutage is a dependency or a queue that fails at the moment.
type callOutage struct {
	// subject is "service/<dependency>" or "queue/<queue>".
	subject     string
	since, last time.Time
	fails       int
	err         string
	// told: the admins got the notice of the incident.
	told bool
	// back: the calls pass again after the notice. The next round tells
	// the admins.
	back bool
}

// callWatch keeps the failures of Magi's own calls. Its zero value is
// ready for use.
type callWatch struct {
	mu sync.Mutex
	// now replaces the clock in a test.
	now     func() time.Time
	outages map[string]*callOutage
	// checked is the time of the last dependency check, and deps the
	// number of dependencies in it.
	checked time.Time
	deps    int
}

func (w *callWatch) clock() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now()
}

func (w *callWatch) fail(subject string, err error, at time.Time) {
	if w.outages == nil {
		w.outages = map[string]*callOutage{}
	}
	o := w.outages[subject]
	if o == nil {
		o = &callOutage{subject: subject, since: at}
		w.outages[subject] = o
	}
	// A failure soon after a pass that the admins did not hear about yet
	// is the same outage: no second notice.
	o.back = false
	o.fails++
	o.last, o.err = at, err.Error()
}

func (w *callWatch) pass(subject string) {
	o := w.outages[subject]
	if o == nil {
		return
	}
	if o.told {
		o.back = true
		return
	}
	delete(w.outages, subject)
}

// noteClaim counts the result of one claim of a worker. A claim that fails
// because Magi stops (a release of Magi) is no failure.
func (s *System) noteClaim(ctx context.Context, queue string, err error) {
	if ctx.Err() != nil {
		return
	}
	w := &s.calls
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		w.fail("queue/"+queue, err, w.clock())
	} else {
		w.pass("queue/" + queue)
	}
}

// noteDeps counts the results of one dependency check.
func (s *System) noteDeps(checks []DepCheck) {
	w := &s.calls
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.clock()
	w.checked, w.deps = now, len(checks)
	for _, c := range checks {
		if c.Err != nil {
			w.fail("service/"+c.Name, c.Err, now)
		} else {
			w.pass("service/" + c.Name)
		}
	}
}

// due tells if an outage that the admins did not hear about is an
// incident now.
func (o *callOutage) due(now, started time.Time) bool {
	if !started.IsZero() && now.Sub(started) < claimOutage {
		return false
	}
	if strings.HasPrefix(o.subject, "queue/") {
		return now.Sub(o.since) >= claimOutage
	}
	return o.fails >= depFailLimit
}

// callParts are the parts of the release watch that an outage of subject
// depends on. A queue is the workflow service and the queue (Corndogs)
// behind it.
func callParts(subject string) []string {
	kind, name, _ := strings.Cut(subject, "/")
	if kind == "queue" || name == "workflow" {
		return []string{"service/workflow", "service/corndogs"}
	}
	return []string{"service/" + name}
}

// callNotice is one notice about Magi's own calls.
type callNotice struct {
	title, urgency, text, key string
}

// CallWatch checks the dependencies of Magi each minute and tells the
// admins when Magi's own calls keep failing. The first check is one minute
// after the start.
func (s *System) CallWatch(ctx context.Context) {
	t := time.NewTicker(depEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.checkCalls(ctx, s.callNotice)
	}
}

// checkCalls does one dependency check and one round of notices.
func (s *System) checkCalls(ctx context.Context, tell func(context.Context, string, callNotice) error) {
	checks := s.CheckDeps(ctx)
	// Magi stops: the failures are of this process, not of the services.
	if ctx.Err() != nil {
		return
	}
	if bad := DepsFailed(checks); bad != nil {
		s.Log.Warn("dependency check", "failed", bad)
	}
	s.noteDeps(checks)
	s.callRound(ctx, tell)
}

// callRound tells the admins the new incidents and the recoveries of
// Magi's own calls: one notice for each admin with all of them, so that an
// outage of many queues is not a storm of notices.
func (s *System) callRound(ctx context.Context, tell func(context.Context, string, callNotice) error) {
	if ctx.Err() != nil || len(s.Cfg.Admins) == 0 {
		return
	}
	w := &s.calls
	w.mu.Lock()
	now := w.clock()
	var news, backs []callOutage
	workflowTold := false
	for _, o := range w.outages {
		switch {
		case o.back:
			backs = append(backs, *o)
		case !o.told && o.due(now, s.started):
			news = append(news, *o)
		}
		if o.subject == "service/workflow" && o.told {
			workflowTold = true
		}
	}
	w.mu.Unlock()
	news = s.notOwned(ctx, news)
	// The queues fail because the workflow service fails: its notice
	// says it.
	if workflowTold || slices.ContainsFunc(news, func(o callOutage) bool { return o.subject == "service/workflow" }) {
		news = slices.DeleteFunc(news, func(o callOutage) bool { return strings.HasPrefix(o.subject, "queue/") })
	}
	byName := func(a, b callOutage) int { return strings.Compare(a.subject, b.subject) }
	slices.SortFunc(news, byName)
	slices.SortFunc(backs, byName)
	if len(news) > 0 {
		var b strings.Builder
		b.WriteString("Magi's own calls to these parts keep failing:")
		for _, o := range news {
			b.WriteString("\n- " + s.describeOutage(o, true))
		}
		subjects := make([]string, len(news))
		for i, o := range news {
			subjects[i] = o.subject
		}
		if s.sendCalls(ctx, tell, incidentNotices["unhealthy"].title, lossUrgency(subjects...), "health-calls", b.String(), news) {
			s.markCalls(news, func(o *callOutage) {
				if !o.back {
					o.told = true
				}
			})
		}
	}
	if len(backs) > 0 {
		var b strings.Builder
		b.WriteString("Magi's own calls pass again:")
		for _, o := range backs {
			fmt.Fprintf(&b, "\n- %s, which failed since %s", strings.Replace(o.subject, "/", " ", 1), o.since.In(s.zone()).Format("2 January, 15:04"))
		}
		if s.sendCalls(ctx, tell, incidentNotices["recovered"].title, happened, "health-calls-back", b.String(), backs) {
			s.markCalls(backs, func(o *callOutage) {
				if o.back {
					delete(w.outages, o.subject)
				}
			})
		}
	}
}

// notOwned removes the outages of parts that the release watch shows as
// not ready: the watch tells the admins about them. When the release
// controller does not answer, Magi tells about each outage.
func (s *System) notOwned(ctx context.Context, news []callOutage) []callOutage {
	if len(news) == 0 || s.Release == nil {
		return news
	}
	st, err := s.Release.HealthStatus(s.AsService(ctx), releaseapi.HealthStatusRequest{})
	if err != nil || !st.Watched {
		return news
	}
	notReady := map[string]bool{}
	dbs, dbReady := 0, false
	for _, wl := range st.Workloads {
		notReady[wl.Kind+"/"+wl.Name] = !wl.Ready
		if wl.Kind == "database" {
			dbs++
			dbReady = dbReady || wl.Ready
		}
	}
	// No instance of the database is ready: the services fail because of
	// it, and the watch tells about it.
	if dbs > 0 && !dbReady {
		s.Log.Warn("calls fail while the database is not ready; the release watch tells the admins")
		return nil
	}
	return slices.DeleteFunc(news, func(o callOutage) bool {
		for _, p := range callParts(o.subject) {
			if notReady[p] {
				s.Log.Warn("calls fail while the part is not ready; the release watch tells the admins", "subject", o.subject, "part", p)
				return true
			}
		}
		return false
	})
}

// describeOutage is one line about an outage. full adds the last error.
func (s *System) describeOutage(o callOutage, full bool) string {
	at := o.since.In(s.zone()).Format("2 January, 15:04")
	kind, name, _ := strings.Cut(o.subject, "/")
	line := fmt.Sprintf("service %s: %d checks in a row failed, since %s", name, o.fails, at)
	if kind == "queue" {
		line = fmt.Sprintf("queue %s: the workers of Magi could not claim a step since %s (%d tries)", name, at, o.fails)
	}
	if full {
		line += ". Last error: " + clip(neutralize(o.err), 300)
	}
	return line
}

// sendCalls sends one notice to each admin. It returns false when an admin
// did not get it; the next round sends it again, and the key stops a
// second notice for the admins that got it.
func (s *System) sendCalls(ctx context.Context, tell func(context.Context, string, callNotice) error, title, urgency, what, text string, outs []callOutage) bool {
	h := fnv.New64a()
	for _, o := range outs {
		fmt.Fprintf(h, "%s@%d;", o.subject, o.since.UnixMilli())
	}
	for _, admin := range s.Cfg.Admins {
		n := callNotice{title: title, urgency: urgency, text: text, key: fmt.Sprintf("%s:%x/%s", what, h.Sum64(), admin)}
		if err := tell(ctx, admin, n); err != nil {
			s.Log.Warn("health: notice about calls", "err", err)
			return false
		}
	}
	return true
}

// markCalls applies f to the outages that are still there.
func (s *System) markCalls(outs []callOutage, f func(*callOutage)) {
	w := &s.calls
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, c := range outs {
		if o := w.outages[c.subject]; o != nil && o.since.Equal(c.since) {
			f(o)
		}
	}
}

// callNotice sends one notice of the health of Magi to the system feed of
// one admin.
func (s *System) callNotice(ctx context.Context, admin string, n callNotice) error {
	_, err := s.sendNotice(ctx, noticeReq{owner: admin, persona: SystemFeed, urgency: n.urgency, title: n.title, text: n.text, key: n.key})
	return err
}

// describeCalls is the state of Magi's own calls for the lookup of the
// system state, or "" when there is nothing to tell a person who is no
// admin. sensitive is true when the text has error text of a service.
func (s *System) describeCalls(admin bool) (out string, sensitive bool) {
	w := &s.calls
	w.mu.Lock()
	var outs []callOutage
	for _, o := range w.outages {
		if !o.back {
			outs = append(outs, *o)
		}
	}
	checked, deps := w.checked, w.deps
	w.mu.Unlock()
	slices.SortFunc(outs, func(a, b callOutage) int { return strings.Compare(a.subject, b.subject) })
	if len(outs) == 0 {
		if checked.IsZero() {
			if !admin {
				return "", false
			}
			return "Magi's own calls to its services: not checked yet (Magi checks them each minute after its start).", false
		}
		return fmt.Sprintf("Magi's own calls to its services: all %d pass (checked %s).", deps, checked.In(s.zone()).Format("15:04")), false
	}
	var b strings.Builder
	b.WriteString("Magi's own calls fail (the release watch can show these parts as ready):")
	for _, o := range outs {
		b.WriteString("\n- " + s.describeOutage(o, admin))
	}
	return b.String(), admin
}
