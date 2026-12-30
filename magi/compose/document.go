package compose

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// maxDocument is the most bytes of the text of learn-document. A note of
// a person is a few pages; a longer text is a whole manual or a dump, and
// each of its sections is a model call.
const maxDocument = 200 << 10

// documentSummary is the most characters of the summary of a document:
// a summary tells what the document is about, and the store keeps no long
// text in it.
const documentSummary = 1000

// documentSystem is the system of the external reference of a document:
// the locator is its source.
const documentSystem = "document"

// DocumentImport is the workflow that learns a document. Its one step is
// in Magi. Each section of a document is a model call, and the gateway
// ends a request after 120 s: on 2026-12-28, 3 of 107 notes failed with
// "rpc 504" in the call, and each left a part of its import.
const DocumentImport = "document-import"

// documentImportDefinition returns the workflow of an import. A failed
// import does not run again: its episode tells that it is incomplete, and
// the person sends the document again. A step that Magi gives back when
// it stops runs again (a lost attempt is not an attempt).
func documentImportDefinition() workflowapi.Definition {
	return workflowapi.Definition{
		Name:        DocumentImport,
		Description: ptr("Magi reads a document and keeps what it learned in the knowledge graph."),
		Start:       "import",
		Steps: []workflowapi.Step{
			{Id: "import", Kind: "task", Queue: ptr("magi.document"), Next: map[string]string{}, MaxAttempts: ptr(uint64(1))},
		},
	}
}

// documentImportFor is the most time of one import (a test makes it
// short). The model calls of 200 KB of notes take less.
var documentImportFor = 30 * time.Minute

// documentReads is the most model calls of the thing notes at one time
// for one document. The attribute "parallel" of the thing-notes model in
// the catalog can make it smaller.
const documentReads = 3

// LearnDocument is the operator call that learns a document into the
// knowledge graph, the same way as a study learns a repository. The
// caller is the default reader. The call checks the request and starts
// the import; it does not wait for the model calls.
func (m *Service) LearnDocument(ctx context.Context, req magiapi.LearnDocumentRequest) (magiapi.DocumentImport, error) {
	if err := m.S.isOperator(ctx); err != nil {
		return magiapi.DocumentImport{}, err
	}
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.DocumentImport{}, err
	}
	run, err := m.S.startDocumentImport(m.S.AsService(ctx), caller.Subject, req, "")
	if err != nil {
		return magiapi.DocumentImport{}, err
	}
	return documentImport(run), nil
}

// GetDocumentImport is the operator call that tells the state of an
// import of the caller.
func (m *Service) GetDocumentImport(ctx context.Context, req magiapi.GetDocumentImportRequest) (magiapi.DocumentImport, error) {
	if err := m.S.isOperator(ctx); err != nil {
		return magiapi.DocumentImport{}, err
	}
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.DocumentImport{}, err
	}
	run, err := m.S.Workflow.GetRun(m.S.AsService(ctx), workflowapi.GetRunRequest{Id: req.Id})
	if rpc.CodeOf(err) == 404 || (err == nil && (run.Definition != DocumentImport || run.Owner != caller.Subject)) {
		return magiapi.DocumentImport{}, rpc.NotFound("no import %s", req.Id)
	}
	if err != nil {
		return magiapi.DocumentImport{}, err
	}
	return documentImport(run), nil
}

// documentImport is the state of the run of an import.
func documentImport(r workflowapi.Run) magiapi.DocumentImport {
	out := magiapi.DocumentImport{Id: r.Id, Title: r.Vars["document.title"], Source: r.Vars["source"], Status: "running", Error: r.Error,
		CreatedMs: r.CreatedMs, UpdatedMs: r.UpdatedMs}
	switch r.Status {
	case "succeeded":
		out.Status = "done"
		var res magiapi.LearnDocumentResponse
		if err := json.Unmarshal([]byte(r.Vars["document.result"]), &res); err == nil {
			out.Result = &res
		}
	case "failed", "cancelled":
		out.Status = r.Status
	}
	return out
}

