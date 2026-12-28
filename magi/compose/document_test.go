package compose

import (
	"context"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/tokens"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/model"
	knowledgeapi "github.com/catalystcommunity/magi/primitives/knowledge/api"
	modelsapi "github.com/catalystcommunity/magi/primitives/models/api"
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

// documentWorker installs the workflow of an import and runs its step, as
// RunWorkers does.
func documentWorker(t *testing.T, s *System) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	if _, err := s.Workflow.PutDefinition(s.AsService(ctx), documentImportDefinition()); err != nil {
		t.Fatal(err)
	}
	go s.Work(ctx, "magi.document", s.importDocument)
}

// documentClient serves the magi service of s through the real HTTP
// transport.
func documentClient(t *testing.T, s *System) *magiapi.MagiClient {
	t.Helper()
	srv := &rpc.Server{Verifier: testVerifier, Log: s.Log}
	srv.Register("MagiService", magiapi.MagiServiceOps(&Service{S: s}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	return magiapi.NewMagiClient(rpc.NewClient(h.URL, nil))
}

// waitImport looks at an import with get-document-import until it ends.
func waitImport(t *testing.T, mc *magiapi.MagiClient, ctx context.Context, id string) magiapi.DocumentImport {
	t.Helper()
	var imp magiapi.DocumentImport
	waitFor(t, "the end of the import "+id, func() bool {
		var err error
		if imp, err = mc.GetDocumentImport(ctx, magiapi.GetDocumentImportRequest{Id: id}); err != nil {
			t.Fatal(err)
		}
		return imp.Status != "running"
	})
	return imp
}

// learnThrough starts an import with learn-document and waits for its
// counts.
func learnThrough(t *testing.T, mc *magiapi.MagiClient, ctx context.Context, req magiapi.LearnDocumentRequest) (magiapi.LearnDocumentResponse, error) {
	t.Helper()
	imp, err := mc.LearnDocument(ctx, req)
	if err != nil {
		return magiapi.LearnDocumentResponse{}, err
	}
	if imp = waitImport(t, mc, ctx, imp.Id); imp.Status != "done" || imp.Result == nil {
		return magiapi.LearnDocumentResponse{}, fmt.Errorf("the import %s: %+v", imp.Id, imp)
	}
	return *imp.Result, nil
}

// learn-document through the real HTTP transport with the generated
// client: an operator or an administrator calls it, the caller is the
// default reader, and the checks of the request.
func TestLearnDocumentOperation(t *testing.T) {
	s := turnSystem(t)
	m := &sectionModel{answers: shedAnswers, sections: append([]string{"Long notes", "Hose notes"}, shedSections...)}
	s.LibrarianModel = m
	s.Cfg.Admins = []string{"user:admin@example.local"}
	documentWorker(t, s)
	mc := documentClient(t, s)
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
	res, err := learnThrough(t, mc, op, magiapi.LearnDocumentRequest{Title: "Shed notes", Text: shedNotes, Source: src("shed"), Readers: []string{"user:kim@example.local"}})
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
	res, err = learnThrough(t, mc, admin, magiapi.LearnDocumentRequest{Title: "Hose notes", Text: "# Hose notes\n\nThe hose is green.\n", Source: src("hose")})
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
	if res, err := learnThrough(t, mc, op, magiapi.LearnDocumentRequest{Title: "Long notes", Text: text, Source: src("long")}); err != nil || res.Entities != 1 {
		t.Fatalf("a text at the limit: %+v, %v", res, err)
	}
	if _, err := mc.LearnDocument(op, magiapi.LearnDocumentRequest{Title: "Long notes", Text: text + "x", Source: src("long")}); rpc.CodeOf(err) != 400 ||
		!strings.Contains(err.Error(), "the document has 204801 bytes, and the limit is 204800 (200 KB)") {
		t.Fatalf("a text past the limit: %v", err)
	}

	// With no paragraph, the summary is the first three statements.
	res, err = learnThrough(t, mc, op, magiapi.LearnDocumentRequest{Title: "Hose notes", Text: "# Hose notes\n\n- The hose is green.\n- It is long.\n- It has a tap.\n- It is old.\n", Source: src("list")})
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
		res, err := learnThrough(t, mc, op, magiapi.LearnDocumentRequest{Title: "Long notes", Text: "# Long notes\n\n" + c.para + "\n", Source: src(fmt.Sprintf("moss%d", len(c.para)))})
		if err != nil {
			t.Fatal(err)
		}
		e, err := s.Knowledge.Get(s.AsService(context.Background()), knowledgeapi.GetRequest{Id: res.Document})
		if err != nil || e.Entity == nil || e.Entity.Summary != c.want {
			t.Fatalf("summary of %d characters: %+v, %v", len(c.para), e.Entity, err)
		}
	}
}

// gatedModel is a sectionModel whose calls wait: until gate is closed when
// gate is set, else for wait. most is the most calls at one time.
type gatedModel struct {
	*sectionModel
	wait      time.Duration
	gate      chan struct{}
	mu        sync.Mutex
	now, most int
}

func (m *gatedModel) ChatSchema(ctx context.Context, msgs []model.Message, schema map[string]any, maxTokens int) (model.Message, error) {
	m.mu.Lock()
	m.now++
	m.most = max(m.most, m.now)
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.now--
		m.mu.Unlock()
	}()
	var waited <-chan time.Time
	if m.gate == nil {
		waited = time.After(m.wait)
	}
	select {
	case <-m.gate:
	case <-waited:
	case <-ctx.Done():
		return model.Message{}, ctx.Err()
	}
	return m.sectionModel.ChatSchema(ctx, msgs, schema, maxTokens)
}

