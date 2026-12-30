package compose

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
	releaseapi "github.com/catalystcommunity/magi/primitives/release/goapi"
	sourceapi "github.com/catalystcommunity/magi/primitives/source/api"
	speechapi "github.com/catalystcommunity/magi/primitives/speech/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// The fakes of the services that CheckDeps calls. Each answers its read
// operation; knowledge fails while fail is set.

type depArtifacts struct{ artifactsapi.ArtifactService }

func (depArtifacts) List(context.Context, artifactsapi.ListRequest) (artifactsapi.ListResponse, error) {
	return artifactsapi.ListResponse{Artifacts: []artifactsapi.Artifact{}}, nil
}

type depExecution struct{ executionapi.ExecutionService }

func (depExecution) List(context.Context, executionapi.ListRequest) (executionapi.ListResponse, error) {
	return executionapi.ListResponse{Environments: []executionapi.Environment{}}, nil
}

type depSource struct{ sourceapi.SourceService }

func (depSource) ListRepos(context.Context, sourceapi.ListReposRequest) (sourceapi.ListReposResponse, error) {
	return sourceapi.ListReposResponse{Repositories: []sourceapi.Repository{}}, nil
}

type depSpeech struct{ speechapi.SpeechService }

func (depSpeech) ListVoices(context.Context, speechapi.ListVoicesRequest) (speechapi.ListVoicesResponse, error) {
	return speechapi.ListVoicesResponse{Voices: []speechapi.Voice{}}, nil
}

// Synthesize: a notice that is said gets no audio here.
func (depSpeech) Synthesize(context.Context, speechapi.SynthesizeRequest) (speechapi.Audio, error) {
	return speechapi.Audio{}, rpc.Unavailable("no voice in this test")
}

type depKnowledge struct {
	knowledgeapi.KnowledgeService
	fail atomic.Bool
}

func (k *depKnowledge) Search(context.Context, knowledgeapi.SearchRequest) (knowledgeapi.SearchResponse, error) {
	if k.fail.Load() {
		return knowledgeapi.SearchResponse{}, rpc.Unavailable("the index is read-only")
	}
	return knowledgeapi.SearchResponse{Hits: []knowledgeapi.Hit{}, Entities: []knowledgeapi.Entity{}, Claims: []knowledgeapi.Claim{},
		Episodes: []knowledgeapi.Episode{}, Procedures: []knowledgeapi.Procedure{}}, nil
}

// depWorkflow answers the reads. Its claims fail while failClaims is set,
// as the claims of the queue on 7 December 2026.
type depWorkflow struct {
	workflowapi.WorkflowService
	failClaims atomic.Bool
}

func (*depWorkflow) GetDefinition(_ context.Context, r workflowapi.GetDefinitionRequest) (workflowapi.Definition, error) {
	return workflowapi.Definition{Name: r.Name, Steps: []workflowapi.Step{}}, nil
}

func (*depWorkflow) ListRuns(context.Context, workflowapi.ListRunsRequest) (workflowapi.ListRunsResponse, error) {
	return workflowapi.ListRunsResponse{Runs: []workflowapi.Run{}}, nil
}

func (w *depWorkflow) Claim(context.Context, workflowapi.ClaimRequest) (workflowapi.ClaimResponse, error) {
	if w.failClaims.Load() {
		return workflowapi.ClaimResponse{}, rpc.Unavailable("write: input/output error")
	}
	// No step: a long poll that ends.
	time.Sleep(5 * time.Millisecond)
	return workflowapi.ClaimResponse{}, nil
}

// depRelease is the release controller: its health status, and the read
// operation of CheckDeps.
type depRelease struct{ *healthRelease }

func (depRelease) ListTargets(context.Context, releaseapi.ListTargetsRequest) (releaseapi.ListTargetsResponse, error) {
	return releaseapi.ListTargetsResponse{Targets: []releaseapi.Target{}}, nil
}

