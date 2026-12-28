package compose

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
	sourceapi "github.com/catalystcommunity/magi/primitives/source/api"
	speechapi "github.com/catalystcommunity/magi/primitives/speech/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// Service implements the human-facing MagiService.
//
// Reads and writes of a person's own records use the person's token, so
// each primitive authorizes the person. Background work uses the service
// token with act-as scopes.
type Service struct{ S *System }

var _ magiapi.MagiService = (*Service)(nil)

func (m *Service) GetAudio(ctx context.Context, req magiapi.GetAudioRequest) (magiapi.AudioResponse, error) {
	a, err := m.S.Artifacts.Get(AsCaller(ctx), artifactsapi.GetRequest{Digest: req.Digest})
	if err != nil {
		return magiapi.AudioResponse{}, err
	}
	if !strings.HasPrefix(a.Artifact.MediaType, "audio/") {
		return magiapi.AudioResponse{}, rpc.Invalid("artifact is not audio")
	}
	return magiapi.AudioResponse{Body: a.Body, MediaType: a.Artifact.MediaType}, nil
}

func (m *Service) StartTask(ctx context.Context, req magiapi.StartTaskRequest) (magiapi.Task, error) {
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.Task{}, err
	}
	if req.Kind != CodeChange {
		return magiapi.Task{}, rpc.Invalid("unknown task kind %q", req.Kind)
	}
	title := deref(req.Title)
	if title == "" {
		title = firstLine(req.Instructions, 60)
	}
	model := deref(req.Model)
	if model != "" {
		// A model choice spends Magi's provider keys, so only an operator
		// makes one.
		if err := m.S.isOperator(ctx); err != nil {
			return magiapi.Task{}, err
		}
		if err := checkCostLimit(model); err != nil {
			return magiapi.Task{}, err
		}
	}
	base := deref(req.Base)
	if base != "" {
		// A base makes an eval run, which starts at an older commit, so
		// only an operator starts one.
		if err := m.S.isOperator(ctx); err != nil {
			return magiapi.Task{}, err
		}
		if !IsCommit(base) {
			return magiapi.Task{}, rpc.Invalid("base must be a commit of the default branch (7 to 40 hex characters)")
		}
	}
	// A person starts this task directly: no persona, and so no tools.
	from := origin{dispatch: m.S.newDispatch(caller.Subject, "", "", "").encode()}
	run, err := m.S.startCodeChange(m.S.AsService(ctx), caller.Subject, from, title, req.Instructions, deref(req.Repo), deref(req.Runner), model, base, deref(req.Gate))
	if err != nil {
		return magiapi.Task{}, err
	}
	return task(run), nil
}

// checkCostLimit refuses a model choice whose max_cost_usd is not a number
// of dollars above 0. The apprentice refuses it too, but only in the work
// step, after the environment and the plan.
func checkCostLimit(model string) error {
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(model), &m) != nil {
		return nil // a model name, or a value that the apprentice judges
	}
	raw, ok := m["max_cost_usd"]
	if !ok {
		return nil
	}
	var v float64
	if json.Unmarshal(raw, &v) != nil || !(v > 0) {
		return rpc.Invalid("model max_cost_usd must be a number of dollars above 0")
	}
	return nil
}

// origin is the message that asked for a task, if any.
// origin is where a run reports. key, when set, makes the start safe to
// repeat: a second start with the key returns the first run.
// dispatch is the authority of the run (dispatch.go); a run does not start
// without it.
type origin struct {
	stream, utterance, persona, key, dispatch string
	// request has the words of the person that the task comes from: the
	// message of the turn, or the text of the Longhouse task. The persona
	// writes the instructions from them and can lose a fact; the planner
	// and the checker of the task read both.
	request string
	// answer is the dispatch for the turn that gets the answer of a
	// question (answerDispatchVar). Only an investigation has it.
	answer string
	// queue is the task queue that starts the task (the run variable
	// queue.run of the task).
	queue string
}

// maxRequest limits the words of the person in the data of a task.
const maxRequest = 8000

// requestOf gives the words of the person for the work that a turn
// starts: the message of the turn, or, in the turn of an event, the words
// that started the task of that event. Without the second part, a change
// that follows the answer to a question loses the words of the person.
func requestOf(a workflowapi.Assignment, utt conversationapi.Utterance) string {
	if utt.AuthorKind == "human" {
		return utt.Text
	}
	return a.Vars["request"]
}