// startDocumentImport checks the request and starts the import as a run
// of caller. ctx must carry the service token. investigation is the run of
// the investigation whose answer is the document, or "".
func (s *System) startDocumentImport(ctx context.Context, caller string, req magiapi.LearnDocumentRequest, investigation string) (workflowapi.Run, error) {
	title, source, readers, err := checkDocument(req, caller)
	if err != nil {
		return workflowapi.Run{}, err
	}
	// The text is an artifact of the caller: the workflow service writes
	// the vars of a run again at each step, and a text has up to 200 KB.
	text, err := s.Artifacts.Put(ctx, artifactsapi.PutRequest{MediaType: "text/markdown", Body: []byte(req.Text), Owner: ptr(caller),
		Labels: map[string]string{"kind": "document", "source": clip(source, 200)}})
	if err != nil {
		return workflowapi.Run{}, fmt.Errorf("keep the text: %w", err)
	}
	// An import needs no secret, as a study.
	d := s.newDispatch(caller, "", "", "")
	d.Grants = nil
	vars := map[string]string{"title": "Import of " + source, "document.title": title, "source": source, "readers": strings.Join(readers, ","),
		"document.text": text.Digest, dispatchVar: d.encode()}
	var key *string
	if investigation != "" {
		// The answer step can run again: the key gives the same import.
		vars["investigation"], key = investigation, ptr("answer:"+investigation)
	}
	return s.Workflow.Start(ctx, workflowapi.StartRequest{Definition: DocumentImport, Vars: vars, Owner: ptr(caller), Key: key})
}

// importDocument is the step of an import. Its context is that of the
// worker, not that of the call of learn-document.
func (s *System) importDocument(ctx context.Context, a workflowapi.Assignment, _ func(string)) (Result, error) {
	text, err := s.Artifacts.Get(ctx, artifactsapi.GetRequest{Digest: a.Vars["document.text"]})
	if err != nil {
		return Result{}, fmt.Errorf("read the text of the document: %w", err)
	}
	var refs []knowledgeapi.Ref
	if run := a.Vars["investigation"]; run != "" {
		refs = append(refs, knowledgeapi.Ref{Kind: "workflow-run", Ref: run})
	}
	res, err := s.learnDocument(ctx, a.Owner, magiapi.LearnDocumentRequest{Title: a.Vars["document.title"], Text: string(text.Body),
		Source: a.Vars["source"], Readers: strings.Split(a.Vars["readers"], ",")}, refs...)
	if err != nil {
		return Result{}, err
	}
	b, err := json.Marshal(res)
	if err != nil {
		return Result{}, err
	}
	return Result{Outcome: "done", Outputs: map[string]string{"task.result": "learned", "document.result": string(b)}}, nil
}

// docSection is a part of a document from one Markdown heading to the
// next: its statements, and how many of them are list items and commands.
type docSection struct {
	heading         string
	statements      []string
	items, commands int
}

// markdownHeading is a line of a heading: one to six "#" and a space.
var markdownHeading = regexp.MustCompile(`^#{1,6}(?:\s|$)`)

// commandItem is an item that is a command: the whole item in backticks,
// or a shell prompt.
var commandItem = regexp.MustCompile("^(?:`[^`]+`|\\$\\s+\\S.*)$")

// parseDocument splits a Markdown document into sections at its headings.
// Each list item is one statement, and each sentence of a paragraph is
// one statement. Each line of a code block is a command. A line that goes
// on after an item is part of that item. summary are the statements of
// the first paragraph.
func parseDocument(text string) (sections []docSection, summary []string) {
	cur := docSection{}
	var para []string
	first := true
	endParagraph := func() {
		if len(para) == 0 {
			return
		}
		sents := sentences(strings.Join(para, " "))
		cur.statements = append(cur.statements, sents...)
		if first {
			summary, first = sents, false
		}
		para = nil
	}
	endSection := func() {
		endParagraph()
		if cur.heading != "" || len(cur.statements) > 0 {
			sections = append(sections, cur)
		}
	}
	fence, inItem := "", false
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if fence != "" {
			if strings.HasPrefix(trimmed, fence) {
				fence = ""
			} else if trimmed != "" {
				cur.statements = append(cur.statements, "`"+trimmed+"`")
				cur.items++
				cur.commands++
			}
			continue
		}
		switch {
		case strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~"):
			endParagraph()
			fence, inItem = trimmed[:3], false
		case markdownHeading.MatchString(trimmed):
			endSection()
			cur = docSection{heading: cleanStatement(strings.TrimSpace(strings.Trim(strings.TrimLeft(trimmed, "#"), " *:")))}
			inItem = false
		case trimmed == "":
			endParagraph()
			inItem = false
		default:
			if m := briefItem.FindStringSubmatch(line); m != nil {
				endParagraph()
				if item := cleanStatement(m[1]); item != "" {
					cur.statements = append(cur.statements, item)
					cur.items++
					if commandItem.MatchString(item) {
						cur.commands++
					}
					inItem = true
				}
				continue
			}
			if inItem && len(cur.statements) > 0 {
				cur.statements[len(cur.statements)-1] += " " + cleanStatement(trimmed)
				continue
			}
			para = append(para, cleanStatement(trimmed))
		}
	}
	endSection()
	return sections, summary
}

