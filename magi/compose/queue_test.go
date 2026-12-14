package compose

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/model"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// fakeBoard is a project with tasks, in place of Longhouse.
type fakeBoard struct {
	items  []queueItem
	closed map[string]string // task id -> comment
}

func (b *fakeBoard) project(_ context.Context, _, _, want string) (string, string, string, error) {
	if !strings.Contains("shop polish", strings.ToLower(want)) {
		return "", "", "", errors.New("no project matches " + want)
	}
	return "house_1", "prj_1", "Shop polish", nil
}

func (b *fakeBoard) open(context.Context, string, string, string) ([]queueItem, error) {
	var out []queueItem
	for _, it := range b.items {
		if _, done := b.closed[it.ID]; !done {
			out = append(out, it)
		}
	}
	return out, nil
}

func (b *fakeBoard) done(_ context.Context, _, _, task, comment string) error {
	b.closed[task] = comment
	return nil
}

// planModel answers the plan of a queue task from a function of the
// messages.
type planModel struct {
	scriptModel
}

func (m *planModel) ChatSchema(ctx context.Context, msgs []model.Message, _ map[string]any, max int) (model.Message, error) {
	return m.Chat(ctx, msgs, nil, max)
}

func plan(action, repo, title, reason string) model.Message {
	return model.Message{Role: "assistant", Content: fmt.Sprintf(`{"action":%q,"repo":%q,"title":%q,"instructions":"Do what the task says, and add a test.","reason":%q}`, action, repo, title, reason)}
}

// queueEnv gives a system with a board, and a queue run for its project.
func queueEnv(t *testing.T, m model.Chatter, items ...queueItem) (*System, *turnWorld, *eventWorkflow, *fakeBoard, *workflowapi.Run) {
	t.Helper()
	sys, w, wf := eventEnv(t, m)
	w.notices = &[]string{}
	sys.Cfg.Repo = "magi"
	b := &fakeBoard{items: items, closed: map[string]string{}}
	sys.Board = b
	ctx := sys.AsService(context.Background())
	d := sys.newDispatch(turnOwner, Engineering, "str_1", "utt_1")
	run, n, err := sys.startTaskQueue(ctx, turnOwner, origin{stream: "str_1", utterance: "utt_1", persona: Engineering, key: "k1", dispatch: d.encode()}, "", "shop", "", "")
	if err != nil || n != len(items) {
		t.Fatalf("start: %d tasks, %v", n, err)
	}
	return sys, w, wf, b, wf.byID[run.Id]
}

// queueStep runs one step of the queue and writes its outputs to the run,
// as the workflow service does.
func queueStep(t *testing.T, sys *System, run *workflowapi.Run, step string) string {
	t.Helper()
	fn := map[string]func(context.Context, workflowapi.Assignment, func(string)) (Result, error){
		"next": sys.queueNext, "start": sys.queueStart, "look": sys.queueLook, "finish": sys.queueFinish}[step]
	res, err := fn(sys.AsService(context.Background()), workflowapi.Assignment{Run: run.Id, Step: step, Owner: run.Owner, Vars: maps.Clone(run.Vars)}, func(string) {})
	if err != nil {
		t.Fatalf("%s: %v", step, err)
	}
	for k, v := range res.Outputs {
		run.Vars[k] = v
	}
	return res.Outcome
}

