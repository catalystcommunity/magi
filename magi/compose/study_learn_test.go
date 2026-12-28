package compose

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/magi/model"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// sectionModel is the model of the thing notes for a study: it gives the
// items of the section that the input names. fail is a section whose call
// fails. sections are the names of the sections (default: the sections
// of a brief).
type sectionModel struct {
	mu       sync.Mutex
	answers  map[string]string
	fail     string
	inputs   []string
	sections []string
}

func (m *sectionModel) Chat(context.Context, []model.Message, []model.Tool, int) (model.Message, error) {
	return model.Message{}, nil
}

func (m *sectionModel) ChatSchema(_ context.Context, msgs []model.Message, _ map[string]any, _ int) (model.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in := msgs[len(msgs)-1].Content
	m.inputs = append(m.inputs, in)
	names := m.sections
	if names == nil {
		names = studySections
	}
	for _, name := range names {
		if !strings.Contains(in, "section "+strconv.Quote(name)) {
			continue
		}
		if name == m.fail {
			return model.Message{}, errors.New("HTTP 503: the model is not there")
		}
		if a, ok := m.answers[name]; ok {
			return model.Message{Role: "assistant", Content: `{"items":[` + a + `]}`}, nil
		}
		return model.Message{Role: "assistant", Content: `{"items":[]}`}, nil
	}
	return model.Message{}, fmt.Errorf("no section in the input: %q", in)
}

// thingItem is one item of the thing notes as JSON.
func thingItem(subject, relation, object, value string) string {
	return fmt.Sprintf(`{"subject":%q,"subject_kind":"","relation":%q,"object":%q,"object_kind":"","value":%q}`, subject, relation, object, value)
}

const (
	studyUpstream = "https://git.example.local/team/widgets.git"
	firstCommit   = "1111111111111111111111111111111111111111"
	secondCommit  = "2222222222222222222222222222222222222222"
)

const firstBrief = `## What it is
Widgets is a shop for garden widgets. Its users are garden clubs.

## Parts
- widgets-api: the HTTP service that sells widgets.
- widgets-cli: a command-line tool for the stock.

## Stack
- Widgets is written in Go.
- It keeps its data in PostgreSQL, and Go talks to PostgreSQL with pgx.
- The admin of Widgets is at 10.1.2.3.

## Build and test
- ` + "`make build`" + `
- ` + "`make test`" + `

## Deploy
- Widgets is deployed with a Helm chart.
- The chart pulls images from https://registry.example.local/widgets.

## Uses
- Widgets uses Corkboard for its task queue.

## Design
- Widgets is at version 1.4.
`

var firstAnswers = map[string]string{
	"what it is": thingItem("Widgets", "is-a", "", "shop for garden widgets"),
	"parts":      thingItem("Widgets", "has-part", "widgets-api", "") + "," + thingItem("Widgets", "has-part", "widgets-cli", ""),
	// A fact with no project on a side is not a fact of this study.
	"stack":  thingItem("Widgets", "written-in", "Go", "") + "," + thingItem("it", "uses", "PostgreSQL", "") + "," + thingItem("Go", "uses", "PostgreSQL", ""),
	"deploy": thingItem("Widgets", "deployed-with", "Helm chart", ""),
	"uses":   thingItem("Widgets", "uses", "Corkboard", ""),
	"design": thingItem("Widgets", "version", "", "1.4"),
}

// The second brief: Corkboard is gone, Redis is new, the version changed,
// the build has one more command, and the rest is the same.
var secondBrief = strings.NewReplacer(
	"Widgets is a shop for garden widgets.", "Widgets is a shop for garden widgets and seeds.",
	"- Widgets uses Corkboard for its task queue.", "- Widgets uses Redis for its cache.",
	"version 1.4", "version 1.5",
	"- `make test`\n", "- `make test`\n- `make lint`\n",
).Replace(firstBrief)

func secondAnswers() map[string]string {
	a := map[string]string{}
	for k, v := range firstAnswers {
		a[k] = v
	}
	a["uses"] = thingItem("Widgets", "uses", "Redis", "")
	a["design"] = thingItem("Widgets", "version", "", "1.5")
	return a
}