// downRelease is a release controller that does not answer.
type downRelease struct{ releaseapi.ReleaseService }

func (downRelease) HealthStatus(context.Context, releaseapi.HealthStatusRequest) (releaseapi.HealthStatusResponse, error) {
	return releaseapi.HealthStatusResponse{}, rpc.Unavailable("the controller stops")
}

// fromFeed tells if n is a notice of the system feed with the Magi
// system as the author of its utterance.
func (c *noticeConv) fromFeed(n conversationapi.Notice) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	u := c.utts[n.Utterance]
	return n.Persona == SystemFeed && u.AuthorKind == "system" && u.Author == "magi"
}

// noticeConv is the conversation service of the notices. A post with a
// key that it has gives the first utterance back, as the real service.
type noticeConv struct {
	conversationapi.ConversationService
	mu      sync.Mutex
	keys    map[string]conversationapi.Utterance
	texts   map[string]string
	notices []conversationapi.Notice
	// utts are the posts by id: a notice gets the stream, the persona, and
	// the author of its utterance.
	utts map[string]conversationapi.Utterance
	// personas of the streams by id.
	personas map[string]string
}

func (c *noticeConv) ListPersonas(context.Context, conversationapi.ListPersonasRequest) (conversationapi.ListPersonasResponse, error) {
	return conversationapi.ListPersonasResponse{Personas: []conversationapi.Persona{}}, nil
}

func (c *noticeConv) OpenStream(_ context.Context, r conversationapi.OpenStreamRequest) (conversationapi.Stream, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := conversationapi.Stream{Id: "st_" + r.Persona + "_" + deref(r.Person), Person: deref(r.Person), Persona: r.Persona}
	if c.personas == nil {
		c.personas = map[string]string{}
	}
	c.personas[st.Id] = st.Persona
	return st, nil
}

func (c *noticeConv) Post(_ context.Context, r conversationapi.PostRequest) (conversationapi.Utterance, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.keys == nil {
		c.keys, c.texts, c.utts = map[string]conversationapi.Utterance{}, map[string]string{}, map[string]conversationapi.Utterance{}
	}
	if u, ok := c.keys[deref(r.Key)]; ok && r.Key != nil {
		u.CreatedMs -= uint64(time.Hour.Milliseconds())
		return u, nil
	}
	u := conversationapi.Utterance{Id: fmt.Sprintf("u%d", len(c.texts)+1), Stream: r.Stream, Author: deref(r.Author), AuthorKind: deref(r.AuthorKind),
		Modality: deref(r.Modality), Text: r.Text, Attachments: append([]conversationapi.Ref{}, r.Attachments...), CreatedMs: nowMs()}
	c.texts[u.Id] = r.Text
	c.utts[u.Id] = u
	if r.Key != nil {
		c.keys[*r.Key] = u
	}
	return u, nil
}

func (c *noticeConv) Notify(_ context.Context, r conversationapi.NotifyRequest) (conversationapi.Notice, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	u := c.utts[r.Utterance]
	n := conversationapi.Notice{Id: fmt.Sprintf("n%d", len(c.notices)+1), Utterance: r.Utterance, Title: r.Title, Text: c.texts[r.Utterance],
		Urgency: deref(r.Urgency), Deliveries: []conversationapi.NoticeDelivery{}, Stream: u.Stream, Persona: c.personas[u.Stream]}
	c.notices = append(c.notices, n)
	return n, nil
}

// ListNotices gives the notices, the newest first, as the conversation
// service does.
func (c *noticeConv) ListNotices(_ context.Context, r conversationapi.ListNoticesRequest) (conversationapi.ListNoticesResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := conversationapi.ListNoticesResponse{Notices: []conversationapi.Notice{}}
	for i := len(c.notices) - 1; i >= 0; i-- {
		n := c.notices[i]
		if deref(r.Open) && n.AckedMs != nil {
			continue
		}
		if r.Persona == nil || n.Persona == "" || n.Persona == *r.Persona {
			out.Notices = append(out.Notices, n)
		}
	}
	return out, nil
}

