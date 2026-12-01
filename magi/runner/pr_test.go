package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGithubRepo(t *testing.T) {
	for in, want := range map[string]string{
		"git@github.com:catalystcommunity/magi.git":       "catalystcommunity/magi",
		"https://github.com/catalystcommunity/magi":       "catalystcommunity/magi",
		"https://github.com/catalystcommunity/magi.git/":  "catalystcommunity/magi",
		"ssh://git@github.com/catalystcommunity/magi.git": "catalystcommunity/magi",
		"file:///srv/git/magi":                            "",
		"git@gitlab.com:x/y.git":                          "",
	} {
		if got := githubRepo(in); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
}

func TestPRCheck(t *testing.T) {
	old := gh
	t.Cleanup(func() { gh = old })
	r := &Runner{}
	for state, want := range map[string]string{
		`{"state":"OPEN","mergeCommit":null}`:               "open",
		`{"state":"MERGED","mergeCommit":{"oid":"abc123"}}`: "merged",
		`{"state":"CLOSED","mergeCommit":null}`:             "closed",
	} {
		var asked []string
		gh = func(_ context.Context, args ...string) ([]byte, error) { asked = args; return []byte(state), nil }
		res, err := r.prCheckState(context.Background(), "https://github.com/o/r/pull/7")
		if err != nil || res.Outcome != want {
			t.Fatalf("%s: %+v %v", state, res, err)
		}
		if strings.Join(asked[:3], " ") != "pr view https://github.com/o/r/pull/7" {
			t.Fatalf("gh %v", asked)
		}
		if want == "merged" && res.Outputs["publish.commit"] != "abc123" {
			t.Fatalf("merge commit %v", res.Outputs)
		}
	}
}

func TestPRBody(t *testing.T) {
	b := prBody(map[string]string{"instructions": "Add a note.", "apprentice.summary": "Added it."}, "run_x", "0123456789abcdef")
	for _, want := range []string{"Add a note.", "Added it.", "`run_x`", "`0123456789ab`"} {
		if !strings.Contains(b, want) {
			t.Errorf("body lacks %q:\n%s", want, b)
		}
	}
	if prTitle(map[string]string{"title": strings.Repeat("x", 150)}) != strings.Repeat("x", 100) {
		t.Error("long title")
	}
}

// The hello tells the facts of the repositories that have some.
func TestRepoFactsOfTheHello(t *testing.T) {
	got := repoFacts(map[string]Repo{
		"magi":    {Upstream: "git@github.com:o/magi.git"},
		"widgets": {Description: "The widgets shop.", TitlePattern: `^(feat|fix): `, TitleRule: "A conventional commit subject."},
		"docs":    {Description: "The handbook."},
	})
	if len(got) != 2 || got[0].Name != "docs" || got[1].Name != "widgets" {
		t.Fatalf("%+v", got)
	}
	if *got[0].Description != "The handbook." || got[0].TitlePattern != nil || got[0].TitleRule != nil {
		t.Fatalf("docs = %+v", got[0])
	}
	if *got[1].TitlePattern != `^(feat|fix): ` || *got[1].TitleRule != "A conventional commit subject." {
		t.Fatalf("widgets = %+v", got[1])
	}
}

// A title pattern that is no regular expression stops the runner at its
// start, not at the first task.
func TestLoadConfigRefusesABadTitlePattern(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	data := `{"server":"https://magi.example.local","name":"n","token_file":"/tmp/t","state_dir":"/tmp/s","repos":{"r":{"title_pattern":"("}}}`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "title_pattern") {
		t.Fatalf("err = %v", err)
	}
}