// facts gives the current facts of the project as "relation other", and
// the claims.
func facts(t *testing.T, s *System, project string) ([]string, []knowledgeapi.Claim) {
	t.Helper()
	about, err := s.Knowledge.About(s.AsService(context.Background()), knowledgeapi.AboutRequest{Id: project})
	if err != nil {
		t.Fatal(err)
	}
	label := map[string]string{}
	for _, e := range about.Related {
		label[e.Id] = e.Label
	}
	var out []string
	var claims []knowledgeapi.Claim
	for _, c := range about.Claims {
		if c.Subject != project || c.Status != "current" {
			continue
		}
		other := deref(c.Value)
		if c.Object != nil {
			other = label[*c.Object]
		}
		out = append(out, c.Relation+" "+other)
		claims = append(claims, c)
	}
	slices.Sort(out)
	return out, claims
}

// The learn step with a fake brief: the records of the project, their
// owners and readers, the procedures, the episode and the evidence; then a
// second study that updates them.
func TestLearnStudy(t *testing.T) {
	s := turnSystem(t)
	m := &sectionModel{answers: firstAnswers}
	s.LibrarianModel = m
	ctx := s.AsService(context.Background())
	const starter, kim, lee, zed = "user:op@example.local", "user:kim@example.local", "user:lee@example.local", "user:zed@example.local"
	n := time.Now().UnixNano()
	learnRun := func(run, brief, commit, status string) (Result, error) {
		a := workflowapi.Assignment{Run: run, Step: "learn", Attempt: 1, Owner: starter, Vars: map[string]string{
			"title": "Study of widgets", "repo": "widgets", "mode": QuestionMode, "readers": lee + "," + kim, "upstream": studyUpstream,
			"base_commit": commit, "apprentice.summary": brief, "apprentice.status": status}}
		return s.learn(ctx, a, func(string) {})
	}
	run1 := fmt.Sprintf("run_study1_%d", n)
	res, err := learnRun(run1, firstBrief, firstCommit, "finished")
	if err != nil {
		t.Fatal(err)
	}
	out := res.Outputs
	// 7 entities (the project and 6 things), 8 facts, 2 procedures.
	if out["task.result"] != "learned" || out["study.records"] != "17" || out["brief.page"] == "" || out["study.entity"] == "" || out["study.episode"] == "" {
		t.Fatalf("outputs = %v", out)
	}
	project := out["study.entity"]
	// The statements with an IP address and with a URL of another host
	// never reach the model.
	if len(m.inputs) != 7 {
		t.Fatalf("model calls = %d, want one for each section with statements (7)", len(m.inputs))
	}
	for _, in := range m.inputs {
		if strings.Contains(in, "10.1.2.3") || strings.Contains(in, "registry.example.local") {
			t.Fatalf("a dropped statement reached the model: %q", in)
		}
	}
	about, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: project})
	if err != nil {
		t.Fatal(err)
	}
	e := about.Entity
	readers := []string{kim, lee}
	if e.Kind != "thing" || e.Label != "widgets" || e.Summary != "Widgets is a shop for garden widgets. Its users are garden clubs." ||
		!slices.Equal(e.Owners, []string{studyOwner}) || !slices.Equal(e.Readers, readers) || e.Trust != "own" {
		t.Fatalf("project = %+v", e)
	}
	if e.External == nil || e.External.System != "repository" || e.External.Locator != studyUpstream+"@"+firstCommit {
		t.Fatalf("external = %+v", e.External)
	}
	got, claims := facts(t, s, project)
	want := []string{"deployed-with Helm chart", "has-part widgets-api", "has-part widgets-cli", "is-a shop for garden widgets",
		"uses Corkboard", "uses PostgreSQL", "version 1.4", "written-in Go"}
	if !slices.Equal(got, want) {
		t.Fatalf("facts = %q, want %q", got, want)
	}
	for _, c := range claims {
		if !slices.Equal(c.Owners, []string{studyOwner}) || !slices.Equal(c.Readers, readers) || !c.Supported {
			t.Fatalf("claim = %+v", c)
		}
	}
	// The fact of two other things is not a fact of the project.
	for _, r := range about.Related {
		if r.Label == "Go" {
			if res, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: r.Id}); err != nil || len(res.Claims) != 1 {
				t.Fatalf("Go has the facts %+v, %v; want only written-in", res.Claims, err)
			}
		}
	}
	if len(about.Episodes) != 1 {
		t.Fatalf("episodes = %+v", about.Episodes)
	}
	ep := about.Episodes[0]
	if ep.Id != out["study.episode"] || ep.Kind != "import" || ep.EndedMs == nil || deref(ep.Outcome) != "17 records" ||
		!slices.Equal(ep.Owners, []string{studyOwner}) || !slices.Equal(ep.Readers, readers) {
		t.Fatalf("episode = %+v", ep)
	}
	for _, part := range []string{"repository widgets", studyUpstream, firstCommit, run1, "17 records"} {
		if !strings.Contains(ep.Summary, part) {
			t.Errorf("the episode summary has no %q: %s", part, ep.Summary)
		}
	}
	refs := map[string]string{}
	for _, r := range ep.Refs {
		refs[r.Kind] = r.Ref
	}
	if refs["workflow-run"] != run1 || refs["external"] != studyUpstream+"@"+firstCommit || refs["artifact"] != out["brief.page"] {
		t.Fatalf("episode refs = %+v", ep.Refs)
	}
	// Each new record has evidence that points to the episode.
	toEpisode := map[string]bool{}
	for _, ev := range about.Evidence {
		if ev.Ref.Kind == "episode" && ev.Ref.Ref == ep.Id && ev.Stance == "supports" {
			toEpisode[ev.Subject] = true
		}
	}
	if !toEpisode[project] {
		t.Error("the project has no evidence of the episode")
	}
	for _, c := range claims {
		if !toEpisode[c.Id] {
			t.Errorf("the fact %s %s has no evidence of the episode", c.Id, c.Relation)
		}
	}
	procs := map[string]knowledgeapi.Procedure{}
	for _, p := range about.Procedures {
		procs[p.Name] = p
	}
	build, deploy := procs["widgets: build and test"], procs["widgets: deploy"]
	if len(procs) != 2 || build.Steps != "- `make build`\n- `make test`" || build.Revision != 1 ||
		deploy.Steps != "- Widgets is deployed with a Helm chart." || !slices.Equal(deploy.Entities, []string{project}) ||
		!slices.Equal(build.Owners, []string{studyOwner}) || !slices.Equal(build.Readers, readers) {
		t.Fatalf("procedures = %+v", about.Procedures)
	}
	// A person reads the project only as a reader.
	for who, can := range map[string]bool{kim: true, lee: true, zed: false} {
		res, err := s.Knowledge.Search(ctx, knowledgeapi.SearchRequest{Text: ptr("widgets"), ActFor: ptr(who)})
		if err != nil {
			t.Fatal(err)
		}
		found := slices.ContainsFunc(res.Entities, func(e knowledgeapi.Entity) bool { return e.Id == project })
		if found != can {
			t.Errorf("%s finds the project: %v, want %v", who, found, can)
		}
	}
	// A person states a fact about the project: a study does not change it.
	club, err := s.Knowledge.PutEntity(ctx, knowledgeapi.PutEntityRequest{Kind: "thing", Label: "Garden club", ActFor: ptr(kim)})
	if err != nil {
		t.Fatal(err)
	}
	own, err := s.Knowledge.AssertClaim(ctx, knowledgeapi.AssertClaimRequest{Subject: club.Id, Relation: "uses", Object: &project, ActFor: ptr(kim)})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]knowledgeapi.Claim{}
	for _, c := range claims {
		byID[c.Relation+" "+deref(c.Value)+deref(c.Object)] = c
	}

	// The second study of the same repository.
	m.answers, m.inputs = secondAnswers(), nil
	run2 := fmt.Sprintf("run_study2_%d", n)
	res, err = learnRun(run2, secondBrief, secondCommit, "finished")
	if err != nil {
		t.Fatal(err)
	}
	// 1 new thing (Redis), 1 new fact, 1 changed fact, 1 ended fact, 1
	// new revision of a procedure.
	if res.Outputs["study.entity"] != project || res.Outputs["study.records"] != "5" {
		t.Fatalf("second outputs = %v", res.Outputs)
	}
	got, claims2 := facts(t, s, project)
	want = []string{"deployed-with Helm chart", "has-part widgets-api", "has-part widgets-cli", "is-a shop for garden widgets",
		"uses PostgreSQL", "uses Redis", "version 1.5", "written-in Go"}
	if !slices.Equal(got, want) {
		t.Fatalf("second facts = %q, want %q", got, want)
	}
	// A fact that stays is the same record, not a copy.
	kept := 0
	for _, c := range claims2 {
		if old, ok := byID[c.Relation+" "+deref(c.Value)+deref(c.Object)]; ok {
			kept++
			if old.Id != c.Id {
				t.Errorf("the fact %s is a new record %s, want %s", c.Relation, c.Id, old.Id)
			}
		}
	}
	if kept != 6 {
		t.Fatalf("kept facts = %d, want 6", kept)
	}
	all, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: project, IncludeEnded: ptr(true)})
	if err != nil {
		t.Fatal(err)
	}
	var corkboard, oldVersion *knowledgeapi.Claim
	cork := corkboardID(t, all)
	for i, c := range all.Claims {
		if c.Relation == "version" && deref(c.Value) == "1.4" {
			oldVersion = &all.Claims[i]
		}
		if c.Object != nil && *c.Object == cork {
			corkboard = &all.Claims[i]
		}
	}
	if corkboard == nil || corkboard.Status != "ended" || corkboard.ValidToMs == nil || corkboard.ReplacedBy != nil {
		t.Fatalf("the fact that the second brief does not give: %+v", corkboard)
	}
	if oldVersion == nil || oldVersion.Status != "ended" || oldVersion.ReplacedBy == nil {
		t.Fatalf("the old version: %+v", oldVersion)
	}
	if nv := claimByID(claims2, *oldVersion.ReplacedBy); nv == nil || deref(nv.Value) != "1.5" {
		t.Fatalf("the update of the version gave %+v", nv)
	}
	// The fact of the person did not change.
	if mine, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: own.Id, ActFor: ptr(kim)}); err != nil || mine.Claim == nil ||
		mine.Claim.Status != "current" || mine.Claim.ValidToMs != nil {
		t.Fatalf("the fact of the person: %+v, %v", mine.Claim, err)
	}
	if all.Entity.Summary != "Widgets is a shop for garden widgets and seeds. Its users are garden clubs." || all.Entity.Properties["commit"] != secondCommit {
		t.Fatalf("project after the second study = %+v", all.Entity)
	}
	procs = map[string]knowledgeapi.Procedure{}
	for _, p := range all.Procedures {
		procs[p.Name] = p
	}
	if b := procs["widgets: build and test"]; b.Revision != 2 || b.Steps != "- `make build`\n- `make test`\n- `make lint`" {
		t.Fatalf("build and test = %+v", b)
	}
	if d := procs["widgets: deploy"]; d.Revision != 1 {
		t.Fatalf("deploy got a new revision with the same steps: %+v", d)
	}
	if len(all.Episodes) != 2 {
		t.Fatalf("episodes = %d, want 2", len(all.Episodes))
	}

	// A model call that fails stops the step before a fact ends: the step
	// runs again.
	m.fail = "stack"
	_, err = learnRun(fmt.Sprintf("run_study3_%d", n), firstBrief, firstCommit, "finished")
	if err == nil || !strings.Contains(err.Error(), `read the section "stack"`) || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("a failed model call: %v", err)
	}
	if after, _ := facts(t, s, project); !slices.Equal(after, want) {
		t.Fatalf("facts after a failed call = %q, want %q", after, want)
	}
	m.fail = ""

	// No brief, and a brief that the apprentice did not finish: no records.
	res, err = learnRun(fmt.Sprintf("run_study4_%d", n), "", firstCommit, "error")
	if err != nil || res.Outputs["task.result"] != "no-brief" || res.Outputs["brief.page"] != "" {
		t.Fatalf("no brief: %+v, %v", res, err)
	}
	res, err = learnRun(fmt.Sprintf("run_study5_%d", n), "## What it is\nWidgets is", firstCommit, "max_steps")
	if err != nil || res.Outputs["task.result"] != "partial-brief" || res.Outputs["brief.page"] == "" {
		t.Fatalf("a partial brief: %+v, %v", res, err)
	}
	if after, _ := facts(t, s, project); !slices.Equal(after, want) {
		t.Fatalf("facts after a partial brief = %q, want %q", after, want)
	}
	if a, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: project}); err != nil || len(a.Episodes) != 2 {
		t.Fatalf("episodes after no brief: %d, %v", len(a.Episodes), err)
	}
}