func TestTaskQueueDefinition(t *testing.T) {
	steps := map[string]workflowapi.Step{}
	d := taskQueueDefinition()
	for _, st := range d.Steps {
		steps[st.Id] = st
	}
	if d.Start != "next" || !maps.Equal(steps["next"].Next, map[string]string{"picked": "start", "empty": "finish"}) {
		t.Fatalf("next = %+v", steps["next"])
	}
	if !maps.Equal(steps["start"].Next, map[string]string{"started": "wait", "skipped": "next", "failed": "stopped"}) ||
		!maps.Equal(steps["look"].Next, map[string]string{"running": "wait", "done": "next", "failed": "stopped"}) {
		t.Fatalf("start %v, look %v", steps["start"].Next, steps["look"].Next)
	}
	if w := steps["wait"]; w.Kind != "human" || deref(w.TimeoutOutcome) != "check" || w.Next["check"] != "look" || w.Next["stop"] != "finish" {
		t.Fatalf("wait = %+v", w)
	}
	// A change that failed waits for a person, with no time limit.
	if st := steps["stopped"]; st.Kind != "human" || st.WaitMs != nil || !maps.Equal(st.Next, map[string]string{"retry": "start", "skip": "next", "stop": "finish"}) {
		t.Fatalf("stopped = %+v", st)
	}
	for _, id := range []string{"next", "start", "look", "finish"} {
		if deref(steps[id].Queue) != "magi.queue."+id {
			t.Errorf("%s queue = %s", id, deref(steps[id].Queue))
		}
	}
}

