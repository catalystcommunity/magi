package compose

// Settle: a turn that starts again finds the result of each action that an
// earlier start began and did not record (docs/decisions/0004). The gate
// writes an intent before the handler runs (toolgate.go). When Magi stops
// between the change and the record of the effect, the intent stays open,
// and the next start settles it with the arguments of the intent before
// the model runs.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	cal "github.com/catalystcommunity/catalystcal/clients/go"
	lh "github.com/catalystcommunity/longhouse/clients/go"

	"github.com/catalystcommunity/magi/lib/rpc"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// settleKind is how Magi finds the result of an open intent.
type settleKind int

const (
	// settleAgain: the handler runs again with the arguments of the
	// intent. A key (or a record that the target keeps one time) turns the
	// second run into a look-up.
	settleAgain settleKind = iota + 1
	// settleFind: Magi looks for the effect in the target system. It has
	// no key there.
	settleFind
	// settleState: Magi reads the target. When it has the requested state,
	// the action is complete.
	settleState
)

// settler is how Magi settles an open intent of one tool.
type settler struct {
	kind settleKind
	// look reads the target for settleFind and settleState. found is false
	// when the action made no change; an error leaves the action in doubt.
	look func(s *System, ctx context.Context, t *toolTurn, in intent) (out string, found bool, err error)
}

// toolSettle has an entry for each tool with an effect (a test checks
// this), so that a new tool cannot leave the settle out.
var toolSettle = map[string]settler{
	// The workflow starts have the key of the effect. The others record one
	// time for one input: a fact (Assert), an event (the key of the
	// episode), a page (its digest), a notice (the key of its post), the
	// quiet time, a link to connect.
	"remember": {kind: settleAgain}, "record_event": {kind: settleAgain},
	"start_code_change": {kind: settleAgain}, "investigate": {kind: settleAgain}, "start_task_queue": {kind: settleAgain},
	"add_todo": {kind: settleAgain}, "set_reminder": {kind: settleAgain},
	"send_notice": {kind: settleAgain}, "quiet_mode": {kind: settleAgain}, "make_page": {kind: settleAgain}, "connect_account": {kind: settleAgain},
	"create_event": {kind: settleAgain},
	// Longhouse has no key: Magi looks for what it made.
	"add_longhouse_task":    {kind: settleFind, look: (*System).settleLonghouseTask},
	"add_longhouse_project": {kind: settleFind, look: (*System).settleLonghouseProject},
	// A dispute has no key either.
	"dispute_knowledge": {kind: settleFind, look: (*System).settleDispute},
	// A change of a record that is there.
	"update_longhouse_task": {kind: settleState, look: (*System).settleLonghouseUpdate},
	"change_knowledge":      {kind: settleState, look: (*System).settleKnowledge},
	"resolve_dispute":       {kind: settleState, look: (*System).settleResolve},
	"decide_task":           {kind: settleState, look: (*System).settleDecision},
	"cancel_task":           {kind: settleState, look: (*System).settleCancel},
	"finish_todo":           {kind: settleState, look: (*System).settleFinishTodo},
	"change_todo":           {kind: settleState, look: (*System).settleChangeTodo},
	"change_event":          {kind: settleState, look: (*System).settleEvent},
	"cancel_event":          {kind: settleState, look: (*System).settleEvent},
}

// settle settles the open intents of an earlier start. A found effect
// becomes an effect of the turn: the model learns of it ("Magi already did
// this"), and the same call gets its result. An action that made no change
// loses its intent, and the model decides again. The others are in doubt:
// the gate does not run them again in this turn.
func (s *System) settle(ctx context.Context, t *toolTurn, open []intent) map[string]intent {
	doubt := map[string]intent{}
	for _, in := range open {
		out, ref, found, err := s.settleOne(ctx, t, in)
		switch {
		case err != nil:
			s.Log.Warn("settle an action of an earlier start: in doubt", "utterance", t.utt.Id, "tool", in.Tool, "err", err)
			doubt[in.Key] = in
		case found:
			s.keepEffect(ctx, t, effect{Key: in.Key, Tool: in.Tool, Args: in.Args, Result: out, Ref: ref, By: in.By})
		default:
			s.dropIntent(ctx, t, in)
		}
	}
	return doubt
}