// ack acknowledges the notice id, as the person does on a device.
func (c *noticeConv) ack(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.notices {
		if c.notices[i].Id == id {
			c.notices[i].AckedMs = ptr(nowMs())
		}
	}
}

func (c *noticeConv) ListAnnotations(context.Context, conversationapi.ListAnnotationsRequest) (conversationapi.ListAnnotationsResponse, error) {
	return conversationapi.ListAnnotationsResponse{Annotations: []conversationapi.Annotation{}}, nil
}

func (c *noticeConv) Annotate(_ context.Context, r conversationapi.AnnotateRequest) (conversationapi.Annotation, error) {
	return conversationapi.Annotation{Utterance: r.Utterance, Kind: r.Kind}, nil
}

func (c *noticeConv) sent() []conversationapi.Notice {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]conversationapi.Notice(nil), c.notices...)
}

// callClock gives the watch of calls a clock that the test sets: the
// time after the start of Magi at t0.
func callClock(s *System, t0 time.Time) func(time.Duration) {
	var mu sync.Mutex
	now := t0
	s.started = t0
	s.calls.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	return func(d time.Duration) {
		mu.Lock()
		now = t0.Add(d)
		mu.Unlock()
	}
}

// toldCalls records the notices about calls.
type toldCalls struct {
	mu  sync.Mutex
	got []callNotice
	to  []string
}

func (r *toldCalls) tell(_ context.Context, admin string, n callNotice) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got, r.to = append(r.got, n), append(r.to, admin)
	return nil
}

func (r *toldCalls) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
}