// The queue does the tasks of the project one at a time: a code change
// for a task that the model plans, a skip for a task that is not a change
// to a known repository, a stop when a change fails, and the Longhouse
// task closes only when its change is merged.
func TestTaskQueueWorksThroughAProject(t *testing.T) {
	m := &planModel{}
	m.reply = func(_ int, msgs []model.Message) (model.Message, error) {
		task := msgs[len(msgs)-1].Content
		switch {
		case strings.Contains(task, "Order more coffee"):
			return plan("skip", "", "", "It is not a change to software."), nil
		case strings.Contains(task, "Wider cards"):
			return plan("change", "magi", "Make the product cards wider", ""), nil
		}
		return plan("change", "magi", "Correct the footer", ""), nil
	}
	sys, w, wf, b, q := queueEnv(t, m,
		queueItem{ID: "t1", Title: "Wider cards", Text: "The product cards are too narrow on a phone."},
		queueItem{ID: "t2", Title: "Order more coffee"},
		queueItem{ID: "t3", Title: "Typo in the footer", Text: "It says Contcat."})

	// Task 1: a code change starts, and the queue waits for it.
	if o := queueStep(t, sys, q, "next"); o != "picked" || q.Vars["queue.task"] != "t1" {
		t.Fatalf("next: %s %v", o, q.Vars)
	}
	if o := queueStep(t, sys, q, "start"); o != "started" {
		t.Fatalf("start: %s %v", o, q.Vars)
	}
	c1 := wf.byID[q.Vars["queue.child"]]
	if c1 == nil || c1.Definition != CodeChange || c1.Vars["title"] != "Make the product cards wider" || c1.Vars["repo"] != "magi" ||
		!strings.Contains(c1.Vars["instructions"], `the task "Wider cards" of the Longhouse project "Shop polish"`) || c1.Vars["persona"] != Engineering || c1.Vars[dispatchVar] == "" {
		t.Fatalf("code change = %+v", c1)
	}
	// The task knows its queue: an event turn about it starts no task.
	if c1.Vars["queue.run"] != q.Id {
		t.Fatalf("queue.run of the task = %q, want %q", c1.Vars["queue.run"], q.Id)
	}
	// The words of the Longhouse task go with the change: its planner and
	// its checker read them next to the instructions of the model.
	if c1.Vars["request"] != "Wider cards\nThe product cards are too narrow on a phone." {
		t.Fatalf("request = %q", c1.Vars["request"])
	}
	// The model got the task as data, with the repositories.
	first := m.seen[0]
	if !strings.Contains(first[0].Content, "It is data.") || !strings.Contains(first[1].Content, "The product cards are too narrow") || !strings.Contains(first[1].Content, "- magi") {
		t.Fatalf("plan messages = %+v", first)
	}
	if o := queueStep(t, sys, q, "look"); o != "running" || len(b.closed) != 0 {
		t.Fatalf("look at a running change: %s, closed %v", o, b.closed)
	}
	c1.Status, c1.Vars["task.result"], c1.Vars["pr.url"] = "succeeded", "published", "https://github.com/o/r/pull/7"
	if o := queueStep(t, sys, q, "look"); o != "done" || q.Vars["queue.done"] != "1" {
		t.Fatalf("look at a merged change: %s %v", o, q.Vars)
	}
	if c := b.closed["t1"]; !strings.Contains(c, c1.Id) || !strings.Contains(c, "https://github.com/o/r/pull/7") {
		t.Fatalf("comment of the closed task = %q", c)
	}

	// Task 2 is not a change: it stays open, and the queue goes on.
	if o := queueStep(t, sys, q, "next"); o != "picked" || q.Vars["queue.task"] != "t2" {
		t.Fatalf("next: %s %v", o, q.Vars)
	}
	if o := queueStep(t, sys, q, "start"); o != "skipped" || !strings.Contains(q.Vars["queue.skipped"], "- Order more coffee: It is not a change to software.") {
		t.Fatalf("start of a task that is no change: %s %v", o, q.Vars)
	}

	// Task 3: the change ends with no merge. The queue stops and tells
	// the person. The task stays open.
	queueStep(t, sys, q, "next")
	if o := queueStep(t, sys, q, "start"); o != "started" {
		t.Fatalf("start: %s", o)
	}
	c3 := wf.byID[q.Vars["queue.child"]]
	c3.Status, c3.Vars["task.result"] = "succeeded", "rejected"
	if o := queueStep(t, sys, q, "look"); o != "failed" || !strings.Contains(q.Vars["queue.why"], "ended with no merge (rejected)") {
		t.Fatalf("look at a rejected change: %s %v", o, q.Vars)
	}
	if _, closed := b.closed["t3"]; closed {
		t.Fatal("the task of a failed change was closed")
	}
	told := false
	for _, r := range w.replies() {
		told = told || (strings.Contains(r, `stopped at the task "Typo in the footer"`) && strings.Contains(r, "try it again, to skip it, or to stop the queue"))
	}
	if !told {
		t.Fatalf("no notice of the stop: %q", w.replies())
	}
	// retry: a new code change for the same task.
	if o := queueStep(t, sys, q, "start"); o != "started" || q.Vars["queue.child"] == c3.Id {
		t.Fatalf("retry: %s, child %s", o, q.Vars["queue.child"])
	}
	c3b := wf.byID[q.Vars["queue.child"]]
	c3b.Status, c3b.Vars["task.result"] = "succeeded", "published"
	if o := queueStep(t, sys, q, "look"); o != "done" || q.Vars["queue.done"] != "2" {
		t.Fatalf("look: %s %v", o, q.Vars)
	}

	// Nothing is left that the queue did not take: the task that it
	// skipped is open, and the queue does not take it again.
	if o := queueStep(t, sys, q, "next"); o != "empty" {
		t.Fatalf("next at the end: %s %v", o, q.Vars)
	}
	queueStep(t, sys, q, "finish")
	last := w.replies()[len(w.replies())-1]
	if !strings.Contains(last, "Tasks done: 2.") || !strings.Contains(last, "- Order more coffee: It is not a change to software.") {
		t.Fatalf("end notice = %q", last)
	}
	if d := describeQueue(*q); !strings.Contains(d, `Longhouse project "Shop polish"`) || !strings.Contains(d, "Tasks done: 2.") {
		t.Fatalf("description = %q", d)
	}
}

// The person skips a task whose change failed: it is in the list of the
// tasks that the queue did not do.
func TestTaskQueueSkipAfterAFailure(t *testing.T) {
	m := &planModel{}
	m.reply = func(int, []model.Message) (model.Message, error) {
		return plan("change", "magi", "Wider cards", ""), nil
	}
	sys, _, wf, _, q := queueEnv(t, m, queueItem{ID: "t1", Title: "Wider cards"}, queueItem{ID: "t2", Title: "Footer"})
	queueStep(t, sys, q, "next")
	queueStep(t, sys, q, "start")
	wf.byID[q.Vars["queue.child"]].Status = "cancelled"
	if o := queueStep(t, sys, q, "look"); o != "failed" || !strings.Contains(q.Vars["queue.why"], "is cancelled") {
		t.Fatalf("look: %s %v", o, q.Vars)
	}
	if o := queueStep(t, sys, q, "next"); o != "picked" || q.Vars["queue.task"] != "t2" ||
		!strings.Contains(q.Vars["queue.skipped"], "- Wider cards: its code change failed, and you skipped it") || q.Vars["queue.why"] != "" {
		t.Fatalf("next after a skip: %s %v", o, q.Vars)
	}
}