func (s *System) settleOne(ctx context.Context, t *toolTurn, in intent) (string, *conversationapi.Ref, bool, error) {
	st, ok := toolSettle[in.Tool]
	if !ok {
		return "", nil, false, fmt.Errorf("the tool %s has no settle", in.Tool)
	}
	if st.kind != settleAgain {
		out, found, err := st.look(s, ctx, t, in)
		return out, nil, found, err
	}
	out, ref := s.runTool(ctx, t, in.Tool, in.Args)
	switch {
	case toolDone(out):
		return out, ref, true, nil
	case strings.HasPrefix(out, "error"):
		return "", nil, false, errors.New(out)
	}
	// A refusal or a request for a confirmation: the first run made no
	// change either.
	return "", nil, false, nil
}

// since is the earliest time of a change of the intent in. Clocks of two
// systems differ by less than repeatMargin.
func (in intent) since() time.Time {
	return time.UnixMilli(int64(in.StartedMs)).Add(-repeatMargin)
}

// lhPage is the size of one page of a Longhouse list in a look-up.
// Longhouse pages with an offset and no cursor, and a task that someone
// deletes between two pages moves the others up: a later page can then
// miss the effect. So a look-up reads one page only.
const lhPage = 500

// errFullPage: the look-up read a full page and did not find the effect on
// it. The effect can be on a later page, so the action is in doubt. It is
// not "not done": then the model can make it again.
var errFullPage = errors.New("the first page of the Longhouse list is full and does not have the effect")

// settleLonghouseTask finds the task that add_longhouse_task made: the same
// title, made by the member of the person after the intent. When Magi
// stopped between the task and its project, it adds the task to the
// project now.
func (s *System) settleLonghouseTask(ctx context.Context, t *toolTurn, in intent) (string, bool, error) {
	if s.Longhouse == nil {
		return "", false, errors.New("Longhouse is not configured")
	}
	tr := s.Longhouse.transport(t.a.Owner)
	h, err := s.lhHouse(ctx, tr, in.Args["house"])
	if err != nil {
		return "", false, err
	}
	lim := uint64(lhPage)
	l, err := lh.NewTaskClient(tr).ListTasks(ctx, lh.TaskListRequest{HouseId: lh.HouseID(h.id), Limit: &lim})
	if err != nil {
		return "", false, err
	}
	title := clip(strings.TrimSpace(in.Args["title"]), 500)
	for _, task := range l.Tasks {
		if task.Title != title || task.OwnerMemberId != lh.MemberID(h.member) || task.CreatedAt.Before(in.since()) {
			continue
		}
		projects := map[lh.TaskID][]string{}
		if v := in.Args["project"]; v != "" {
			ps, err := s.lhProjects(ctx, tr, h)
			if err != nil {
				return "", false, err
			}
			p, err := pickProject(ps, v)
			if err != nil {
				return "", false, err
			}
			pc := lh.NewProjectClient(tr)
			pl, err := pc.ListProjectTasks(ctx, lh.ProjectScopedListRequest{HouseId: lh.HouseID(h.id), ProjectId: p.ProjectId, Limit: &lim})
			if err != nil {
				return "", false, err
			}
			member := false
			for _, x := range pl.Tasks {
				member = member || x.TaskId == task.TaskId
			}
			if !member && len(pl.Tasks) >= lhPage {
				// The task can be on a later page: a second add repeats
				// the project change.
				return "", false, errFullPage
			}
			if !member {
				if _, err := pc.AddProjectTask(ctx, lh.ProjectTaskOrderRequest{ProjectId: p.ProjectId, TaskId: task.TaskId, Position: 0}); err != nil {
					return "", false, err
				}
			}
			projects[task.TaskId] = []string{p.Name}
		}
		return "Created: " + s.describeTask(task, h, projects), true, nil
	}
	if len(l.Tasks) >= lhPage {
		return "", false, errFullPage
	}
	return "", false, nil
}

