package compose

import (
	"context"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

const parseNotes = "Intro line before any heading. It has two sentences.\n" + `
# Shed notes

The shed runs Potting. Version 1.4 is the current one, e.g. the spring build.

## Parts
- **Potting** keeps the seed list
  in SQLite.
- Potting uses Trowel.

#hashtag is a tag, not a heading.

## Backups
` + "```sh\npg_dump seeds\n# a comment, not a heading\n```\n- `restic backup /srv`\n- Check the log.\n" + `
## Set up the hose
Turn the tap.
`

// A document splits at its headings. Items, sentences, and the lines of a
// code block are statements; a section of mostly commands or with a
// heading of a how-to is a procedure.
func TestParseDocument(t *testing.T) {
	sections, summary := parseDocument(parseNotes)
	want := []docSection{
		{heading: "", statements: []string{"Intro line before any heading.", "It has two sentences."}},
		{heading: "Shed notes", statements: []string{"The shed runs Potting.", "Version 1.4 is the current one, e.g. the spring build."}},
		{heading: "Parts", statements: []string{"Potting keeps the seed list in SQLite.", "Potting uses Trowel.", "#hashtag is a tag, not a heading."}, items: 2},
		{heading: "Backups", statements: []string{"`pg_dump seeds`", "`# a comment, not a heading`", "`restic backup /srv`", "Check the log."}, items: 4, commands: 3},
		{heading: "Set up the hose", statements: []string{"Turn the tap."}},
	}
	if len(sections) != len(want) {
		t.Fatalf("sections = %+v", sections)
	}
	for i, w := range want {
		g := sections[i]
		if g.heading != w.heading || !slices.Equal(g.statements, w.statements) || g.items != w.items || g.commands != w.commands {
			t.Errorf("section %d = %+v, want %+v", i, g, w)
		}
	}
	if !slices.Equal(summary, []string{"Intro line before any heading.", "It has two sentences."}) {
		t.Errorf("summary = %q", summary)
	}
	for i, isProc := range []bool{false, false, false, true, true} {
		if got := sections[i].procedure(); got != isProc {
			t.Errorf("section %q: procedure %v, want %v", sections[i].heading, got, isProc)
		}
	}
	for _, h := range []string{"How to water the beds", "Run the backup", "Deploy Potting", "Build the image", "Install Trowel", "Set up the hose", "Fix a stuck tap", "Release Potting"} {
		if !(docSection{heading: h, statements: []string{"Do it."}}).procedure() {
			t.Errorf("%q is not a procedure", h)
		}
	}
	for _, h := range []string{"Runners", "Settings", "Parts"} {
		if (docSection{heading: h, statements: []string{"Do it."}}).procedure() {
			t.Errorf("%q is a procedure", h)
		}
	}
	// Half of the items as commands is not most.
	if (docSection{heading: "Notes", statements: []string{"`make`", "Look."}, items: 2, commands: 1}).procedure() {
		t.Error("a section with half of its items as commands is a procedure")
	}
}

func TestDocumentNames(t *testing.T) {
	named := foldText("Potting keeps the seed list in SQLite. The shed-door is green.")
	for label, want := range map[string]bool{"Potting": true, "sqlite": true, "shed-door": true, "seed list": true,
		"Pot": false, "shed": true, "it": false, "the project": false, "Trowel": false, "": false} {
		if got := documentNames(named, label); got != want {
			t.Errorf("documentNames(%q) = %v, want %v", label, got, want)
		}
	}
}

const shedNotes = `# Shed notes

The garden shed runs Potting, a small service for the seed list. Potting is written in Go.

## Parts
- Potting keeps the seed list in SQLite.
- Potting uses Trowel for its mail.
- The old box listens on 192.168.7.20.

## Watering
Sprinkle waters the beds at six in the morning. Sprinkle reads the schedule from Potting.

## How to deploy Potting
1. ` + "`make image`" + `
2. ` + "`make push`" + `
3. Restart the Potting container.
`

var shedSections = []string{"Shed notes", "Parts", "Watering", "How to deploy Potting"}

var shedAnswers = map[string]string{
	"Shed notes": thingItem("Potting", "written-in", "Go", ""),
	"Parts":      thingItem("Potting", "uses", "SQLite", "") + "," + thingItem("Potting", "uses", "Trowel", ""),
	// The words "document" and "section" are only in the text around the
	// statements: the document names no such thing.
	"Watering":              thingItem("Sprinkle", "reads-from", "Potting", "") + "," + thingItem("document", "has-part", "section", ""),
	"How to deploy Potting": thingItem("Potting", "runs-in", "container", ""),
}

// relations gives the current facts of the entity as "subject relation
// other", with the labels of the things.
func relations(t *testing.T, s *System, id string) []string {
	t.Helper()
	about, err := s.Knowledge.About(s.AsService(context.Background()), knowledgeapi.AboutRequest{Id: id})
	if err != nil {
		t.Fatal(err)
	}
	label := map[string]string{about.Entity.Id: about.Entity.Label}
	for _, e := range about.Related {
		label[e.Id] = e.Label
	}
	var out []string
	for _, c := range about.Claims {
		if c.Status == "current" {
			out = append(out, label[c.Subject]+" "+c.Relation+" "+firstNonEmpty(deref(c.Value), label[deref(c.Object)]))
		}
	}
	slices.Sort(out)
	return out
}

// thingID gives the id of the thing with the label among the related
// entities of about.
func thingID(t *testing.T, about knowledgeapi.AboutResponse, label string) string {
	t.Helper()
	for _, e := range about.Related {
		if strings.EqualFold(e.Label, label) {
			return e.Id
		}
	}
	t.Fatalf("no thing %s in %+v", label, about.Related)
	return ""
}

// A document with two sections and a how-to section: the entity of the
// document, the facts of the things that it names, the procedure, the
// episode, the evidence, and a statement with an IP address that never
// reaches the model.
func TestLearnDocument(t *testing.T) {
	s := turnSystem(t)
	m := &sectionModel{answers: shedAnswers, sections: shedSections}
	s.LibrarianModel = m
	ctx := s.AsService(context.Background())
	const op, kim, lee, zed = "user:op@example.local", "user:kim@example.local", "user:lee@example.local", "user:zed@example.local"
	source := fmt.Sprintf("notes/shed-%d.md", time.Now().UnixNano())
	res, err := s.learnDocument(ctx, op, magiapi.LearnDocumentRequest{Title: "Shed notes", Text: shedNotes, Source: source, Readers: []string{lee, kim}})
	if err != nil {
		t.Fatal(err)
	}
	// 7 entities: the document, Potting, Go, SQLite, Trowel, Sprinkle,
	// container. 5 facts, 1 procedure, 1 dropped statement.
	if res.Entities != 7 || res.Facts != 5 || res.Changed != 0 || res.Ended != 0 || res.Procedures != 1 || res.Dropped != 1 || res.Document == "" || res.Episode == "" {
		t.Fatalf("result = %+v", res)
	}
	if len(m.inputs) != 4 {
		t.Fatalf("model calls = %d, want one for each section (4)", len(m.inputs))
	}
	for _, in := range m.inputs {
		if strings.Contains(in, "192.168.7.20") || !strings.Contains(in, `document "Shed notes"`) {
			t.Fatalf("model input %q", in)
		}
	}
	readers := []string{kim, lee}
	about, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: res.Document})
	if err != nil {
		t.Fatal(err)
	}
	e := about.Entity
	if e.Kind != "document" || e.Label != "Shed notes" || e.Summary != "The garden shed runs Potting, a small service for the seed list. Potting is written in Go." ||
		!slices.Equal(e.Owners, []string{studyOwner}) || !slices.Equal(e.Readers, readers) || e.Trust != "own" {
		t.Fatalf("document = %+v", e)
	}
	if e.External == nil || e.External.System != "document" || e.External.Locator != source {
		t.Fatalf("external = %+v", e.External)
	}
	if len(about.Episodes) != 1 {
		t.Fatalf("episodes = %+v", about.Episodes)
	}
	ep := about.Episodes[0]
	if ep.Id != res.Episode || ep.Kind != "import" || ep.Title != "Import of "+source || ep.EndedMs == nil || deref(ep.Outcome) != "13 records" ||
		!slices.Equal(ep.Owners, []string{studyOwner}) || !slices.Equal(ep.Readers, readers) || len(ep.Entities) != 7 {
		t.Fatalf("episode = %+v", ep)
	}
	if len(ep.Refs) != 1 || ep.Refs[0].Kind != "external" || ep.Refs[0].Ref != source {
		t.Fatalf("episode refs = %+v", ep.Refs)
	}
	if len(about.Procedures) != 1 {
		t.Fatalf("procedures = %+v", about.Procedures)
	}
	proc := about.Procedures[0]
	if proc.Name != "Shed notes: How to deploy Potting" || proc.Goal != "How to deploy Potting" || proc.Revision != 1 ||
		proc.Steps != "- `make image`\n- `make push`\n- Restart the Potting container." ||
		!slices.Equal(proc.Owners, []string{studyOwner}) || !slices.Equal(proc.Readers, readers) {
		t.Fatalf("procedure = %+v", proc)
	}
	// The procedure is about the document and the things of its section.
	potting, err := s.Knowledge.Search(ctx, knowledgeapi.SearchRequest{Text: ptr("Potting"), Kind: ptr("thing")})
	if err != nil {
		t.Fatal(err)
	}
	pottingID := ""
	for _, x := range potting.Entities {
		if x.Label == "Potting" && slices.Equal(x.Owners, []string{studyOwner}) && slices.Contains(x.Readers, kim) {
			pottingID = x.Id
		}
	}
	if pottingID == "" {
		t.Fatalf("no thing Potting: %+v", potting.Entities)
	}
	pa, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: pottingID})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{res.Document, pottingID, thingID(t, pa, "container")}; !slices.Equal(sorted(proc.Entities), sorted(want)) {
		t.Fatalf("procedure entities = %q, want %q", proc.Entities, want)
	}
	got := relations(t, s, pottingID)
	want := []string{"Potting runs-in container", "Potting uses SQLite", "Potting uses Trowel", "Potting written-in Go", "Sprinkle reads-from Potting"}
	if !slices.Equal(got, want) {
		t.Fatalf("facts = %q, want %q", got, want)
	}
	// Each new record has evidence that points to the episode.
	toEpisode := map[string]bool{}
	for _, ev := range pa.Evidence {
		if ev.Ref.Kind == "episode" && ev.Ref.Ref == ep.Id && deref(ev.Ref.Title) == "Import of "+source && ev.Stance == "supports" {
			toEpisode[ev.Subject] = true
		}
	}
	if len(pa.Claims) != 5 {
		t.Fatalf("claims = %+v", pa.Claims)
	}
	for _, c := range append(pa.Claims, knowledgeapi.Claim{Id: pottingID, Relation: "(the thing)"}) {
		if !toEpisode[c.Id] {
			t.Errorf("%s %s has no evidence of the episode", c.Id, c.Relation)
		}
	}
	for _, c := range pa.Claims {
		if !slices.Equal(c.Owners, []string{studyOwner}) || !slices.Equal(c.Readers, readers) || c.Trust != "own" {
			t.Errorf("claim = %+v", c)
		}
	}
	docEv := false
	for _, ev := range about.Evidence {
		docEv = docEv || (ev.Subject == res.Document && ev.Ref.Ref == ep.Id)
	}
	if !docEv {
		t.Error("the document has no evidence of the episode")
	}
	// The fact of the words around the statements is not there.
	if found, err := s.Knowledge.Search(ctx, knowledgeapi.SearchRequest{Text: ptr("section"), Kind: ptr("thing")}); err != nil {
		t.Fatal(err)
	} else {
		for _, x := range found.Entities {
			if strings.EqualFold(x.Label, "section") || strings.EqualFold(x.Label, "document") {
				t.Fatalf("a thing that the document does not name: %+v", x)
			}
		}
	}
	// A person reads the document only as a reader.
	for who, can := range map[string]bool{kim: true, lee: true, zed: false} {
		_, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: res.Document, ActFor: ptr(who)})
		if (err == nil) != can {
			t.Errorf("%s reads the document: %v, want %v", who, err, can)
		}
	}
	// A document with the name of a thing as its title is not that thing,
	// and a second document with the same title is not the first. The
	// next import of each source finds its own entity.
	m.sections = append(m.sections, "Potting")
	for i, src := range []string{source + ".potting", source + ".other", source + ".potting"} {
		d, err := s.learnDocument(ctx, op, magiapi.LearnDocumentRequest{Title: "Potting", Text: "# Potting\n\nThe pots are blue.\n", Source: src})
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: d.Document})
		if err != nil || got.Entity == nil || got.Entity.Kind != "document" || got.Entity.Label != "Potting ("+src+")" || got.Entity.External.Locator != src {
			t.Fatalf("document %d: %+v, %v", i, got.Entity, err)
		}
		if d.Document == pottingID || (i == 2) != (d.Entities == 0) {
			t.Fatalf("document %d: %+v", i, d)
		}
	}
	if got, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: pottingID}); err != nil || got.Entity.Kind != "thing" || got.Entity.Label != "Potting" {
		t.Fatalf("the thing Potting: %+v, %v", got.Entity, err)
	}
}

