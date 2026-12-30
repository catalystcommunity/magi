package compose

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// Study is the workflow that learns a repository into the knowledge
// graph. An apprentice reads the repository in an environment and writes
// a project brief; the learn step of Magi turns the brief into records.
// A new installation knows nothing about the projects of its people, and
// the graph otherwise fills only from conversations.
const Study = "study"

// studiesAtOnce is the most studies that run at the same time, of all
// people. A study takes a runner and up to 60 model calls.
const studiesAtOnce = 2

// studyOwner owns the records of a study. Only a study changes them; a
// person reads them when the person is a reader.
const studyOwner = "service:magi"

// studySystem is the system of the external reference of a project.
const studySystem = "repository"

// studyDefinition returns the study workflow. With runners, the
// environment and the apprentice are on the runner of the run. Each
// failure goes to the learn step: it tells the person that the study
// learned nothing.
func studyDefinition(runners bool) workflowapi.Definition {
	task := func(id, queue string, next map[string]string, attempts uint64) workflowapi.Step {
		if runners {
			queue = "runner.${runner}." + id
		}
		return workflowapi.Step{Id: id, Kind: "task", Queue: ptr(queue), Next: next, MaxAttempts: ptr(attempts)}
	}
	return workflowapi.Definition{
		Name:        Study,
		Description: ptr("An apprentice reads a repository in an environment and writes a project brief. Magi keeps what it learned in the knowledge graph."),
		Start:       "prepare",
		Steps: []workflowapi.Step{
			task("prepare", "magi.prepare", map[string]string{"done": "study", "fail": "learn"}, 2),
			task("study", "apprentice", map[string]string{"done": "learn", "blocked": "learn", "fail": "learn"}, 2),
			{Id: "learn", Kind: "task", Queue: ptr("magi.learn"), Next: map[string]string{"done": "cleanup"}, MaxAttempts: ptr(uint64(3))},
			task("cleanup", "magi.cleanup", map[string]string{}, 3),
		},
	}
}

// BriefFile is the file of the project brief of a study, at the root of
// the repository clone. The runner reads it after the study step and gives
// it in study.brief: a final message of a worker is short, and the runner
// keeps only the end of a long one.
const BriefFile = "BRIEF.md"

// studyPrompt is the question of each study. It is in the repository,
// not from the caller: the learn step reads the sections that it names.
const studyPrompt = `Study this repository and write a project brief: what the project is, its parts, and how it is built, tested, and deployed.

Read these first: the README files, the docs directory, the manifests (go.mod, Cargo.toml, package.json, pyproject.toml, Dockerfile, deploy files, Helm charts, CI files), the files with rules for contributors or coding agents (for example CLAUDE.md, AGENTS.md, CONTRIBUTING.md, docs/decisions), and the top-level layout. Read code only when these do not tell you enough. Do not change other files.

Write the brief to the file ` + BriefFile + ` at the root of the repository clone (the work directory). Create the file, or replace it when it is there. The brief is in Markdown, with exactly these sections, in this order, each with a "##" heading:

## What it is
One or two sentences: the purpose of the project and its users.

## Parts
The components (services, libraries, apps, command-line tools), each with what it does.

## Stack
The languages, frameworks, databases, queues, and protocols.

## Build and test
The exact commands to build and to test, one command in each item.

## Deploy
How and where the project is deployed: the method (for example a Helm chart, a container image, CI jobs). Name no host and no address.

## Uses
Other projects and services that the project depends on, by name.

## Design
Notable decisions and rules of the project.

## Files
Where to look for the main areas, as paths relative to the root of the repository.

Rules:
- Each section except "What it is" is a list. Each item starts with "- " and is one short, plain statement about one thing.
- Use the name of the project, not "it", when a statement is about the project.
- Write only what the repository says. Leave a section empty when the repository does not tell it.
- Never write a secret, a token, a password, a key, an IP address, an e-mail address, or a host name of a private network. Write no URL except the address of the repository itself.

When ` + BriefFile + ` is complete, end with a short final message: one sentence that tells that you wrote ` + BriefFile + `. Do not put the brief in the final message.`

// studySections are the sections of a brief, in order, by the lower-case
// text of their heading.
var studySections = []string{"what it is", "parts", "stack", "build and test", "deploy", "uses", "design", "files"}

// brief is a project brief: the statements of each section.
type brief map[string][]string

// briefItem matches an item of a list: "- ", "* ", or "1. ".
var briefItem = regexp.MustCompile(`^\s*(?:[-*+]|\d+[.)])\s+(.+)$`)

// briefBold matches a line that starts with a bold label: "**Parts**",
// "**Parts:**", or "**Parts**: text".
var briefBold = regexp.MustCompile(`^(?:\*\*|__)(.+?)(?:\*\*|__)\s*:?\s*(.*)$`)

// briefSection gives the section of the brief that a heading or a label
// names, or "".
func briefSection(label string) string {
	h := strings.ToLower(strings.TrimSpace(strings.Trim(label, " *_:`")))
	if slices.Contains(studySections, h) {
		return h
	}
	return ""
}