// settleLonghouseProject finds the project that add_longhouse_project
// made: the same name, made by the member of the person after the intent.
func (s *System) settleLonghouseProject(ctx context.Context, t *toolTurn, in intent) (string, bool, error) {
	if s.Longhouse == nil {
		return "", false, errors.New("Longhouse is not configured")
	}
	tr := s.Longhouse.transport(t.a.Owner)
	h, err := s.lhHouse(ctx, tr, in.Args["house"])
	if err != nil {
		return "", false, err
	}
	ps, err := s.lhProjects(ctx, tr, h)
	if err != nil {
		return "", false, err
	}
	name := clip(strings.TrimSpace(in.Args["name"]), 200)
	for _, p := range ps {
		if p.Name != name || (p.CreatedByMemberId != nil && *p.CreatedByMemberId != lh.MemberID(h.member)) || p.CreatedAt.Before(in.since()) {
			continue
		}
		return "Created project " + p.Name + " in " + h.name + " id " + string(p.ProjectId), true, nil
	}
	if len(ps) >= lhPage {
		return "", false, errFullPage
	}
	return "", false, nil
}

// settleLonghouseUpdate reads the task: the fields of the call must have
// their new values, and the comment of the call must be there, from the
// member of the person after the intent.
func (s *System) settleLonghouseUpdate(ctx context.Context, t *toolTurn, in intent) (string, bool, error) {
	if s.Longhouse == nil {
		return "", false, errors.New("Longhouse is not configured")
	}
	tr := s.Longhouse.transport(t.a.Owner)
	h, err := s.lhHouse(ctx, tr, in.Args["house"])
	if err != nil {
		return "", false, err
	}
	id := lh.TaskID(strings.TrimSpace(in.Args["task"]))
	task, err := lh.NewTaskClient(tr).GetTask(ctx, id)
	if err != nil {
		return "", false, err
	}
	out := ""
	fields := false
	for _, f := range []string{"status", "title", "description", "due"} {
		v := strings.TrimSpace(in.Args[f])
		if v == "" {
			continue
		}
		fields = true
		var same bool
		switch f {
		case "status":
			same = task.Status != nil && string(*task.Status) == v
		case "title":
			same = task.Title == clip(v, 500)
		case "description":
			same = deref(task.Description) == v
		case "due":
			d, err := lhDue(v, s.zone())
			same = err == nil && task.DueAt != nil && task.DueAt.Equal(d)
		}
		if !same {
			return "", false, nil
		}
	}
	if fields {
		out = "Complete: " + s.describeTask(task, h, nil)
	}
	if c := strings.TrimSpace(in.Args["comment"]); c != "" {
		lim := uint64(lhPage)
		cs, err := lh.NewCommentClient(tr).ListComments(ctx, lh.CommentListRequest{TargetType: "task", TargetId: string(id), Limit: &lim})
		if err != nil {
			return "", false, err
		}
		found := false
		for _, x := range cs {
			found = found || (x.Body == clip(c, 4000) && x.MemberId == lh.MemberID(h.member) && !x.CreatedAt.Before(in.since()))
		}
		if !found && len(cs) >= lhPage {
			return "", false, errFullPage
		}
		if !found {
			return "", false, nil
		}
		out = strings.TrimSpace(out + "\nComment added.")
	}
	return out, out != "", nil
}

