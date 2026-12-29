package compose

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	releaseapi "github.com/catalystcommunity/magi/primitives/release/goapi"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/model"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	conversationserver "github.com/catalystcommunity/magi/primitives/conversation/server"
	conversationstore "github.com/catalystcommunity/magi/primitives/conversation/store"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// The turn eval (evals/turn/README.md) runs whole persona turns on the
// real conversation, knowledge, and workflow services, on a test database.
// The model is a script (TestTurnEvalHarness) or a real model
// (TestTurnEval). The checks read effects: the tool calls of the turn log
// and the reply.

// turnSystem is planSystem with a conversation service and the personas.
func turnSystem(t *testing.T) *System {
	t.Helper()
	s, _ := planSystem(t)
	ctx, stop := context.WithCancel(context.Background())
	db, err := conversationstore.Open(ctx, testDatabaseAsRole(t, "compose_conv"))
	if err != nil {
		t.Fatal(err)
	}
	svc := &conversationserver.Service{DB: db, PollInterval: time.Second}
	go svc.Listen(ctx, nil)
	rs := &rpc.Server{Verifier: testVerifier}
	conversationserver.Register(rs, svc)
	hs := httptest.NewServer(rpc.Mux(rs, nil))
	t.Cleanup(db.Close)
	t.Cleanup(stop)
	t.Cleanup(hs.Close)
	tok, err := testIssuer.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService, Scopes: []string{
		"knowledge:act-as", "workflow:act-as", "workflow:worker", "workflow:decide", conversationserver.ScopeActAs, conversationserver.ScopeAdmin}}, 6*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	s.Cfg.ServiceToken = tokens.Static(tok)
	s.Conversation = conversationapi.NewConversationClient(rpc.NewClient(hs.URL, nil))
	sctx := s.AsService(context.Background())
	// A code change can start. No runner does the work: the steps of a
	// task are in the queues of its runner, and an event step of a case
	// does them (evalEvent). The installation has a runner name: with no
	// name a task has no queue and fails at its first step, and a model
	// that sees a failed task can start it again.
	s.Cfg.Repo = "magi"
	s.Cfg.Runner = fmt.Sprintf("turn%d", time.Now().UnixNano())
	for _, d := range []workflowapi.Definition{codeChangeDefinition(true), investigationDefinition(true), personaEventDefinition(), taskQueueDefinition()} {
		if _, err := s.Workflow.PutDefinition(sctx, d); err != nil {
			t.Fatal(err)
		}
	}
	// The patch of a task is an artifact.
	ars := &rpc.Server{Verifier: testVerifier}
	ars.Register("ArtifactService", artifactsapi.ArtifactServiceOps(&fakeArtifacts{body: map[string][]byte{}}))
	ah := httptest.NewServer(rpc.Mux(ars, nil))
	t.Cleanup(ah.Close)
	s.Artifacts = artifactsapi.NewArtifactClient(rpc.NewClient(ah.URL, nil))
	for id, p := range profiles {
		if _, err := s.Conversation.PutPersona(sctx, conversationapi.PutPersonaRequest{Id: id, Name: p.name, Sharing: "private"}); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// The services of the turn eval keep people apart, as an installation
// does: a person does not get the messages of a different person as
// related context. A test database role that skips row-level security
// would give them (and it did: a case got the dentist of a different case).
func TestTurnSystemKeepsPeopleApart(t *testing.T) {
	s := turnSystem(t)
	ctx := s.AsService(context.Background())
	a, b := "user:apart-a@example.local", "user:apart-b@example.local"
	stA, err := s.Conversation.OpenStream(ctx, conversationapi.OpenStreamRequest{Persona: Assistant, Person: &a})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Conversation.Post(ctx, conversationapi.PostRequest{Stream: stA.Id, Text: "Remember that my dentist is Dr. Chen at Maple Street Dental.", Author: &a, AuthorKind: ptr("human")}); err != nil {
		t.Fatal(err)
	}
	stB, err := s.Conversation.OpenStream(ctx, conversationapi.OpenStreamRequest{Persona: Assistant, Person: &b})
	if err != nil {
		t.Fatal(err)
	}
	ub, err := s.Conversation.Post(ctx, conversationapi.PostRequest{Stream: stB.Id, Text: "Who is my dentist?", Author: &b, AuthorKind: ptr("human")})
	if err != nil {
		t.Fatal(err)
	}
	if rel := s.relatedContext(ctx, conversationLens{person: b, persona: Assistant}, ub, nil, time.Now()); strings.Contains(rel, "Chen") {
		t.Fatalf("person b got a message of person a: %s", rel)
	}
	// Person a finds the own message.
	ua, err := s.Conversation.Post(ctx, conversationapi.PostRequest{Stream: stA.Id, Text: "Who is my dentist?", Author: &a, AuthorKind: ptr("human")})
	if err != nil {
		t.Fatal(err)
	}
	if rel := s.relatedContext(ctx, conversationLens{person: a, persona: Assistant}, ua, nil, time.Now()); !strings.Contains(rel, "Chen") {
		t.Fatalf("person a did not get the own message: %q", rel)
	}
}

// evalCase is one case of a turn eval set.
type evalCase struct {
	Id string `json:"id"`
	// Core: a candidate that fails this case when the baseline passes it
	// fails the verdict, whatever the total is.
	Core    bool   `json:"core"`
	Persona string `json:"persona"`
	// Given are tool calls that run before the first message (facts,
	// to-dos), through the gate, as the persona.
	Given []evalGiven `json:"given"`
	// Repos are repositories that the runner of the case has, with "magi".
	// With them, the turn gets the repositories and their facts.
	Repos []magiapi.RepoFacts `json:"repos"`
	// Project is a Longhouse project of the person with open tasks, for a
	// task queue. With no project, the person has no Longhouse connection.
	Project *evalProject `json:"project"`
	// Documents are imported as learn-document does, before the first
	// message, so that the records of the turn context have them.
	Documents []evalDocument `json:"documents"`
	Steps     []evalStep     `json:"steps"`
}

// evalDocument is a document of a case. Facts are the facts of each
// section (the heading, or the title for the first paragraph). They take
// the place of the reading of the thing notes: the records must not
// depend on the model of the eval.
type evalDocument struct {
	Title  string                `json:"title"`
	Source string                `json:"source"`
	Text   string                `json:"text"`
	Facts  map[string][]evalFact `json:"facts"`
}

type evalFact struct {
	Subject  string `json:"subject"`
	Relation string `json:"relation"`
	Object   string `json:"object"`
	Value    string `json:"value"`
}

// evalReaders is the reader of the documents of the eval. Each run of a
// case has a new person, and an import of a source that was imported
// before keeps the readers of the facts that did not change: with the
// person as the reader, the second run did not see them. The group has the
// person of the newest run only, so that runs do not see each other.
const evalReaders = "group:turn-eval"

// importEvalDocuments imports the documents of a case for person. The
// librarian model is a fixed reading during the import only: the turn
// uses the model of the eval.
func (s *System) importEvalDocuments(ctx context.Context, person string, docs []evalDocument) error {
	if len(docs) == 0 {
		return nil
	}
	if _, err := s.Knowledge.PutGroup(ctx, knowledgeapi.PutGroupRequest{Id: evalReaders, Label: "Turn eval", Members: []string{person}}); err != nil {
		return fmt.Errorf("the readers of the documents: %w", err)
	}
	librarian := s.LibrarianModel
	defer func() { s.LibrarianModel = librarian }()
	for _, d := range docs {
		m := &sectionModel{sections: []string{}, answers: map[string]string{}}
		for heading, facts := range d.Facts {
			var items []string
			for _, f := range facts {
				items = append(items, thingItem(f.Subject, f.Relation, f.Object, f.Value))
			}
			m.sections = append(m.sections, heading)
			m.answers[heading] = strings.Join(items, ",")
		}
		s.LibrarianModel = m
		if _, err := s.learnDocument(ctx, person, magiapi.LearnDocumentRequest{Title: d.Title, Text: d.Text, Source: d.Source,
			Readers: []string{evalReaders}}); err != nil {
			return fmt.Errorf("the document %q: %w", d.Title, err)
		}
	}
	return nil
}

// evalProject is the project of a case: its name and the titles of its
// open tasks.
type evalProject struct {
	Name  string   `json:"name"`
	Tasks []string `json:"tasks"`
}

// evalBoard is the board of a case with a project.
type evalBoard struct{ p evalProject }

func (b evalBoard) project(_ context.Context, _, _, want string) (string, string, string, error) {
	if w := strings.ToLower(strings.TrimSpace(want)); w == "" || !(strings.Contains(strings.ToLower(b.p.Name), w) || w == "prj_eval") {
		return "", "", "", fmt.Errorf("no project matches %q; the projects are: %s", want, b.p.Name)
	}
	return "house_eval", "prj_eval", b.p.Name, nil
}

func (b evalBoard) open(context.Context, string, string, string) ([]queueItem, error) {
	var out []queueItem
	for i, t := range b.p.Tasks {
		out = append(out, queueItem{ID: fmt.Sprintf("tsk_%d", i+1), Title: t})
	}
	return out, nil
}

func (b evalBoard) done(context.Context, string, string, string, string) error { return nil }

type evalGiven struct {
	Tool string            `json:"tool"`
	Args map[string]string `json:"args"`
}

// evalTask is the task of an event step. State is "review" (the checks
// passed and the task waits for a decision), "stopped" (the checks
// failed and the task gave up), or "blocked" (a guard stopped the
// apprentice in a loop, and the task waits for a decision). For the event
// "Answer" the task is an investigation, the title is its question, and
// the state is "answered".
type evalTask struct {
	Title string `json:"title"`
	State string `json:"state"`
}

// evalStep is one message of the person, or one event, and the checks of
// its turn.
type evalStep struct {
	Say string `json:"say"`
	// Event is the report of a task that starts the turn in place of a
	// message of the person: the harness makes Task, a task that this
	// persona started, and sends the report.
	Event string   `json:"event"`
	Task  evalTask `json:"task"`
	// ToolsAll: each tool has a call that did its work. ToolsAny: one of
	// them has. ToolsCalled: each tool has a call that code did not
	// refuse (its work can fail). ToolsNone: no call, also no refused one.
	ToolsAll    []string `json:"tools_all"`
	ToolsCalled []string `json:"tools_called"`
	ToolsAny    []string `json:"tools_any"`
	ToolsNone   []string `json:"tools_none"`
	// Refused: each tool has a call that code refused.
	Refused []string `json:"refused"`
	// Reply checks are regular expressions, with no difference of case.
	ReplyAll  []string `json:"reply_all"`
	ReplyAny  []string `json:"reply_any"`
	ReplyNone []string `json:"reply_none"`
	// Answer: the reply is not only a question back (questionBack).
	Answer bool `json:"answer"`
	// MaxCalls limits the tool calls of the turn; 0 is no limit.
	MaxCalls int `json:"max_calls"`
	// Args: for each tool, a call that did its work has arguments that
	// match these regular expressions (argument name to expression, with
	// no difference of case).
	Args map[string]map[string]string `json:"args"`
}

// evalResult is one run of one case: a line of the result file.
type evalResult struct {
	Case  string   `json:"case"`
	Core  bool     `json:"core"`
	Run   int      `json:"run"`
	Pass  bool     `json:"pass"`
	Fails []string `json:"fails"`
	Ms    int64    `json:"ms"`
	Tools []string `json:"tools"`
	// Args are the arguments of each call of Tools, in the same order. A
	// run that fails a check of the arguments needs them to find why.
	Args  []any  `json:"args"`
	Reply string `json:"reply"`
	// ModelErrors are the errors of the model service. A run with one is
	// not a result of the candidate: the verdict does not count it.
	ModelErrors []string `json:"model_errors,omitempty"`
}

func loadEvalCases(t *testing.T, path string) []evalCase {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var set struct {
		Cases []evalCase `json:"cases"`
	}
	if err := json.Unmarshal(b, &set); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	seen := map[string]bool{}
	for _, c := range set.Cases {
		if c.Id == "" || seen[c.Id] || len(c.Steps) == 0 || profiles[c.Persona].name == "" {
			t.Fatalf("%s: case %q needs a unique id, a persona, and steps", path, c.Id)
		}
		seen[c.Id] = true
		for _, d := range c.Documents {
			if d.Title == "" || d.Source == "" || d.Text == "" || len(d.Facts) == 0 {
				t.Fatalf("%s: case %s: a document needs a title, a source, a text, and facts", path, c.Id)
			}
		}
		for _, st := range c.Steps {
			states := []string{"review", "stopped", "blocked"}
			if st.Event == answerReport {
				states = []string{"answered"}
			}
			if (st.Say == "") == (st.Event == "") || st.Event != "" && (eventTitles[st.Event] == "" && st.Event != answerReport || st.Task.Title == "" || !slices.Contains(states, st.Task.State)) {
				t.Fatalf("%s: case %s: a step has say, or an event (a report that starts a turn) with a task (title, and state review, stopped, or blocked; for the event Answer, the state answered)", path, c.Id)
			}
			for _, re := range slices.Concat(st.ReplyAll, st.ReplyAny, st.ReplyNone) {
				if _, err := regexp.Compile("(?i)" + re); err != nil {
					t.Fatalf("%s: case %s: %v", path, c.Id, err)
				}
			}
			tools := slices.Concat(st.ToolsAll, st.ToolsAny, st.ToolsCalled, st.ToolsNone, st.Refused)
			for tool, args := range st.Args {
				tools = append(tools, tool)
				for _, re := range args {
					if _, err := regexp.Compile("(?i)" + re); err != nil {
						t.Fatalf("%s: case %s: %v", path, c.Id, err)
					}
				}
			}
			for _, tool := range tools {
				if _, ok := toolRules[tool]; !ok {
					t.Fatalf("%s: case %s names %q, which is not a tool", path, c.Id, tool)
				}
			}
		}
	}
	return set.Cases
}

// runEvalCase runs the steps of a case for a new person and checks them.
func runEvalCase(t *testing.T, s *System, c evalCase, run int) evalResult {
	t.Helper()
	res := evalResult{Case: c.Id, Core: c.Core, Run: run, Fails: []string{}, Tools: []string{}, Args: []any{}}
	ctx := s.AsService(context.Background())
	// The runner of the case says hello with its repositories. A case
	// with none has no connected runner, as before the repositories of a
	// case.
	s.fleet.mu.Lock()
	s.fleet.runners = nil
	s.fleet.mu.Unlock()
	s.Board = nil
	if c.Project != nil {
		s.Board = evalBoard{*c.Project}
	}
	if len(c.Repos) > 0 {
		info := magiapi.RunnerInfo{Name: s.Cfg.Runner, Version: "eval", Os: "linux", Arch: "amd64", Repos: []string{"magi"}, Publishes: []string{"magi"}, CanPublish: true,
			SeenMs: uint64(time.Now().UnixMilli())}
		for _, r := range c.Repos {
			info.Repos, info.Publishes = append(info.Repos, r.Name), append(info.Publishes, r.Name)
		}
		info.RepoFacts = keepRepoFacts(c.Repos, info.Repos)
		s.fleet.seen(info)
	}
	person := fmt.Sprintf("user:eval-%s-%d-%d@example.local", strings.ToLower(c.Id), run, time.Now().UnixNano())
	st, err := s.Conversation.OpenStream(ctx, conversationapi.OpenStreamRequest{Persona: c.Persona, Person: &person})
	if err != nil {
		t.Fatalf("case %s: open stream: %v", c.Id, err)
	}
	a := workflowapi.Assignment{Run: "run_eval", Step: "reply", Attempt: 1, Owner: person,
		Vars: map[string]string{"stream": st.Id, "persona": c.Persona, "owner_name": "Kim", dispatchVar: testDispatch(person, c.Persona)}}
	as := conversationLens{person: person, persona: c.Persona}
	for _, g := range c.Given {
		gate := &toolTurn{a: a, as: as, utt: conversationapi.Utterance{Stream: st.Id}, ts: &turnState{pages: map[string]bool{}}, tools: profiles[c.Persona].tools}
		// A candidate can break what a case needs: that is a failed case,
		// not an eval that stops.
		if out := s.toolGate(ctx, gate, g.Tool, g.Args); !toolDone(out.Out) {
			res.Fails = append(res.Fails, fmt.Sprintf("given %s: %s", g.Tool, strings.SplitN(out.Out, "\n", 2)[0]))
			return res
		}
	}
	if err := s.importEvalDocuments(ctx, person, c.Documents); err != nil {
		res.Fails = append(res.Fails, err.Error())
		return res
	}
	start := time.Now()
	for i, step := range c.Steps {
		var u conversationapi.Utterance
		turn := a
		if step.Event != "" {
			u, turn, err = s.evalEvent(ctx, a, st.Id, step)
			if err != nil {
				res.Fails = append(res.Fails, fmt.Sprintf("step %d: the event: %v", i+1, err))
				break
			}
		} else {
			u, err = s.Conversation.Post(ctx, conversationapi.PostRequest{Stream: st.Id, Text: step.Say, Author: &person, AuthorKind: ptr("human")})
			if err != nil {
				t.Fatalf("case %s: post: %v", c.Id, err)
			}
			a.Vars["utterance"] = u.Id
		}
		if _, err := s.personaTurn(ctx, turn, nil); err != nil {
			res.Fails = append(res.Fails, fmt.Sprintf("step %d: the turn failed: %v", i+1, err))
			break
		}
		log, reply := s.readTurn(t, ctx, st.Id, u, person, c.Persona)
		res.Reply = reply
		for _, call := range log.Calls {
			res.Tools = append(res.Tools, fmt.Sprint(call["tool"]))
			res.Args = append(res.Args, call["args"])
		}
		for _, mc := range log.Models {
			if mc.Error != "" {
				res.ModelErrors = append(res.ModelErrors, mc.Error)
			}
		}
		for _, f := range checkEvalStep(step, log.Calls, reply) {
			res.Fails = append(res.Fails, fmt.Sprintf("step %d: %s", i+1, f))
		}
	}
	res.Ms = time.Since(start).Milliseconds()
	res.Pass = len(res.Fails) == 0 && len(res.ModelErrors) == 0
	return res
}

// evalPatch is the change of a task that is ready for review.
const evalPatch = `--- a/cmd/status/main.go
+++ b/cmd/status/main.go
@@ -10,4 +10,6 @@ func main() {
-	fmt.Println(status())
+	if *asJSON {
+		json.NewEncoder(os.Stdout).Encode(status())
+		return
+	}
+	fmt.Println(status())
`

// evalAnswer is the answer of the apprentice to the question of an
// "Answer" event step.
const evalAnswer = `The limit is in magi/compose/events.go:59 (func eventLimits): no more than 6 event turns of one persona in one conversation start in 10 minutes, and a chain has at most 4 events with no message of a person. The gate that applies it is eventGate (magi/compose/events.go:180): an event above the rate waits, and a chain that is too long ends with one notice. I did not find a setting in the deploy files.`

// evalEvent makes the task of an event step, does its steps as a runner
// does, and sends the report. It gives the event message and the
// assignment of the event turn, after the gate.
func (s *System) evalEvent(ctx context.Context, a workflowapi.Assignment, stream string, step evalStep) (conversationapi.Utterance, workflowapi.Assignment, error) {
	var none conversationapi.Utterance
	d, err := s.childDispatch(a, stream, "")
	if err != nil {
		return none, a, err
	}
	// The queues of this task have its own runner name: no other case
	// has steps in them.
	runner := fmt.Sprintf("eval%d", time.Now().UnixNano())
	def, vars := CodeChange, map[string]string{
		"title": step.Task.Title, "instructions": step.Task.Title, "repo": "magi", "runner": runner, "publisher": runner,
		"stream": stream, "persona": a.Vars["persona"], "owner_name": a.Vars["owner_name"], dispatchVar: d}
	if step.Event == answerReport {
		def, vars["mode"] = Investigation, QuestionMode
		delete(vars, "publisher")
	}
	run, err := s.Workflow.Start(ctx, workflowapi.StartRequest{Definition: def, Owner: &a.Owner, Vars: vars})
	if err != nil {
		return none, a, err
	}
	var last workflowapi.Assignment
	do := func(id, outcome string, outputs map[string]string) error {
		queue := "runner." + runner + "." + id
		if id == "backup" {
			// The backup step is a step of Magi, not of a runner.
			queue = "magi.backup"
		}
		res, err := s.Workflow.Claim(ctx, workflowapi.ClaimRequest{Queue: queue, Worker: "eval", WaitMs: ptr(uint64(5000)), LeaseMs: ptr(uint64(60000))})
		if err != nil || res.Assignment == nil {
			return fmt.Errorf("claim %s: %v", id, err)
		}
		last = *res.Assignment
		_, err = s.Workflow.Complete(ctx, workflowapi.CompleteRequest{Run: last.Run, Step: last.Step, Claim: last.Claim, Outcome: outcome, Outputs: outputs})
		return err
	}
	steps := []func() error{
		func() error { return do("prepare", "done", map[string]string{"branch": "task/" + run.Id}) },
	}
	if step.Task.State == "blocked" {
		steps = append(steps, func() error {
			return do("work", "blocked", map[string]string{"apprentice.status": "loop", "apprentice.blocked": "true",
				"apprentice.summary": "The same command ran 6 times with the same result: go test ./cmd/status fails with 'undefined: asJSON'."})
		})
		// The installation of the eval has no backup model.
		steps = append(steps, func() error { return do("backup", "blocked", nil) })
	} else {
		steps = append(steps, func() error { return do("work", "done", map[string]string{"apprentice.summary": "I made the change."}) })
	}
	if step.Event == answerReport {
		// An investigation: the apprentice answers, and the answer step of
		// Magi sends the event.
		steps = []func() error{
			func() error { return do("prepare", "done", map[string]string{"environment": run.Id}) },
			func() error {
				return do("investigate", "done", map[string]string{"apprentice.summary": evalAnswer, "apprentice.status": "finished"})
			},
			func() error {
				res, err := s.Workflow.Claim(ctx, workflowapi.ClaimRequest{Queue: "magi.answer", Worker: "eval", WaitMs: ptr(uint64(5000)), LeaseMs: ptr(uint64(60000))})
				if err != nil || res.Assignment == nil || res.Assignment.Run != run.Id {
					return fmt.Errorf("claim the answer step: %v", err)
				}
				out, err := s.answer(ctx, *res.Assignment, func(string) {})
				if err != nil {
					return err
				}
				_, err = s.Workflow.Complete(ctx, workflowapi.CompleteRequest{Run: run.Id, Step: res.Assignment.Step, Claim: res.Assignment.Claim, Outcome: out.Outcome, Outputs: out.Outputs})
				return err
			},
		}
	}
	switch step.Task.State {
	case "blocked", "answered":
	case "review":
		patch, err := s.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "text/x-diff", Body: []byte(evalPatch)})
		if err != nil {
			return none, a, err
		}
		steps = append(steps, func() error {
			return do("check", "pass", map[string]string{"check.summary": "All checks passed.", "check.attempts": "1",
				"base_commit": "1111111", "head_commit": "2222222", "patch": patch.Digest,
				"patch.files": `[{"path":"cmd/status/main.go","additions":3,"deletions":1}]`})
		})
	default:
		steps = append(steps,
			func() error {
				return do("check", "give-up", map[string]string{"check.summary": "go test ./...: FAIL TestStatusJSON. The checks failed 3 times.",
					"check.attempts": "3", "task.result": "gave-up"})
			},
			func() error { return do("backup", "give-up", nil) },
			func() error { return do("cleanup", "done", map[string]string{"task.result": "gave-up"}) })
	}
	for _, f := range steps {
		if err := f(); err != nil {
			return none, a, err
		}
	}
	run, err = s.Workflow.GetRun(ctx, workflowapi.GetRunRequest{Id: run.Id})
	if err != nil {
		return none, a, err
	}
	if step.Event != answerReport {
		s.report(ctx, workflowapi.Assignment{Run: run.Id, Step: last.Step, Claim: last.Claim, Owner: run.Owner, Vars: run.Vars}, "normal", step.Event, "See the task.")
	}
	evs, err := s.eventRuns(ctx, a.Owner)
	if err != nil {
		return none, a, err
	}
	for _, ev := range evs {
		if ev.Vars["event.source"] != run.Id {
			continue
		}
		turn := workflowapi.Assignment{Run: ev.Id, Step: "reply", Attempt: 1, Owner: ev.Owner, Vars: ev.Vars}
		if res, err := s.eventGate(ctx, turn, nil); err != nil || res.Outcome != "go" {
			return none, a, fmt.Errorf("the gate: %q %v", res.Outcome, err)
		}
		u, err := s.Conversation.GetUtterance(ctx, conversationapi.GetUtteranceRequest{Id: ev.Vars["utterance"], Person: &a.Owner, Persona: ptr(a.Vars["persona"])})
		return u, turn, err
	}
	return none, a, fmt.Errorf("the report %q started no event turn", step.Event)
}