func sorted(v []string) []string {
	v = slices.Clone(v)
	slices.Sort(v)
	return v
}

// A second import of the same source: a fact that the new text does not
// give ends, a procedure gets the new steps, and the facts of a study and
// of a person do not change.
func TestLearnDocumentAgain(t *testing.T) {
	s := turnSystem(t)
	m := &sectionModel{}
	s.LibrarianModel = m
	ctx := s.AsService(context.Background())
	const op, kim = "user:op@example.local", "user:kim@example.local"
	n := time.Now().UnixNano()
	repo := fmt.Sprintf("potting%d", n)
	// A study of the repository: "Potting written-in Go" is its fact.
	m.answers = map[string]string{"stack": thingItem(repo, "written-in", "Go", "")}
	study, err := s.learn(ctx, workflowapi.Assignment{Run: fmt.Sprintf("run_pot_%d", n), Step: "learn", Attempt: 1, Owner: op, Vars: map[string]string{
		"repo": repo, "readers": kim, "base_commit": firstCommit, "apprentice.status": "finished",
		"apprentice.summary": "## What it is\n" + repo + " is a seed list service.\n\n## Stack\n- " + repo + " is written in Go.\n"}}, func(string) {})
	if err != nil || study.Outputs["task.result"] != "learned" {
		t.Fatalf("study: %+v, %v", study, err)
	}
	project := study.Outputs["study.entity"]
	// A person states a fact about the project.
	club, err := s.Knowledge.PutEntity(ctx, knowledgeapi.PutEntityRequest{Kind: "thing", Label: "Garden club", ActFor: ptr(kim)})
	if err != nil {
		t.Fatal(err)
	}
	own, err := s.Knowledge.AssertClaim(ctx, knowledgeapi.AssertClaimRequest{Subject: club.Id, Relation: "uses", Object: &project, ActFor: ptr(kim)})
	if err != nil {
		t.Fatal(err)
	}

	notes := strings.ReplaceAll(shedNotes, "Potting", repo)
	answers := map[string]string{}
	for k, v := range shedAnswers {
		answers[strings.ReplaceAll(k, "Potting", repo)] = strings.ReplaceAll(v, "Potting", repo)
	}
	m.sections = []string{"Shed notes", "Parts", "Watering", "How to deploy " + repo}
	m.answers, m.inputs = answers, nil
	source := fmt.Sprintf("notes/shed-%d.md", n)
	learn := func(text string) magiapi.LearnDocumentResponse {
		t.Helper()
		res, err := s.learnDocument(ctx, op, magiapi.LearnDocumentRequest{Title: "Shed notes", Text: text, Source: source, Readers: []string{kim}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	first := learn(notes)
	// The thing of the project is the thing of the document, and the thing
	// Go of the study has the reader already: no new entity for them. The
	// fact of the study is not a new record either, but no import of the
	// source had it before, so it counts as new.
	if first.Entities != 5 || first.Facts != 5 || first.Ended != 0 || first.Procedures != 1 {
		t.Fatalf("first import = %+v", first)
	}
	// The fact of the person is not in the list: the service does not read
	// it. The check of it is below.
	want := []string{repo + " runs-in container", repo + " uses SQLite", repo + " uses Trowel", repo + " written-in Go", "Sprinkle reads-from " + repo}
	if got := relations(t, s, project); !slices.Equal(got, sorted(want)) {
		t.Fatalf("facts after the first import = %q, want %q", got, want)
	}
	before, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: project})
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, c := range before.Claims {
		ids[c.Relation+" "+deref(c.Object)] = c.Id
	}
	trowel, sqlite, golang := thingID(t, before, "Trowel"), thingID(t, before, "SQLite"), thingID(t, before, "Go")

	// The new text has no Trowel and no "written in Go", one more step, and
	// a new first paragraph.
	second := strings.NewReplacer(
		"- "+repo+" uses Trowel for its mail.\n", "",
		" "+repo+" is written in Go.", " It has a new seed list.",
		"3. Restart", "3. `make migrate`\n4. Restart",
	).Replace(notes)
	answers["Shed notes"] = "" // no item
	answers["Parts"] = thingItem(repo, "uses", "SQLite", "")
	m.answers = answers
	res := learn(second)
	if res.Entities != 0 || res.Facts != 0 || res.Changed != 0 || res.Ended != 1 || res.Procedures != 1 || res.Dropped != 1 || res.Document != first.Document {
		t.Fatalf("second import = %+v", res)
	}
	want = []string{repo + " runs-in container", repo + " uses SQLite", repo + " written-in Go", "Sprinkle reads-from " + repo}
	if got := relations(t, s, project); !slices.Equal(got, sorted(want)) {
		t.Fatalf("facts after the second import = %q, want %q", got, want)
	}
	all, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: project, IncludeEnded: ptr(true)})
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, c := range all.Claims {
		switch c.Id {
		case ids["uses "+trowel]:
			checked++
			if c.Status != "ended" || c.ValidToMs == nil || c.ReplacedBy != nil {
				t.Errorf("the removed fact: %+v", c)
			}
		case ids["uses "+sqlite]:
			checked++
			if c.Status != "current" {
				t.Errorf("the fact that the text gives again: %+v", c)
			}
		case ids["written-in "+golang]:
			checked++
			if c.Status != "current" || c.ValidToMs != nil {
				t.Errorf("the import ended the fact of the study: %+v", c)
			}
		}
	}
	if checked != 3 {
		t.Fatalf("checked facts = %d, want 3: %+v", checked, all.Claims)
	}
	if mine, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: own.Id, ActFor: ptr(kim)}); err != nil || mine.Claim == nil ||
		mine.Claim.Status != "current" || mine.Claim.ValidToMs != nil {
		t.Fatalf("the fact of the person: %+v, %v", mine.Claim, err)
	}
	doc, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: first.Document})
	if err != nil {
		t.Fatal(err)
	}
	if doc.Entity.Summary != "The garden shed runs "+repo+", a small service for the seed list. It has a new seed list." {
		t.Fatalf("summary = %q", doc.Entity.Summary)
	}
	if len(doc.Procedures) != 1 || doc.Procedures[0].Revision != 2 || doc.Procedures[0].Steps != "- `make image`\n- `make push`\n- `make migrate`\n- Restart the "+repo+" container." {
		t.Fatalf("procedures = %+v", doc.Procedures)
	}
	if len(doc.Episodes) != 2 {
		t.Fatalf("episodes = %d, want 2", len(doc.Episodes))
	}
	// The same text again changes nothing: no new revision of the procedure.
	if again := learn(second); again.Entities != 0 || again.Facts != 0 || again.Ended != 0 || again.Procedures != 0 {
		t.Fatalf("third import = %+v", again)
	}
}