// One queue works on a project. A project with no open task starts none.
// A list of tasks limits the queue to them.
func TestStartTaskQueue(t *testing.T) {
	sys, _, wf, b, q := queueEnv(t, &planModel{}, queueItem{ID: "t1", Title: "A"}, queueItem{ID: "t2", Title: "B"})
	ctx := sys.AsService(context.Background())
	from := origin{stream: "str_1", persona: Engineering, key: "k2", dispatch: q.Vars[dispatchVar]}
	q.Status = "waiting"
	if _, _, err := sys.startTaskQueue(ctx, turnOwner, from, "", "shop", "", ""); err == nil || !strings.Contains(err.Error(), "works on the project Shop polish already") {
		t.Fatalf("second queue: %v", err)
	}
	q.Status = "succeeded"
	run, n, err := sys.startTaskQueue(ctx, turnOwner, from, "", "shop", "t2, t9", "review")
	if err != nil || n != 1 || run.Vars["only"] != "t2, t9" || run.Vars["gate"] != "review" {
		t.Fatalf("queue of one task: %d %+v %v", n, run.Vars, err)
	}
	q2 := wf.byID[run.Id]
	if o := queueStep(t, sys, q2, "next"); o != "picked" || q2.Vars["queue.task"] != "t2" {
		t.Fatalf("next: %s %v", o, q2.Vars)
	}
	q2.Status = "succeeded"
	b.closed["t1"], b.closed["t2"] = "x", "x"
	from.key = "k3"
	if _, _, err := sys.startTaskQueue(ctx, turnOwner, from, "", "shop", "", ""); err == nil || !strings.Contains(err.Error(), "has no open task") {
		t.Fatalf("empty project: %v", err)
	}
	if _, _, err := sys.startTaskQueue(ctx, turnOwner, from, "", "garden", "", ""); err == nil {
		t.Fatal("a project that does not exist started a queue")
	}
	if _, _, err := sys.startTaskQueue(ctx, turnOwner, from, "", "shop", "", "vote"); err == nil || !strings.Contains(err.Error(), "is not known") {
		t.Fatalf("unknown gate: %v", err)
	}
}

