package compose

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/catalystcommunity/magi/magi/model"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// A model that is away for some minutes is a wait of the apprentice
// (primitives/apprentice: away_wait_s). A model that is away for longer
// ends the work round with the status "model_unavailable", and the task
// waits at the step "blocked" for a person (docs/decisions/0020). Nothing
// is wrong with the work: the person can only say "resume" when the model
// is back. This check says it for them: when the model of the work answers
// again, it resumes the task, with a limit for each task.

const (
	// modelBackResumes is the most times that Magi resumes one task for
	// this reason. A task that loses its model each time needs a person.
	modelBackResumes = 3
	// modelBackMark starts the comment of such a resume. The count of the
	// resumes of a task is the count of the decisions with this comment.
	modelBackMark = "The model of the work was not reachable for a time, and it answers again."
)

// modelBackComment is the comment for the apprentice of the next round.
const modelBackComment = modelBackMark + " Go on with the work: the files in the work directory have the work until now. Do only what is missing."

// resumable tells if a run waits at "blocked" only because the model of its
// work was away, and how many times Magi resumed it for that before.
func resumable(run workflowapi.Run) (ok bool, before int) {
	if run.Definition != CodeChange || run.Status != "waiting" || run.CurrentStep != "blocked" ||
		run.Vars["apprentice.status"] != "model_unavailable" || len(run.History) == 0 {
		return false, 0
	}
	for _, h := range run.History {
		if h.Step == "blocked" && strings.HasPrefix(deref(h.Comment), modelBackMark) {
			before++
		}
	}
	return before < modelBackResumes, before
}

// checkModelBack resumes each task of resumable when the model of the
// work answers again. It gives the ids of the tasks that it resumed. The
// model is asked at most one time for each look, and only when a task
// waits.
func (s *System) checkModelBack(ctx context.Context) []string {
	ctx = s.AsService(ctx)
	res, err := s.Workflow.ListRuns(ctx, workflowapi.ListRunsRequest{Definition: ptr(CodeChange), Status: ptr("waiting"), Limit: ptr(uint64(200))})
	if err != nil {
		s.Log.Warn("model back check: list", "err", err)
		return nil
	}
	var waiting []workflowapi.Run
	for _, run := range res.Runs {
		if ok, _ := resumable(run); ok {
			waiting = append(waiting, run)
		}
	}
	if len(waiting) == 0 {
		return nil
	}
	up := s.modelUp
	if up == nil {
		up = s.workModelAnswers
	}
	if !up(ctx) {
		return nil
	}
	var resumed []string
	for _, run := range waiting {
		_, before := resumable(run)
		if _, err := s.Workflow.Decide(ctx, workflowapi.DecideRequest{Run: run.Id, Step: "blocked", Outcome: "resume", Comment: ptr(modelBackComment)}); err != nil {
			s.Log.Warn("model back check: resume", "run", run.Id, "err", err)
			continue
		}
		s.Log.Info("the model is back; resumed a task", "run", run.Id, "resume", before+1)
		// "low": the person needs no turn of the persona for it, but the
		// notice "Task blocked" said that a decision waits.
		s.report(ctx, workflowapi.Assignment{Run: run.Id, Owner: run.Owner, Vars: run.Vars}, "low", "Task resumed",
			fmt.Sprintf("The model of the work answers again, so I resumed the task %q. No decision of yours is necessary.", clip(run.Vars["title"], 100)))
		resumed = append(resumed, run.Id)
	}
	return resumed
}

// workModelAnswers tells if a model of the work of a code change answers
// a short request now. A busy inference host (503) does not answer.
func (s *System) workModelAnswers(ctx context.Context) bool {
	fixed := s.Coder
	if fixed == nil {
		fixed = &model.Client{}
	}
	chain, err := runnerModels(ctx, fixed, s.Router, "")
	if err != nil {
		return false
	}
	hc := &http.Client{Timeout: 60 * time.Second}
	for _, m := range chain {
		if m.BaseURL == "" && m.Placed == nil {
			continue
		}
		body := map[string]any{"model": m.Model, "max_tokens": 1, "messages": []map[string]string{{"role": "user", "content": "Say OK."}}}
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		ok := modelAnswers(cctx, hc, s.Router, m, body)
		cancel()
		if ok {
			return true
		}
	}
	return false
}

// modelAnswers sends body to m, on the host that the placement selects
// for a model of the inference hosts, and tells if the answer is 200.
func modelAnswers(ctx context.Context, hc *http.Client, router *ModelRouter, m *runnerModel, body map[string]any) bool {
	base, done := m.BaseURL, func(int) {}
	if m.Placed != nil {
		root, d, err := router.Hosts.route(ctx, *m.Placed, false)
		if err != nil {
			return false
		}
		base, done = root+"/v1", d
	}
	resp, err := postModel(ctx, hc, m, base, body)
	if err != nil {
		done(0)
		return false
	}
	resp.Body.Close()
	done(resp.StatusCode)
	return resp.StatusCode == http.StatusOK
}