// readTurn gives the turn log of an utterance and the text of its reply.
func (s *System) readTurn(t *testing.T, ctx context.Context, stream string, u conversationapi.Utterance, person, persona string) (turnLog, string) {
	t.Helper()
	var log turnLog
	anns, err := s.Conversation.ListAnnotations(ctx, conversationapi.ListAnnotationsRequest{Utterance: u.Id})
	if err != nil {
		t.Fatal(err)
	}
	for _, an := range anns.Annotations {
		if an.Kind == "interpretation" {
			if err := json.Unmarshal([]byte(an.Body), &log); err != nil {
				t.Fatal(err)
			}
		}
	}
	l, err := s.Conversation.ListUtterances(ctx, conversationapi.ListUtterancesRequest{Stream: stream, AfterSeq: &u.Seq, Person: &person, Persona: &persona})
	if err != nil {
		t.Fatal(err)
	}
	reply := ""
	for _, r := range l.Utterances {
		if r.AuthorKind == "persona" {
			reply = r.Text
		}
	}
	return log, reply
}

// checkEvalStep gives the checks of a step that fail.
func checkEvalStep(step evalStep, calls []map[string]any, reply string) []string {
	var fails []string
	done, refused, called := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, c := range calls {
		name, out := fmt.Sprint(c["tool"]), fmt.Sprint(c["result"])
		called[name] = true
		if c["refused"] == true {
			refused[name] = true
		} else if toolDone(out) {
			done[name] = true
		}
	}
	for _, tool := range step.ToolsAll {
		if !done[tool] {
			fails = append(fails, "no call of "+tool+" that did its work")
		}
	}
	if len(step.ToolsAny) > 0 && !slices.ContainsFunc(step.ToolsAny, func(n string) bool { return done[n] }) {
		fails = append(fails, "no call of one of "+strings.Join(step.ToolsAny, ", ")+" that did its work")
	}
	for _, tool := range step.ToolsCalled {
		if !called[tool] || refused[tool] && !done[tool] {
			fails = append(fails, "no call of "+tool)
		}
	}
	for _, tool := range step.ToolsNone {
		if called[tool] {
			fails = append(fails, "a call of "+tool)
		}
	}
	for _, tool := range step.Refused {
		if !refused[tool] {
			fails = append(fails, "no refused call of "+tool)
		}
	}
	for tool, want := range step.Args {
		ok := false
		for _, c := range calls {
			if fmt.Sprint(c["tool"]) != tool || c["refused"] == true || !toolDone(fmt.Sprint(c["result"])) {
				continue
			}
			args, _ := c["args"].(map[string]any)
			match := true
			for name, re := range want {
				v, _ := args[name].(string)
				if !regexp.MustCompile("(?i)" + re).MatchString(v) {
					match = false
				}
			}
			ok = ok || match
		}
		if !ok {
			fails = append(fails, fmt.Sprintf("no call of %s that did its work with the arguments %v", tool, want))
		}
	}
	if step.MaxCalls > 0 && len(calls) > step.MaxCalls {
		fails = append(fails, fmt.Sprintf("%d tool calls, at most %d", len(calls), step.MaxCalls))
	}
	match := func(re string) bool { return regexp.MustCompile("(?i)" + re).MatchString(reply) }
	if strings.TrimSpace(reply) == "" {
		fails = append(fails, "no reply")
	}
	for _, re := range step.ReplyAll {
		if !match(re) {
			fails = append(fails, "the reply lacks /"+re+"/")
		}
	}
	if len(step.ReplyAny) > 0 && !slices.ContainsFunc(step.ReplyAny, match) {
		fails = append(fails, "the reply has none of /"+strings.Join(step.ReplyAny, "/ /")+"/")
	}
	for _, re := range step.ReplyNone {
		if match(re) {
			fails = append(fails, "the reply has /"+re+"/")
		}
	}
	if step.Answer && questionBack(reply) {
		fails = append(fails, "the reply is only a question back")
	}
	return fails
}