// settleKnowledge reads the record of change_knowledge: a retracted record
// is gone, an updated fact has a new one, an ended fact has an end, and a
// fixed record changed after the intent.
func (s *System) settleKnowledge(ctx context.Context, t *toolTurn, in intent) (string, bool, error) {
	owner := s.knowledgeActor(ctx, t.a.Owner, in.Args["id"])
	r, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: in.Args["id"], ActFor: &owner})
	if rpc.CodeOf(err) == 404 {
		return "Complete: the record is retracted.", in.Args["operation"] == "retract", nil
	}
	if err != nil {
		return "", false, err
	}
	changed := func(ms uint64) bool { return !time.UnixMilli(int64(ms)).Before(in.since()) }
	var done bool
	switch c, e := r.Claim, r.Entity; in.Args["operation"] {
	case "update":
		done = (c != nil && (c.Status != "current" || c.ReplacedBy != nil)) || (e != nil && changed(e.UpdatedMs))
	case "end":
		done = c != nil && c.ValidToMs != nil
	case "fix":
		done = (c != nil && changed(c.UpdatedMs)) || (e != nil && changed(e.UpdatedMs))
	}
	if !done {
		return "", false, nil
	}
	return "Complete: " + in.Args["operation"] + " of " + in.Args["id"] + ".", true, nil
}

// settleDispute finds the dispute that dispute_knowledge made: an open
// dispute of the person of the same record, with the same reason, made
// after the intent. list-disputes gives the disputes that the person made.
func (s *System) settleDispute(ctx context.Context, t *toolTurn, in intent) (string, bool, error) {
	owner := t.a.Owner
	r, err := s.Knowledge.ListDisputes(ctx, knowledgeapi.ListDisputesRequest{State: ptr("open"), ActFor: &owner})
	if err != nil {
		return "", false, err
	}
	for _, d := range r.Disputes {
		if d.Record == in.Args["record"] && d.By == owner && d.Reason == in.Args["reason"] && !time.UnixMilli(int64(d.CreatedMs)).Before(in.since()) {
			// Magi can have stopped before the notices: their keys stop a
			// second notice.
			s.disputeNotices(ctx, d, displayName(t.a))
			return "Complete: the dispute " + d.Id + " of the record " + d.Record + " is open.", true, nil
		}
	}
	return "", false, nil
}

// settleResolve finds the dispute that resolve_dispute closed: the dispute
// has the state of the outcome.
func (s *System) settleResolve(ctx context.Context, t *toolTurn, in intent) (string, bool, error) {
	actor := s.knowledgeActor(ctx, t.a.Owner, in.Args["id"])
	r, err := s.Knowledge.ListDisputes(ctx, knowledgeapi.ListDisputesRequest{ActFor: &actor})
	if err != nil {
		return "", false, err
	}
	want := map[string]string{"accept": "accepted", "reject": "rejected"}[in.Args["outcome"]]
	for _, d := range r.Disputes {
		if d.Id == in.Args["id"] && d.State == want {
			return "Complete: the dispute " + d.Id + " of the record " + d.Record + " is " + d.State + ".", true, nil
		}
	}
	return "", false, nil
}

// ownedRun reads a run of the person. A run that is not there, or of
// another person, has no change of this turn.
func (s *System) ownedRun(ctx context.Context, owner, id string) (workflowapi.Run, bool, error) {
	run, err := s.Workflow.GetRun(s.AsService(ctx), workflowapi.GetRunRequest{Id: strings.TrimSpace(id)})
	if rpc.CodeOf(err) == 404 {
		return run, false, nil
	}
	if err != nil {
		return run, false, err
	}
	return run, run.Owner == owner, nil
}

// settleDecision finds the decision in the history of the task: a step
// that ended with the outcome after the intent. People say "merge" for
// approve, and the handler changes the one to the other.
func (s *System) settleDecision(ctx context.Context, t *toolTurn, in intent) (string, bool, error) {
	run, ok, err := s.ownedRun(ctx, t.a.Owner, in.Args["task"])
	if !ok || err != nil {
		return "", false, err
	}
	want := in.Args["outcome"]
	for _, h := range run.History {
		o := deref(h.Outcome)
		same := o == want || (want == "merge" && o == "approve") || (want == "approve" && o == "merge")
		if same && h.EndedMs != nil && !time.UnixMilli(int64(*h.EndedMs)).Before(in.since()) {
			return fmt.Sprintf("Complete: task %s: %s.", run.Id, o), true, nil
		}
	}
	return "", false, nil
}