// startCodeChange starts a code-change run owned by owner. ctx must carry
// the service token. The run reports to the stream of from. model is the
// model var of the run: a JSON object for the apprentice, or empty. base is
// the commit of the default branch where the change starts, or empty: with a
// base the run is an eval run, which ends at review. gate is what approves
// the change ("task", "ci", "review"), or empty for the gate of the
// repository.
func (s *System) startCodeChange(ctx context.Context, owner string, from origin, title, instructions, repo, runner, model, base, gate string) (workflowapi.Run, error) {
	if strings.TrimSpace(instructions) == "" {
		return workflowapi.Run{}, rpc.Invalid("instructions are required")
	}
	if from.dispatch == "" {
		return workflowapi.Run{}, errNoDispatch
	}
	if repo == "" {
		repo = s.Cfg.Repo
	}
	if err := s.readOnlyRefusal(repo, "a code change"); err != nil {
		return workflowapi.Run{}, err
	}
	runner, publisher, err := s.chooseRunners(runner, repo)
	if err != nil {
		return workflowapi.Run{}, err
	}
	if err := s.titleRule(repo, title); err != nil {
		return workflowapi.Run{}, err
	}
	// The gate of the change: what the caller asks for, or the rule of the
	// repository on the runner that publishes it.
	if gate, err = s.taskGate(publisher, repo, gate); err != nil {
		return workflowapi.Run{}, err
	}
	// A task does not stop for the lessons: an error of the knowledge service
	// gives no text.
	lessons := s.lessonsFor(ctx, repo, title, instructions)
	if len(lessons) > 6000 {
		lessons = lessons[:6000]
	}
	vars := map[string]string{"title": title, "instructions": instructions, "repo": repo, "check_command": s.Cfg.CheckCommand,
		"runner": runner, "publisher": publisher, "stream": from.stream, "utterance": from.utterance, "persona": from.persona, dispatchVar: from.dispatch}
	if r := strings.TrimSpace(from.request); r != "" {
		vars["request"] = clip(r, maxRequest)
	}
	if from.queue != "" {
		vars["queue.run"] = from.queue
	}
	if model != "" {
		vars["model"] = model
	}
	if base != "" {
		vars["base"] = base
	}
	if gate != "" {
		vars["gate"] = gate
	}
	if lessons != "" {
		vars["lessons"] = lessons
	}
	return s.Workflow.Start(ctx, workflowapi.StartRequest{Definition: CodeChange, Vars: vars, Owner: ptr(owner), Key: optional(from.key)})
}

func (m *Service) GetTask(ctx context.Context, req magiapi.GetTaskRequest) (magiapi.Task, error) {
	run, err := m.S.Workflow.GetRun(AsCaller(ctx), workflowapi.GetRunRequest{Id: req.Id})
	if err != nil {
		return magiapi.Task{}, err
	}
	if !slices.Contains(taskKinds, run.Definition) {
		return magiapi.Task{}, rpc.NotFound("no task %s", req.Id)
	}
	return task(run), nil
}

// ListTasks gives the code changes and the studies of the caller, the
// newest first.
func (m *Service) ListTasks(ctx context.Context, req magiapi.ListTasksRequest) (magiapi.ListTasksResponse, error) {
	var runs []workflowapi.Run
	for _, def := range []string{CodeChange, Study} {
		res, err := m.S.Workflow.ListRuns(AsCaller(ctx), workflowapi.ListRunsRequest{Definition: ptr(def), Status: req.Status, Limit: req.Limit})
		if err != nil {
			return magiapi.ListTasksResponse{}, err
		}
		runs = append(runs, res.Runs...)
	}
	slices.SortStableFunc(runs, func(x, y workflowapi.Run) int { return cmp.Compare(y.CreatedMs, x.CreatedMs) })
	if req.Limit != nil && *req.Limit > 0 && uint64(len(runs)) > *req.Limit {
		runs = runs[:*req.Limit]
	}
	out := magiapi.ListTasksResponse{Tasks: []magiapi.Task{}}
	for _, r := range runs {
		out.Tasks = append(out.Tasks, task(r))
	}
	return out, nil
}