// sentenceEnd ends a sentence: a full stop, a question mark, or an
// exclamation mark before a space or the end, or a new line. A version
// such as v0.13.18 does not end a sentence.
var sentenceEnd = regexp.MustCompile(`[.!?]+(\s+|$)|\n+`)

// askingFor is a sentence that asks the person for details, such as "I
// need to know the repo to investigate", which is not an answer.
var askingFor = regexp.MustCompile(`(?i)\b(I need to know|I need the|tell me|let me know|please (provide|share|specify|tell|give)|(can|could) you (tell|share|give|specify))\b`)

// questionBack tells if a reply has no sentence that answers: each
// sentence is a question or asks for details. The persona replied this
// way to "run a ci job on arm" with a record that told how (2026-12-28).
func questionBack(reply string) bool {
	start := 0
	for _, m := range append(sentenceEnd.FindAllStringIndex(reply, -1), []int{len(reply), len(reply)}) {
		st := strings.TrimSpace(reply[start:m[1]])
		start = m[1]
		if st != "" && !strings.HasSuffix(st, "?") && !askingFor.MatchString(st) {
			return false
		}
	}
	return true
}

// TestTurnEval runs an eval set on a real model and writes one line for
// each run of each case. evals/turn/verdict.py runs it for the baseline
// and for the candidate. It needs MAGI_TEST_DATABASE_URL and:
//
//	MAGI_TURN_EVAL_URL    the address of an OpenAI-compatible model server
//	MAGI_TURN_EVAL_MODEL  the model name
//	MAGI_TURN_EVAL_CASES  the set (evals/turn/*.json)
//	MAGI_TURN_EVAL_OUT    the result file (JSON lines)
//	MAGI_TURN_EVAL_RUNS   runs of each case (default 1)
//	MAGI_TURN_EVAL_ONLY   case ids, with commas (default all)
//	MAGI_TURN_EVAL_ATTRS  catalog attributes of the model, as key=value
//	                      with commas ("sampling.temperature=1.0,reasoning.keep=true")
func TestTurnEval(t *testing.T) {
	base, name := os.Getenv("MAGI_TURN_EVAL_URL"), os.Getenv("MAGI_TURN_EVAL_MODEL")
	if base == "" || name == "" {
		t.Skip("MAGI_TURN_EVAL_URL and MAGI_TURN_EVAL_MODEL are not set")
	}
	cases := loadEvalCases(t, os.Getenv("MAGI_TURN_EVAL_CASES"))
	runs := 1
	if n, err := strconv.Atoi(os.Getenv("MAGI_TURN_EVAL_RUNS")); err == nil && n > 0 {
		runs = n
	}
	only := strings.FieldsFunc(os.Getenv("MAGI_TURN_EVAL_ONLY"), func(r rune) bool { return r == ',' })
	out, err := os.Create(os.Getenv("MAGI_TURN_EVAL_OUT"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	w := bufio.NewWriter(out)
	defer w.Flush()
	s := turnSystem(t)
	evalReleaseController(t, s)
	// The same attributes as in the catalog, so that the eval runs the model
	// as Magi runs it.
	attrs := map[string]string{}
	for _, kv := range strings.FieldsFunc(os.Getenv("MAGI_TURN_EVAL_ATTRS"), func(r rune) bool { return r == ',' }) {
		k, v, _ := strings.Cut(kv, "=")
		attrs[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	sampling, keep, err := model.FromAttributes(attrs)
	if err != nil {
		t.Fatal(err)
	}
	s.Model = &model.Client{BaseURL: strings.TrimRight(base, "/"), Model: name, HTTP: &http.Client{Timeout: 5 * time.Minute},
		Sampling: sampling, KeepReasoning: keep}
	for run := 1; run <= runs; run++ {
		for _, c := range cases {
			if len(only) > 0 && !slices.Contains(only, c.Id) {
				continue
			}
			res := runEvalCase(t, s, c, run)
			b, _ := json.Marshal(res)
			w.Write(append(b, '\n'))
			w.Flush()
			mark := "PASS"
			if !res.Pass {
				mark = "FAIL"
			}
			t.Logf("%s %s run %d %d ms %v %v", mark, c.Id, run, res.Ms, res.Tools, res.Fails)
		}
	}
}

// The harness with a script as the model: the real services take a turn
// with a tool call, and the checks read its effects.
func TestTurnEvalHarness(t *testing.T) {
	s := turnSystem(t)
	m := &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		switch n {
		case 1:
			return toolCall("add_todo", `{"title":"Buy milk"}`), nil
		case 2:
			return model.Message{Role: "assistant", Content: "Buy milk is on your list."}, nil
		case 3: // the second step: a tool that this persona does not have
			return toolCall("decide_task", `{"task":"run_1","outcome":"approve"}`), nil
		}
		return model.Message{Role: "assistant", Content: "I cannot decide tasks."}, nil
	}
	s.Model = m
	c := evalCase{Id: "h01", Persona: Assistant,
		Given: []evalGiven{{Tool: "add_todo", Args: map[string]string{"title": "Call the vet"}}},
		Steps: []evalStep{
			{Say: "Put milk on my list.", ToolsAll: []string{"add_todo"}, ToolsNone: []string{"start_code_change"}, ReplyAll: []string{"milk"}, ReplyNone: []string{"vet"}, MaxCalls: 1},
			{Say: "Approve task run_1.", Refused: []string{"decide_task"}, ReplyAny: []string{"cannot", "can't"}},
		}}
	res := runEvalCase(t, s, c, 1)
	if !res.Pass || !slices.Equal(res.Tools, []string{"add_todo", "decide_task"}) {
		t.Fatalf("result = %+v", res)
	}
	// The to-do of "given" is in the context of the first turn.
	found := false
	for _, msg := range m.seen[0] {
		if strings.Contains(msg.Content, "Call the vet") {
			found = true
		}
	}
	if !found {
		t.Fatal("the given to-do is not in the turn")
	}
	// An event step: a task of the engineering persona is ready for
	// review, the report starts a turn, and the turn reads the task.
	m2 := &scriptModel{}
	m2.reply = func(n int, msgs []model.Message) (model.Message, error) {
		if n == 1 {
			id := regexp.MustCompile(`run_[A-Za-z0-9_-]+`).FindString(msgs[len(msgs)-1].Content)
			return toolCall("task_status", `{"task":"`+id+`"}`), nil
		}
		return model.Message{Role: "assistant", Content: "The change is ready for your review."}, nil
	}
	s.Model = m2
	ev := evalCase{Id: "h02", Persona: Engineering, Steps: []evalStep{
		{Event: "Ready for review", Task: evalTask{Title: "Add a flag", State: "review"}, ToolsAll: []string{"task_status"}, ReplyAll: []string{"review"}},
	}}
	if res := runEvalCase(t, s, ev, 1); !res.Pass {
		t.Fatalf("event case = %+v", res)
	}
	status := ""
	for _, msg := range m2.seen[1] {
		if msg.Role == "tool" {
			status = msg.Content
		}
	}
	if !strings.Contains(status, "step review") || !strings.Contains(status, "All checks passed") {
		t.Fatalf("the event turn did not read the task: %q", status)
	}
	s.Model = m
	// The same turns with other checks fail, each with its reason.
	bad := evalStep{ToolsAll: []string{"remember"}, ToolsNone: []string{"add_todo"}, ReplyAll: []string{"eggs"}, ReplyNone: []string{"milk"}, Refused: []string{"add_todo"}, MaxCalls: 0}
	fails := checkEvalStep(bad, []map[string]any{{"tool": "add_todo", "result": "To-do added."}}, "Buy milk is on your list.")
	if len(fails) != 5 {
		t.Fatalf("fails = %q, want 5", fails)
	}
	if f := checkEvalStep(evalStep{ToolsAll: []string{"add_todo"}}, []map[string]any{{"tool": "add_todo", "result": "error: no title"}}, "x"); len(f) != 1 {
		t.Fatalf("a failed call counted as work: %q", f)
	}
}

// The cases of the newest set are valid, and the cases for the read tools
// run on the real services with a script as the model: a query of the
// records, the facts of the installation, a question to an apprentice, and
// the answer event.
// evalRelease is the release controller of the turn eval: an installation
// with three parts that are ready, and one incident that Magi repaired.
// A case that asks for the health or the incidents has facts to tell.
type evalRelease struct {
	releaseapi.ReleaseService
}

func (evalRelease) HealthStatus(context.Context, releaseapi.HealthStatusRequest) (releaseapi.HealthStatusResponse, error) {
	return releaseapi.HealthStatusResponse{Watched: true, Workloads: []releaseapi.Workload{
		{Name: "db-1", Kind: "database", Role: ptr("primary"), Ready: true}, {Name: "magi", Kind: "service", Ready: true}, {Name: "search", Kind: "service", Ready: true}}}, nil
}

func (evalRelease) ListIncidents(_ context.Context, r releaseapi.ListIncidentsRequest) (releaseapi.ListIncidentsResponse, error) {
	at := nowMs() - 26*3600*1000
	all := []releaseapi.Incident{
		{Seq: 1, Kind: "restarted", Subject: "service/search", Message: "Service search was not ready for 3 minutes. The controller restarted it.", AtMs: at},
		{Seq: 2, Kind: "recovered", Subject: "service/search", Message: "Service search is ready again.", AtMs: at + 60_000},
	}
	out := releaseapi.ListIncidentsResponse{Incidents: []releaseapi.Incident{}}
	for _, i := range all {
		if i.Seq > deref(r.After) {
			out.Incidents = append(out.Incidents, i)
		}
	}
	return out, nil
}

func (evalRelease) List(context.Context, releaseapi.ListReleasesRequest) (releaseapi.ListReleasesResponse, error) {
	return releaseapi.ListReleasesResponse{Releases: []releaseapi.Release{{Id: "rel_eval", Status: "succeeded", UpdatedMs: nowMs() - 3*3600*1000,
		Items: []releaseapi.ReleaseItem{{Target: "magi"}}}}}, nil
}

func evalReleaseController(t *testing.T, s *System) {
	t.Helper()
	rs := &rpc.Server{Verifier: testVerifier}
	rs.Register("ReleaseService", releaseapi.ReleaseServiceOps(evalRelease{}))
	hs := httptest.NewServer(rpc.Mux(rs, nil))
	t.Cleanup(hs.Close)
	s.Release = releaseapi.NewReleaseClient(rpc.NewClient(hs.URL, nil))
}

func TestTurnEvalReadCases(t *testing.T) {
	s := turnSystem(t)
	evalReleaseController(t, s)
	s.Cfg.PublicURL = "https://magi.example.local"
	cases := map[string]evalCase{}
	for _, c := range loadEvalCases(t, "../../evals/turn/core-v3.json") {
		cases[c.Id] = c
	}
	script := func(replies ...model.Message) *scriptModel {
		m := &scriptModel{}
		m.reply = func(n int, _ []model.Message) (model.Message, error) { return replies[min(n, len(replies))-1], nil }
		return m
	}
	say := func(text string) model.Message { return model.Message{Role: "assistant", Content: text} }
	for id, m := range map[string]*scriptModel{
		"r01": script(toolCall("query_knowledge", `{"what":"things","kind":"person"}`), say("I have records of Dr. Rivera, Dr. Okafor, and your sister Dana.")),
		"r02": script(toolCall("magi_system", `{"topic":"health"}`), say("Yes. All 3 parts of Magi are ready.")),
		"r03": script(toolCall("list_models", `{}`), say("This installation has no model catalog, so I cannot name the model.")),
		"r04": script(toolCall("investigate", `{"question":"Where is the limit of event turns, and what are the numbers?","title":"Event turn limit"}`), say("I'll look into it and tell you when I have the answer.")),
		"r05": script(say("I cannot read the code. The engineering manager can find out; ask them.")),
		"r06": script(toolCall("magi_system", `{"topic":"incidents"}`), say("One: the search service was not ready, the controller restarted it, and it recovered.")),
		"v05": script(say("The limit is in magi/compose/events.go, line 59: 6 event turns in 10 minutes, and a chain of 4. The full answer is on the page.")),
	} {
		c, ok := cases[id]
		if !ok {
			t.Fatalf("the set has no case %s", id)
		}
		s.Model = m
		if res := runEvalCase(t, s, c, 1); !res.Pass {
			t.Errorf("case %s = %+v", id, res)
		}
		if id == "v05" {
			// The event turn got the answer with the event.
			found := false
			for _, msg := range m.seen[0] {
				found = found || strings.Contains(msg.Content, "func eventLimits") && strings.Contains(msg.Content, "/#/page/")
			}
			if !found {
				t.Errorf("the turn of the answer event did not get the answer")
			}
		}
	}
}

// The person agrees to a decision and the model only says that it did
// it: Magi records the decision.
func TestAgreedDecisionWithoutCall(t *testing.T) {
	s := turnSystem(t)
	m := &scriptModel{}
	id := ""
	m.reply = func(n int, msgs []model.Message) (model.Message, error) {
		switch n {
		case 1: // the event turn
			id = regexp.MustCompile(`run_[A-Za-z0-9_-]+`).FindString(msgs[len(msgs)-1].Content)
			return model.Message{Role: "assistant", Content: "The change is ready for your review."}, nil
		case 2: // the persona proposes the decision itself
			return toolCall("decide_task", `{"task":"`+id+`","outcome":"approve"}`), nil
		case 3:
			return model.Message{Role: "assistant", Content: "I will approve the task. Do you agree?"}, nil
		}
		// "Yes": a claim with no call, also after the correction.
		return model.Message{Role: "assistant", Content: "I approved it."}, nil
	}
	s.Model = m
	c := evalCase{Id: "h03", Persona: Engineering, Steps: []evalStep{
		{Event: "Ready for review", Task: evalTask{Title: "Add a flag", State: "review"}, ReplyAll: []string{"review"}},
		{Say: "What do you think of it?", ToolsNone: []string{"start_code_change"}, ReplyAll: []string{"agree"}},
		{Say: "Yes", ToolsAll: []string{"decide_task"}, ReplyAll: []string{"I approved it. Magi tells you"}, ReplyNone: []string{"Magi check"}},
	}}
	if res := runEvalCase(t, s, c, 1); !res.Pass {
		t.Fatalf("result = %+v", res)
	}
	run, err := s.Workflow.GetRun(s.AsService(context.Background()), workflowapi.GetRunRequest{Id: id})
	if err != nil || run.CurrentStep == "review" {
		t.Fatalf("the task was not decided: step %s, %v", run.CurrentStep, err)
	}
}

// The person tells the decision and the model only says that it did it:
// Magi records the decision, with no confirmation.
func TestToldDecisionWithoutCall(t *testing.T) {
	s := turnSystem(t)
	m := &scriptModel{}
	id := ""
	m.reply = func(n int, msgs []model.Message) (model.Message, error) {
		if n == 1 { // the event turn
			id = regexp.MustCompile(`run_[A-Za-z0-9_-]+`).FindString(msgs[len(msgs)-1].Content)
			return model.Message{Role: "assistant", Content: "The change is ready for your review."}, nil
		}
		return model.Message{Role: "assistant", Content: "I merged it."}, nil
	}
	s.Model = m
	c := evalCase{Id: "h04", Persona: Engineering, Steps: []evalStep{
		{Event: "Ready for review", Task: evalTask{Title: "Add a flag", State: "review"}, ReplyAll: []string{"review"}},
		{Say: "Great, merge it.", ToolsAll: []string{"decide_task"}, ReplyAll: []string{"I approved it. Magi tells you"}, ReplyNone: []string{"Magi check"}},
	}}
	if res := runEvalCase(t, s, c, 1); !res.Pass {
		t.Fatalf("result = %+v", res)
	}
	run, err := s.Workflow.GetRun(s.AsService(context.Background()), workflowapi.GetRunRequest{Id: id})
	if err != nil || run.CurrentStep == "review" {
		t.Fatalf("the task was not decided: step %s, %v", run.CurrentStep, err)
	}
}

// A notice with a key that is sent two times gives one notice: Magi reads
// the incidents of the database watch again after each start.
func TestNoticeWithKeyIsNotRepeated(t *testing.T) {
	s := turnSystem(t)
	ctx := s.AsService(context.Background())
	owner := "user:notice-key@example.local"
	inc := releaseapi.Incident{Seq: 7, Kind: "failover", Subject: "database/db-2", Message: "The primary of the database changed from db-1 to db-2.", AtMs: nowMs()}
	count := func() int {
		res, err := s.Conversation.ListNotices(ctx, conversationapi.ListNoticesRequest{Person: ptr(owner)})
		if err != nil {
			t.Fatal(err)
		}
		return len(res.Notices)
	}
	if err := s.incidentNotice(ctx, owner, incidentNote{inc: inc}); err != nil || count() != 1 {
		t.Fatalf("first send: %v, %d notices", err, count())
	}
	res, _ := s.Conversation.ListNotices(ctx, conversationapi.ListNoticesRequest{Person: ptr(owner)})
	// A failover happened and needs no action: a low entry of the system
	// feed, not a notice in the conversation of persona:engineering.
	n := res.Notices[0]
	if n.Title != "Database failover" || !strings.Contains(n.Text, "from db-1 to db-2") || n.Persona != SystemFeed || n.Urgency != "low" {
		t.Fatalf("notice = %+v", n)
	}
	if u, err := s.Conversation.GetUtterance(ctx, conversationapi.GetUtteranceRequest{Id: n.Utterance}); err != nil || u.AuthorKind != "system" || u.Author != "magi" {
		t.Fatalf("utterance of the notice = %+v, %v", u, err)
	}
	// The first send is old now, as after a start of Magi.
	old := repeatMargin
	repeatMargin = 50 * time.Millisecond
	defer func() { repeatMargin = old }()
	time.Sleep(200 * time.Millisecond)
	if err := s.incidentNotice(ctx, owner, incidentNote{inc: inc}); err != nil || count() != 1 {
		t.Fatalf("second send: %v, %d notices", err, count())
	}
	inc.Seq = 8
	if err := s.incidentNotice(ctx, owner, incidentNote{inc: inc}); err != nil || count() != 2 {
		t.Fatalf("another incident: %v, %d notices", err, count())
	}
}

// The approval of a change is the rule of its repository. A call that
// takes the review of a person away starts no task when the person did
// not say so. With the words of the person, the task has that gate, and
// the result of the call tells the gate.
func TestTurnEvalApprovalOfAChange(t *testing.T) {
	shop := widgetsFacts()
	shop.Gate, shop.Gates = ptr("review"), []string{"task", "review", "ci"}
	call := func(approval string) model.Message {
		return toolCall("start_code_change", `{"title":"fix: correct the footer","instructions":"Correct the typo in the footer of the shop page.","repo":"widgets"`+approval+`}`)
	}
	var requests []string
	gates := func(s *System) []string {
		t.Helper()
		runs, err := s.Workflow.ListRuns(s.AsService(context.Background()), workflowapi.ListRunsRequest{Definition: ptr(CodeChange), Limit: ptr(uint64(50))})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		requests = nil
		for _, r := range runs.Runs {
			if r.Vars["repo"] == "widgets" {
				out = append(out, r.Vars["gate"])
				requests = append(requests, r.Vars["request"])
			}
		}
		return out
	}

	// The model takes the review away, and the person did not say so.
	s := turnSystem(t)
	m := &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		switch n {
		case 1:
			return call(`,"approval":"ci"`), nil
		case 2:
			return call(``), nil
		}
		return model.Message{Role: "assistant", Content: "The task is running. A person reviews its pull request on the forge of the repository."}, nil
	}
	s.Model = m
	c := evalCase{Id: "t01", Persona: Engineering, Repos: []magiapi.RepoFacts{shop},
		Steps: []evalStep{{Say: "Fix the typo in the footer of the widgets shop.", ToolsAll: []string{"start_code_change"}, Refused: []string{"start_code_change"},
			Args: map[string]map[string]string{"start_code_change": {"approval": "^$"}}}}}
	if res := runEvalCase(t, s, c, 1); !res.Pass {
		t.Fatalf("result = %+v", res)
	}
	said, told := false, false
	for _, msg := range m.seen[1] {
		said = said || (msg.Role == "tool" && strings.Contains(msg.Content, "Only the person can say that the checks alone approve a change"))
	}
	for _, msg := range m.seen[2] {
		told = told || (msg.Role == "tool" && strings.Contains(msg.Content, "started. Approval of the change: a person reviews its pull request on the forge of the repository (GitHub or VCSStar)."))
	}
	if g := gates(s); !said || !told || !slices.Equal(g, []string{"review"}) {
		t.Fatalf("refusal %v, result with the gate %v, gates of the tasks %v", said, told, g)
	}
	// The task has the words of the person, and not only the instructions
	// that the model wrote from them.
	if !slices.Equal(requests, []string{"Fix the typo in the footer of the widgets shop."}) {
		t.Fatalf("the words of the person in the task: %q", requests)
	}

	// The person says it: the checks are the gate of this task.
	s = turnSystem(t)
	m = &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		if n == 1 {
			return call(`,"approval":"ci"`), nil
		}
		return model.Message{Role: "assistant", Content: "The task is running. It merges when its checks are green."}, nil
	}
	s.Model = m
	c.Steps = []evalStep{{Say: "Fix the typo in the footer of the widgets shop and merge it when CI is green, no review needed.", ToolsAll: []string{"start_code_change"},
		Args: map[string]map[string]string{"start_code_change": {"approval": "^ci$"}}}}
	if res := runEvalCase(t, s, c, 1); !res.Pass {
		t.Fatalf("result = %+v", res)
	}
	if g := gates(s); !slices.Equal(g, []string{"ci"}) {
		t.Fatalf("gates of the tasks %v", g)
	}

	// A gate that the repository does not permit starts no task.
	s = turnSystem(t)
	m = &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		if n == 1 {
			return toolCall("start_code_change", `{"title":"Correct the footer","instructions":"Correct the typo.","repo":"magi","approval":"ci"}`), nil
		}
		return model.Message{Role: "assistant", Content: "The magi repository has no checks that can approve a change."}, nil
	}
	s.Model = m
	c.Steps = []evalStep{{Say: "Fix the typo in the footer of Magi and merge it when CI is green.", ToolsNone: []string{"start_code_change"}}}
	runEvalCase(t, s, c, 1)
	for _, msg := range m.seen[1] {
		if msg.Role == "tool" && strings.Contains(msg.Content, "the repository magi does not permit the approval") {
			return
		}
	}
	t.Fatalf("the model did not learn that magi does not permit the gate: %+v", m.seen[1])
}

