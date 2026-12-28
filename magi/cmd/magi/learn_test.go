package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// LearnDocument refuses a text with "refuse" in it, as Magi refuses a bad
// request.
func (f *fakePages) LearnDocument(_ context.Context, r magiapi.LearnDocumentRequest) (magiapi.LearnDocumentResponse, error) {
	f.learned = append(f.learned, r)
	if strings.Contains(r.Text, "refuse") {
		return magiapi.LearnDocumentResponse{}, rpc.Invalid("the title has an IP address")
	}
	return magiapi.LearnDocumentResponse{Document: "ent_" + r.Source, Episode: "epi_" + r.Source, Entities: 2, Facts: 3, Changed: 1, Ended: 1, Procedures: 1, Dropped: 1}, nil
}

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