// parseBrief reads the sections of a brief. A heading of any level starts
// a section; a heading that is not a section of the brief ends the section
// before it. Text in "What it is" can be sentences with no list.
//
// The "##" headings of the prompt are the main format. A worker once wrote
// a brief in another format, and the study learned nothing. So a brief with
// no heading of a section also reads a bold heading line ("**Parts**") and
// a list item "Parts: text" as the start of a section. A brief with
// headings does not: there an item of "Files" can start with "Deploy:".
func parseBrief(text string) brief {
	out := brief{}
	cur := ""
	lines := strings.Split(text, "\n")
	headings := slices.ContainsFunc(lines, func(l string) bool {
		t := strings.TrimSpace(l)
		return strings.HasPrefix(t, "#") && briefSection(strings.TrimLeft(t, "#")) != ""
	})
	add := func(s string) {
		if s = cleanStatement(s); cur != "" && s != "" {
			out[cur] = append(out[cur], s)
		}
	}
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			cur = briefSection(strings.TrimLeft(trimmed, "#"))
			continue
		}
		if !headings {
			// A bold line alone is a heading. A bold label with text is a
			// heading only when it names a section.
			if m := briefBold.FindStringSubmatch(trimmed); m != nil && (m[2] == "" || briefSection(m[1]) != "") {
				cur = briefSection(m[1])
				add(m[2])
				continue
			}
			if m := briefItem.FindStringSubmatch(line); m != nil {
				if label, rest, ok := strings.Cut(cleanStatement(m[1]), ":"); ok && briefSection(label) != "" {
					cur = briefSection(label)
					add(rest)
					continue
				}
			}
		}
		if cur == "" || trimmed == "" {
			continue
		}
		item := trimmed
		if m := briefItem.FindStringSubmatch(line); m != nil {
			item = m[1]
		} else if cur != "what it is" {
			// A line of an item that went on: it is part of that item.
			if n := len(out[cur]); n > 0 {
				out[cur][n-1] += " " + cleanStatement(trimmed)
			}
			continue
		}
		add(item)
	}
	return out
}

// cleanStatement removes the marks of Markdown emphasis from a statement.
// Backticks stay: a command in backticks is still the exact command.
func cleanStatement(s string) string {
	return strings.TrimSpace(strings.NewReplacer("**", "", "__", "").Replace(s))
}

// PublicUpstream is the address of an upstream with no user name and no
// password: a token in an HTTPS address of a forge is a secret.
func PublicUpstream(raw string) string {
	raw = strings.TrimSpace(raw)
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		u.User = nil
		return u.String()
	}
	// "git@host:owner/repo.git"
	if at, colon := strings.Index(raw, "@"), strings.Index(raw, ":"); at >= 0 && at < colon {
		return raw[at+1:]
	}
	return raw
}

// upstreamHost is the host name of an upstream address, or "".
func upstreamHost(upstream string) string {
	if u, err := url.Parse(upstream); err == nil && u.Host != "" {
		return strings.ToLower(u.Hostname())
	}
	if host, _, ok := strings.Cut(upstream, ":"); ok && !strings.ContainsAny(host, "/\\") {
		return strings.ToLower(host)
	}
	return ""
}

var (
	ipv4Word = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	// An IPv6 address: eight groups, or groups around "::". "std::fs" is
	// no address: its first group is not hex, or a letter comes before
	// the "::".
	ipv6Word = regexp.MustCompile(`(?i)(?:^|[^\w:])(?:(?:[0-9a-f]{1,4}:){7}[0-9a-f]{1,4}|(?:[0-9a-f]{1,4}(?::[0-9a-f]{1,4})*)?::(?:[0-9a-f]{1,4}(?::[0-9a-f]{1,4})*)?)(?:$|[^\w:])`)
	urlHost  = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://(?:[^/\s@]+@)?([^/\s:?#)\]]+)`)
	// A host name of a private network.
	privateHost = regexp.MustCompile(`(?i)\b((?:[a-z0-9-]+\.)+(?:local|internal|lan|corp|home|intranet|localdomain|private))\b`)
	mailWord    = regexp.MustCompile(`\b[\w.+-]+@[\w-]+(?:\.[\w-]+)+\b`)
	// A word that looks like a secret: the form of a known token, a
	// private key, an assignment to a secret name, or a long word of
	// random letters and digits.
	secretWord = regexp.MustCompile(`(?i)-----BEGIN [A-Z ]*PRIVATE KEY|\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_\w{20,}|glpat-[\w-]{20,}|xox[abprs]-[\w-]{10,}|sk-[\w-]{20,}|AKIA[0-9A-Z]{16}|AIza[\w-]{30,}|eyJ[\w-]{10,}\.[\w-]{10,}\.[\w-]{5,})|\b(?:password|passwd|secret|token|api[_-]?key|access[_-]?key|client[_-]?secret)\s*[:=]\s*\S+`)
	// A path has slashes, so its parts are shorter than a token.
	longRandom = regexp.MustCompile(`[A-Za-z0-9_=-]{32,}`)
	digit      = regexp.MustCompile(`[0-9]`)
	letter     = regexp.MustCompile(`[A-Za-z]`)
)