func (m *Service) GetTaskDiff(ctx context.Context, req magiapi.GetTaskDiffRequest) (magiapi.TaskDiff, error) {
	// Reading the run with the caller's token is the access check.
	run, err := m.S.Workflow.GetRun(AsCaller(ctx), workflowapi.GetRunRequest{Id: req.Id})
	if err != nil {
		return magiapi.TaskDiff{}, err
	}
	return m.S.taskDiff(ctx, run)
}

// taskDiff reads the change of run: the patch that a runner uploaded, or the
// diff of its branch against its base. A run that stopped before its checks
// passed has the patch of its work directory; the result then is partial.
func (s *System) taskDiff(ctx context.Context, run workflowapi.Run) (magiapi.TaskDiff, error) {
	if digest := run.Vars["work.patch"]; digest != "" {
		// The newest state: a later checked change removes this value.
		out, err := s.storedPatch(ctx, run.Id, digest, run.Vars["work.patch.files"])
		out.Partial = ptr(true)
		return out, err
	}
	branch, base := run.Vars["branch"], run.Vars["base_commit"]
	if branch == "" || base == "" || run.Vars["head_commit"] == "" {
		return magiapi.TaskDiff{}, errNoCheckedChange
	}
	if digest := run.Vars["patch"]; digest != "" {
		return s.storedPatch(ctx, run.Id, digest, run.Vars["patch.files"])
	}
	d, err := s.Source.Diff(s.AsService(ctx), sourceapi.DiffRequest{Repo: run.Vars["repo"], Base: base, Head: branch, MaxBytes: ptr(uint64(1 << 20))})
	if err != nil {
		return magiapi.TaskDiff{}, err
	}
	out := magiapi.TaskDiff{Task: run.Id, Patch: d.Patch, Truncated: d.Truncated, Files: []magiapi.FileChange{}}
	for _, f := range d.Files {
		out.Files = append(out.Files, magiapi.FileChange{Path: f.Path, Additions: f.Additions, Deletions: f.Deletions})
	}
	return out, nil
}

var errNoCheckedChange = rpc.Conflict("the task has no checked change yet")

// checkedChange gives a change only when it passed the checks. A persona
// reads a change to review it or to report it. Work that stopped before its
// checks passed is not such a change, so a persona gets the same error as
// for a task with no change.
func checkedChange(d magiapi.TaskDiff, err error) (magiapi.TaskDiff, error) {
	if err == nil && d.Partial != nil && *d.Partial {
		return magiapi.TaskDiff{}, errNoCheckedChange
	}
	return d, err
}

// storedPatch reads a patch that a runner uploaded, with its file list.
func (s *System) storedPatch(ctx context.Context, task, digest, files string) (magiapi.TaskDiff, error) {
	got, err := s.Artifacts.Get(s.AsService(ctx), artifactsapi.GetRequest{Digest: digest})
	if err != nil {
		return magiapi.TaskDiff{}, err
	}
	out := magiapi.TaskDiff{Task: task, Patch: string(got.Body), Files: []magiapi.FileChange{}}
	if len(out.Patch) > 1<<20 {
		out.Patch, out.Truncated = out.Patch[:1<<20], true
	}
	json.Unmarshal([]byte(files), &out.Files)
	return out, nil
}

func (m *Service) Decide(ctx context.Context, req magiapi.DecideRequest) (magiapi.Task, error) {
	uctx := AsCaller(ctx)
	run, err := m.S.Workflow.GetRun(uctx, workflowapi.GetRunRequest{Id: req.Task})
	if err != nil {
		return magiapi.Task{}, err
	}
	if run.Status != "waiting" {
		return magiapi.Task{}, rpc.Conflict("the task is not waiting for a decision (status %s)", run.Status)
	}
	if req.Outcome == "approve" && run.Vars["base"] != "" {
		// An eval run starts at an older commit; its change is graded, not
		// merged, so it never reaches the upstream.
		return magiapi.Task{}, rpc.Invalid("an eval run (base %s) ends at review; reject it after the grade", run.Vars["base"])
	}
	if req.Outcome == "revise" && run.Vars["base"] != "" {
		// Its environment is released at review, and a work round needs it.
		return magiapi.Task{}, rpc.Invalid("an eval run (base %s) released its environment at review, so it cannot be revised; reject it after the grade", run.Vars["base"])
	}
	run, err = m.S.Workflow.Decide(uctx, workflowapi.DecideRequest{Run: run.Id, Step: run.CurrentStep, Outcome: req.Outcome, Comment: req.Comment,
		Vars: reviewCommentVars(run, req.Outcome, deref(req.Comment))})
	if err != nil {
		return magiapi.Task{}, err
	}
	return task(run), nil
}

