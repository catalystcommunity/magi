package compose

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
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

// LearnDocument is the operator call that learns a document into the
// knowledge graph, the same way as a study learns a repository. The
// caller is the default reader.
func (m *Service) LearnDocument(ctx context.Context, req magiapi.LearnDocumentRequest) (magiapi.LearnDocumentResponse, error) {
	if err := m.S.isOperator(ctx); err != nil {
		return magiapi.LearnDocumentResponse{}, err
	}
	caller, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.LearnDocumentResponse{}, err
	}
	return m.S.learnDocument(m.S.AsService(ctx), caller.Subject, req)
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

// learnDocument turns a document into knowledge records (docs/knowledge.md,
// "Documents"). ctx must carry the service token. caller is the default
// reader.
func (s *System) learnDocument(ctx context.Context, caller string, req magiapi.LearnDocumentRequest) (magiapi.LearnDocumentResponse, error) {
	var out magiapi.LearnDocumentResponse
	title, source := strings.TrimSpace(req.Title), strings.TrimSpace(req.Source)
	switch {
	case title == "":
		return out, rpc.Invalid("a title is required")
	case source == "":
		return out, rpc.Invalid("a source is required")
	case strings.TrimSpace(req.Text) == "":
		return out, rpc.Invalid("the document has no text")
	case len(req.Text) > maxDocument:
		return out, rpc.Invalid("the document has %d bytes, and the limit is %d (200 KB)", len(req.Text), maxDocument)
	}
	// The title is the label of an entity and is in the text of each
	// section: the safety checks apply to it as to a statement.
	if why := unsafeStatement(title, ""); why != "" {
		return out, rpc.Invalid("the title has %s", why)
	}
	readers, err := importReaders(req.Readers, caller)
	if err != nil {
		return out, err
	}
	sections, first := parseDocument(req.Text)
	// A document has no upstream: each URL is dropped. A heading that the
	// checks refuse is dropped too, and its statements stay.
	dropped := 0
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
	label, err := s.documentLabel(ctx, title, source)
	if err != nil {
		return out, err
	}
	im := newImporter(s, ctx, "Import of "+source, "import of "+source, readers, origin)
	if err := im.begin(knowledgeapi.RecordEpisodeRequest{Participants: []string{caller},
		Refs: []knowledgeapi.Ref{{Kind: "external", Ref: source, Title: ptr(documentSystem)}}}); err != nil {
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
			Reason: optional(im.reason), Origin: origin}); err != nil {
			return out, fmt.Errorf("fix the title: %w", err)
		}
	}
	about, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: doc.Id})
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
		a, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: id})
		if rpc.CodeOf(err) == 404 {
			// The thing was merged or retracted after the earlier import.
			continue
		}
		if err != nil {
			return out, fmt.Errorf("read %s: %w", id, err)
		}
		im.earlier(a)
	}

	// touched are the entities of the import, each one time.
	touched, had := []string{doc.Id}, map[string]bool{doc.Id: true}
	type procedure struct {
		section docSection
		things  []string
	}
	var procs []procedure
	for _, d := range sections {
		if len(d.statements) == 0 {
			continue
		}
		items, err := s.documentFacts(ctx, title, d.heading, d.statements, named)
		if err != nil {
			// A section with no reading would end its facts of an earlier
			// import. The call fails before a fact ends.
			return out, fmt.Errorf("read the section %q: %w", firstNonEmpty(d.heading, title), err)
		}
		var things []string
		for _, it := range items {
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
		req := knowledgeapi.PutProcedureRequest{Name: name, Goal: firstNonEmpty(p.section.heading, title), Steps: "- " + strings.Join(p.section.statements, "\n- "),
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
		Changed: uint64(got.updated), Ended: uint64(got.ended), Procedures: uint64(got.procedures), Dropped: uint64(dropped)}, nil
}

// documentLabel gives the label of the entity of a document. When no
// entity has the external reference of the source, put-entity takes an
// entity with the same label or alias: a second document with the same
// title would be that document, and a thing with the name of the title
// would become a document. Then the label has the source too.
func (s *System) documentLabel(ctx context.Context, title, source string) (string, error) {
	res, err := s.Knowledge.Search(ctx, knowledgeapi.SearchRequest{Text: &title, Types: []string{"entity"}, Limit: ptr(uint64(100))})
	if err != nil {
		return "", fmt.Errorf("look for the title: %w", err)
	}
	for _, e := range res.Entities {
		ours := e.External != nil && e.External.System == documentSystem && e.External.Locator == source
		if ours || !slices.Equal(e.Owners, []string{studyOwner}) || !trusted(e.Trust) {
			continue
		}
		if strings.EqualFold(e.Label, title) || slicesContainsFold(e.Aliases, title) {
			return title + " (" + source + ")", nil
		}
	}
	return title, nil
}

// documentFacts reads one section of a document with the thing notes, as
// studyFacts reads a section of a brief. The text names the document and
// the section. A fact must name a thing of the document on one side: its
// subject, or an object that is a thing. named is the folded text of the
// document.
func (s *System) documentFacts(ctx context.Context, title, heading string, statements []string, named string) ([]noteItem, error) {
	text := fmt.Sprintf("Notes of the document %q, section %q.\n- %s", title, firstNonEmpty(heading, title), strings.Join(statements, "\n- "))
	raw, _, err := s.takeThingNotes(ctx, text, nil)
	if err != nil {
		return nil, err
	}
	var out []noteItem
	for _, it := range guardThingNotes(raw, text) {
		if documentNames(named, it.Subject) || (it.Object != "" && documentNames(named, it.Object)) {
			out = append(out, it)
		}
	}
	return out, nil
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