// A refused statement in the first paragraph is in a section and in the
// summary: the result and the episode count it one time, and the summary
// does not have it.
func TestLearnDocumentDroppedInSummary(t *testing.T) {
	s := turnSystem(t)
	s.LibrarianModel = &sectionModel{sections: []string{"Box notes", "Parts"}, answers: map[string]string{}}
	ctx := s.AsService(context.Background())
	source := fmt.Sprintf("notes/box-%d.md", time.Now().UnixNano())
	res, err := s.learnDocument(ctx, "user:op@example.local", magiapi.LearnDocumentRequest{Title: "Box notes",
		Text: "# Box notes\n\nThe box is in the shed. The box listens on 192.168.7.20.\n\n## Parts\n- The box has a fan.\n", Source: source})
	if err != nil {
		t.Fatal(err)
	}
	if res.Dropped != 1 {
		t.Fatalf("dropped = %d, want 1 (one statement has an IP address)", res.Dropped)
	}
	about, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: res.Document})
	if err != nil {
		t.Fatal(err)
	}
	if about.Entity.Summary != "The box is in the shed." {
		t.Fatalf("summary = %q", about.Entity.Summary)
	}
	if len(about.Episodes) != 1 || !strings.HasSuffix(about.Episodes[0].Summary, "; 1 statements dropped.") {
		t.Fatalf("episodes = %+v", about.Episodes)
	}
}

