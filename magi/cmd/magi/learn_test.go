package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// LearnDocument refuses a text with "refuse" in it, as Magi refuses a bad
// request. It starts an import with the id "run_SOURCE"; a text with
// "fail" in it gives an import that fails. The import of a source that
// starts with "refused" has a procedure that the store refused.
func (f *fakePages) LearnDocument(_ context.Context, r magiapi.LearnDocumentRequest) (magiapi.DocumentImport, error) {
	f.learned = append(f.learned, r)
	if strings.Contains(r.Text, "refuse") {
		return magiapi.DocumentImport{}, rpc.Invalid("the title has an IP address")
	}
	id := "run_" + r.Source
	if strings.Contains(r.Text, "fail") {
		id = "run_fail_" + r.Source
	}
	return magiapi.DocumentImport{Id: id, Title: r.Title, Source: r.Source, Status: "running"}, nil
}

// GetDocumentImport tells "running" two times for each import, and then
// its end.
func (f *fakePages) GetDocumentImport(_ context.Context, r magiapi.GetDocumentImportRequest) (magiapi.DocumentImport, error) {
	if f.looks == nil {
		f.looks = map[string]int{}
	}
	f.looks[r.Id]++
	source, ok := strings.CutPrefix(r.Id, "run_")
	if !ok {
		return magiapi.DocumentImport{}, rpc.NotFound("no import %s", r.Id)
	}
	out := magiapi.DocumentImport{Id: r.Id, Source: source, Status: "running"}
	switch {
	case f.looks[r.Id] < 3:
	case strings.HasPrefix(source, "fail_"):
		out.Status, out.Error = "failed", ptr(`step import failed: read the section "Parts": HTTP 503`)
	default:
		out.Status = "done"
		out.Result = &magiapi.LearnDocumentResponse{Document: "ent_" + source, Episode: "epi_" + source, Entities: 2, Facts: 3, Changed: 1, Ended: 1, Procedures: 1, Dropped: 1}
		if strings.HasPrefix(source, "refused") {
			out.Result.Procedures, out.Result.DroppedProcedures = 0, 1
		}
	}
	return out, nil
}

func init() { learnPoll = time.Millisecond }

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// learn -dir sends each .md file of the directory, one call each, and
// prints one line for each file.
func TestLearnDirCommand(t *testing.T) {
	f := &fakePages{}
	c := jsonCLI(t, f)
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"hose.md":   "Intro.\n\n```sh\n# not the title\n```\n\n## Hose notes ##\n\nThe hose is green.\n",
		"shed.MD":   "#hashtag\nThe shed is red.\n",
		"notes.txt": "# Not a document\n",
	})
	if err := os.Mkdir(filepath.Join(dir, "sub.md"), 0o700); err != nil {
		t.Fatal(err)
	}
	out := capture(t, func() error {
		return c.run("learn", []string{"-dir", dir, "-readers", "user:kim@example.local, group:family,"})
	})
	want := "hose.md: 8 records (2 entities, 3 new facts, 1 changed facts, 1 ended facts, 1 procedures), 1 statements dropped, episode epi_hose.md\n" +
		"shed.MD: 8 records (2 entities, 3 new facts, 1 changed facts, 1 ended facts, 1 procedures), 1 statements dropped, episode epi_shed.MD\n"
	if out != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
	if len(f.learned) != 2 {
		t.Fatalf("calls = %+v", f.learned)
	}
	// The title is the first heading, or the file name; the source is the
	// file name.
	for i, w := range []struct{ title, source, text string }{
		{"Hose notes", "hose.md", "Intro.\n\n```sh\n# not the title\n```\n\n## Hose notes ##\n\nThe hose is green.\n"},
		{"shed.MD", "shed.MD", "#hashtag\nThe shed is red.\n"},
	} {
		r := f.learned[i]
		if r.Title != w.title || r.Source != w.source || r.Text != w.text || !slices.Equal(r.Readers, []string{"user:kim@example.local", "group:family"}) {
			t.Errorf("call %d = %+v, want %+v", i, r, w)
		}
	}
	// A file that Magi refuses gets a line with the error, and the others
	// go on.
	writeFiles(t, dir, map[string]string{"bad.md": "# Bad\n\nPlease refuse this.\n"})
	f.learned = nil
	var err error
	out = capture(t, func() error {
		err = c.run("learn", []string{"-dir", dir})
		return nil
	})
	if !strings.HasPrefix(out, "bad.md: error: the title has an IP address\nhose.md: 8 records") || len(f.learned) != 3 || f.learned[1].Readers != nil {
		t.Fatalf("output = %q, calls %+v", out, f.learned)
	}
	if err == nil || err.Error() != "1 of 3 files failed" {
		t.Fatalf("error = %v", err)
	}
	empty := t.TempDir()
	if err := c.run("learn", []string{"-dir", empty}); err == nil || err.Error() != empty+" has no .md file" {
		t.Fatalf("an empty directory: %v", err)
	}
}