func (m *Service) CancelTask(ctx context.Context, req magiapi.CancelTaskRequest) (magiapi.Task, error) {
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.Task{}, err
	}
	// The caller's own token reads the run, so a person can stop only
	// their own tasks.
	run, err := m.S.Workflow.GetRun(AsCaller(ctx), workflowapi.GetRunRequest{Id: req.Task})
	if err != nil {
		return magiapi.Task{}, err
	}
	run, err = m.S.cancelTask(m.S.AsService(ctx), run, caller.Subject, deref(req.Reason), deref(req.Confirm))
	if err != nil {
		return magiapi.Task{}, err
	}
	return task(run), nil
}

func (m *Service) QueryKnowledge(ctx context.Context, req magiapi.QueryKnowledgeRequest) (magiapi.QueryKnowledgeResponse, error) {
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.QueryKnowledgeResponse{}, err
	}
	limit := 50
	if req.Limit != nil && *req.Limit > 0 {
		limit = int(min(*req.Limit, 200))
	}
	// The apps show the untrusted records too, so that the person can
	// promote one.
	items, records, _, err := m.S.knowledgeView(m.S.AsService(ctx), caller.Subject, deref(req.Text), deref(req.Kind), limit, req.IncludeEnded != nil && *req.IncludeEnded, true)
	return magiapi.QueryKnowledgeResponse{Items: items, Records: records}, err
}

func (m *Service) Remember(ctx context.Context, req magiapi.RememberRequest) (magiapi.RememberResponse, error) {
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.RememberResponse{}, err
	}
	sctx := m.S.AsService(apiOrigin(ctx, "remember"))
	f := fact{subject: req.Subject, subjectKind: deref(req.SubjectKind), relation: req.Relation, object: deref(req.Object), objectKind: deref(req.ObjectKind),
		value: deref(req.Value), summary: deref(req.Summary), also: req.Also != nil && *req.Also}
	c, note, err := m.S.remember(sctx, caller.Subject, caller.Name, f, true, nil)
	if err != nil {
		return magiapi.RememberResponse{}, rpc.Invalid("%s", err.Error())
	}
	// A fact that was there and that the request did not change is not
	// recorded: the note says so. A new fact that the object held ("X at
	// Y": X works-at Y) is a record of the request too, and its note is
	// "Recorded [" also when the main fact was already there.
	out := magiapi.RememberResponse{Recorded: c.Id != "" && strings.Contains(note, "Recorded ["), Note: optional(note)}
	subject := c.Subject
	if subject == "" {
		e, err := m.S.entityFor(sctx, caller.Subject, caller.Name, req.Subject, deref(req.SubjectKind), nil)
		if err != nil {
			return out, err
		}
		subject = e.Id
	}
	a, err := m.S.Knowledge.About(sctx, knowledgeapi.AboutRequest{Id: subject, ActFor: &caller.Subject})
	if err != nil {
		return out, err
	}
	out.Item = knowledgeItem(a, caller.Subject, map[string]knowledgeapi.Claim{c.Id: c}, "")
	return out, nil
}

