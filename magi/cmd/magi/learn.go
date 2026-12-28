package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	magiapi "github.com/catalystcommunity/magi/magi/api"
)

const learnUsage = "learn -file F [-title T] [-readers a,b,...] [-source S] [-no-wait] | learn -dir D [-readers a,b,...] [-no-wait]"

// learnPoll is the time between two looks at an import that runs (a test
// makes it short).
var learnPoll = 2 * time.Second

// learn learns one document, or each .md file of a directory, into the
// knowledge graph: one call of learn-document for each file. Magi imports
// a document in the background; the command waits for the end of each
// import. It prints one line for each file, with the records or the
// error. With -no-wait it prints the id of each import and does not wait.
func (c *cli) learn(args []string) error {
	fs := flag.NewFlagSet("learn", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	file, dir := fs.String("file", "", "the document"), fs.String("dir", "", "a directory: each .md file in it")
	title := fs.String("title", "", "the title (default: the first Markdown heading, or the file name)")
	source := fs.String("source", "", "a short locator of the document (default: the file name)")
	readers := fs.String("readers", "", "subjects and groups that can read the records, separated by commas (default: you)")
	noWait := fs.Bool("no-wait", false, "print the id of the import and do not wait for its end")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || (*file == "") == (*dir == "") || (*dir != "" && (*title != "" || *source != "")) {
		return errors.New(learnUsage)
	}
	rs := commaList(*readers)
	if *file != "" {
		imp, err := c.learnFile(*file, *title, *source, rs)
		if err != nil {
			return err
		}
		if *noWait {
			fmt.Println(imp.Id)
			return nil
		}
		res, err := c.waitImport(imp)
		if err != nil {
			return err
		}
		fmt.Println(learnedLine(filepath.Base(*file), res))
		return nil
	}
	entries, err := os.ReadDir(*dir)
	if err != nil {
		return err
	}
	files, failed := 0, 0
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".md") {
			continue
		}
		files++
		imp, err := c.learnFile(filepath.Join(*dir, e.Name()), "", "", rs)
		if err == nil && *noWait {
			fmt.Printf("%s: %s\n", e.Name(), imp.Id)
			continue
		}
		var res magiapi.LearnDocumentResponse
		if err == nil {
			res, err = c.waitImport(imp)
		}
		if err != nil {
			failed++
			fmt.Printf("%s: error: %s\n", e.Name(), firstNonEmpty(rpcMessage(err), err.Error()))
			continue
		}
		fmt.Println(learnedLine(e.Name(), res))
	}
	switch {
	case files == 0:
		return fmt.Errorf("%s has no .md file", *dir)
	case failed > 0:
		return fmt.Errorf("%d of %d files failed", failed, files)
	}
	return nil
}

// learnFile sends one file to learn-document. It gives the import that
// it started.
func (c *cli) learnFile(path, title, source string, readers []string) (magiapi.DocumentImport, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return magiapi.DocumentImport{}, err
	}
	name := filepath.Base(path)
	text := string(b)
	return c.magi.LearnDocument(c.ctx, magiapi.LearnDocumentRequest{Title: firstOf(title, firstHeading(text), name), Text: text,
		Source: firstNonEmpty(source, name), Readers: readers})
}

// waitImport waits for the end of an import and gives its counts. An
// import that did not end "done" is an error with its id and its reason.
func (c *cli) waitImport(imp magiapi.DocumentImport) (magiapi.LearnDocumentResponse, error) {
	for imp.Status == "running" {
		select {
		case <-c.ctx.Done():
			return magiapi.LearnDocumentResponse{}, c.ctx.Err()
		case <-time.After(learnPoll):
		}
		var err error
		if imp, err = c.magi.GetDocumentImport(c.ctx, magiapi.GetDocumentImportRequest{Id: imp.Id}); err != nil {
			return magiapi.LearnDocumentResponse{}, err
		}
	}
	if imp.Status != "done" || imp.Result == nil {
		return magiapi.LearnDocumentResponse{}, fmt.Errorf("the import %s %s: %s", imp.Id, imp.Status, firstNonEmpty(deref(imp.Error), "no reason"))
	}
	return *imp.Result, nil
}

// firstHeading gives the text of the first Markdown heading, or "". A line
// in a code block is no heading.
func firstHeading(text string) string {
	code := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			code = !code
			continue
		}
		if h, ok := strings.CutPrefix(line, "#"); ok && !code {
			h = strings.TrimLeft(h, "#")
			if strings.HasPrefix(h, " ") {
				if h = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(h), "#")); h != "" {
					return h
				}
			}
		}
	}
	return ""
}

// learnedLine is the line of one learned document. It tells the procedures
// that the knowledge store refused only when there are some.
func learnedLine(name string, r magiapi.LearnDocumentResponse) string {
	records := r.Entities + r.Facts + r.Changed + r.Ended + r.Procedures
	procs := ""
	if r.DroppedProcedures > 0 {
		procs = fmt.Sprintf(", %d procedures dropped", r.DroppedProcedures)
	}
	return fmt.Sprintf("%s: %d records (%d entities, %d new facts, %d changed facts, %d ended facts, %d procedures), %d statements dropped%s, episode %s",
		name, records, r.Entities, r.Facts, r.Changed, r.Ended, r.Procedures, r.Dropped, procs, r.Episode)
}

// commaList splits a list separated by commas and removes the empty items.
func commaList(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}