// A document that names more things than one record-episode request takes:
// the episode names them all, and the next import ends each of their facts.
func TestLearnDocumentManyThings(t *testing.T) {
	s := turnSystem(t)
	n := time.Now().UnixNano()
	var text strings.Builder
	var items []string
	const things = episodeEntities + 44
	fmt.Fprintf(&text, "# Seeds %d\n\n## Parts\n", n)
	for i := range things {
		name := fmt.Sprintf("Seed%dx%d", n, i)
		fmt.Fprintf(&text, "- Potting stores %s.\n", name)
		items = append(items, thingItem("Potting", "stores", name, ""))
	}
	m := &sectionModel{sections: []string{"Parts"}, answers: map[string]string{"Parts": strings.Join(items, ",")}}
	s.LibrarianModel = m
	ctx := s.AsService(context.Background())
	req := magiapi.LearnDocumentRequest{Title: fmt.Sprintf("Seeds %d", n), Text: text.String(), Source: fmt.Sprintf("seeds-%d.md", n)}
	res, err := s.learnDocument(ctx, "user:op@example.local", req)
	if err != nil {
		t.Fatal(err)
	}
	// The document, Potting, and each seed.
	if res.Entities != things+2 || res.Facts != things {
		t.Fatalf("result = %+v", res)
	}
	about, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: res.Document})
	if err != nil {
		t.Fatal(err)
	}
	if len(about.Episodes) != 1 || len(about.Episodes[0].Entities) != things+2 {
		t.Fatalf("episode entities = %d, want %d", len(about.Episodes[0].Entities), things+2)
	}
	m.answers = map[string]string{}
	req.Text = fmt.Sprintf("# Seeds %d\n\n## Parts\n- Potting stores no seeds now.\n", n)
	again, err := s.learnDocument(ctx, "user:op@example.local", req)
	if err != nil {
		t.Fatal(err)
	}
	if again.Ended != things {
		t.Fatalf("second import = %+v, want %d ended facts", again, things)
	}
}