// sentences splits a paragraph into its sentences: an end mark and a
// space, and then a capital letter, a digit, or a backtick. "Version 1.4"
// and "e.g. the shed" stay one sentence.
func sentences(p string) []string {
	var out []string
	rs := []rune(p)
	start := 0
	for i := 0; i+2 < len(rs); i++ {
		if strings.ContainsRune(".!?", rs[i]) && unicode.IsSpace(rs[i+1]) && (unicode.IsUpper(rs[i+2]) || unicode.IsDigit(rs[i+2]) || rs[i+2] == '`') {
			if s := strings.TrimSpace(string(rs[start : i+1])); s != "" {
				out = append(out, s)
			}
			start = i + 2
		}
	}
	if s := strings.TrimSpace(string(rs[start:])); s != "" {
		out = append(out, s)
	}
	return out
}

// procedureHeading is a heading of a section that tells how to do a thing.
var procedureHeading = regexp.MustCompile(`(?i)^(how to|run|deploy|build|install|set up|fix|release)\b`)

// procedure tells if the section is a procedure: its heading tells how to
// do a thing, or most of its items are commands.
func (d docSection) procedure() bool {
	return len(d.statements) > 0 && (procedureHeading.MatchString(d.heading) || 2*d.commands > d.items)
}

// checkDocument checks a request of learn-document. It gives the title and
// the source with no spaces around them, and the readers.
func checkDocument(req magiapi.LearnDocumentRequest, caller string) (title, source string, readers []string, err error) {
	title, source = strings.TrimSpace(req.Title), strings.TrimSpace(req.Source)
	switch {
	case title == "":
		return "", "", nil, rpc.Invalid("a title is required")
	case source == "":
		return "", "", nil, rpc.Invalid("a source is required")
	case strings.TrimSpace(req.Text) == "":
		return "", "", nil, rpc.Invalid("the document has no text")
	case len(req.Text) > maxDocument:
		return "", "", nil, rpc.Invalid("the document has %d bytes, and the limit is %d (200 KB)", len(req.Text), maxDocument)
	}
	// The title is the label of an entity and is in the text of each
	// section: the safety checks apply to it as to a statement.
	if why := unsafeStatement(title, ""); why != "" {
		return "", "", nil, rpc.Invalid("the title has %s", why)
	}
	readers, err = importReaders(req.Readers, caller)
	if err != nil {
		return "", "", nil, err
	}
	return title, source, readers, nil
}