func callState(s *System, subject string) (callOutage, bool) {
	s.calls.mu.Lock()
	defer s.calls.mu.Unlock()
	if o := s.calls.outages[subject]; o != nil {
		return *o, true
	}
	return callOutage{}, false
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !ok(); {
		if time.Now().After(end) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A dependency that fails 3 checks in a row is an incident: one notice
// through the transport. The 4th failure gives no notice, a pass gives one
// recovered notice. The lookup of the system state shows the outage.
func TestCallWatchDependency(t *testing.T) {
	admin, person := "user:admin@example.local", "user:kim@example.local"
	conv, know := &noticeConv{}, &depKnowledge{}
	rel := depRelease{&healthRelease{workloads: []releaseapi.Workload{
		{Name: "knowledge", Kind: "service", Ready: true}, {Name: "db-1", Kind: "database", Role: ptr("primary"), Ready: true}}}}
	sys, _, _ := adminEnv(t, Config{Admins: []string{admin}}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ArtifactService":     artifactsapi.ArtifactServiceOps(depArtifacts{}),
		"ConversationService": conversationapi.ConversationServiceOps(conv),
		"ExecutionService":    executionapi.ExecutionServiceOps(depExecution{}),
		"KnowledgeService":    knowledgeapi.KnowledgeServiceOps(know),
		"SourceService":       sourceapi.SourceServiceOps(depSource{}),
		"SpeechService":       speechapi.SpeechServiceOps(depSpeech{}),
		"WorkflowService":     workflowapi.WorkflowServiceOps(&depWorkflow{}),
		"ReleaseService":      releaseapi.ReleaseServiceOps(rel),
	})
	set := callClock(sys, time.Now())
	ctx := context.Background()
	check := func(at time.Duration) []conversationapi.Notice {
		set(at)
		sys.checkCalls(ctx, sys.callNotice)
		return conv.sent()
	}
	// All pass: nothing to tell.
	if got := check(time.Minute); len(got) != 0 {
		t.Fatalf("all pass: notices %+v", got)
	}
	if out, _ := sys.describeSystem(ctx, admin, "health", "", time.Now()); !strings.Contains(out, "Magi's own calls to its services: all 8 pass") {
		t.Fatalf("health with all calls passing = %q", out)
	}
	know.fail.Store(true)
	for i := 2; i <= 3; i++ {
		if got := check(time.Duration(i) * time.Minute); len(got) != 0 {
			t.Fatalf("failure %d: notices %+v", i-1, got)
		}
	}
	got := check(4 * time.Minute)
	if len(got) != 1 {
		t.Fatalf("third failure: %d notices, want 1: %+v", len(got), got)
	}
	n := got[0]
	if !conv.fromFeed(n) {
		t.Fatalf("the notice is not in the system feed: %+v", n)
	}
	if n.Title != "A part of Magi is not healthy" || n.Urgency != "high" ||
		!strings.Contains(n.Text, "service knowledge: 3 checks in a row failed") || !strings.Contains(n.Text, "Last error: rpc 503: the index is read-only") {
		t.Fatalf("notice = %+v", n)
	}
	// An admin reads the outage and its error; a person reads only the part.
	out, sensitive := sys.describeSystem(ctx, admin, "health", "", time.Now())
	if !sensitive || !strings.Contains(out, "All 2 parts are ready.") || !strings.Contains(out, "- service knowledge: 3 checks in a row failed") ||
		!strings.Contains(out, "the index is read-only") {
		t.Fatalf("health for an admin = %q (sensitive %v)", out, sensitive)
	}
	out, sensitive = sys.describeSystem(ctx, person, "health", "", time.Now())
	if sensitive || !strings.HasPrefix(out, "All 2 parts are ready.\nMagi's own calls fail") || !strings.Contains(out, "- service knowledge") ||
		strings.Contains(out, "read-only") {
		t.Fatalf("health for a person = %q (sensitive %v)", out, sensitive)
	}
	if got := check(5 * time.Minute); len(got) != 1 {
		t.Fatalf("fourth failure: %d notices, want still 1", len(got))
	}
	know.fail.Store(false)
	got = check(6 * time.Minute)
	if len(got) != 2 {
		t.Fatalf("pass: %d notices, want a recovered notice", len(got))
	}
	if n := got[1]; !conv.fromFeed(n) || n.Title != "A part of Magi is healthy again" || n.Urgency != "low" || !strings.Contains(n.Text, "service knowledge, which failed since") {
		t.Fatalf("recovered notice = %+v", n)
	}
	if got := check(7 * time.Minute); len(got) != 2 {
		t.Fatalf("second pass: %d notices, want still 2", len(got))
	}
	if _, ok := callState(sys, "service/knowledge"); ok {
		t.Fatal("the outage is still kept after the recovered notice")
	}
}

// The workers of Magi count their failed claims (Work, through the
// transport): 3 minutes of failures on a queue are one notice, the next
// good claim is one recovered notice.
func TestCallWatchClaims(t *testing.T) {
	old := claimRetry
	claimRetry = time.Millisecond
	t.Cleanup(func() { claimRetry = old })
	admin := "user:admin@example.local"
	wf := &depWorkflow{}
	wf.failClaims.Store(true)
	sys, _, _ := adminEnv(t, Config{Admins: []string{admin}}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"WorkflowService": workflowapi.WorkflowServiceOps(wf),
	})
	set := callClock(sys, time.Now())
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		sys.Work(ctx, "magi.test", func(context.Context, workflowapi.Assignment, func(string)) (Result, error) {
			t.Error("the handler ran with no step")
			return Result{}, nil
		})
	}()
	// The worker ends before claimRetry gets its old value.
	t.Cleanup(func() { stop(); <-done })
	waitUntil(t, "two failed claims", func() bool { o, _ := callState(sys, "queue/magi.test"); return o.fails >= 2 })
	var told toldCalls
	set(3*time.Minute - time.Second)
	sys.callRound(ctx, told.tell)
	if told.count() != 0 {
		t.Fatalf("before 3 minutes: %+v", told.got)
	}
	set(3 * time.Minute)
	sys.callRound(ctx, told.tell)
	if told.count() != 1 {
		t.Fatalf("after 3 minutes: %d notices, want 1", told.count())
	}
	if n := told.got[0]; n.urgency != "high" || n.title != "A part of Magi is not healthy" ||
		!strings.Contains(n.text, "queue magi.test: the workers of Magi could not claim a step since") || !strings.Contains(n.text, "rpc 503: write: input/output error") {
		t.Fatalf("notice = %+v", n)
	}
	set(4 * time.Minute)
	sys.callRound(ctx, told.tell)
	if told.count() != 1 {
		t.Fatalf("the same outage: %d notices, want still 1", told.count())
	}
	wf.failClaims.Store(false)
	waitUntil(t, "a good claim", func() bool { o, _ := callState(sys, "queue/magi.test"); return o.back })
	sys.callRound(ctx, told.tell)
	if told.count() != 2 {
		t.Fatalf("a good claim: %d notices, want a recovered notice", told.count())
	}
	if n := told.got[1]; n.urgency != "low" || n.title != "A part of Magi is healthy again" || !strings.Contains(n.text, "queue magi.test, which failed since") {
		t.Fatalf("recovered notice = %+v", n)
	}
	sys.callRound(ctx, told.tell)
	if told.count() != 2 {
		t.Fatalf("no news: %d notices", told.count())
	}
	// A release of Magi: the process stops, and a claim that fails then is
	// not a failure of the queue.
	stop()
	sys.noteClaim(ctx, "magi.stops", errors.New("context canceled"))
	if _, ok := callState(sys, "queue/magi.stops"); ok {
		t.Fatal("a claim that failed because Magi stops was counted")
	}
}