// unsafeStatement tells why a statement must not go into a record, or "".
// upstream is the host of the repository: its address is the one URL
// that a record can have.
func unsafeStatement(s, upstream string) string {
	if ipv4Word.MatchString(s) || ipv6Word.MatchString(s) {
		return "an IP address"
	}
	for _, m := range urlHost.FindAllStringSubmatch(s, -1) {
		if upstream == "" || !strings.EqualFold(m[1], upstream) {
			return "a URL with a host other than the upstream"
		}
	}
	for _, m := range privateHost.FindAllStringSubmatch(s, -1) {
		if !strings.EqualFold(m[1], upstream) {
			return "a private host name"
		}
	}
	if mailWord.MatchString(s) {
		return "an e-mail address"
	}
	if secretWord.MatchString(s) {
		return "a word that looks like a secret"
	}
	for _, w := range longRandom.FindAllString(s, -1) {
		if digit.MatchString(w) && letter.MatchString(w) {
			return "a word that looks like a secret"
		}
	}
	return ""
}

// safeBrief drops each statement that unsafeStatement refuses. It gives
// one line for each dropped statement, with the reason and no text.
func safeBrief(b brief, upstream string) (brief, []string) {
	out := brief{}
	var dropped []string
	for _, name := range studySections {
		for i, st := range b[name] {
			if why := unsafeStatement(st, upstream); why != "" {
				dropped = append(dropped, fmt.Sprintf("%s, statement %d: %s", name, i+1, why))
				continue
			}
			out[name] = append(out[name], st)
		}
	}
	return out, dropped
}

// StartStudy is the operator call that starts a study. The caller owns
// the run and gets the page of the brief.
func (m *Service) StartStudy(ctx context.Context, req magiapi.StartStudyRequest) (magiapi.Task, error) {
	if err := m.S.isOperator(ctx); err != nil {
		return magiapi.Task{}, err
	}
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.Task{}, err
	}
	run, err := m.S.startStudy(m.S.AsService(ctx), caller.Subject, req.Repo, req.Readers)
	if err != nil {
		return magiapi.Task{}, err
	}
	return task(run), nil
}

// startStudy starts a study of repo owned by owner. readers can read the
// records; the default is the owner. ctx must carry the service token.
func (s *System) startStudy(ctx context.Context, owner, repo string, readers []string) (workflowapi.Run, error) {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return workflowapi.Run{}, rpc.Invalid("a repository is required")
	}
	clean, err := importReaders(readers, owner)
	if err != nil {
		return workflowapi.Run{}, err
	}
	// Only a runner reads the repository: Magi itself has no copy of it.
	runner := ""
	for _, r := range s.fleet.connected() {
		if slices.Contains(r.Repos, repo) && (runner == "" || r.Name == s.Cfg.Runner) {
			runner = r.Name
		}
	}
	if runner == "" {
		return workflowapi.Run{}, rpc.Invalid("no connected runner has the repository %s. The repositories are: %s", repo, s.repoNames())
	}
	running := 0
	for _, st := range []string{"running", "waiting"} {
		res, err := s.Workflow.ListRuns(ctx, workflowapi.ListRunsRequest{Definition: ptr(Study), Status: ptr(st), Limit: ptr(uint64(200))})
		if err != nil {
			return workflowapi.Run{}, err
		}
		running += len(res.Runs)
	}
	if running >= studiesAtOnce {
		return workflowapi.Run{}, rpc.Conflict("%d studies run now, and that is the limit. Start the study when one of them has ended", running)
	}
	// A study gets no secret, as an investigation: its dispatch has no
	// grants.
	d := s.newDispatch(owner, "", "", "")
	d.Grants = nil
	vars := map[string]string{"title": "Study of " + repo, "instructions": studyPrompt, "mode": QuestionMode, "repo": repo, "runner": runner,
		"readers": strings.Join(clean, ","), dispatchVar: d.encode()}
	return s.Workflow.Start(ctx, workflowapi.StartRequest{Definition: Study, Vars: vars, Owner: ptr(owner)})
}

// importReaders checks the readers of the records of an import (a study
// or a document) and removes the copies. The default reader is owner.
func importReaders(readers []string, owner string) ([]string, error) {
	var clean []string
	for _, r := range readers {
		if r = strings.TrimSpace(r); r == "" {
			continue
		}
		kind, name, _ := strings.Cut(r, ":")
		if !slices.Contains([]string{"user", "group", "service"}, kind) || name == "" || strings.ContainsAny(r, " ,\t\n") {
			return nil, rpc.Invalid("the reader %q is not a subject or a group: use user:NAME, group:NAME, or service:NAME", r)
		}
		if !slices.Contains(clean, r) {
			clean = append(clean, r)
		}
	}
	if len(clean) == 0 {
		clean = []string{owner}
	}
	return clean, nil
}