// learn-document answers before the model calls, and the import goes on
// after the call of the caller ended. get-document-import tells "running",
// and then "done" with the counts. Only the owner of the import reads
// its state.
func TestLearnDocumentInBackground(t *testing.T) {
	s := turnSystem(t)
	m := &gatedModel{sectionModel: &sectionModel{answers: shedAnswers, sections: shedSections}, gate: make(chan struct{})}
	s.LibrarianModel = m
	documentWorker(t, s)
	mc := documentClient(t, s)
	const owner = "user:op@example.local"
	op := startTaskCtx(t, testIssuer, owner, authn.KindUser, ScopeOperate)
	source := fmt.Sprintf("notes/shed-%d.md", time.Now().UnixNano())

	call, cancel := context.WithCancel(op)
	started, err := mc.LearnDocument(call, magiapi.LearnDocumentRequest{Title: " Shed notes ", Text: shedNotes, Source: source})
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(started.Id, "run_") || started.Status != "running" || started.Title != "Shed notes" || started.Source != source ||
		started.Result != nil || started.Error != nil || started.CreatedMs == 0 {
		t.Fatalf("started = %+v", started)
	}
	waitFor(t, "a model call of the import", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.now > 0
	})
	now, err := mc.GetDocumentImport(op, magiapi.GetDocumentImportRequest{Id: started.Id})
	if err != nil || now.Status != "running" || now.Result != nil || now.Title != "Shed notes" || now.Source != source {
		t.Fatalf("while the model works: %+v, %v", now, err)
	}
	close(m.gate)
	done := waitImport(t, mc, op, started.Id)
	if done.Status != "done" || done.Error != nil || done.Result == nil {
		t.Fatalf("done = %+v", done)
	}
	res := *done.Result
	if res.Entities != 7 || res.Facts != 5 || res.Changed != 0 || res.Ended != 0 || res.Procedures != 1 || res.Dropped != 1 || res.Document == "" || res.Episode == "" {
		t.Fatalf("result = %+v", res)
	}
	about, err := s.Knowledge.About(s.AsService(context.Background()), knowledgeapi.AboutRequest{Id: res.Document})
	if err != nil {
		t.Fatal(err)
	}
	if len(about.Episodes) != 1 || about.Episodes[0].Id != res.Episode || deref(about.Episodes[0].Outcome) != "13 records" ||
		!strings.HasPrefix(about.Episodes[0].Summary, `Magi learned the document "Shed notes" (`+source+") for "+owner+". 13 records:") ||
		!slices.Equal(about.Episodes[0].Readers, []string{owner}) {
		t.Fatalf("episodes = %+v", about.Episodes)
	}

	// A run of an other workflow is no import.
	sctx := s.AsService(context.Background())
	other := fmt.Sprintf("doc-other-%d", time.Now().UnixNano())
	if _, err := s.Workflow.PutDefinition(sctx, workflowapi.Definition{Name: other, Start: "wait",
		Steps: []workflowapi.Step{{Id: "wait", Kind: "human", Prompt: ptr("Wait."), Outcomes: []string{"ok"}, Next: map[string]string{}}}}); err != nil {
		t.Fatal(err)
	}
	run, err := s.Workflow.Start(sctx, workflowapi.StartRequest{Definition: other, Owner: ptr(owner)})
	if err != nil {
		t.Fatal(err)
	}
	lee := startTaskCtx(t, testIssuer, "user:lee@example.local", authn.KindUser, ScopeOperate)
	user := startTaskCtx(t, testIssuer, owner, authn.KindUser)
	for _, c := range []struct {
		name string
		ctx  context.Context
		id   string
		code int
		want string
	}{
		{"an other operator", lee, started.Id, 404, "no import " + started.Id},
		{"an id that is not there", op, "run_none", 404, "no import run_none"},
		{"a run of an other workflow", op, run.Id, 404, "no import " + run.Id},
		{"no operator scope", user, started.Id, 403, "an operator call needs scope magi:operate"},
	} {
		if _, err := mc.GetDocumentImport(c.ctx, magiapi.GetDocumentImportRequest{Id: c.id}); rpc.CodeOf(err) != c.code || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %d %q", c.name, err, c.code, c.want)
		}
	}
}