// learnDocument turns a document into knowledge records (docs/knowledge.md,
// "Documents"). ctx must carry the service token. caller is the default
// reader. An import that fails after its episode completes the episode
// with the reason and the things until then: the next import of the
// source finds their facts there. refs are more references of the episode,
// for example the investigation run of an answer (importDocument). The
// person who asked owns the records of an answer, and the magi service
// owns the records of each other document.
func (s *System) learnDocument(ctx context.Context, caller string, req magiapi.LearnDocumentRequest, refs ...knowledgeapi.Ref) (out magiapi.LearnDocumentResponse, err error) {
	title, source, readers, err := checkDocument(req, caller)
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeoutCause(ctx, documentImportFor, fmt.Errorf("the import took more than %s, the limit of one import", documentImportFor))
	defer cancel()
	var im *importer
	// touched are the entities of the import, each one time.
	var touched []string
	dropped := 0
	defer func() {
		if err == nil {
			return
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = context.Cause(ctx)
		}
		if im == nil || im.got.episode == "" {
			return
		}
		// The time of the import can be over: the record of its end gets
		// its own time.
		fctx, done := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer done()
		im.ctx, im.incomplete = fctx, true
		got := im.got
		text := fmt.Sprintf("The import of the document %q (%s) for %s is incomplete: %s. %d records until then: %s; %d statements dropped. Import the document again: the new import replaces the facts of this source.",
			title, source, caller, clip(neutralize(err.Error()), 300), got.records(), got.counts(), dropped)
		if ferr := im.finish(text, touched); ferr != nil {
			s.Log.Warn("complete the episode of an incomplete import", "episode", got.episode, "err", ferr)
		}
	}()
	sections, first := parseDocument(req.Text)
	// A document has no upstream: each URL is dropped. A heading that the
	// checks refuse is dropped too, and its statements stay.
	safe := func(sts []string) []string {
		var keep []string
		for _, st := range sts {
			if unsafeStatement(st, "") != "" {
				dropped++
				continue
			}
			keep = append(keep, st)
		}
		return keep
	}
	all := []string{title}
	for i := range sections {
		if sections[i].heading != "" && unsafeStatement(sections[i].heading, "") != "" {
			dropped++
			sections[i].heading = ""
		}
		sections[i].statements = safe(sections[i].statements)
		all = append(all, sections[i].heading)
		all = append(all, sections[i].statements...)
	}
	// The statements of the first paragraph are in a section too, and the
	// loop above counted each refused one.
	summary := slices.DeleteFunc(first, func(st string) bool { return unsafeStatement(st, "") != "" })
	if len(summary) == 0 {
		for _, d := range sections {
			summary = append(summary, d.statements...)
		}
		summary = summary[:min(3, len(summary))]
	}
	named := foldText(strings.Join(all, "\n"))

	origin := knowledgeOrigin(withKnowledgeOrigin(ctx, map[string]string{"tool": "learn-document", "by": caller, "source": source}))
	// Only an owner fixes or retracts a record, and a reader only disputes
	// it (owner decision of 2026-12-30). A wrong answer of an investigation
	// is for the person who asked to fix: the person owns its records.
	owner := studyOwner
	if slices.ContainsFunc(refs, func(r knowledgeapi.Ref) bool { return r.Kind == "workflow-run" }) {
		owner = caller
	}
	im = newImporter(s, ctx, "Import of "+source, "import of "+source, owner, readers, origin)
	label, err := s.documentLabel(ctx, title, source, im.owners, im.actFor)
	if err != nil {
		return out, err
	}
	if err := im.begin(knowledgeapi.RecordEpisodeRequest{Participants: []string{caller},
		Refs: append([]knowledgeapi.Ref{{Kind: "external", Ref: source, Title: ptr(documentSystem)}}, refs...)}); err != nil {
		return out, err
	}
	doc, err := im.source(knowledgeapi.PutEntityRequest{Kind: "document", Label: label, Summary: optional(clipText(strings.Join(summary, " "), documentSummary)),
		External: &knowledgeapi.ExternalRef{System: documentSystem, Locator: source}})
	if err != nil {
		return out, err
	}
	// The source names the document: a new title of the same source is a
	// fix of the label.
	if doc.Label != label {
		if _, err := s.Knowledge.Change(ctx, knowledgeapi.ChangeRequest{Id: doc.Id, Operation: "fix", Set: map[string]string{"label": label},
			Reason: optional(im.reason), ActFor: im.actFor, Origin: origin}); err != nil {
			return out, fmt.Errorf("fix the title: %w", err)
		}
	}
	about, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: doc.Id, ActFor: im.actFor})
	if err != nil {
		return out, fmt.Errorf("read the document: %w", err)
	}
	// The facts of an earlier import of the source are on the things of
	// its episode, not on the document.
	entities := []string{doc.Id}
	for _, ep := range about.Episodes {
		if ep.Title == im.title {
			entities = append(entities, ep.Entities...)
		}
	}
	seen := map[string]bool{}
	for _, id := range entities {
		if seen[id] {
			continue
		}
		seen[id] = true
		a, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: id, ActFor: im.actFor})
		if rpc.CodeOf(err) == 404 {
			// The thing was merged or retracted after the earlier import.
			continue
		}
		if err != nil {
			return out, fmt.Errorf("read %s: %w", id, err)
		}
		im.earlier(a)
	}

	touched = []string{doc.Id}
	had := map[string]bool{doc.Id: true}
	type procedure struct {
		section docSection
		things  []string
	}
	var procs []procedure
	reads := s.readSections(ctx, title, sections)
	// A cut label of one section can have its longer label in another
	// section: all readings come before the first fact. The facts of the
	// sections before a failed one are recorded, as before.
	read := make([][]noteItem, len(sections))
	var readErr error
	failed := len(sections)
	for i, d := range sections {
		if len(d.statements) == 0 {
			continue
		}
		r := <-reads[i]
		if r.err != nil {
			// A section with no reading would end its facts of an earlier
			// import. The import fails before a fact ends.
			readErr, failed = fmt.Errorf("read the section %q: %w", firstNonEmpty(d.heading, title), r.err), i
			break
		}
		read[i] = r.items
	}
	// A fact must name a thing of the document on one side: its subject,
	// or an object that is a thing.
	mergeCutLabels(read, named, func(it noteItem) bool {
		return documentNames(named, it.Subject) || (it.Object != "" && documentNames(named, it.Object))
	})
	for i, d := range sections {
		if i == failed {
			return out, readErr
		}
		if len(d.statements) == 0 {
			continue
		}
		var things []string
		for _, it := range read[i] {
			if err := im.fact(it); err != nil {
				return out, err
			}
			for _, side := range []string{it.Subject, it.Object} {
				if id, ok := im.things[foldText(side)]; side != "" && ok {
					things = append(things, id)
					if !had[id] {
						touched, had[id] = append(touched, id), true
					}
				}
			}
		}
		if d.procedure() {
			procs = append(procs, procedure{d, things})
		}
	}
	if err := im.end("not in the text of the import of " + source); err != nil {
		return out, err
	}
	for _, p := range procs {
		name := label + ": " + firstNonEmpty(p.section.heading, title)
		steps := fitSteps(p.section.statements, fmt.Sprintf("the section %q of the document %q (%s)", firstNonEmpty(p.section.heading, title), title, source))
		req := knowledgeapi.PutProcedureRequest{Name: name, Goal: firstNonEmpty(p.section.heading, title), Steps: steps,
			Entities: append([]string{doc.Id}, p.things...)}
		if err := im.procedure(req, about.Procedures); err != nil {
			return out, err
		}
	}
	got := im.got
	text := fmt.Sprintf("Magi learned the document %q (%s) for %s. %d records: %s; %d statements dropped.", title, source, caller, got.records(), got.counts(), dropped)
	// The episode names the things of the import: the next import of the
	// source finds their facts there.
	if err := im.finish(text, touched); err != nil {
		return out, err
	}
	return magiapi.LearnDocumentResponse{Document: doc.Id, Episode: got.episode, Entities: uint64(got.entities), Facts: uint64(got.added),
		Changed: uint64(got.updated), Ended: uint64(got.ended), Procedures: uint64(got.procedures), Dropped: uint64(dropped),
		DroppedProcedures: uint64(got.droppedProcedures)}, nil
}