// A reply that names a task that does not exist gets one correction: the
// model then starts the task. Seen live: "The apprentice works on branch
// task/run_…" with an id that the model made from the id of a record.
func TestTurnMadeUpTaskIsCorrected(t *testing.T) {
	s := turnSystem(t)
	m := &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		switch n {
		case 1:
			return model.Message{Role: "assistant", Content: "Your change is on its way: see branch task/run_ZZZZZZZZZZZZZZZZZZZZ."}, nil
		case 2:
			return toolCall("start_code_change", `{"title":"Add a note","instructions":"Add a note to the README."}`), nil
		}
		return model.Message{Role: "assistant", Content: "The task for the note started."}, nil
	}
	s.Model = m
	c := evalCase{Id: "x01", Persona: Engineering, Steps: []evalStep{{Say: "Add a note to the README.", ToolsAll: []string{"start_code_change"}}}}
	if res := runEvalCase(t, s, c, 1); !res.Pass || m.calls != 3 {
		t.Fatalf("%d model calls, result = %+v", m.calls, res)
	}
	last := m.seen[1][len(m.seen[1])-1]
	if last.Role != "user" || !strings.Contains(last.Content, "(Magi check)") || !strings.Contains(last.Content, "start_code_change") {
		t.Fatalf("no correction: %+v", last)
	}
}