// A model call that fails in the middle of an import: the import fails
// with the reason, its episode tells that it is incomplete and names the
// things until then, and no fact of the earlier import ends. The next
// import of the source is the fix.
func TestLearnDocumentIncomplete(t *testing.T) {
	s := turnSystem(t)
	answers := map[string]string{}
	for k, v := range shedAnswers {
		answers[k] = v
	}
	m := &sectionModel{answers: answers, sections: shedSections}
	s.LibrarianModel = m
	documentWorker(t, s)
	mc := documentClient(t, s)
	const owner = "user:op@example.local"
	op := startTaskCtx(t, testIssuer, owner, authn.KindUser, ScopeOperate)
	ctx := s.AsService(context.Background())
	source := fmt.Sprintf("notes/shed-%d.md", time.Now().UnixNano())
	first, err := learnThrough(t, mc, op, magiapi.LearnDocumentRequest{Title: "Shed notes", Text: shedNotes, Source: source})
	if err != nil {
		t.Fatal(err)
	}
	about, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: first.Document})
	if err != nil || len(about.Episodes) != 1 {
		t.Fatalf("about = %+v, %v", about.Episodes, err)
	}
	potting := ""
	for _, id := range about.Episodes[0].Entities {
		if e, err := s.Knowledge.Get(ctx, knowledgeapi.GetRequest{Id: id}); err == nil && e.Entity != nil && e.Entity.Label == "Potting" {
			potting = id
		}
	}
	if potting == "" {
		t.Fatalf("no thing Potting in %q", about.Episodes[0].Entities)
	}
	before := []string{"Potting runs-in container", "Potting uses SQLite", "Potting uses Trowel", "Potting written-in Go", "Sprinkle reads-from Potting"}
	if got := relations(t, s, potting); !slices.Equal(got, before) {
		t.Fatalf("facts of the first import = %q", got)
	}

	// The new text has no Trowel: a complete import would end that fact.
	// The call of the third section fails.
	second := strings.Replace(shedNotes, "- Potting uses Trowel for its mail.\n", "", 1)
	m.mu.Lock()
	answers["Parts"] = thingItem("Potting", "uses", "SQLite", "")
	m.fail = "Watering"
	m.mu.Unlock()
	imp, err := mc.LearnDocument(op, magiapi.LearnDocumentRequest{Title: "Shed notes", Text: second, Source: source})
	if err != nil {
		t.Fatal(err)
	}
	imp = waitImport(t, mc, op, imp.Id)
	const why = `read the section "Watering": HTTP 503: the model is not there`
	if imp.Status != "failed" || deref(imp.Error) != "step import failed: "+why || imp.Result != nil {
		t.Fatalf("failed import = %+v", imp)
	}
	about, err = s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: first.Document})
	if err != nil || len(about.Episodes) != 2 {
		t.Fatalf("episodes = %+v, %v", about.Episodes, err)
	}
	ep := about.Episodes[0]
	if ep.Id == first.Episode {
		ep = about.Episodes[1]
	}
	// The sections before the failed one gave two facts again.
	summary := fmt.Sprintf("The import of the document %q (%s) for %s is incomplete: %s. 0 records until then: 0 entities, 0 new facts, 0 changed facts, 0 ended facts, 0 procedures; 2 facts stay as they were; 1 statements dropped. Import the document again: the new import replaces the facts of this source.",
		"Shed notes", source, owner, why)
	if ep.Summary != summary || deref(ep.Outcome) != "incomplete, 0 records" || ep.EndedMs == nil || ep.Title != "Import of "+source {
		t.Fatalf("episode = %+v\nwant summary %q", ep, summary)
	}
	// The document, Potting, Go, and SQLite.
	if len(ep.Entities) != 4 || !slices.Contains(ep.Entities, first.Document) || !slices.Contains(ep.Entities, potting) {
		t.Fatalf("entities of the incomplete episode = %q", ep.Entities)
	}
	all, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: potting, IncludeEnded: ptr(true)})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Claims) != len(before) {
		t.Fatalf("claims = %+v", all.Claims)
	}
	for _, c := range all.Claims {
		if c.Status != "current" || c.ValidToMs != nil {
			t.Errorf("the failed import ended %s %s: %+v", c.Id, c.Relation, c)
		}
	}

	m.mu.Lock()
	m.fail = ""
	m.mu.Unlock()
	fixed, err := learnThrough(t, mc, op, magiapi.LearnDocumentRequest{Title: "Shed notes", Text: second, Source: source})
	if err != nil {
		t.Fatal(err)
	}
	if fixed.Ended != 1 || fixed.Facts != 0 || fixed.Entities != 0 {
		t.Fatalf("the import after the failure = %+v", fixed)
	}
	if got := relations(t, s, potting); !slices.Equal(got, []string{"Potting runs-in container", "Potting uses SQLite", "Potting written-in Go", "Sprinkle reads-from Potting"}) {
		t.Fatalf("facts after the fix = %q", got)
	}
}