// The release watch tells about a part that it shows as not ready: Magi
// sends no second notice. When the watch shows it as ready, and Magi's
// calls still fail, Magi tells.
func TestCallWatchLeavesTheWatchItsParts(t *testing.T) {
	admin := "user:admin@example.local"
	rel := &healthRelease{workloads: []releaseapi.Workload{
		{Name: "knowledge", Kind: "service"}, {Name: "corndogs", Kind: "service"},
		{Name: "db-1", Kind: "database", Role: ptr("primary"), Ready: true}}}
	sys, _, _ := adminEnv(t, Config{Admins: []string{admin}}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ReleaseService": releaseapi.ReleaseServiceOps(rel),
	})
	set := callClock(sys, time.Now())
	ctx := context.Background()
	var told toldCalls
	fail := func(at time.Duration) {
		set(at)
		sys.noteDeps([]DepCheck{{Name: "knowledge", Err: errors.New("rpc 503: unavailable")}, {Name: "conversation"}})
		sys.noteClaim(ctx, "magi.persona", errors.New("rpc 503: write: input/output error"))
		sys.callRound(ctx, told.tell)
	}
	for i := 1; i <= 5; i++ {
		fail(time.Duration(i) * time.Minute)
	}
	if told.count() != 0 {
		t.Fatalf("the watch shows the parts as not ready: %+v", told.got)
	}
	rel.workloads[0].Ready, rel.workloads[1].Ready = true, true
	fail(6 * time.Minute)
	if told.count() != 1 || !strings.Contains(told.got[0].text, "service knowledge") || !strings.Contains(told.got[0].text, "queue magi.persona") {
		t.Fatalf("the parts are ready, the calls fail: %+v", told.got)
	}
}