// documentLabel gives the label of the entity of a document. When no
// entity has the external reference of the source, put-entity takes an
// entity of the same owners with the same label or alias: a second
// document with the same title would be that document, and a thing with
// the name of the title would become a document. Then the label has the
// source too. owners are the owners of the import, and actFor is the
// person who owns it, or nil. The answer of an investigation is of the
// person: put-entity takes no entity of a study for it. But a thing of a
// study with the title also gives the label with the source: else the
// readers see two entities with one name.
func (s *System) documentLabel(ctx context.Context, title, source string, owners []string, actFor *string) (string, error) {
	for _, who := range slices.Compact([]*string{nil, actFor}) {
		res, err := s.Knowledge.Search(ctx, knowledgeapi.SearchRequest{Text: &title, Types: []string{"entity"}, Limit: ptr(uint64(100)), ActFor: who})
		if err != nil {
			return "", fmt.Errorf("look for the title: %w", err)
		}
		for _, e := range res.Entities {
			ours := e.External != nil && e.External.System == documentSystem && e.External.Locator == source
			if ours || !(slices.Equal(e.Owners, []string{studyOwner}) || slices.Equal(e.Owners, owners)) || !trusted(e.Trust) {
				continue
			}
			if strings.EqualFold(e.Label, title) || slicesContainsFold(e.Aliases, title) {
				return title + " (" + source + ")", nil
			}
		}
	}
	return title, nil
}