// learn is the step after the apprentice. It keeps the brief as a page of
// the person who started the study and turns it into knowledge records.
// The brief is the file that the runner read (study.brief), else the final
// message of the worker.
func (s *System) learn(ctx context.Context, a workflowapi.Assignment, note func(string)) (Result, error) {
	text := strings.TrimSpace(firstNonEmpty(a.Vars["study.brief"], a.Vars["apprentice.summary"]))
	status := a.Vars["apprentice.status"]
	repo := a.Vars["repo"]
	if text == "" || status == "error" || status == "" {
		why := firstNonEmpty(clip(a.Vars["apprentice.error"], 300), "the environment or the apprentice failed before a brief")
		s.report(ctx, a, "low", "Study failed", "I could not study the repository "+repo+": "+neutralize(why)+". Magi learned nothing from it.")
		return Result{Outcome: "done", Outputs: map[string]string{"task.result": "no-brief"}}, nil
	}
	page, err := s.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: pageMedia, Body: []byte(briefPage(a.Vars, text, status)), Owner: ptr(a.Owner),
		Labels: map[string]string{"kind": "page", "title": clip("Study: "+repo, 200), "persona": firstNonEmpty(a.Vars["persona"], Persona)}})
	if err != nil {
		return Result{}, fmt.Errorf("keep the brief: %w", err)
	}
	out := map[string]string{"brief.page": page.Digest}
	note("The brief is on page " + page.Digest + ".")
	if status != "finished" {
		// A limit or a guard stopped the apprentice: the text is not a
		// whole brief, and a section that it does not have would end the
		// facts of an earlier study.
		out["task.result"] = "partial-brief"
		s.report(ctx, a, "low", "Study stopped", fmt.Sprintf("The apprentice stopped before the brief of %s was done (%s). Magi kept no records. What it found is on this page: %s", repo, status, s.pageLink(page.Digest)))
		return Result{Outcome: "done", Outputs: out}, nil
	}
	b := parseBrief(text)
	if !slices.ContainsFunc(studySections, func(name string) bool { return name != "what it is" && len(b[name]) > 0 }) {
		// A brief in a format that parseBrief does not read gave only the
		// project entity, and the study reported "learned" (2026-12-28).
		out["task.result"] = "no-sections"
		s.report(ctx, a, "low", "Study failed", fmt.Sprintf("The brief of %s has none of the sections that Magi reads (Parts, Stack, Build and test, Deploy, Uses, Design, Files). Magi kept no records. The text of the worker is on this page: %s", repo, s.pageLink(page.Digest)))
		return Result{Outcome: "done", Outputs: out}, nil
	}
	got, err := s.learnBrief(ctx, a, b, page.Digest, note)
	if err != nil {
		return Result{}, err
	}
	out["task.result"] = "learned"
	out["study.entity"], out["study.episode"], out["study.records"] = got.entity, got.episode, fmt.Sprint(got.records())
	s.report(ctx, a, "low", "Study done", fmt.Sprintf("I studied the repository %s at commit %.12s. The knowledge graph has %d new or changed records from it (%s). The brief is on this page: %s",
		repo, a.Vars["base_commit"], got.records(), got.counts(), s.pageLink(page.Digest)))
	return Result{Outcome: "done", Outputs: out}, nil
}

// briefPage is the page of a study: the repository, the commit, and the
// brief text as the apprentice wrote it.
func briefPage(vars map[string]string, text, status string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Study of %s\n\nCommit %s of the default branch.\n\n", vars["repo"], firstNonEmpty(vars["base_commit"], "(not known)"))
	if status != "finished" {
		fmt.Fprintf(&b, "**The apprentice stopped before it was done (%s). This is what it found until then.**\n\n", status)
	}
	b.WriteString(text + "\n")
	return b.String()
}

// learned counts the records of one study.
type learned struct {
	entity, episode                                   string
	entities, added, updated, ended, kept, procedures int
	// droppedProcedures are the procedures that the store refused.
	droppedProcedures int
}

func (l learned) records() int { return l.entities + l.added + l.updated + l.ended + l.procedures }

func (l learned) counts() string {
	out := fmt.Sprintf("%d entities, %d new facts, %d changed facts, %d ended facts, %d procedures; %d facts stay as they were",
		l.entities, l.added, l.updated, l.ended, l.procedures, l.kept)
	if l.droppedProcedures > 0 {
		out += fmt.Sprintf("; %d procedures dropped", l.droppedProcedures)
	}
	return out
}

// projectWords are the subjects of a statement that mean the project.
var projectWords = regexp.MustCompile(`(?i)^(it|this|this project|the project|this repository|the repository|this repo|the repo|this codebase|the codebase)$`)