// When the release controller does not answer, its failure is a
// dependency failure like any other, and Magi tells about each outage.
func TestCallWatchReleaseControllerDown(t *testing.T) {
	admin := "user:admin@example.local"
	sys, _, _ := adminEnv(t, Config{Admins: []string{admin}}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ReleaseService": releaseapi.ReleaseServiceOps(downRelease{}),
	})
	set := callClock(sys, time.Now())
	ctx := context.Background()
	var told toldCalls
	for i := 1; i <= 3; i++ {
		set(time.Duration(i) * time.Minute)
		sys.noteDeps([]DepCheck{{Name: "release", Err: errors.New("rpc 503: the controller stops")}, {Name: "knowledge", Err: errors.New("rpc 503: unavailable")}})
		sys.callRound(ctx, told.tell)
	}
	if told.count() != 1 || !strings.Contains(told.got[0].text, "service release: 3 checks") || !strings.Contains(told.got[0].text, "service knowledge: 3 checks") {
		t.Fatalf("notices = %+v", told.got)
	}
}

// Many queues fail at the same time: one notice for each admin, not one
// for each queue. When the workflow service fails, its notice covers the
// queues.
func TestCallWatchNoStorm(t *testing.T) {
	admins := []string{"user:admin@example.local", "user:second@example.local"}
	sys, _, _ := adminEnv(t, Config{Admins: admins}, nil)
	set := callClock(sys, time.Now())
	ctx := context.Background()
	var told toldCalls
	queues := []string{"magi.persona", "magi.answer", "magi.check"}
	for _, q := range queues {
		sys.noteClaim(ctx, q, errors.New("rpc 503: claim"))
	}
	set(3 * time.Minute)
	sys.callRound(ctx, told.tell)
	if told.count() != 2 || told.to[0] != admins[0] || told.to[1] != admins[1] || told.got[0].key == told.got[1].key {
		t.Fatalf("notices = %+v to %q", told.got, told.to)
	}
	for _, q := range queues {
		if !strings.Contains(told.got[0].text, "queue "+q+":") {
			t.Errorf("the notice has no line for %s: %s", q, told.got[0].text)
		}
	}

	other, _, _ := adminEnv(t, Config{Admins: admins[:1]}, nil)
	set = callClock(other, time.Now())
	var told2 toldCalls
	for i := 1; i <= 4; i++ {
		set(time.Duration(i) * time.Minute)
		other.noteDeps([]DepCheck{{Name: "workflow", Err: errors.New("rpc 503: queue down")}})
		for _, q := range queues {
			other.noteClaim(ctx, q, errors.New("rpc 503: claim"))
		}
		other.callRound(ctx, told2.tell)
	}
	if told2.count() != 1 || !strings.Contains(told2.got[0].text, "service workflow") || strings.Contains(told2.got[0].text, "queue magi.") {
		t.Fatalf("the workflow service fails: %+v", told2.got)
	}
}

// A start of Magi during an outage: no notice before 3 minutes after the
// start, also when the checks failed 3 times before it.
func TestCallWatchWaitsAfterAStart(t *testing.T) {
	admin := "user:admin@example.local"
	sys, _, _ := adminEnv(t, Config{Admins: []string{admin}}, nil)
	set := callClock(sys, time.Now())
	ctx := context.Background()
	var told toldCalls
	// The claims fail from the start of Magi.
	sys.noteClaim(ctx, "magi.persona", errors.New("rpc 503: claim"))
	for _, at := range []time.Duration{30 * time.Second, time.Minute, 90 * time.Second, 3*time.Minute - time.Second} {
		set(at)
		sys.noteDeps([]DepCheck{{Name: "source", Err: errors.New("rpc 503: unavailable")}})
		sys.noteClaim(ctx, "magi.persona", errors.New("rpc 503: claim"))
		sys.callRound(ctx, told.tell)
	}
	if told.count() != 0 {
		t.Fatalf("before 3 minutes after the start: %+v", told.got)
	}
	set(3 * time.Minute)
	sys.callRound(ctx, told.tell)
	if told.count() != 1 || !strings.Contains(told.got[0].text, "service source: 4 checks") || !strings.Contains(told.got[0].text, "queue magi.persona") {
		t.Fatalf("3 minutes after the start: %+v", told.got)
	}
}