// A brief with no section that the learn step reads is a failure: the
// first real studies (2026-12-28) gave a short summary of a file with no
// "##" sections, and the step reported "learned" with only the project. A
// brief with only "What it is" is the same failure. The step keeps the page,
// makes no records, and tells the person with the link to the page.
func TestLearnStudyNoSections(t *testing.T) {
	s := turnSystem(t)
	m := &sectionModel{answers: firstAnswers}
	s.LibrarianModel = m
	ctx := s.AsService(context.Background())
	n := time.Now().UnixNano()
	starter := fmt.Sprintf("user:nosections-%d@example.local", n)
	for i, text := range []string{
		"I wrote the project brief to /work/repo/PROJECT_BRIEF.md. It tells what Widgets is, its parts, and how it is built, tested, and deployed.",
		"## What it is\nWidgets is a shop for garden widgets.\n\n## Notes\n- Widgets has a test suite.\n",
	} {
		repo := fmt.Sprintf("nosections%d-%d", i, n)
		a := workflowapi.Assignment{Run: fmt.Sprintf("run_nosections%d_%d", i, n), Step: "learn", Attempt: 1, Owner: starter, Vars: map[string]string{
			"title": "Study of " + repo, "repo": repo, "mode": QuestionMode, "upstream": studyUpstream,
			"base_commit": firstCommit, "apprentice.summary": text, "apprentice.status": "finished"}}
		res, err := s.learn(ctx, a, func(string) {})
		if err != nil {
			t.Fatal(err)
		}
		out := res.Outputs
		if res.Outcome != "done" || out["task.result"] != "no-sections" || out["brief.page"] == "" || out["study.entity"] != "" || out["study.records"] != "" {
			t.Fatalf("brief %d: %+v", i, res)
		}
		if len(m.inputs) != 0 {
			t.Fatalf("brief %d: the step read sections with the model: %q", i, m.inputs)
		}
		found, err := s.Knowledge.Search(ctx, knowledgeapi.SearchRequest{Text: ptr(repo)})
		if err != nil {
			t.Fatal(err)
		}
		if len(found.Entities) != 0 || len(found.Claims) != 0 {
			t.Fatalf("brief %d: records = %+v", i, found)
		}
		page, err := s.Artifacts.Get(ctx, artifactsapi.GetRequest{Digest: out["brief.page"]})
		if err != nil || !strings.Contains(string(page.Body), text) {
			t.Fatalf("brief %d: page = %q, %v", i, page.Body, err)
		}
		notices, err := s.Conversation.ListNotices(ctx, conversationapi.ListNoticesRequest{Person: ptr(starter)})
		if err != nil {
			t.Fatal(err)
		}
		report := ""
		for _, no := range notices.Notices {
			if no.Title == "Study failed: Study of "+repo {
				report = no.Text
			}
		}
		if !strings.Contains(report, "The brief of "+repo+" has none of the sections that Magi reads") || !strings.Contains(report, "Magi kept no records.") ||
			!strings.Contains(report, "/#/page/"+out["brief.page"]) || strings.Contains(report, "learned") {
			t.Fatalf("brief %d: the report = %q, notices %+v", i, report, notices.Notices)
		}
	}
}