// learnBrief turns a brief into the records of the project of a.
func (s *System) learnBrief(ctx context.Context, a workflowapi.Assignment, b brief, pageDigest string, note func(string)) (learned, error) {
	ctx = s.AsService(ctx)
	repo, run := a.Vars["repo"], a.Run
	upstream := a.Vars["upstream"]
	readers := strings.Split(a.Vars["readers"], ",")
	if a.Vars["readers"] == "" {
		readers = []string{a.Owner}
	}
	origin := knowledgeOrigin(withKnowledgeOrigin(ctx, map[string]string{"by": "study", "run": run, "repo": repo}))
	b, dropped := safeBrief(b, upstreamHost(upstream))
	for _, d := range dropped {
		note("Dropped " + d + ".")
	}
	locator := firstNonEmpty(upstream, repo) + "@" + a.Vars["base_commit"]
	// The title of the episode, also on the evidence of each record: it
	// tells the facts of the studies of this repository.
	im := newImporter(s, ctx, "Study of "+repo, "study "+run, studyOwner, readers, origin)
	// The key gives the same episode when the step runs again.
	if err := im.begin(knowledgeapi.RecordEpisodeRequest{Key: optional("study:" + run), Participants: []string{a.Owner},
		Refs: []knowledgeapi.Ref{{Kind: "workflow-run", Ref: run}, {Kind: "external", Ref: locator, Title: ptr(studySystem)}, {Kind: "artifact", Ref: pageDigest, Title: ptr("brief")}}}); err != nil {
		return im.got, err
	}
	what := strings.Join(b["what it is"], " ")
	project, err := im.source(knowledgeapi.PutEntityRequest{Kind: "thing", Label: repo, Summary: optional(what),
		Properties: map[string]string{"commit": a.Vars["base_commit"]},
		External:   &knowledgeapi.ExternalRef{System: studySystem, Locator: locator, Context: optional("upstream and commit of the study " + run)}})
	if err != nil {
		return im.got, err
	}
	im.got.entity = project.Id
	about, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: project.Id})
	if err != nil {
		return im.got, fmt.Errorf("read the project: %w", err)
	}
	// The project can be the object of a fact of a study of another
	// repository ("other uses this"), and that study is the authority for
	// it: earlier takes only the facts of the studies of this repository.
	im.earlier(about)
	im.things[foldText(repo)] = project.Id
	// A cut label of one section can have its longer label in another
	// section (mergeCutLabels): all readings come before the first fact.
	read := make([][]noteItem, len(studySections))
	text := []string{repo}
	for i, name := range studySections {
		if len(b[name]) == 0 {
			continue
		}
		items, err := s.studyFacts(ctx, repo, name, b[name])
		if err != nil {
			// A section with no reading would end its facts of an earlier
			// study. The step fails before its first fact, and runs again.
			return im.got, fmt.Errorf("read the section %q: %w", name, err)
		}
		read[i] = items
		text = append(text, b[name]...)
	}
	// A fact must have the project on one side: a later study of the
	// project can then end it.
	mergeCutLabels(read, foldText(strings.Join(text, "\n")), func(it noteItem) bool {
		return strings.EqualFold(it.Subject, repo) || strings.EqualFold(it.Object, repo)
	})
	for i, name := range studySections {
		if len(b[name]) == 0 {
			continue
		}
		note(fmt.Sprintf("Section %q: %d statements, %d facts.", name, len(b[name]), len(read[i])))
		for _, it := range read[i] {
			if err := im.fact(it); err != nil {
				return im.got, err
			}
		}
	}
	if err := im.end("not in the brief of study " + run); err != nil {
		return im.got, err
	}
	for _, p := range []struct{ section, name, goal string }{
		{"build and test", repo + ": build and test", "Build and test the project " + repo + "."},
		{"deploy", repo + ": deploy", "Deploy the project " + repo + "."},
	} {
		if len(b[p.section]) == 0 {
			continue
		}
		req := knowledgeapi.PutProcedureRequest{Name: p.name, Goal: p.goal, Steps: fitSteps(b[p.section], fmt.Sprintf("the section %q of the brief on the page %s", p.section, s.pageLink(pageDigest))),
			Entities: []string{project.Id}}
		if err := im.procedure(req, about.Procedures); err != nil {
			return im.got, err
		}
	}
	got := im.got
	summary := fmt.Sprintf("Magi studied the repository %s (%s) at commit %s in the workflow run %s. %d records: %s.",
		repo, firstNonEmpty(upstream, "no upstream"), firstNonEmpty(a.Vars["base_commit"], "(not known)"), run, got.records(), got.counts())
	return got, im.finish(summary, []string{project.Id})
}

// importer writes the records of one import into the knowledge graph: a
// study of a repository, or a document (document.go). The magi service
// owns the records. The person who asked owns the records of the answer of
// an investigation, except a thing of the magi service (thing). The
// evidence of each new record points to the episode of the import, and the
// title of the episode tells the import. Thus an import changes or ends
// only the facts of earlier imports with the same title and owners, never
// a fact of another import or of a person. Make one importer for each
// import.
type importer struct {
	s               *System
	ctx             context.Context
	title, reason   string
	owners, readers []string
	// actFor is the person who owns the records, or nil for the magi
	// service. The service reads only what it owns or reads: a write of a
	// record of the person and each read of it acts for the person.
	actFor   *string
	origin   *string
	evidence []knowledgeapi.Ref
	// things are the ids of the things of the import, by folded label.
	things map[string]string
	// before are the current facts of earlier imports with the same
	// title, and keep are the facts that this import gives.
	before map[string]knowledgeapi.Claim
	keep   map[string]bool
	got    learned
	// incomplete: the import stopped before its end (document.go).
	incomplete bool
}

