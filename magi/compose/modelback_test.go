package compose

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/catalystcommunity/magi/magi/model"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// blockedRun puts a code change into the fake workflow that waits at the
// step blocked, with the apprentice status and the earlier decisions.
func blockedRun(sys *System, wf *eventWorkflow, id, status string, comments ...string) *workflowapi.Run {
	a := taskStep(sys, id, 0)
	a.Vars["apprentice.status"] = status
	run := &workflowapi.Run{Id: id, Definition: CodeChange, Owner: turnOwner, Status: "waiting", CurrentStep: "blocked", Vars: a.Vars}
	for _, c := range comments {
		run.History = append(run.History, workflowapi.StepState{Step: "blocked", Attempt: 1, Status: "done", Comment: ptr(c)})
		run.History = append(run.History, workflowapi.StepState{Step: "work", Attempt: 1, Status: "done"})
	}
	run.History = append(run.History, workflowapi.StepState{Step: "blocked", Attempt: 1, Status: "waiting"})
	wf.w.mu.Lock()
	wf.byID[id] = run
	wf.ids = append(wf.ids, id)
	wf.w.mu.Unlock()
	return run
}

// A task that waits only because the model of its work was away goes on
// by itself when the model answers again, a limited number of times. A
// task that waits for a different reason waits for its person.
func TestTaskGoesOnWhenTheModelIsBack(t *testing.T) {
	sys, w, wf := eventEnv(t, nil)
	w.notices = &[]string{}
	var up atomic.Bool
	var asked atomic.Int32
	sys.modelUp = func(context.Context) bool { asked.Add(1); return up.Load() }

	away := blockedRun(sys, wf, "run_away", "model_unavailable")
	blockedRun(sys, wf, "run_loop", "loop")
	blockedRun(sys, wf, "run_money", "blocked_provider")
	blockedRun(sys, wf, "run_tired", "model_unavailable", modelBackComment, modelBackComment, modelBackComment)

	// The model is still away: nothing changes.
	if got := sys.checkModelBack(context.Background()); len(got) != 0 || asked.Load() != 1 {
		t.Fatalf("with the model away: resumed %v, %d requests to the model", got, asked.Load())
	}
	up.Store(true)
	got := sys.checkModelBack(context.Background())
	if !slices.Equal(got, []string{"run_away"}) {
		t.Fatalf("resumed %v, want only run_away", got)
	}
	if d := away.Vars["test.decided"]; !strings.HasPrefix(d, "resume: "+modelBackMark) {
		t.Fatalf("the decision = %q", d)
	}
	for _, id := range []string{"run_loop", "run_money", "run_tired"} {
		if d := wf.byID[id].Vars["test.decided"]; d != "" {
			t.Errorf("%s was decided: %q", id, d)
		}
	}
	if len(*w.notices) != 1 || (*w.notices)[0] != "low" {
		t.Fatalf("notices: %v", *w.notices)
	}
	// No task waits for the model: the model is not asked.
	before := asked.Load()
	sys.checkModelBack(context.Background())
	if asked.Load() != before {
		t.Fatal("the model was asked with no task that waits for it")
	}
}

// The request that tells if the model of the work answers: a short
// request to the model of the run, and a busy host is not an answer.
func TestWorkModelAnswers(t *testing.T) {
	var status atomic.Int32
	var got atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		got.Store(body)
		w.WriteHeader(int(status.Load()))
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"OK"}}]}`))
	}))
	defer srv.Close()
	sys := &System{Coder: &model.Client{BaseURL: srv.URL, Model: "coder-local"}}
	status.Store(http.StatusServiceUnavailable)
	if sys.workModelAnswers(context.Background()) {
		t.Fatal("a busy model answers")
	}
	status.Store(http.StatusOK)
	if !sys.workModelAnswers(context.Background()) {
		t.Fatal("a model that answers does not")
	}
	body, _ := got.Load().(map[string]any)
	if body["model"] != "coder-local" || body["max_tokens"] != float64(1) {
		t.Fatalf("the request: %v", body)
	}
	srv.Close()
	if sys.workModelAnswers(context.Background()) {
		t.Fatal("a model that is not there answers")
	}
}