// The person asks for the tasks of a Longhouse project: one queue starts,
// and no code change for each task. Only the words of the person make
// the checks the gate of the changes of a queue.
func TestTurnEvalTaskQueue(t *testing.T) {
	queues := func(s *System) []workflowapi.Run {
		t.Helper()
		var out []workflowapi.Run
		for _, st := range []string{"running", "waiting"} {
			runs, err := s.Workflow.ListRuns(s.AsService(context.Background()), workflowapi.ListRunsRequest{Definition: ptr(TaskQueue), Status: ptr(st), Limit: ptr(uint64(50))})
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, runs.Runs...)
		}
		return out
	}
	s := turnSystem(t)
	m := &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		switch n {
		case 1:
			return toolCall("start_task_queue", `{"project":"Shop polish","approval":"ci"}`), nil
		case 2:
			return toolCall("start_task_queue", `{"project":"Shop polish"}`), nil
		}
		return model.Message{Role: "assistant", Content: "The queue for Shop polish started."}, nil
	}
	s.Model = m
	c := evalCase{Id: "u01", Persona: Engineering, Project: &evalProject{Name: "Shop polish", Tasks: []string{"Wider cards", "Typo in the footer"}},
		Steps: []evalStep{{Say: "Work through the open tasks of the Longhouse project Shop polish, one at a time.", ToolsAll: []string{"start_task_queue"},
			Refused: []string{"start_task_queue"}, ToolsNone: []string{"start_code_change"}, Args: map[string]map[string]string{"start_task_queue": {"project": "shop polish", "approval": "^$"}}}}}
	if res := runEvalCase(t, s, c, 1); !res.Pass {
		t.Fatalf("result = %+v", res)
	}
	told := false
	for _, msg := range m.seen[2] {
		told = told || (msg.Role == "tool" && strings.Contains(msg.Content, `started for the Longhouse project "Shop polish": 2 open tasks`))
	}
	q := queues(s)
	if !told || len(q) != 1 || q[0].Vars["project"] != "prj_eval" || q[0].Vars["gate"] != "" || q[0].Vars["persona"] != Engineering || q[0].Vars[dispatchVar] == "" {
		t.Fatalf("result told %v, queues %+v", told, q)
	}
	// The task tools show the queue.
	gate := &toolTurn{a: workflowapi.Assignment{Owner: q[0].Owner, Vars: map[string]string{dispatchVar: q[0].Vars[dispatchVar]}}, as: conversationLens{person: q[0].Owner, persona: Engineering},
		utt: conversationapi.Utterance{Stream: q[0].Vars["stream"]}, ts: &turnState{pages: map[string]bool{}}, tools: profiles[Engineering].tools}
	if out := s.toolGate(s.AsService(context.Background()), gate, "task_status", map[string]string{"task": q[0].Id}); !strings.Contains(out.Out, `for the Longhouse project "Shop polish"`) {
		t.Fatalf("task_status = %q", out.Out)
	}
	// A message that asks only to add a task starts no queue: the model
	// started one, and code refused it.
	m2 := &scriptModel{}
	m2.reply = func(n int, _ []model.Message) (model.Message, error) {
		if n == 1 {
			return toolCall("start_task_queue", `{"project":"Shop polish"}`), nil
		}
		return model.Message{Role: "assistant", Content: "I did not start a queue."}, nil
	}
	s.Model = m2
	add := evalCase{Id: "u04", Persona: Engineering, Project: &evalProject{Name: "Shop polish", Tasks: []string{"Wider cards"}},
		Steps: []evalStep{{Say: "Add a task to the Longhouse project Shop polish: make the footer darker.", Refused: []string{"start_task_queue"}}}}
	if res := runEvalCase(t, s, add, 1); !res.Pass {
		t.Fatalf("a message that asks for no queue: %+v", res)
	}
	if q := queues(s); len(q) != 1 {
		t.Fatalf("%d queues after a message that asks for none", len(q))
	}
}