// newImporter makes the importer of one import. title is the title of its
// episode, and reason is the reason of each change. owner owns the records:
// studyOwner, or the person who asked for the answer of an investigation.
// ctx must carry the service token.
func newImporter(s *System, ctx context.Context, title, reason, owner string, readers []string, origin *string) *importer {
	im := &importer{s: s, ctx: ctx, title: title, reason: reason, owners: []string{owner}, readers: readers, origin: origin,
		things: map[string]string{}, before: map[string]knowledgeapi.Claim{}, keep: map[string]bool{}}
	if owner != studyOwner {
		im.actFor = &owner
	}
	return im
}

// begin records the episode of the import. It comes first: each new
// record gets evidence that points to it.
func (im *importer) begin(req knowledgeapi.RecordEpisodeRequest) error {
	req.Kind, req.Title, req.Owners, req.Readers, req.ActFor, req.Origin = "import", im.title, im.owners, im.readers, im.actFor, im.origin
	req.StartedMs = ptr(uint64(time.Now().UnixMilli()))
	ep, err := im.s.Knowledge.RecordEpisode(im.ctx, req)
	if err != nil {
		return fmt.Errorf("record the episode: %w", err)
	}
	im.got.episode = ep.Id
	im.evidence = []knowledgeapi.Ref{{Kind: "episode", Ref: ep.Id, Title: &im.title}}
	return nil
}

// link adds the evidence of the episode to the record id. Only an owner of
// the record links it: actFor is im.actFor, or nil for a thing of the
// magi service (thing).
func (im *importer) link(id string, actFor *string) error {
	_, err := im.s.Knowledge.LinkEvidence(im.ctx, knowledgeapi.LinkEvidenceRequest{Subject: id, Ref: im.evidence[0], Stance: ptr("supports"), ActFor: actFor, Origin: im.origin})
	return err
}

// source puts the entity that the import is about: the project of a
// study, or a document. put-entity keeps the fields of an entity that was
// there. The newest import is the authority for the summary and the
// properties.
func (im *importer) source(req knowledgeapi.PutEntityRequest) (knowledgeapi.Entity, error) {
	req.Owners, req.Readers, req.ActFor, req.Origin = im.owners, im.readers, im.actFor, im.origin
	e, err := im.s.Knowledge.PutEntity(im.ctx, req)
	if err != nil {
		return e, fmt.Errorf("put %s: %w", req.Label, err)
	}
	set := map[string]string{}
	if what := deref(req.Summary); what != "" && e.Summary != what {
		set["summary"] = what
	}
	for k, v := range req.Properties {
		if e.Properties[k] != v {
			set["property."+k] = v
		}
	}
	if len(set) > 0 {
		if _, err := im.s.Knowledge.Change(im.ctx, knowledgeapi.ChangeRequest{Id: e.Id, Operation: "fix", Set: set, Reason: optional(im.reason), ActFor: im.actFor,
			Origin: im.origin}); err != nil {
			return e, fmt.Errorf("fix %s: %w", req.Label, err)
		}
	}
	if !deref(e.Unchanged) {
		im.got.entities++
		if err := im.link(e.Id, im.actFor); err != nil {
			return e, fmt.Errorf("link %s to the episode: %w", req.Label, err)
		}
	}
	return e, nil
}

// earlier adds the facts of about that an earlier import with the same
// title made: the oldest evidence of the fact points to the episode of
// such an import. The records of a person have other owners.
func (im *importer) earlier(about knowledgeapi.AboutResponse) {
	first := map[string]knowledgeapi.Ref{}
	for _, ev := range about.Evidence {
		if _, ok := first[ev.Subject]; !ok {
			first[ev.Subject] = ev.Ref
		}
	}
	for _, c := range about.Claims {
		made, ok := first[c.Id]
		if c.Status == "current" && slices.Equal(c.Owners, im.owners) && ok && made.Kind == "episode" && deref(made.Title) == im.title {
			im.before[c.Id] = c
		}
	}
}

