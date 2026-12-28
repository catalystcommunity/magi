package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	magiapi "github.com/catalystcommunity/magi/magi/api"
)

const learnUsage = "learn -file F [-title T] [-readers a,b,...] [-source S] | learn -dir D [-readers a,b,...]"

// learn learns one document, or each .md file of a directory, into the
// knowledge graph: one call of learn-document for each file. It prints
// one line for each file, with the records or the error.
func (c *cli) learn(args []string) error {
	fs := flag.NewFlagSet("learn", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	file, dir := fs.String("file", "", "the document"), fs.String("dir", "", "a directory: each .md file in it")
	title := fs.String("title", "", "the title (default: the first Markdown heading, or the file name)")
	source := fs.String("source", "", "a short locator of the document (default: the file name)")
	readers := fs.String("readers", "", "subjects and groups that can read the records, separated by commas (default: you)")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || (*file == "") == (*dir == "") || (*dir != "" && (*title != "" || *source != "")) {
		return errors.New(learnUsage)
	}
	rs := commaList(*readers)
	if *file != "" {
		res, err := c.learnFile(*file, *title, *source, rs)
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
		res, err := c.learnFile(filepath.Join(*dir, e.Name()), "", "", rs)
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

// learnFile sends one file to learn-document.
func (c *cli) learnFile(path, title, source string, readers []string) (magiapi.LearnDocumentResponse, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return magiapi.LearnDocumentResponse{}, err
	}
	name := filepath.Base(path)
	text := string(b)
	return c.magi.LearnDocument(c.ctx, magiapi.LearnDocumentRequest{Title: firstOf(title, firstHeading(text), name), Text: text,
		Source: firstNonEmpty(source, name), Readers: readers})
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

// learnedLine is the line of one learned document.
func learnedLine(name string, r magiapi.LearnDocumentResponse) string {
	records := r.Entities + r.Facts + r.Changed + r.Ended + r.Procedures
	return fmt.Sprintf("%s: %d records (%d entities, %d new facts, %d changed facts, %d ended facts, %d procedures), %d statements dropped, episode %s",
		name, records, r.Entities, r.Facts, r.Changed, r.Ended, r.Procedures, r.Dropped, r.Episode)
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