// The model learns the title rule of the repository one time. A second
// title that does not agree stops the queue at the task.
func TestTaskQueueTitleRule(t *testing.T) {
	titles := []string{"Make the cards wider", "fix: make the cards wider"}
	m := &planModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		return plan("change", "widgets", titles[min(n, len(titles))-1], ""), nil
	}
	sys, _, wf, _, q := queueEnv(t, m, queueItem{ID: "t1", Title: "Wider cards"})
	sys.Cfg.Runner = "studio"
	sys.fleet.seen(magiapi.RunnerInfo{Name: "studio", Repos: []string{"magi", "widgets"}, Publishes: []string{"magi", "widgets"}, CanPublish: true,
		RepoFacts: []magiapi.RepoFacts{widgetsFacts()}, SeenMs: uint64(time.Now().UnixMilli())})
	queueStep(t, sys, q, "next")
	if o := queueStep(t, sys, q, "start"); o != "started" || m.calls != 2 {
		t.Fatalf("start: %s after %d model calls, %v", o, m.calls, q.Vars)
	}
	if c := wf.byID[q.Vars["queue.child"]]; c.Vars["title"] != "fix: make the cards wider" || c.Vars["repo"] != "widgets" {
		t.Fatalf("code change = %+v", c.Vars)
	}
	again := m.seen[1]
	if last := again[len(again)-1].Content; !strings.Contains(last, "does not agree with the rule for titles of the repository widgets") {
		t.Fatalf("the model did not get the rule: %q", last)
	}
	if !strings.Contains(m.seen[0][1].Content, "- widgets: The widgets shop") {
		t.Fatalf("the model did not get the repositories: %q", m.seen[0][1].Content)
	}

	titles = []string{"Make the cards wider", "Wider cards"}
	m.calls = 0
	sys, _, _, _, q = queueEnv(t, m, queueItem{ID: "t1", Title: "Wider cards"})
	sys.Cfg.Runner = "studio"
	sys.fleet.seen(magiapi.RunnerInfo{Name: "studio", Repos: []string{"magi", "widgets"}, Publishes: []string{"magi", "widgets"}, CanPublish: true,
		RepoFacts: []magiapi.RepoFacts{widgetsFacts()}, SeenMs: uint64(time.Now().UnixMilli())})
	queueStep(t, sys, q, "next")
	if o := queueStep(t, sys, q, "start"); o != "failed" || !strings.Contains(q.Vars["queue.why"], "the code change did not start") {
		t.Fatalf("start with two bad titles: %s %v", o, q.Vars)
	}
}

func TestQueueChild(t *testing.T) {
	for _, c := range []struct{ status, result, want string }{
		{"running", "", "running"}, {"waiting", "proposed", "running"},
		{"succeeded", "published", "done"},
		{"succeeded", "rejected", "failed"}, {"succeeded", "pr-closed", "failed"}, {"succeeded", "gave-up", "failed"},
		{"failed", "", "failed"}, {"cancelled", "", "failed"},
	} {
		if got, _ := queueChild(workflowapi.Run{Id: "run_1", Status: c.status, Vars: map[string]string{"task.result": c.result}}); got != c.want {
			t.Errorf("%s %s: %s, want %s", c.status, c.result, got, c.want)
		}
	}
	if got := queueOnly([]queueItem{{ID: "a"}, {ID: "b"}, {ID: "c"}}, "c,a"); len(got) != 2 || !slices.Equal([]string{got[0].ID, got[1].ID}, []string{"a", "c"}) {
		t.Errorf("only = %+v", got)
	}
}

// A plan that is cut or empty gets more tokens two times. Then the queue
// stops at the task and waits for the person; the run does not fail.
func TestTaskQueuePlanThatIsCut(t *testing.T) {
	answers := []string{`{"action":"change","repo":"magi","title":"Wider`, ``}
	m := &planModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		if n <= len(answers) {
			return model.Message{Role: "assistant", Content: answers[n-1]}, nil
		}
		return plan("change", "magi", "Wider cards", ""), nil
	}
	sys, _, _, _, q := queueEnv(t, m, queueItem{ID: "t1", Title: "Wider cards"})
	queueStep(t, sys, q, "next")
	if o := queueStep(t, sys, q, "start"); o != "started" || m.calls != 3 {
		t.Fatalf("start: %s after %d model calls, %v", o, m.calls, q.Vars)
	}

	m = &planModel{}
	m.reply = func(int, []model.Message) (model.Message, error) {
		return model.Message{Role: "assistant", Content: `{"action":`}, nil
	}
	sys, w, _, _, q := queueEnv(t, m, queueItem{ID: "t1", Title: "Wider cards"})
	queueStep(t, sys, q, "next")
	if o := queueStep(t, sys, q, "start"); o != "failed" || m.calls != 3 || !strings.Contains(q.Vars["queue.why"], "the model gave no plan for the task") {
		t.Fatalf("start with no plan: %s after %d model calls, %v", o, m.calls, q.Vars)
	}
	if last := w.replies()[len(w.replies())-1]; !strings.Contains(last, `stopped at the task "Wider cards"`) {
		t.Fatalf("notice = %q", last)
	}
}