// The learn step reads study.brief, the file that the runner read, and not
// the short final message of the worker. A brief of more than 4000
// characters (the summary that the runner keeps of an outside worker)
// reaches the step whole: its first and its last section give records.
func TestLearnStudyLongBrief(t *testing.T) {
	s := turnSystem(t)
	n := time.Now().UnixNano()
	repo := fmt.Sprintf("longbrief%d", n)
	m := &sectionModel{answers: map[string]string{
		"parts": thingItem(repo, "has-part", "widgets-api", ""),
		"files": thingItem(repo, "has-file", "", "api/"),
	}}
	s.LibrarianModel = m
	ctx := s.AsService(context.Background())
	var design strings.Builder
	for i := range 80 {
		fmt.Fprintf(&design, "- Widgets keeps the rule number %d of its design in the docs.\n", i+1)
	}
	long := "## What it is\nWidgets is a shop for garden widgets.\n\n## Parts\n- widgets-api: the HTTP service.\n\n## Design\n" + design.String() +
		"\n## Files\n- api/: the HTTP service.\n"
	if len(long) <= 4000 {
		t.Fatalf("the brief has %d characters: the test needs more than 4000", len(long))
	}
	a := workflowapi.Assignment{Run: fmt.Sprintf("run_longbrief_%d", n), Step: "learn", Attempt: 1, Owner: "user:op@example.local", Vars: map[string]string{
		"title": "Study of " + repo, "repo": repo, "mode": QuestionMode, "upstream": studyUpstream, "base_commit": firstCommit,
		"apprentice.summary": "I wrote BRIEF.md.", "study.brief": long, "apprentice.status": "finished"}}
	res, err := s.learn(ctx, a, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outputs["task.result"] != "learned" || res.Outputs["study.entity"] == "" {
		t.Fatalf("outputs = %v", res.Outputs)
	}
	page, err := s.Artifacts.Get(ctx, artifactsapi.GetRequest{Digest: res.Outputs["brief.page"]})
	if err != nil || !strings.Contains(string(page.Body), long) || strings.Contains(string(page.Body), "I wrote BRIEF.md.") {
		t.Fatalf("the page does not have the whole brief: %v", err)
	}
	// The sections in the order of the brief: what it is, parts, design,
	// files.
	if len(m.inputs) != 4 || !strings.Contains(m.inputs[2], "rule number 1 ") || !strings.Contains(m.inputs[2], "rule number 80 ") {
		t.Fatalf("model calls = %d, want one for each section (4) with each statement: %q", len(m.inputs), m.inputs)
	}
	about, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: res.Outputs["study.entity"]})
	if err != nil {
		t.Fatal(err)
	}
	if about.Entity.Summary != "Widgets is a shop for garden widgets." {
		t.Fatalf("project = %+v", about.Entity)
	}
	if got, _ := facts(t, s, about.Entity.Id); !slices.Equal(got, []string{"has-file api/", "has-part widgets-api"}) {
		t.Fatalf("facts = %q", got)
	}
}