// thing gives the id of the thing with the label. put-entity adds the
// readers of the request to the readers of an entity that is there, and
// removes none. Thus a thing that an import with other readers made (and
// the project of an earlier study) gets the readers of this import too.
//
// put-entity finds a thing only with the same owners. When an answer of an
// investigation (owned by the person) names a thing of the magi service
// (of a study or of a document import), the answer uses that thing: a copy
// of the person would split the facts of the thing, and the next study
// would not find it. The thing keeps its owner, studyOwner, and it gets the
// readers of the answer, as when the magi service owned the answers too.
// The facts of the answer about it are of the person. Only a thing that no
// import of the magi service made is of the person.
func (im *importer) thing(label string) (string, error) {
	if id, ok := im.things[foldText(label)]; ok {
		return id, nil
	}
	owners, actFor := im.owners, im.actFor
	if im.actFor != nil {
		shared, err := im.serviceThing(label)
		if err != nil {
			return "", err
		}
		if shared {
			owners, actFor = []string{studyOwner}, nil
		}
	}
	e, err := im.s.Knowledge.PutEntity(im.ctx, knowledgeapi.PutEntityRequest{Kind: "thing", Label: label, Owners: owners, Readers: im.readers, ActFor: actFor, Origin: im.origin})
	if err != nil {
		return "", fmt.Errorf("put %q: %w", label, err)
	}
	if !deref(e.Unchanged) {
		im.got.entities++
		if err := im.link(e.Id, actFor); err != nil {
			return "", err
		}
	}
	im.things[foldText(label)] = e.Id
	return e.Id, nil
}

// serviceThing tells if a trusted entity of the magi service has the
// label or the alias, as put-entity finds it. The search is of the
// service: the person can be a reader of no record of the study yet.
func (im *importer) serviceThing(label string) (bool, error) {
	res, err := im.s.Knowledge.Search(im.ctx, knowledgeapi.SearchRequest{Text: &label, Types: []string{"entity"}, Limit: ptr(uint64(100))})
	if err != nil {
		return false, fmt.Errorf("look for %q: %w", label, err)
	}
	return slices.ContainsFunc(res.Entities, func(e knowledgeapi.Entity) bool {
		return slices.Equal(e.Owners, []string{studyOwner}) && trusted(e.Trust) && (strings.EqualFold(e.Label, label) || slicesContainsFold(e.Aliases, label))
	}), nil
}

// fact records one item of the thing notes. A fact that an earlier import
// made stays the same record.
func (im *importer) fact(it noteItem) error {
	subject, err := im.thing(it.Subject)
	if err != nil {
		return err
	}
	req := knowledgeapi.AssertClaimRequest{Subject: subject, Relation: it.Relation, Evidence: im.evidence, Owners: im.owners, Readers: im.readers, ActFor: im.actFor,
		Origin: im.origin}
	if it.Object != "" {
		obj, err := im.thing(it.Object)
		if err != nil {
			return err
		}
		req.Object = &obj
	} else {
		req.Value = &it.Value
	}
	// A relation with one value: a new value is a change of the fact of an
	// earlier import.
	if !it.Also {
		if old, ok := singleFact(im.before, im.keep, subject, it.Relation); ok && !sameFact(old, req) {
			set := map[string]string{"value": deref(req.Value)}
			if req.Object != nil {
				set = map[string]string{"object": *req.Object}
			}
			res, err := im.s.Knowledge.Change(im.ctx, knowledgeapi.ChangeRequest{Id: old.Id, Operation: "update", Set: set, Reason: optional(im.reason), ActFor: im.actFor,
				Origin: im.origin})
			if err != nil {
				return fmt.Errorf("update %s: %w", old.Id, err)
			}
			if res.Claim != nil {
				im.keep[res.Claim.Id] = true
				if err := im.link(res.Claim.Id, im.actFor); err != nil {
					return err
				}
			}
			im.keep[old.Id] = true
			im.got.updated++
			return nil
		}
	}
	c, err := im.s.Knowledge.AssertClaim(im.ctx, req)
	if err != nil {
		return fmt.Errorf("assert %s %s: %w", it.Subject, it.Relation, err)
	}
	if _, was := im.before[c.Id]; was || im.keep[c.Id] {
		if was && !im.keep[c.Id] {
			im.got.kept++
		}
	} else {
		im.got.added++
	}
	im.keep[c.Id] = true
	return nil
}

// end ends each fact of an earlier import that this import does not give:
// it stopped being true, and it stays as a past fact. The knowledge
// primitive has no operation "end" (only fix, update, retract): an end is a
// fix of valid_to_ms, as the "end" of the note taker (changeRecord).
func (im *importer) end(reason string) error {
	now := fmt.Sprint(time.Now().UnixMilli())
	for id := range im.before {
		if im.keep[id] {
			continue
		}
		if _, err := im.s.Knowledge.Change(im.ctx, knowledgeapi.ChangeRequest{Id: id, Operation: "fix", Set: map[string]string{"valid_to_ms": now},
			Reason: optional(reason), ActFor: im.actFor, Origin: im.origin}); err != nil {
			return fmt.Errorf("end %s: %w", id, err)
		}
		im.got.ended++
	}
	return nil
}

// procedureSteps is the most bytes of the steps of a procedure. The
// knowledge server checks steps as a required text, and a required text has
// at most maxText (4096) bytes (primitives/knowledge/server/server.go). On
// 2026-12-28 a note of 239 lines failed with "rpc 400: steps is too long".
const procedureSteps = 4096