// learn-document through the real HTTP transport with the generated
// client: an operator or an administrator calls it, the caller is the
// default reader, and the checks of the request.
func TestLearnDocumentOperation(t *testing.T) {
	s := turnSystem(t)
	m := &sectionModel{answers: shedAnswers, sections: append([]string{"Long notes", "Hose notes"}, shedSections...)}
	s.LibrarianModel = m
	s.Cfg.Admins = []string{"user:admin@example.local"}
	srv := &rpc.Server{Verifier: testVerifier, Log: s.Log}
	srv.Register("MagiService", magiapi.MagiServiceOps(&Service{S: s}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	mc := magiapi.NewMagiClient(rpc.NewClient(h.URL, nil))
	n := time.Now().UnixNano()
	src := func(name string) string { return fmt.Sprintf("%s-%d.md", name, n) }

	user := startTaskCtx(t, testIssuer, "user:a@example.local", authn.KindUser)
	if _, err := mc.LearnDocument(user, magiapi.LearnDocumentRequest{Title: "Shed notes", Text: shedNotes, Source: src("shed")}); rpc.CodeOf(err) != 403 ||
		!strings.Contains(err.Error(), "an operator call needs scope magi:operate") {
		t.Fatalf("a user without the operator scope: %v", err)
	}
	if len(m.inputs) != 0 {
		t.Fatal("a refused call read the document")
	}
	op := startTaskCtx(t, testIssuer, "user:op@example.local", authn.KindUser, ScopeOperate)
	res, err := mc.LearnDocument(op, magiapi.LearnDocumentRequest{Title: "Shed notes", Text: shedNotes, Source: src("shed"), Readers: []string{"user:kim@example.local"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Entities != 7 || res.Facts != 5 || res.Procedures != 1 || res.Dropped != 1 || res.Episode == "" {
		t.Fatalf("result = %+v", res)
	}
	readersOf := func(id string) []string {
		t.Helper()
		e, err := s.Knowledge.Get(s.AsService(context.Background()), knowledgeapi.GetRequest{Id: id})
		if err != nil || e.Entity == nil {
			t.Fatalf("get %s: %+v, %v", id, e, err)
		}
		return e.Entity.Readers
	}
	if r := readersOf(res.Document); !slices.Equal(r, []string{"user:kim@example.local"}) {
		t.Fatalf("readers = %q", r)
	}
	// An administrator with no scope can call it; the caller is the reader.
	admin := startTaskCtx(t, testIssuer, "user:admin@example.local", authn.KindUser)
	res, err = mc.LearnDocument(admin, magiapi.LearnDocumentRequest{Title: "Hose notes", Text: "# Hose notes\n\nThe hose is green.\n", Source: src("hose")})
	if err != nil {
		t.Fatal(err)
	}
	if r := readersOf(res.Document); !slices.Equal(r, []string{"user:admin@example.local"}) {
		t.Fatalf("default readers = %q", r)
	}

	for _, c := range []struct {
		req  magiapi.LearnDocumentRequest
		want string
	}{
		{magiapi.LearnDocumentRequest{Title: " ", Text: shedNotes, Source: src("x")}, "a title is required"},
		{magiapi.LearnDocumentRequest{Title: "Shed notes", Text: shedNotes, Source: " "}, "a source is required"},
		{magiapi.LearnDocumentRequest{Title: "Shed notes", Text: " \n", Source: src("x")}, "the document has no text"},
		{magiapi.LearnDocumentRequest{Title: "Shed at 10.0.0.9", Text: shedNotes, Source: src("x")}, "the title has an IP address"},
		{magiapi.LearnDocumentRequest{Title: "Shed notes", Text: shedNotes, Source: src("x"), Readers: []string{"kim"}}, `the reader "kim" is not a subject or a group`},
	} {
		if _, err := mc.LearnDocument(op, c.req); rpc.CodeOf(err) != 400 || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v, want %q", c.req.Title+" "+c.req.Source, err, c.want)
		}
	}

	// The text at the limit of 200 KB is learned; one byte more is refused.
	var long strings.Builder
	long.WriteString("# Long notes\n\nMoss grows on the north side.\n")
	for long.Len() < maxDocument-200 {
		long.WriteString("\nThe moss is soft and green.\n")
	}
	long.WriteString("\nThe end" + strings.Repeat(" of the notes", 10))
	text := long.String()
	text += strings.Repeat("s", maxDocument-len(text)-1) + "."
	if len(text) != 200*1024 {
		t.Fatalf("the text has %d bytes", len(text))
	}
	if res, err := mc.LearnDocument(op, magiapi.LearnDocumentRequest{Title: "Long notes", Text: text, Source: src("long")}); err != nil || res.Entities != 1 {
		t.Fatalf("a text at the limit: %+v, %v", res, err)
	}
	if _, err := mc.LearnDocument(op, magiapi.LearnDocumentRequest{Title: "Long notes", Text: text + "x", Source: src("long")}); rpc.CodeOf(err) != 400 ||
		!strings.Contains(err.Error(), "the document has 204801 bytes, and the limit is 204800 (200 KB)") {
		t.Fatalf("a text past the limit: %v", err)
	}

	// With no paragraph, the summary is the first three statements.
	res, err = mc.LearnDocument(op, magiapi.LearnDocumentRequest{Title: "Hose notes", Text: "# Hose notes\n\n- The hose is green.\n- It is long.\n- It has a tap.\n- It is old.\n", Source: src("list")})
	if err != nil {
		t.Fatal(err)
	}
	if e, err := s.Knowledge.Get(s.AsService(context.Background()), knowledgeapi.GetRequest{Id: res.Document}); err != nil || e.Entity == nil ||
		e.Entity.Summary != "The hose is green. It is long. It has a tap." {
		t.Fatalf("summary of a list: %+v, %v", e.Entity, err)
	}

	// The summary has at most 1000 characters.
	at := strings.Repeat("moss ", 199) + "moss."
	for _, c := range []struct{ para, want string }{
		{at, at},
		{at[:len(at)-1] + "y.", at[:len(at)-1] + "y…"},
	} {
		if len([]rune(c.para)) > documentSummary+1 {
			t.Fatalf("the paragraph has %d characters", len([]rune(c.para)))
		}
		res, err := mc.LearnDocument(op, magiapi.LearnDocumentRequest{Title: "Long notes", Text: "# Long notes\n\n" + c.para + "\n", Source: src(fmt.Sprintf("moss%d", len(c.para)))})
		if err != nil {
			t.Fatal(err)
		}
		e, err := s.Knowledge.Get(s.AsService(context.Background()), knowledgeapi.GetRequest{Id: res.Document})
		if err != nil || e.Entity == nil || e.Entity.Summary != c.want {
			t.Fatalf("summary of %d characters: %+v, %v", len(c.para), e.Entity, err)
		}
	}
}