func (m *Service) ChangeKnowledge(ctx context.Context, req magiapi.ChangeKnowledgeRequest) (magiapi.ChangeKnowledgeResponse, error) {
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.ChangeKnowledgeResponse{}, err
	}
	sctx := m.S.AsService(apiOrigin(ctx, "change-knowledge"))
	if req.Operation == "undo" {
		// An undo takes back what the person did or confirmed: only the
		// person decides it (owner decision O5). A persona proposes it as
		// a held call, which the person confirms in the app.
		if caller.Kind != authn.KindUser {
			return magiapi.ChangeKnowledgeResponse{}, rpc.Denied("an undo needs the token of a person, signed in with their own account")
		}
		c, item, err := m.S.undoKnowledge(sctx, caller.Subject, req.Id, deref(req.Reason))
		if err != nil {
			return magiapi.ChangeKnowledgeResponse{}, err
		}
		return magiapi.ChangeKnowledgeResponse{Change: knowledgeChange(c), Item: item}, nil
	}
	if req.Operation == "promote" {
		// A promote lets text of others into the prompts: only the person
		// decides it (decision record 0026, decision 4), as an undo.
		if caller.Kind != authn.KindUser {
			return magiapi.ChangeKnowledgeResponse{}, rpc.Denied("a promote needs the token of a person, signed in with their own account")
		}
		c, item, err := m.S.promoteKnowledge(sctx, caller.Subject, req.Id, deref(req.Reason))
		if err != nil {
			return magiapi.ChangeKnowledgeResponse{}, err
		}
		return magiapi.ChangeKnowledgeResponse{Change: knowledgeChange(c), Item: item}, nil
	}
	r, err := m.S.changeRecord(sctx, caller.Subject, caller.Name, req.Id, req.Operation, deref(req.Field), deref(req.Value), deref(req.Reason),
		req.Erase != nil && *req.Erase, nil)
	if err != nil {
		if rpc.CodeOf(err) == 0 {
			return magiapi.ChangeKnowledgeResponse{}, rpc.Invalid("%s", err.Error())
		}
		return magiapi.ChangeKnowledgeResponse{}, err
	}
	return magiapi.ChangeKnowledgeResponse{Change: knowledgeChange(r.Change), Item: m.S.changedItem(sctx, caller.Subject, r)}, nil
}

func (m *Service) MergeKnowledge(ctx context.Context, req magiapi.MergeKnowledgeRequest) (magiapi.ChangeKnowledgeResponse, error) {
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.ChangeKnowledgeResponse{}, err
	}
	sctx := m.S.AsService(apiOrigin(ctx, "merge-knowledge"))
	c, err := m.S.Knowledge.Merge(sctx, knowledgeapi.MergeRequest{Keep: req.Keep, Merge: req.Merge, Reason: req.Reason, ActFor: &caller.Subject,
		Origin: knowledgeOrigin(sctx)})
	if err != nil {
		return magiapi.ChangeKnowledgeResponse{}, err
	}
	keep := knowledgeapi.Entity{Id: req.Keep}
	return magiapi.ChangeKnowledgeResponse{Change: knowledgeChange(c), Item: m.S.changedItem(sctx, caller.Subject, knowledgeapi.ChangeResponse{Entity: &keep})}, nil
}

func (m *Service) UnmergeKnowledge(ctx context.Context, req magiapi.UnmergeKnowledgeRequest) (magiapi.ChangeKnowledgeResponse, error) {
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.ChangeKnowledgeResponse{}, err
	}
	c, err := m.S.Knowledge.Unmerge(m.S.AsService(ctx), knowledgeapi.UnmergeRequest{Change: req.Change, ActFor: &caller.Subject,
		Origin: knowledgeOrigin(apiOrigin(ctx, "unmerge-knowledge"))})
	if err != nil {
		return magiapi.ChangeKnowledgeResponse{}, err
	}
	return magiapi.ChangeKnowledgeResponse{Change: knowledgeChange(c)}, nil
}

func (m *Service) KnowledgeHistory(ctx context.Context, req magiapi.KnowledgeHistoryRequest) (magiapi.KnowledgeHistoryResponse, error) {
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.KnowledgeHistoryResponse{}, err
	}
	h, err := m.S.Knowledge.History(m.S.AsService(ctx), knowledgeapi.HistoryRequest{Id: req.Id, SinceMs: req.SinceMs, Limit: req.Limit, ActFor: &caller.Subject})
	if err != nil {
		return magiapi.KnowledgeHistoryResponse{}, err
	}
	out := magiapi.KnowledgeHistoryResponse{Changes: []magiapi.KnowledgeChange{}}
	for _, c := range h.Changes {
		out.Changes = append(out.Changes, knowledgeChange(c))
	}
	return out, nil
}