// A brief with a build-and-test section over the limit of the store: the
// study is learned, and the procedure has the first whole steps and the
// note that tells how many are left out and the page of the brief.
func TestLearnStudyLongBuildAndTest(t *testing.T) {
	s := turnSystem(t)
	n := time.Now().UnixNano()
	repo := fmt.Sprintf("longbuild%d", n)
	s.LibrarianModel = &sectionModel{answers: map[string]string{"parts": thingItem(repo, "has-part", "widgets-api", "")}}
	ctx := s.AsService(context.Background())
	var build strings.Builder
	var sts []string
	for i := range 200 {
		st := fmt.Sprintf("`make test-part-%03d`", i+1)
		sts = append(sts, st)
		fmt.Fprintf(&build, "- %s\n", st)
	}
	if l := len("- " + strings.Join(sts, "\n- ")); l <= procedureSteps {
		t.Fatalf("the steps have %d bytes: the test needs more than %d", l, procedureSteps)
	}
	brief := "## What it is\nWidgets is a shop for garden widgets.\n\n## Parts\n- widgets-api: the HTTP service.\n\n## Build and test\n" + build.String()
	a := workflowapi.Assignment{Run: fmt.Sprintf("run_longbuild_%d", n), Step: "learn", Attempt: 1, Owner: "user:op@example.local", Vars: map[string]string{
		"title": "Study of " + repo, "repo": repo, "mode": QuestionMode, "upstream": studyUpstream, "base_commit": firstCommit,
		"apprentice.summary": brief, "apprentice.status": "finished"}}
	res, err := s.learn(ctx, a, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	if res.Outputs["task.result"] != "learned" || res.Outputs["study.entity"] == "" {
		t.Fatalf("outputs = %v", res.Outputs)
	}
	about, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: res.Outputs["study.entity"]})
	if err != nil {
		t.Fatal(err)
	}
	if len(about.Procedures) != 1 || about.Procedures[0].Name != repo+": build and test" {
		t.Fatalf("procedures = %+v", about.Procedures)
	}
	steps := strings.Split(about.Procedures[0].Steps, "\n")
	// Each step has 20 bytes, and 23 with its mark and its line end. The
	// note has 241 bytes: 167 steps and the note are 4082 bytes, and one
	// more step does not fit.
	const kept = 167
	if len(steps) != kept+1 || len(about.Procedures[0].Steps) != 4082 {
		t.Fatalf("steps = %d lines, %d bytes, want %d lines, 4082 bytes", len(steps), len(about.Procedures[0].Steps), kept+1)
	}
	for i, line := range steps[:kept] {
		if line != "- "+sts[i] {
			t.Fatalf("step %d = %q, want %q", i+1, line, "- "+sts[i])
		}
	}
	want := `- 33 more steps are not here: the knowledge store keeps at most 4096 bytes of steps. Read all the steps in the section "build and test" of the brief on the page ` +
		s.pageLink(res.Outputs["brief.page"]) + "."
	if steps[kept] != want {
		t.Fatalf("the last step = %q, want %q", steps[kept], want)
	}
}