// learn -file sends one file; -title and -source replace the defaults.
func TestLearnFileCommand(t *testing.T) {
	f := &fakePages{}
	c := jsonCLI(t, f)
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"hose.md": "# Hose notes\n\nThe hose is green.\n"})
	path := filepath.Join(dir, "hose.md")
	out := capture(t, func() error { return c.run("learn", []string{"-file", path}) })
	if out != "hose.md: 8 records (2 entities, 3 new facts, 1 changed facts, 1 ended facts, 1 procedures), 1 statements dropped, episode epi_hose.md\n" {
		t.Fatalf("output = %q", out)
	}
	capture(t, func() error {
		return c.run("learn", []string{"-file", path, "-title", "Garden hose", "-source", "garden/hose.md", "-readers", "group:family"})
	})
	if len(f.learned) != 2 || f.learned[0].Title != "Hose notes" || f.learned[0].Source != "hose.md" || f.learned[0].Readers != nil ||
		f.learned[1].Title != "Garden hose" || f.learned[1].Source != "garden/hose.md" || !slices.Equal(f.learned[1].Readers, []string{"group:family"}) {
		t.Fatalf("calls = %+v", f.learned)
	}
	if err := c.run("learn", []string{"-file", filepath.Join(dir, "none.md")}); err == nil || !strings.Contains(err.Error(), "none.md") {
		t.Fatalf("a missing file: %v", err)
	}
	for _, args := range [][]string{nil, {"-file", path, "-dir", dir}, {"-dir", dir, "-title", "T"}, {"-dir", dir, "-source", "S"}, {"-file", path, "extra"}, {"-bad"}} {
		if err := c.run("learn", args); err == nil || err.Error() != learnUsage {
			t.Errorf("learn %q: %v", args, err)
		}
	}
	if len(f.learned) != 2 {
		t.Fatalf("a bad command sent a document: %+v", f.learned)
	}
}

// learn waits for the end of the import: it looks at the import until it
// is done, and prints the counts. -no-wait prints the id only and does not
// look. A failed import is an error with its id and its reason.
func TestLearnWaitsForImport(t *testing.T) {
	f := &fakePages{}
	c := jsonCLI(t, f)
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"hose.md": "# Hose notes\n\nThe hose is green.\n", "pump.md": "# Pump\n\nThe pump will fail.\n"})
	out := capture(t, func() error { return c.run("learn", []string{"-file", filepath.Join(dir, "hose.md")}) })
	if out != "hose.md: 8 records (2 entities, 3 new facts, 1 changed facts, 1 ended facts, 1 procedures), 1 statements dropped, episode epi_hose.md\n" {
		t.Fatalf("output = %q", out)
	}
	if f.looks["run_hose.md"] != 3 {
		t.Fatalf("looks = %v, want 3 for run_hose.md (running, running, done)", f.looks)
	}

	f.looks = nil
	out = capture(t, func() error { return c.run("learn", []string{"-file", filepath.Join(dir, "hose.md"), "-no-wait"}) })
	if out != "run_hose.md\n" || len(f.looks) != 0 {
		t.Fatalf("-no-wait: output %q, looks %v", out, f.looks)
	}
	out = capture(t, func() error { return c.run("learn", []string{"-dir", dir, "-no-wait"}) })
	if out != "hose.md: run_hose.md\npump.md: run_fail_pump.md\n" || len(f.looks) != 0 {
		t.Fatalf("-dir -no-wait: output %q, looks %v", out, f.looks)
	}

	err := c.run("learn", []string{"-file", filepath.Join(dir, "pump.md")})
	if err == nil || err.Error() != `the import run_fail_pump.md failed: step import failed: read the section "Parts": HTTP 503` {
		t.Fatalf("a failed import: %v", err)
	}
	var derr error
	out = capture(t, func() error {
		derr = c.run("learn", []string{"-dir", dir})
		return nil
	})
	if out != "hose.md: 8 records (2 entities, 3 new facts, 1 changed facts, 1 ended facts, 1 procedures), 1 statements dropped, episode epi_hose.md\n"+
		`pump.md: error: the import run_fail_pump.md failed: step import failed: read the section "Parts": HTTP 503`+"\n" {
		t.Fatalf("-dir with a failed import: %q", out)
	}
	if derr == nil || derr.Error() != "1 of 2 files failed" {
		t.Fatalf("-dir error = %v", derr)
	}
}

// The line of an import with a procedure that the knowledge store refused
// tells the dropped procedure.
func TestLearnDroppedProcedure(t *testing.T) {
	f := &fakePages{}
	c := jsonCLI(t, f)
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{"refused.md": "# Pump notes\n\n## How to deploy the pump\n- `pump-ctl apply`\n"})
	out := capture(t, func() error { return c.run("learn", []string{"-file", filepath.Join(dir, "refused.md")}) })
	if out != "refused.md: 7 records (2 entities, 3 new facts, 1 changed facts, 1 ended facts, 0 procedures), 1 statements dropped, 1 procedures dropped, episode epi_refused.md\n" {
		t.Fatalf("output = %q", out)
	}
}

// A fact of a document tells its subject: it is on a thing of the
// document, not on the document.
func TestPrintKnowledgeDocumentFact(t *testing.T) {
	doc := magiapi.KnowledgeItem{Id: "ent_doc", Kind: "document", Label: "Dev Postgres", Mine: true, Facts: []magiapi.KnowledgeFact{
		{Id: "clm_1", Relation: "listens-on", Direction: "document", Subject: ptr("dev Postgres"), SubjectId: ptr("ent_pg"), Value: ptr("host port 5433"),
			Status: "current", Supported: true, Mine: true}}}
	out := capture(t, func() error { printKnowledge([]magiapi.KnowledgeItem{doc}, nil); return nil })
	if !strings.Contains(out, "dev Postgres listens-on host port 5433") || strings.Contains(out, "Dev Postgres listens-on") {
		t.Fatalf("output:\n%s", out)
	}
}