// documentFacts reads one section of a document with the thing notes, as
// studyFacts reads a section of a brief. The text names the document and
// the section. learnDocument keeps only the facts that name a thing of the
// document, after mergeCutLabels.
func (s *System) documentFacts(ctx context.Context, title, heading string, statements []string) ([]noteItem, error) {
	text := fmt.Sprintf("Notes of the document %q, section %q.\n- %s", title, firstNonEmpty(heading, title), strings.Join(statements, "\n- "))
	raw, err := s.importThingNotes(ctx, text)
	if err != nil {
		return nil, err
	}
	return guardThingNotes(raw, text), nil
}

// sectionRead is the reading of one section by the thing notes.
type sectionRead struct {
	items []noteItem
	err   error
}

// readSections reads the sections that have statements with the thing
// notes, in order, with at most documentReadsAtOnce calls at one time. The
// reading of section i comes on reads[i]. The caller ends ctx when it
// stops before the end: the calls that remain then fail at once.
func (s *System) readSections(ctx context.Context, title string, sections []docSection) (reads []chan sectionRead) {
	for range sections {
		reads = append(reads, make(chan sectionRead, 1))
	}
	slots := make(chan struct{}, s.documentReadsAtOnce(ctx))
	go func() {
		for i, d := range sections {
			if len(d.statements) == 0 {
				continue
			}
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				reads[i] <- sectionRead{err: ctx.Err()}
				continue
			}
			go func() {
				defer func() { <-slots }()
				items, err := s.documentFacts(ctx, title, d.heading, d.statements)
				reads[i] <- sectionRead{items: items, err: err}
			}()
		}
	}()
	return reads
}

// documentReadsAtOnce gives the most model calls at one time of the thing
// notes of a document: documentReads, or the attribute "parallel" of the
// first thing-notes model of the catalog when it is smaller (for example
// 1 for an engine with one slot).
func (s *System) documentReadsAtOnce(ctx context.Context) int {
	if s.Router == nil {
		return documentReads
	}
	// The thing notes use the librarian model when the catalog has no
	// default for thing-notes (takeThingNotes).
	ms, err := s.Router.Models(backgroundModel(ctx, "thing-notes"), "librarian", nil, false)
	if err != nil {
		s.Log.Warn("the models of the thing notes", "err", err)
		return documentReads
	}
	if len(ms) > 0 {
		if n, err := strconv.Atoi(strings.TrimSpace(ms[0].Attributes["parallel"])); err == nil && n > 0 {
			return min(n, documentReads)
		}
	}
	return documentReads
}

// documentNames tells if the folded text of a document has the label as
// whole words. "it" and "the project" name no thing.
func documentNames(named, label string) bool {
	l := foldText(label)
	if l == "" || projectWords.MatchString(l) {
		return false
	}
	for i := 0; ; {
		j := strings.Index(named[i:], l)
		if j < 0 {
			return false
		}
		j += i
		end := j + len(l)
		if (j == 0 || !wordRune(named[:j], true)) && (end == len(named) || !wordRune(named[end:], false)) {
			return true
		}
		i = j + 1
	}
}

// wordRune tells if the last rune of s (or the first rune, with last
// false) is a letter or a digit.
func wordRune(s string, last bool) bool {
	rs := []rune(s)
	r := rs[0]
	if last {
		r = rs[len(rs)-1]
	}
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}