// corkboardID gives the id of the thing Corkboard.
func corkboardID(t *testing.T, about knowledgeapi.AboutResponse) string {
	t.Helper()
	for _, e := range about.Related {
		if e.Label == "Corkboard" {
			return e.Id
		}
	}
	t.Fatal("no thing Corkboard")
	return ""
}

func claimByID(cs []knowledgeapi.Claim, id string) *knowledgeapi.Claim {
	for i := range cs {
		if cs[i].Id == id {
			return &cs[i]
		}
	}
	return nil
}

// Two studies of two repositories with different readers: the study of
// one repository does not end a fact of the study of the other, and a
// thing that both name gets the readers of each study.
func TestLearnStudyOfTwoRepositories(t *testing.T) {
	s := turnSystem(t)
	m := &sectionModel{}
	s.LibrarianModel = m
	ctx := s.AsService(context.Background())
	const starter, kim, zed = "user:op@example.local", "user:kim@example.local", "user:zed@example.local"
	n := time.Now().UnixNano()
	learnRun := func(run, repo, readers, brief string, answers map[string]string) Result {
		t.Helper()
		m.answers = answers
		a := workflowapi.Assignment{Run: run, Step: "learn", Attempt: 1, Owner: starter, Vars: map[string]string{
			"title": "Study of " + repo, "repo": repo, "mode": QuestionMode, "readers": readers, "upstream": "https://git.example.local/team/" + repo + ".git",
			"base_commit": firstCommit, "apprentice.summary": brief, "apprentice.status": "finished"}}
		res, err := s.learn(ctx, a, func(string) {})
		if err != nil || res.Outputs["task.result"] != "learned" {
			t.Fatalf("study of %s: %+v, %v", repo, res, err)
		}
		return res
	}
	sprockets := learnRun(fmt.Sprintf("run_sprockets_%d", n), "sprockets", kim, `## What it is
Sprockets is a shop for bicycle parts.

## Uses
- Sprockets uses Gears for its price lists.
- Sprockets keeps its data in PostgreSQL.
`, map[string]string{
		"what it is": thingItem("Sprockets", "is-a", "", "shop for bicycle parts"),
		"uses":       thingItem("Sprockets", "uses", "Gears", "") + "," + thingItem("Sprockets", "uses", "PostgreSQL", ""),
	}).Outputs["study.entity"]
	// The study of Gears says nothing of Sprockets: the fact "Sprockets
	// uses Gears" is about Gears too, and it is not a fact of this study.
	gearsRes := learnRun(fmt.Sprintf("run_gears_%d", n), "gears", zed, `## What it is
Gears is a price list service.

## Stack
- Gears keeps its prices in PostgreSQL.
`, map[string]string{
		"what it is": thingItem("Gears", "is-a", "", "price list service"),
		"stack":      thingItem("Gears", "uses", "PostgreSQL", ""),
	})
	gears := gearsRes.Outputs["study.entity"]
	if gears == "" || gears == sprockets {
		t.Fatalf("gears outputs = %v", gearsRes.Outputs)
	}
	got, _ := facts(t, s, sprockets)
	if want := []string{"is-a shop for bicycle parts", "uses Gears", "uses PostgreSQL"}; !slices.Equal(got, want) {
		t.Fatalf("facts of sprockets after the study of gears = %q, want %q", got, want)
	}
	all, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: gears, IncludeEnded: ptr(true)})
	if err != nil {
		t.Fatal(err)
	}
	usedBy := 0
	for _, c := range all.Claims {
		if c.Subject == sprockets && c.Relation == "uses" && deref(c.Object) == gears {
			usedBy++
			if c.Status != "current" || c.ValidToMs != nil {
				t.Fatalf("the study of gears ended the fact of the study of sprockets: %+v", c)
			}
		}
	}
	if usedBy != 1 {
		t.Fatalf("facts sprockets uses gears = %d, want 1", usedBy)
	}
	// The thing Gears that the study of Sprockets made is the project of the
	// study of Gears, and PostgreSQL is in both: each has the readers of the
	// two studies.
	var postgres string
	for _, r := range all.Related {
		if r.Label == "PostgreSQL" {
			postgres = r.Id
		}
	}
	if postgres == "" {
		t.Fatalf("gears has no fact with PostgreSQL: %+v", all.Related)
	}
	for _, id := range []string{gears, postgres} {
		e, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: id})
		if err != nil || e.Entity == nil {
			t.Fatalf("get %s: %+v, %v", id, e, err)
		}
		if !slices.Equal(e.Entity.Readers, []string{kim, zed}) || !slices.Equal(e.Entity.Owners, []string{studyOwner}) {
			t.Errorf("%s: owners %q, readers %q; want the readers of the two studies", e.Entity.Label, e.Entity.Owners, e.Entity.Readers)
		}
		for _, who := range []string{kim, zed} {
			if _, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: id, ActFor: ptr(who)}); err != nil {
				t.Errorf("%s cannot read %s: %v", who, e.Entity.Label, err)
			}
		}
	}
	// A reader of one study only does not read the project of the other.
	if _, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: sprockets, ActFor: ptr(zed)}); err == nil {
		t.Error("a reader of the study of gears reads the project sprockets")
	}

	// A second study of Sprockets with no fact of Gears ends its own fact.
	learnRun(fmt.Sprintf("run_sprockets2_%d", n), "sprockets", kim, `## What it is
Sprockets is a shop for bicycle parts.

## Uses
- Sprockets keeps its data in PostgreSQL.
`, map[string]string{
		"what it is": thingItem("Sprockets", "is-a", "", "shop for bicycle parts"),
		"uses":       thingItem("Sprockets", "uses", "PostgreSQL", ""),
	})
	if got, _ := facts(t, s, sprockets); !slices.Equal(got, []string{"is-a shop for bicycle parts", "uses PostgreSQL"}) {
		t.Fatalf("facts of sprockets after its second study = %q", got)
	}
	// The fact of Gears stays: the study of Sprockets does not end it.
	if got, _ := facts(t, s, gears); !slices.Equal(got, []string{"is-a price list service", "uses PostgreSQL"}) {
		t.Fatalf("facts of gears after the second study of sprockets = %q", got)
	}
}