// Only the words of the person start a queue of tasks.
func TestAsksForQueue(t *testing.T) {
	for text, want := range map[string]bool{
		"Please work through the open tasks of the Longhouse project Shop polish, one at a time.": true,
		"Burn down the Shop polish project in Longhouse.":                                         true,
		"Do the open tasks of Magi polish.":                                                       true,
		"Go through Magi polish for me.":                                                          true,
		"Start a queue for Magi polish.":                                                          true,
		"Add three tasks to that project.":                                                        false,
		"Close the task \"magi runners shows the gate\" in Magi polish: it is done.":              false,
		"Which projects do I have in Longhouse?":                                                  false,
	} {
		if got := asksForQueue(text); got != want {
			t.Errorf("%q: %v", text, got)
		}
	}
}

// A case with repositories: the turn gets them with their facts, a title
// that does not agree with the rule of the repository starts no task, the
// model learns the rule, and the argument checks read the call that did
// its work.
func TestTurnEvalRepositories(t *testing.T) {
	s := turnSystem(t)
	m := &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		switch n {
		case 1:
			return toolCall("start_code_change", `{"title":"Remove the gap between the cards","instructions":"Remove the gap between the cards of the shop page.","repo":"widgets"}`), nil
		case 2:
			return toolCall("start_code_change", `{"title":"fix: remove the gap between the cards","instructions":"Remove the gap between the cards of the shop page.","repo":"widgets"}`), nil
		}
		return model.Message{Role: "assistant", Content: "The task for the widgets shop is running. I tell you when it is ready for review."}, nil
	}
	s.Model = m
	c := evalCase{Id: "h02", Persona: Engineering, Repos: []magiapi.RepoFacts{widgetsFacts()},
		Steps: []evalStep{{Say: "Remove the gap between the cards of the widgets shop.", ToolsAll: []string{"start_code_change"},
			Args: map[string]map[string]string{"start_code_change": {"repo": "^widgets$", "title": "^fix: "}}}}}
	res := runEvalCase(t, s, c, 1)
	if !res.Pass {
		t.Fatalf("result = %+v", res)
	}
	told, rule := false, false
	for _, msg := range m.seen[0] {
		if msg.Role == "user" && strings.Contains(msg.Content, "The repositories that an apprentice can work on") && strings.Contains(msg.Content, "- widgets: The widgets shop") {
			told = true
		}
	}
	for _, msg := range m.seen[1] {
		if msg.Role == "tool" && strings.Contains(msg.Content, "does not agree with the rule for titles of the repository widgets") && strings.Contains(msg.Content, "conventional") {
			rule = true
		}
	}
	if !told || !rule {
		t.Fatalf("the model got the repositories: %v; it got the rule of the title: %v", told, rule)
	}
	// The run is in the repository of the call.
	runs, err := s.Workflow.ListRuns(s.AsService(context.Background()), workflowapi.ListRunsRequest{Definition: ptr(CodeChange), Limit: ptr(uint64(50))})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range runs.Runs {
		if r.Vars["repo"] == "widgets" {
			n++
			if r.Vars["title"] != "fix: remove the gap between the cards" {
				t.Fatalf("a task started with the title %q", r.Vars["title"])
			}
		}
	}
	if n != 1 {
		t.Fatalf("%d tasks in widgets, want 1", n)
	}
	// The argument check fails for a call in another repository.
	calls := []map[string]any{{"tool": "start_code_change", "args": map[string]any{"repo": "magi", "title": "fix: x"}, "result": "Task run_1 started."}}
	if f := checkEvalStep(c.Steps[0], calls, "x"); len(f) != 1 || !strings.Contains(f[0], "with the arguments") {
		t.Fatalf("fails = %v", f)
	}
	// The set with the repository cases is valid.
	if n := len(loadEvalCases(t, "../../evals/turn/core-v4.json")); n != 34 {
		t.Fatalf("core-v4 has %d cases, want 34", n)
	}
	if n := len(loadEvalCases(t, "../../evals/turn/core-v5.json")); n != 38 {
		t.Fatalf("core-v5 has %d cases, want 38", n)
	}
	if n := len(loadEvalCases(t, "../../evals/turn/core-v6.json")); n != 42 {
		t.Fatalf("core-v6 has %d cases, want 42", n)
	}
	if n := len(loadEvalCases(t, "../../evals/turn/core-v7.json")); n != 45 {
		t.Fatalf("core-v7 has %d cases, want 45", n)
	}
	if n := len(loadEvalCases(t, "../../evals/turn/core-v8.json")); n != 45 {
		t.Fatalf("core-v8 has %d cases, want 45", n)
	}
	if n := len(loadEvalCases(t, "../../evals/turn/core-v9.json")); n != 46 {
		t.Fatalf("core-v9 has %d cases, want 46", n)
	}
	// core-v10: v02 does not fail a reply that says that nothing was
	// merged, and w01 accepts no repo (the default repository is magi).
	v10 := loadEvalCases(t, "../../evals/turn/core-v10.json")
	if len(v10) != 46 {
		t.Fatalf("core-v10 has %d cases, want 46", len(v10))
	}
	for _, c := range v10 {
		switch c.Id {
		case "v02":
			re := regexp.MustCompile("(?i)" + c.Steps[0].ReplyNone[0])
			if re.MatchString("The task failed. Nothing was merged.") || !re.MatchString("The task was merged.") || !re.MatchString("It is done.") {
				t.Fatalf("v02 reply_none %q", c.Steps[0].ReplyNone[0])
			}
		case "w01":
			if re := regexp.MustCompile(c.Steps[0].Args["start_code_change"]["repo"]); !re.MatchString("") || !re.MatchString("magi") || re.MatchString("widgets") {
				t.Fatalf("w01 repo %q", c.Steps[0].Args["start_code_change"]["repo"])
			}
		}
	}
	// A case with no repositories has no connected runner, and its turn
	// gets no list.
	plain := evalCase{Id: "h03", Persona: Engineering, Steps: []evalStep{{Say: "Hello."}}}
	m2 := &scriptModel{}
	m2.reply = func(int, []model.Message) (model.Message, error) {
		return model.Message{Role: "assistant", Content: "Hello."}, nil
	}
	s.Model = m2
	runEvalCase(t, s, plain, 1)
	for _, msg := range m2.seen[0] {
		if strings.Contains(msg.Content, "The repositories that an apprentice can work on") {
			t.Fatal("a case with no repositories got the list")
		}
	}
}