func (m *Service) ListVoices(ctx context.Context, req magiapi.ListVoicesRequest) (magiapi.ListVoicesResponse, error) {
	res, err := m.S.Speech.ListVoices(AsCaller(ctx), speechapi.ListVoicesRequest{Language: req.Language})
	if err != nil {
		return magiapi.ListVoicesResponse{}, err
	}
	out := magiapi.ListVoicesResponse{Voices: []magiapi.VoiceInfo{}}
	for _, v := range res.Voices {
		out.Voices = append(out.Voices, magiapi.VoiceInfo{Id: v.Id, Name: v.Name, Language: v.Language})
	}
	return out, nil
}

// stepVar is a reference to a variable of the run in the prompt of a step.
var stepVar = regexp.MustCompile(`\$\{[a-z0-9_.]+\}`)

// waitStep gives the step of a person at which a task waits, from the
// definition of the kind of the task. A task that waits for a time only
// (no step of a person) gives nil.
func waitStep(r workflowapi.Run) *workflowapi.Step {
	if r.Status != "waiting" {
		return nil
	}
	var d workflowapi.Definition
	switch r.Definition {
	case CodeChange:
		d = codeChangeDefinition(false)
	case Investigation:
		d = investigationDefinition(false)
	case Study:
		d = studyDefinition(false)
	case TaskQueue:
		d = taskQueueDefinition()
	}
	for i, st := range d.Steps {
		if st.Id == r.CurrentStep && st.Kind == "human" {
			return &d.Steps[i]
		}
	}
	return nil
}

func task(r workflowapi.Run) magiapi.Task {
	t := magiapi.Task{Id: r.Id, Kind: r.Definition, Title: r.Vars["title"], Status: r.Status, CurrentStep: r.CurrentStep,
		Branch: optional(r.Vars["branch"]), Repo: optional(r.Vars["repo"]),
		PullRequest: optional(r.Vars["pr.url"]),
		MergeAfter:  optional(r.Vars["merge.after"]),
		Error:       r.Error, CreatedMs: r.CreatedMs, UpdatedMs: r.UpdatedMs, Steps: []magiapi.TaskStep{}, Refs: []magiapi.Ref{}}
	if res := r.Vars["task.result"]; res != "" && r.Status == "succeeded" {
		t.Status = res
	}
	// After a failed release, the task tells where the change is and how
	// to release it again.
	if r.Status == "succeeded" && slices.Contains(RetryResults, r.Vars["task.result"]) && r.Vars["release.kept_branch"] != "" && t.Error == nil {
		t.Error = ptr(KeptReleaseText(firstNonEmpty(r.Vars["release.cause"], r.Vars["task.result"]), r.Id))
	}
	if terminalOpen(r) {
		t.Terminal = ptr(true)
	}
	if st := waitStep(r); st != nil {
		t.WaitingFor, t.Decisions = ptr(stepVar.ReplaceAllStringFunc(deref(st.Prompt), func(m string) string { return r.Vars[m[2:len(m)-1]] })), st.Outcomes
	}
	t.Steps = taskSteps(r)
	for _, st := range t.Steps {
		if st.CostUsd != nil {
			t.CostUsd = ptr(runCost(r))
			break
		}
	}
	for _, k := range []string{"check.output", "apprentice.transcript"} {
		if v := r.Vars[k]; v != "" {
			t.Refs = append(t.Refs, magiapi.Ref{Kind: "artifact", Ref: v, Title: ptr(k)})
		}
	}
	if c := r.Vars["merge.commit"]; c != "" {
		t.Refs = append(t.Refs, magiapi.Ref{Kind: "commit", Ref: c, Title: ptr("merge")})
	}
	return t
}