// A cut answer of the model for one section: the section calls the model
// again, and the import is done with all its facts. Two cut answers fail
// the import as before, with the section and the reason.
func TestLearnDocumentCutAnswer(t *testing.T) {
	s := turnSystem(t)
	m := &cutModel{sectionModel: &sectionModel{answers: shedAnswers, sections: shedSections}, section: "Parts", bad: 1}
	s.LibrarianModel = m
	ctx := s.AsService(context.Background())
	const op = "user:op@example.local"
	n := time.Now().UnixNano()
	res, err := s.learnDocument(ctx, op, magiapi.LearnDocumentRequest{Title: "Shed notes", Text: shedNotes, Source: fmt.Sprintf("notes/cut-once-%d.md", n)})
	if err != nil || res.Entities != 7 || res.Facts != 5 || m.calls != 2 {
		t.Fatalf("one cut answer: %+v, %d calls of the section, %v", res, m.calls, err)
	}
	m.cmu.Lock()
	m.bad, m.calls = 2, 0
	m.cmu.Unlock()
	_, err = s.learnDocument(ctx, op, magiapi.LearnDocumentRequest{Title: "Shed notes", Text: shedNotes, Source: fmt.Sprintf("notes/cut-twice-%d.md", n)})
	if err == nil || err.Error() != `read the section "Parts": thing notes answer is not JSON: unexpected end of JSON input` || m.calls != 2 {
		t.Fatalf("two cut answers: %d calls of the section, %v", m.calls, err)
	}
}