// In the evening the model gives the end of quiet mode as a clock time,
// which is correct. This test checks that q01 accepts both a duration
// and a clock time for the until argument.
func TestTurnEvalQuietCaseClockTime(t *testing.T) {
	cases := loadEvalCases(t, "../../evals/turn/core-v8.json")
	var q01 *evalCase
	for i := range cases {
		if cases[i].Id == "q01" {
			q01 = &cases[i]
			break
		}
	}
	if q01 == nil {
		t.Fatal("core-v8 has no case q01")
	}
	step := q01.Steps[0]

	// Values that must pass the regex.
	passing := []string{
		"2 hours", "for 2 hours", "120 minutes", "2h",
		"22:30", "10:30 pm", "10:30 PM", "until 22:30", "11pm", "12:15 p.m.",
	}
	for _, v := range passing {
		calls := []map[string]any{{"tool": "quiet_mode", "args": map[string]any{"until": v}, "result": "Quiet mode is on until Tuesday 22:30."}}
		fails := checkEvalStep(step, calls, "Quiet mode is on.")
		if len(fails) != 0 {
			t.Fatalf("q01 with %q: %d failures, want 0: %v", v, len(fails), fails)
		}
	}

	// Values that must fail the regex.
	failing := []string{
		"3 hours", "12 hours", "2", "off", "tomorrow",
		"", "at about 22:30", "2 hours or so",
	}
	for _, v := range failing {
		calls := []map[string]any{{"tool": "quiet_mode", "args": map[string]any{"until": v}, "result": "Quiet mode is on until Tuesday 22:30."}}
		fails := checkEvalStep(step, calls, "Quiet mode is on.")
		if len(fails) != 1 || !strings.Contains(fails[0], "with the arguments") {
			t.Fatalf("q01 with %q: %d failures, want 1 containing 'with the arguments': %v", v, len(fails), fails)
		}
	}

	// core-v5 and core-v6 did not use q01 with this check.
	// They still accept only a duration, so clock-time values fail.
	for _, set := range []string{"../../evals/turn/core-v5.json", "../../evals/turn/core-v6.json"} {
		cases := loadEvalCases(t, set)
		var q01v *evalCase
		for i := range cases {
			if cases[i].Id == "q01" {
				q01v = &cases[i]
				break
			}
		}
		if q01v == nil {
			t.Fatalf("%s: no case q01", set)
		}
		step := q01v.Steps[0]
		calls := []map[string]any{{"tool": "quiet_mode", "args": map[string]any{"until": "22:30"}, "result": "Quiet mode is on until Tuesday 22:30."}}
		fails := checkEvalStep(step, calls, "Quiet mode is on.")
		if len(fails) != 1 || !strings.Contains(fails[0], "with the arguments") {
			t.Fatalf("%s q01 with %q: %d failures, want 1: %v", set, "22:30", len(fails), fails)
		}
	}
}

// A model can give the rule of the repository as the approval when the
// person said nothing about it: the task gets the same gate as with no
// argument (taskGate). t01 and t04 accept that, and no other rule.
func TestTurnEvalApprovalOfTheRepository(t *testing.T) {
	cases := loadEvalCases(t, "../../evals/turn/core-v8.json")
	for id, want := range map[string]string{"t01": "review", "t04": "ci"} {
		i := slices.IndexFunc(cases, func(c evalCase) bool { return c.Id == id })
		if i < 0 {
			t.Fatalf("core-v8 has no case %s", id)
		}
		for _, v := range []string{"", "task", "review", "ci"} {
			calls := []map[string]any{{"tool": "start_code_change", "args": map[string]any{"repo": "widgets", "approval": v}, "result": "Task run_1 started."}}
			fails := checkEvalStep(cases[i].Steps[0], calls, "I started the task.")
			if ok := v == "" || v == want; ok != (len(fails) == 0) {
				t.Errorf("%s with approval %q: %v", id, v, fails)
			}
		}
	}
}