// settleCancel: the task is cancelled.
func (s *System) settleCancel(ctx context.Context, t *toolTurn, in intent) (string, bool, error) {
	run, ok, err := s.ownedRun(ctx, t.a.Owner, in.Args["task"])
	if !ok || err != nil || run.Status != "cancelled" {
		return "", false, err
	}
	return "Complete: task " + run.Id + " stopped.", true, nil
}

// settleFinishTodo: the to-do ended in the requested state.
func (s *System) settleFinishTodo(ctx context.Context, t *toolTurn, in intent) (string, bool, error) {
	run, ok, err := s.ownedRun(ctx, t.a.Owner, in.Args["id"])
	if !ok || err != nil || run.Definition != Todo {
		return "", false, err
	}
	want := map[string]string{"done": "done", "skip": "skipped", "cancel": "cancelled"}[in.Args["outcome"]]
	if st := stateOf(run); !finished(run.Status) || st != want {
		return "", false, nil
	}
	return fmt.Sprintf("Complete: the to-do %s %q is %s.", run.Id, run.Vars["title"], want), true, nil
}

// settleChangeTodo: the old to-do ended, replaced by the new one. The new
// one has the key of this utterance, so it has the change of this turn.
func (s *System) settleChangeTodo(ctx context.Context, t *toolTurn, in intent) (string, bool, error) {
	run, ok, err := s.ownedRun(ctx, t.a.Owner, in.Args["id"])
	if !ok || err != nil || run.Status != "cancelled" {
		return "", false, err
	}
	_, nu, replaced := strings.Cut(deref(run.Error), "replaced by ")
	if !replaced {
		return "", false, nil
	}
	ids := strings.Fields(nu)
	if len(ids) == 0 {
		return "", false, nil
	}
	nr, ok, err := s.ownedRun(ctx, t.a.Owner, ids[0])
	if !ok || err != nil || nr.Vars["utterance"] != t.utt.Id {
		return "", false, err
	}
	return "Complete: the to-do is now " + describeTodo(nr, nil, s.zone(), time.Now()), true, nil
}

// settleEvent reads the event: cancel_event deleted it, and change_event
// gave it the new fields. A call for one occurrence is not read: its
// change has the same result when the model makes it again.
func (s *System) settleEvent(ctx context.Context, t *toolTurn, in intent) (string, bool, error) {
	if s.Calendar == nil {
		return "", false, errors.New("no calendar service is configured")
	}
	if strings.TrimSpace(in.Args["occurrence"]) != "" {
		return "", false, nil
	}
	tr, err := s.Calendar.transport(ctx, t.a.Owner)
	if err != nil {
		return "", false, err
	}
	e, err := cal.NewEventClient(tr).GetEvent(ctx, cal.EventID(strings.TrimSpace(in.Args["event"])))
	var ce *cal.ClientError
	gone := errors.As(err, &ce) && ce.Code == 404
	if in.Tool == "cancel_event" {
		if gone || (err == nil && e.Status != nil && *e.Status == "cancelled") {
			return "Complete: the event is deleted.", true, nil
		}
		return "", false, err
	}
	if gone || err != nil {
		return "", false, err
	}
	loc := s.zone()
	same := func(arg string, have *cal.Timestamp) bool {
		tm, _, err := localTime(arg, loc)
		return err == nil && have != nil && parseTS(*have).Equal(tm)
	}
	for f, raw := range in.Args {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		ok := true
		switch f {
		case "title":
			ok = e.Title == clip(v, 200)
		case "location":
			ok = deref(e.Location) == raw
		case "description":
			ok = deref(e.Description) == raw
		case "start":
			ok = same(v, e.Start)
		case "end":
			ok = same(v, e.End)
		}
		if !ok {
			return "", false, nil
		}
	}
	o := cal.Occurrence{Event: e, Access: "owner"}
	if e.Start != nil && e.End != nil {
		o.Start, o.End = *e.Start, *e.End
	}
	return "Complete: " + s.describeOcc(o, nil), true, nil
}