// An import has 30 minutes. An import in its time is done; an import past
// it fails with the limit as the reason, and its episode tells it.
func TestLearnDocumentTimeLimit(t *testing.T) {
	if documentImportFor != 30*time.Minute {
		t.Fatalf("the limit is %s, want 30m", documentImportFor)
	}
	old := documentImportFor
	documentImportFor = 3 * time.Second
	t.Cleanup(func() { documentImportFor = old })
	s := turnSystem(t)
	m := &gatedModel{sectionModel: &sectionModel{answers: shedAnswers, sections: shedSections}}
	s.LibrarianModel = m
	documentWorker(t, s)
	mc := documentClient(t, s)
	op := startTaskCtx(t, testIssuer, "user:op@example.local", authn.KindUser, ScopeOperate)
	n := time.Now().UnixNano()
	if res, err := learnThrough(t, mc, op, magiapi.LearnDocumentRequest{Title: "Shed notes", Text: shedNotes, Source: fmt.Sprintf("in-time-%d.md", n)}); err != nil || res.Facts != 5 {
		t.Fatalf("an import in its time: %+v, %v", res, err)
	}

	m.gate = make(chan struct{}) // never open: each call waits for the end of the import
	start := time.Now()
	imp, err := mc.LearnDocument(op, magiapi.LearnDocumentRequest{Title: "Shed notes", Text: shedNotes, Source: fmt.Sprintf("past-%d.md", n)})
	if err != nil {
		t.Fatal(err)
	}
	imp = waitImport(t, mc, op, imp.Id)
	const why = "the import took more than 3s, the limit of one import"
	if imp.Status != "failed" || deref(imp.Error) != "step import failed: "+why || time.Since(start) < 3*time.Second {
		t.Fatalf("an import past its time: %+v after %s", imp, time.Since(start))
	}
	found, err := s.Knowledge.Search(s.AsService(context.Background()), knowledgeapi.SearchRequest{Text: ptr(fmt.Sprintf("past-%d.md", n)), Types: []string{"episode"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(found.Episodes) != 1 || !strings.Contains(found.Episodes[0].Summary, " is incomplete: "+why+". 1 records until then: 1 entities,") ||
		deref(found.Episodes[0].Outcome) != "incomplete, 1 records" {
		t.Fatalf("episodes = %+v", found.Episodes)
	}
}

// The thing notes read at most 3 sections at one time, and fewer when the
// attribute "parallel" of the thing-notes model says so.
func TestLearnDocumentReadsAtOnce(t *testing.T) {
	s := turnSystem(t)
	ctx := s.AsService(context.Background())
	tok, err := testIssuer.Issue(authn.Principal{Subject: "service:magi", Kind: authn.KindService}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range []struct {
		parts    int
		parallel string // "-": no model catalog
		want     int
	}{
		{3, "-", 3},
		{5, "-", 3},
		{5, "", 3},
		{5, "5", 3},
		{5, "x", 3},
		{5, "2", 2},
		{5, "1", 1},
	} {
		var cat *fakeCatalog
		s.Router = nil
		if c.parallel != "-" {
			cat = &fakeCatalog{attrs: map[string]string{"parallel": c.parallel}, tasks: map[string]modelsapi.Selector{"thing-notes": {Any: []string{"schema"}}}}
			srv := &rpc.Server{Verifier: testVerifier, Log: s.Log}
			srv.Register("ModelService", modelsapi.ModelServiceOps(cat))
			h := httptest.NewServer(rpc.Mux(srv, nil))
			t.Cleanup(h.Close)
			s.Router = &ModelRouter{Catalog: modelsapi.NewModelClient(rpc.NewClient(h.URL, nil)), Token: tokens.Static(tok), Log: s.Log}
		}
		var text strings.Builder
		var names []string
		text.WriteString("# Beds\n")
		for p := range c.parts {
			names = append(names, fmt.Sprintf("Part %d", p+1))
			fmt.Fprintf(&text, "\n## Part %d\n- Potting keeps bed %d.\n", p+1, p+1)
		}
		m := &gatedModel{sectionModel: &sectionModel{answers: map[string]string{}, sections: names}, wait: 300 * time.Millisecond}
		s.LibrarianModel = m
		if _, err := s.learnDocument(ctx, "user:op@example.local", magiapi.LearnDocumentRequest{Title: "Beds", Text: text.String(),
			Source: fmt.Sprintf("beds-%d-%d.md", time.Now().UnixNano(), i)}); err != nil {
			t.Fatal(err)
		}
		if len(m.inputs) != c.parts || m.most != c.want {
			t.Errorf("%d parts, parallel %q: %d calls, %d at one time, want %d", c.parts, c.parallel, len(m.inputs), m.most, c.want)
		}
		if cat != nil && (len(cat.selects) == 0 || deref(cat.selects[0].Task) != "thing-notes") {
			t.Errorf("parallel %q: selects %+v, want the task thing-notes", c.parallel, cat.selects)
		}
	}
}

// pumpRest is where the rest of the steps of the tests of fitSteps is.
const pumpRest = `the section "Deploy" of the document "Pump notes" (pump.md)`

// Steps of 4096 bytes (the limit of the store) stay whole. Steps of 4097
// bytes keep the first whole statements and end with the note of the
// steps that are left out. A statement longer than the limit is never cut.
func TestFitSteps(t *testing.T) {
	var sts []string
	for i := range 39 {
		sts = append(sts, fmt.Sprintf("`pump-ctl step %02d %s`", i+1, strings.Repeat("x", 81)))
	}
	if len(sts[0]) != 100 {
		t.Fatalf("a statement has %d bytes, want 100", len(sts[0]))
	}
	// 39 statements of 100 bytes and their list marks are 4016 bytes; the
	// last one with "\n- " makes 4096.
	at := append(slices.Clone(sts), strings.Repeat("y", 77))
	got := fitSteps(at, pumpRest)
	if want := "- " + strings.Join(at, "\n- "); len(got) != procedureSteps || got != want {
		t.Fatalf("steps at the limit: %d bytes, want %d bytes, the same text", len(got), len(want))
	}

	past := append(slices.Clone(sts), strings.Repeat("y", 78))
	if n := len("- " + strings.Join(past, "\n- ")); n != procedureSteps+1 {
		t.Fatalf("the steps past the limit have %d bytes", n)
	}
	got = fitSteps(past, pumpRest)
	note := "- 2 more steps are not here: the knowledge store keeps at most 4096 bytes of steps. Read all the steps in " + pumpRest + "."
	want := "- " + strings.Join(sts[:38], "\n- ") + "\n" + note
	if got != want || len(got) != 4080 {
		t.Fatalf("steps past the limit (%d bytes) = %q\nwant %q", len(got), got, want)
	}
	// One more statement does not fit with the note.
	if len(got)-len(note)+len("- "+sts[38]+"\n")+len(strings.Replace(note, "2 more", "1 more", 1)) <= procedureSteps {
		t.Fatal("fitSteps left out a statement that fits")
	}

	// A command longer than the limit is not cut: the steps are only the
	// note.
	long := "`pump-ctl load " + strings.Repeat("z", procedureSteps) + "`"
	got = fitSteps([]string{long, "Check the log."}, pumpRest)
	if want := "- 2 more steps are not here: the knowledge store keeps at most 4096 bytes of steps. Read all the steps in " + pumpRest + "."; got != want {
		t.Fatalf("a command over the limit: %q", got)
	}
}

// pumpNotes is a note with a procedure section of 239 commands: its steps
// are more than the store keeps.
func pumpNotes() (string, []string) {
	var text strings.Builder
	var sts []string
	text.WriteString("# Pump notes\n\n## How to deploy the pump\n")
	for i := range 239 {
		st := fmt.Sprintf("`pump-ctl apply --stage %03d --wait`", i+1)
		sts = append(sts, st)
		fmt.Fprintf(&text, "- %s\n", st)
	}
	return text.String(), sts
}

// A document with a procedure section over the limit of the store: the
// import is done, and the procedure has the first whole steps and the note
// that tells how many are left out and where they are.
func TestLearnDocumentLongProcedure(t *testing.T) {
	s := turnSystem(t)
	s.LibrarianModel = &sectionModel{sections: []string{"How to deploy the pump"}, answers: map[string]string{}}
	ctx := s.AsService(context.Background())
	text, sts := pumpNotes()
	if n := len("- " + strings.Join(sts, "\n- ")); n <= procedureSteps {
		t.Fatalf("the steps have %d bytes: the test needs more than %d", n, procedureSteps)
	}
	source := fmt.Sprintf("notes/pump-%d.md", time.Now().UnixNano())
	res, err := s.learnDocument(ctx, "user:op@example.local", magiapi.LearnDocumentRequest{Title: "Pump notes", Text: text, Source: source})
	if err != nil {
		t.Fatal(err)
	}
	if res.Procedures != 1 || res.DroppedProcedures != 0 {
		t.Fatalf("result = %+v", res)
	}
	about, err := s.Knowledge.About(ctx, knowledgeapi.AboutRequest{Id: res.Document})
	if err != nil {
		t.Fatal(err)
	}
	if len(about.Procedures) != 1 {
		t.Fatalf("procedures = %+v", about.Procedures)
	}
	steps := strings.Split(about.Procedures[0].Steps, "\n")
	// Each step has 35 bytes, and 38 with its mark and its line end. The
	// note has 210 bytes: 102 steps and the note are 4086 bytes.
	const kept = 102
	if len(steps) != kept+1 || len(about.Procedures[0].Steps) > procedureSteps {
		t.Fatalf("steps = %d lines, %d bytes, want %d lines", len(steps), len(about.Procedures[0].Steps), kept+1)
	}
	for i, line := range steps[:kept] {
		if line != "- "+sts[i] {
			t.Fatalf("step %d = %q, want %q", i+1, line, "- "+sts[i])
		}
	}
	want := fmt.Sprintf(`- 137 more steps are not here: the knowledge store keeps at most 4096 bytes of steps. Read all the steps in the section "How to deploy the pump" of the document "Pump notes" (%s).`, source)
	if steps[kept] != want {
		t.Fatalf("the last step = %q, want %q", steps[kept], want)
	}
}

// refusingKnowledge is the knowledge service of a test that refuses each
// procedure, as the store refuses steps that are too long. The other
// operations go to the real service.
type refusingKnowledge struct{ *knowledgeapi.KnowledgeClient }

func (refusingKnowledge) PutProcedure(context.Context, knowledgeapi.PutProcedureRequest) (knowledgeapi.Procedure, error) {
	return knowledgeapi.Procedure{}, rpc.Invalid("steps is too long")
}

// A procedure that the store refuses does not fail the import: the import
// keeps the facts, counts one dropped procedure, and its episode tells it.
// The count crosses the HTTP transport of get-document-import.
func TestLearnDocumentProcedureRefused(t *testing.T) {
	s := turnSystem(t)
	srv := &rpc.Server{Verifier: testVerifier, Log: s.Log}
	srv.Register("KnowledgeService", knowledgeapi.KnowledgeServiceOps(refusingKnowledge{s.Knowledge}))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	real := s.Knowledge
	s.Knowledge = knowledgeapi.NewKnowledgeClient(rpc.NewClient(h.URL, nil))
	s.LibrarianModel = &sectionModel{answers: shedAnswers, sections: shedSections}
	documentWorker(t, s)
	mc := documentClient(t, s)
	op := startTaskCtx(t, testIssuer, "user:op@example.local", authn.KindUser, ScopeOperate)
	source := fmt.Sprintf("notes/shed-%d.md", time.Now().UnixNano())
	res, err := learnThrough(t, mc, op, magiapi.LearnDocumentRequest{Title: "Shed notes", Text: shedNotes, Source: source})
	if err != nil {
		t.Fatal(err)
	}
	if res.Entities != 7 || res.Facts != 5 || res.Procedures != 0 || res.DroppedProcedures != 1 || res.Dropped != 1 || res.Episode == "" {
		t.Fatalf("result = %+v", res)
	}
	ctx := s.AsService(context.Background())
	about, err := real.About(ctx, knowledgeapi.AboutRequest{Id: res.Document})
	if err != nil {
		t.Fatal(err)
	}
	if len(about.Procedures) != 0 {
		t.Fatalf("procedures = %+v", about.Procedures)
	}
	want := fmt.Sprintf(`Magi learned the document "Shed notes" (%s) for user:op@example.local. 12 records: 7 entities, 5 new facts, 0 changed facts, 0 ended facts, 0 procedures; 0 facts stay as they were; 1 procedures dropped; 1 statements dropped.`, source)
	if len(about.Episodes) != 1 || about.Episodes[0].Summary != want || deref(about.Episodes[0].Outcome) != "12 records" {
		t.Fatalf("episodes = %+v\nwant summary %q", about.Episodes, want)
	}
	potting := ""
	for _, id := range about.Episodes[0].Entities {
		if e, err := real.Get(ctx, knowledgeapi.GetRequest{Id: id}); err == nil && e.Entity != nil && e.Entity.Label == "Potting" {
			potting = id
		}
	}
	if potting == "" {
		t.Fatalf("no thing Potting in %q", about.Episodes[0].Entities)
	}
	if got := relations(t, s, potting); !slices.Equal(got, []string{"Potting runs-in container", "Potting uses SQLite", "Potting uses Trowel", "Potting written-in Go", "Sprinkle reads-from Potting"}) {
		t.Fatalf("facts = %q", got)
	}
}