// downWorkflow is a workflow service that is ready and fails each call, as
// the queue on 7 December 2026. puts counts the tries to write a definition.
type downWorkflow struct {
	workflowapi.WorkflowService
	puts atomic.Int32
}

func (w *downWorkflow) PutDefinition(context.Context, workflowapi.Definition) (workflowapi.Definition, error) {
	w.puts.Add(1)
	return workflowapi.Definition{}, rpc.Unavailable("write: input/output error")
}

func (*downWorkflow) GetDefinition(context.Context, workflowapi.GetDefinitionRequest) (workflowapi.Definition, error) {
	return workflowapi.Definition{}, rpc.Unavailable("read: input/output error")
}

func (*downWorkflow) ListRuns(context.Context, workflowapi.ListRunsRequest) (workflowapi.ListRunsResponse, error) {
	return workflowapi.ListRunsResponse{}, rpc.Unavailable("read: input/output error")
}

// Magi starts while the workflow service fails each call: the install of
// the definitions retries and the workers do not start, but the watch of
// the calls runs. It waits 3 minutes after the start, and then it sends
// the notice through the transport.
func TestStartWatchesCallsWhileInstallFails(t *testing.T) {
	every, retry := depEvery, installRetry
	depEvery, installRetry = 10*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { depEvery, installRetry = every, retry })
	admin := "user:admin@example.local"
	conv, wf := &noticeConv{}, &downWorkflow{}
	rel := depRelease{&healthRelease{workloads: []releaseapi.Workload{
		{Name: "workflow", Kind: "service", Ready: true}, {Name: "corndogs", Kind: "service", Ready: true},
		{Name: "db-1", Kind: "database", Role: ptr("primary"), Ready: true}}}}
	sys, _, _ := adminEnv(t, Config{Admins: []string{admin}}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ArtifactService":     artifactsapi.ArtifactServiceOps(depArtifacts{}),
		"ConversationService": conversationapi.ConversationServiceOps(conv),
		"ExecutionService":    executionapi.ExecutionServiceOps(depExecution{}),
		"KnowledgeService":    knowledgeapi.KnowledgeServiceOps(&depKnowledge{}),
		"SourceService":       sourceapi.SourceServiceOps(depSource{}),
		"SpeechService":       speechapi.SpeechServiceOps(depSpeech{}),
		"WorkflowService":     workflowapi.WorkflowServiceOps(wf),
		"ReleaseService":      releaseapi.ReleaseServiceOps(rel),
	})
	set := callClock(sys, time.Now())
	set(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan bool, 1)
	go func() { started <- sys.Start(ctx) }()
	waitUntil(t, "3 failed checks of the workflow service", func() bool {
		o, ok := callState(sys, "service/workflow")
		return ok && o.fails >= depFailLimit
	})
	if got := conv.sent(); len(got) != 0 {
		t.Fatalf("1 minute after the start: notices %+v", got)
	}
	set(3 * time.Minute)
	waitUntil(t, "the notice about the workflow service", func() bool { return len(conv.sent()) > 0 })
	n := conv.sent()[0]
	if n.Title != "A part of Magi is not healthy" || n.Urgency != "high" || !strings.Contains(n.Text, "service workflow:") ||
		!strings.Contains(n.Text, "Last error: rpc 503: read: input/output error") {
		t.Fatalf("notice = %+v", n)
	}
	if wf.puts.Load() < 2 {
		t.Fatalf("the install tried %d times, want retries", wf.puts.Load())
	}
	select {
	case ok := <-started:
		t.Fatalf("Start returned %v while the install fails", ok)
	default:
	}
	cancel()
	select {
	case ok := <-started:
		if ok {
			t.Fatal("Start returned true without the workers")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start did not return after the end of ctx")
	}
	if got := conv.sent(); len(got) != 1 {
		t.Fatalf("notices = %d, want 1", len(got))
	}
}