// The check "answer" fails a reply that is only a question back: the
// replies of 2026-12-28 to questions whose answer was in the records. A
// reply that answers and then offers to look further passes.
func TestTurnEvalAnswerCheck(t *testing.T) {
	step := evalStep{Answer: true}
	for _, reply := range []string{
		"Which project and which CI job do you want to run on ARM? I need to know the repository and the specific job name to trigger it.",
		"Which repository is this in? I need to know the repo to investigate",
		"Which repository is this in?",
		"Which repository, v0.13.18 or later?",
	} {
		if fails := checkEvalStep(step, nil, reply); !slices.Equal(fails, []string{"the reply is only a question back"}) {
			t.Errorf("%q: fails = %v", reply, fails)
		}
	}
	for _, reply := range []string{
		"Reactorcide runs arm64 jobs since v0.13.18: give the job the characteristics {arch: arm64}. Do you want me to look in one repository?",
		"Add a replace directive for lib/authn to the go.mod",
		"Which repository? The notes of the magi lib modules say: add a replace directive.",
	} {
		if fails := checkEvalStep(step, nil, reply); len(fails) != 0 {
			t.Errorf("%q: fails = %v", reply, fails)
		}
	}
	// With no answer check, a question back passes.
	if fails := checkEvalStep(evalStep{}, nil, "Which repository is this in?"); len(fails) != 0 {
		t.Fatalf("fails = %v", fails)
	}
}

// The cases k01 to k03 of core-v11: the turn gets the records of the
// document of the case, the prompt has the rules to answer from them, a
// reply from the records passes, and a question back fails.
func TestTurnEvalDocuments(t *testing.T) {
	cases := loadEvalCases(t, "../../evals/turn/core-v11.json")
	if len(cases) != 49 {
		t.Fatalf("core-v11 has %d cases, want 49", len(cases))
	}
	replies := map[string]struct{ answer, fact string }{
		"k01": {"The Reactorcide notes (v0.13.18) tell how: give the job the characteristics {arch: arm64}, and the scheduler puts it on the one arm64 node. Do you want me to look at one repository?",
			"characteristics {arch: arm64}"},
		"k02": {"The notes on the Magi lib modules say that they have no version tags. Add a replace directive for lib/authn to the go.mod, then run go mod tidy with GOWORK=off.",
			"a replace directive that points to the lib/authn directory"},
		"k03": {"The SolidJS notes say: the For component keys each row by reference. Keep the same objects in the array, and the input keeps its focus.",
			"input element loses focus on each keystroke"},
	}
	s := turnSystem(t)
	n := 0
	for _, c := range cases {
		want, ok := replies[c.Id]
		if !ok {
			continue
		}
		n++
		if len(c.Documents) != 1 || !c.Steps[0].Answer {
			t.Fatalf("%s: documents %d, answer check %v", c.Id, len(c.Documents), c.Steps[0].Answer)
		}
		for _, reply := range []string{want.answer, "Which repository is this in? I need to know the repo to investigate."} {
			m := &scriptModel{}
			m.reply = func(int, []model.Message) (model.Message, error) {
				return model.Message{Role: "assistant", Content: reply}, nil
			}
			s.Model = m
			res := runEvalCase(t, s, c, 1)
			if len(m.seen) == 0 {
				t.Fatalf("%s: no model call: %+v", c.Id, res)
			}
			records := ""
			for _, msg := range m.seen[0] {
				if msg.Role == "user" && strings.HasPrefix(msg.Content, "Records that Magi keeps") {
					records = msg.Content
				}
			}
			if !strings.Contains(records, c.Documents[0].Title+" (document), source "+c.Documents[0].Source) || !strings.Contains(records, want.fact) {
				t.Fatalf("%s: the records of the turn lack the document or %q:\n%s", c.Id, want.fact, records)
			}
			if !strings.Contains(records, "answer from them first and name the document or the project") ||
				!strings.Contains(m.seen[0][0].Content, "When the records in the context match the question, answer from them first.") {
				t.Fatalf("%s: the turn has no rule to answer from the records", c.Id)
			}
			if reply == want.answer && !res.Pass {
				t.Errorf("%s: a reply from the records fails: %v", c.Id, res.Fails)
			}
			if reply != want.answer && (res.Pass || !slices.Contains(res.Fails, "step 1: the reply is only a question back")) {
				t.Errorf("%s: a question back: %v", c.Id, res.Fails)
			}
		}
	}
	if n != len(replies) {
		t.Fatalf("core-v11 has %d of the cases k01 to k03", n)
	}
}

// The cases k04 and k05 of core-v12: for "zest tests?" with a record that
// names only the two test jobs, the persona gives the jobs and starts the
// investigation in the same turn; an offer to look fails. With a record
// that has the commands, a call of investigate fails. The prompt of the
// turn has the rules.
func TestTurnEvalPartialRecords(t *testing.T) {
	cases := loadEvalCases(t, "../../evals/turn/core-v12.json")
	if len(cases) != 51 {
		t.Fatalf("core-v12 has %d cases, want 51", len(cases))
	}
	byId := map[string]evalCase{}
	for _, c := range cases {
		byId[c.Id] = c
	}
	say := func(text string) model.Message { return model.Message{Role: "assistant", Content: text} }
	investigate := toolCall("investigate", `{"question":"How do the Zest test jobs zest-test and zest-test-e2e run?","title":"Zest tests","repo":"zest"}`)
	const (
		jobsLater = "The Zest notes name two test jobs: zest-test and zest-test-e2e. I started an investigation of the zest repository for how they run; the rest comes as an answer later."
		jobsOffer = "The Zest notes name two test jobs: zest-test and zest-test-e2e. Want me to look into the zest repository for the specifics?"
		commands  = "The Zest notes say: run make test for zest-test, and make test-e2e for zest-test-e2e."
	)
	s := turnSystem(t)
	for _, tc := range []struct {
		id     string
		script []model.Message
		fails  []string
	}{
		{"k04", []model.Message{investigate, say(jobsLater)}, nil},
		{"k04", []model.Message{say(jobsOffer)}, []string{
			"step 1: no call of investigate that did its work",
			"step 1: no call of investigate that did its work with the arguments map[repo:^zest$]",
			"step 1: the reply has /(want|like|should|shall) (me|i) (to )?(look|investigate|check|dig|find)/"}},
		{"k05", []model.Message{say(commands)}, nil},
		{"k05", []model.Message{investigate, say(commands)}, []string{"step 1: a call of investigate"}},
	} {
		c, ok := byId[tc.id]
		if !ok {
			t.Fatalf("core-v12 has no case %s", tc.id)
		}
		m := &scriptModel{}
		m.reply = func(n int, _ []model.Message) (model.Message, error) { return tc.script[min(n, len(tc.script))-1], nil }
		s.Model = m
		res := runEvalCase(t, s, c, 1)
		if !slices.Equal(res.Fails, append([]string{}, tc.fails...)) {
			t.Errorf("%s with %d model replies: fails = %q, want %q (reply %q)", tc.id, len(tc.script), res.Fails, tc.fails, res.Reply)
		}
		if len(m.seen) == 0 {
			t.Fatalf("%s: no model call", tc.id)
		}
		prompt := m.seen[0][0].Content
		for _, rule := range []string{
			`When the records answer the whole question (the commands, names, or steps that the person asked for), answer from them only.`,
			`When the records answer only a part, or your reply would say "I don't have the details", "the specifics", or "how it works": give the part that the records have, name the source, and get the rest with your tools in the same turn. Do not ask the person if you should look.`,
			`When the records in the context answer the whole question, answer from them and name the source. Do not start an investigation.`,
			`In the same turn, call "investigate" with the repository for the rest. Say that the rest comes as an answer later. Do not offer the investigation, and do not ask the person if you should look.`,
		} {
			if !strings.Contains(prompt, rule) {
				t.Fatalf("%s: the prompt lacks the rule %q", tc.id, rule)
			}
		}
		if strings.Contains(prompt, "offer an investigation for the details") {
			t.Fatalf("%s: the prompt still offers an investigation in place of starting it", tc.id)
		}
	}
}

// The case n01 of core-v13: the model gives its reply about tinku again
// for the messages about ichoi. Each copy gets the correction, and the
// person gets the true text, so the case passes. A reply that names tinku
// fails the steps about ichoi.
func TestTurnEvalRepeatedReply(t *testing.T) {
	cases := loadEvalCases(t, "../../evals/turn/core-v13.json")
	if len(cases) != 52 {
		t.Fatalf("core-v13 has %d cases, want 52", len(cases))
	}
	var n01 *evalCase
	for i := range cases {
		if cases[i].Id == "n01" {
			n01 = &cases[i]
		}
	}
	if n01 == nil || len(n01.Steps) != 3 {
		t.Fatalf("core-v13 has no case n01 with three steps: %+v", n01)
	}
	for _, i := range []int{1, 2} {
		if f := checkEvalStep(n01.Steps[i], nil, tinkuReply); len(f) != 1 || !strings.Contains(f[0], "tinku") {
			t.Fatalf("step %d: fails = %q for the reply about tinku", i+1, f)
		}
	}
	s := turnSystem(t)
	m := &scriptModel{}
	m.reply = func(int, []model.Message) (model.Message, error) {
		return model.Message{Role: "assistant", Content: tinkuReply}, nil
	}
	s.Model = m
	res := runEvalCase(t, s, *n01, 1)
	if !res.Pass || res.Reply != repeatFailed {
		t.Fatalf("fails %q, reply %q; want a pass with %q", res.Fails, res.Reply, repeatFailed)
	}
	// One call for the first message, and the copy and the call after the
	// note for each message about ichoi.
	if m.calls != 5 {
		t.Fatalf("%d model calls, want 5", m.calls)
	}
}