// taskSteps maps the history of a run to task steps: each progress note and
// each human comment becomes a note. A failed step gets its output
// (failureOutput).
func taskSteps(r workflowapi.Run) []magiapi.TaskStep {
	steps := []magiapi.TaskStep{}
	for _, st := range r.History {
		ts := magiapi.TaskStep{Step: st.Step, Status: st.Status, Outcome: st.Outcome, StartedMs: st.StartedMs, EndedMs: st.EndedMs, Notes: []string{}}
		for _, p := range st.Progress {
			ts.Notes = append(ts.Notes, p.Note)
		}
		if st.Comment != nil {
			ts.Notes = append(ts.Notes, "Comment: "+*st.Comment)
		}
		ts.CostUsd = stepCost(st)
		if o := deref(st.Outcome); ts.CostUsd != nil && st.Status == "failed" && (o == "lost" || o == "expired") {
			// A round whose worker was lost (given back, or no heartbeat
			// until the lease ended) has no final note with its cost.
			ts.Notes = append(ts.Notes, fmt.Sprintf("lost, cost $%.3f", *ts.CostUsd))
		}
		steps = append(steps, ts)
	}
	// A run variable holds the output of the last step that wrote it. So
	// only the last failed step of that variable gets it: an earlier
	// attempt had a different output.
	given := map[string]bool{}
	for i := len(steps) - 1; i >= 0; i-- {
		k := failureOutput(steps[i].Step, steps[i].Status, deref(steps[i].Outcome))
		if k == "" || given[k] {
			continue
		}
		given[k] = true
		if v := plainText(r.Vars[k]); strings.TrimSpace(v) != "" {
			steps[i].Output = &v
		}
	}
	return steps
}

// failureOutput names the run variable with the output of a step that
// ended with outcome, or "" when the step did not fail or has no output.
// Without it, a person saw only "merge done build-failed" and had to build
// the change again by hand to find the cause. A step that fails ends
// "done" with an outcome that tells the failure.
func failureOutput(step, status, outcome string) string {
	switch {
	case status != "done":
		return ""
	case outcome == "build-failed":
		// merge, rebuild, release, pr-release.
		return "release.output"
	case step == "check" && outcome != "pass" && outcome != "gated":
		return "check_output"
	}
	return ""
}

// ansiEscape matches the escape sequences of a terminal: CSI (colors,
// cursor moves) and OSC (titles, links).
var ansiEscape = regexp.MustCompile("\x1b\\[[0-?]*[ -/]*[@-~]|\x1b\\][^\x07\x1b]*(\x07|\x1b\\\\)?|\x1b[@-Z\\\\-_]")

// plainText makes the output of a command safe to show: valid UTF-8, no
// escape sequences, and no control characters except newline and tab. The
// output comes from code of the change, so it must not control the
// terminal of the person.
func plainText(s string) string {
	s = ansiEscape.ReplaceAllString(strings.ToValidUTF8(s, "�"), "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == '\r':
			return '\n'
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, s)
}

func firstLine(s string, n int) string {
	s = strings.TrimSpace(strings.SplitN(s, "\n", 2)[0])
	if len(s) > n {
		s = s[:n] + "..."
	}
	return s
}

// taskOutputs are the outputs of a run that a person can read.
var taskOutputs = []string{"check.output", "apprentice.transcript"}

func (m *Service) GetTaskOutput(ctx context.Context, req magiapi.GetTaskOutputRequest) (magiapi.TaskOutput, error) {
	// Reading the run with the caller's token is the access check.
	run, err := m.S.Workflow.GetRun(AsCaller(ctx), workflowapi.GetRunRequest{Id: req.Id})
	if err != nil {
		return magiapi.TaskOutput{}, err
	}
	return m.S.taskOutput(ctx, run, req.Name, 1<<20)
}

// taskOutput reads output name of run, at most max bytes (the end).
func (s *System) taskOutput(ctx context.Context, run workflowapi.Run, name string, max int) (magiapi.TaskOutput, error) {
	if !slices.Contains(taskOutputs, name) {
		return magiapi.TaskOutput{}, rpc.Invalid("name must be one of %v", taskOutputs)
	}
	digest := run.Vars[name]
	if digest == "" {
		return magiapi.TaskOutput{}, rpc.NotFound("task %s has no %s yet", run.Id, name)
	}
	a, err := s.Artifacts.Get(s.AsService(ctx), artifactsapi.GetRequest{Digest: digest})
	if err != nil {
		return magiapi.TaskOutput{}, err
	}
	out := magiapi.TaskOutput{Task: run.Id, Name: name, MediaType: a.Artifact.MediaType, Text: string(a.Body)}
	if len(out.Text) > max {
		out.Text, out.Truncated = out.Text[len(out.Text)-max:], true
	}
	return out, nil
}