// fitSteps gives the statements as the steps of a procedure, one list item
// for each statement, in at most procedureSteps bytes. When all of them do
// not fit, it keeps whole statements in order while they fit, and the last
// step tells how many steps it left out and that rest has all of them. It
// never cuts a statement: a cut command does a different thing.
func fitSteps(statements []string, rest string) string {
	all := "- " + strings.Join(statements, "\n- ")
	if len(all) <= procedureSteps {
		return all
	}
	note := func(left int) string {
		return fmt.Sprintf("- %d more steps are not here: the knowledge store keeps at most %d bytes of steps. Read all the steps in %s.", left, procedureSteps, rest)
	}
	var b strings.Builder
	kept := 0
	for _, st := range statements {
		// A shorter count of the steps that are left gives a shorter note:
		// the note after one more step is at most this long.
		if b.Len()+len("- "+st+"\n")+len(note(len(statements)-kept-1)) > procedureSteps {
			break
		}
		b.WriteString("- " + st + "\n")
		kept++
	}
	return b.String() + note(len(statements)-kept)
}

// procedure puts the next revision of a procedure when its steps are not
// those of the procedure with the same name in have. A procedure that the
// store refuses does not stop the import: the facts of the import stay,
// and the counts tell the dropped procedure.
func (im *importer) procedure(req knowledgeapi.PutProcedureRequest, have []knowledgeapi.Procedure) error {
	for _, p := range have {
		if p.Name == req.Name && slices.Equal(p.Owners, im.owners) && p.Steps == req.Steps {
			return nil
		}
	}
	req.Owners, req.Readers, req.ActFor, req.Origin, req.Reason = im.owners, im.readers, im.actFor, im.origin, optional(im.reason)
	proc, err := im.s.Knowledge.PutProcedure(im.ctx, req)
	if err != nil {
		// An import out of time is not a refused procedure: the import fails.
		if im.ctx.Err() != nil {
			return fmt.Errorf("put the procedure %q: %w", req.Name, err)
		}
		im.s.Log.Warn("drop a procedure of an import", "episode", im.got.episode, "procedure", req.Name, "err", err)
		im.got.droppedProcedures++
		return nil
	}
	if err := im.link(proc.Id, im.actFor); err != nil {
		return err
	}
	im.got.procedures++
	return nil
}

// episodeEntities is the most entities of one record-episode request (the
// knowledge server refuses a longer list). The episode of a long document
// names more things: record-episode adds the entities of each request.
const episodeEntities = 256

// finish completes the episode with its summary and the entities of the
// import. The outcome tells an incomplete import.
func (im *importer) finish(summary string, entities []string) error {
	outcome := fmt.Sprintf("%d records", im.got.records())
	if im.incomplete {
		outcome = "incomplete, " + outcome
	}
	req := knowledgeapi.RecordEpisodeRequest{Id: &im.got.episode, Kind: "import", Title: im.title, Summary: &summary,
		EndedMs: ptr(uint64(time.Now().UnixMilli())), Outcome: &outcome, ActFor: im.actFor, Origin: im.origin}
	for first := true; first || len(entities) > 0; first = false {
		n := min(episodeEntities, len(entities))
		req.Entities, entities = entities[:n], entities[n:]
		if _, err := im.s.Knowledge.RecordEpisode(im.ctx, req); err != nil {
			return fmt.Errorf("complete the episode: %w", err)
		}
	}
	return nil
}

// singleFact gives the current fact of an earlier study with subject and
// relation that this study did not keep yet.
func singleFact(before map[string]knowledgeapi.Claim, keep map[string]bool, subject, relation string) (knowledgeapi.Claim, bool) {
	for _, c := range before {
		if c.Subject == subject && c.Relation == relation && !keep[c.Id] {
			return c, true
		}
	}
	return knowledgeapi.Claim{}, false
}

// sameFact tells if the claim says what the request says.
func sameFact(c knowledgeapi.Claim, r knowledgeapi.AssertClaimRequest) bool {
	if r.Object != nil {
		return deref(c.Object) == *r.Object
	}
	return c.Object == nil && strings.EqualFold(deref(c.Value), deref(r.Value))
}

// studyFacts reads one section of a brief with the thing notes
// (thingnotes.go). The conversation path reads only a message of 12
// words or more with two names, and uses the items only when 3 or more
// stay; a section of a brief is about the project, also when it is short.
// The other checks of the thing notes apply. learnBrief keeps only the
// facts with the project on one side, after mergeCutLabels.
func (s *System) studyFacts(ctx context.Context, project, section string, statements []string) ([]noteItem, error) {
	text := fmt.Sprintf("Notes about the project %s, section %q. A statement with no other subject is about %s.\n- %s",
		project, section, project, strings.Join(statements, "\n- "))
	raw, err := s.importThingNotes(ctx, text)
	if err != nil {
		return nil, err
	}
	for i := range raw {
		if projectWords.MatchString(strings.TrimSpace(raw[i].Subject)) {
			raw[i].Subject = project
		}
	}
	return guardThingNotes(raw, text), nil
}
