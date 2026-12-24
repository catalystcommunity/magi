package runner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	magiapi "github.com/catalystcommunity/magi/magi/api"
	sourceapi "github.com/catalystcommunity/magi/primitives/source/api"
	sourceserver "github.com/catalystcommunity/magi/primitives/source/server"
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
	// The instructions, the summary, the findings, and the line for a change
	// that edits its own check (a path in it can come from the apprentice)
	// are sanitized.
	b = prBody(map[string]string{"gate": GateCI, "instructions": "Ask @bo.", "apprentice.summary": "<b>Done</b>", "gate.findings": "![x](https://example.local/x.png)Fine.",
		"check.own": "This change edits its own check: tools/@bo.sh. Check that the check is not weaker."}, "run_x", "0123456789abcdef")
	for _, want := range []string{"## Instructions\n\nAsk @\u200bbo.\n\n", "## Summary of the apprentice\n\n&lt;b>Done&lt;/b>\n\n", "## Checker\n\nFine.\n\n",
		"No person reviews it.\n\nThis change edits its own check: tools/@\u200bbo.sh. Check that the check is not weaker.\n\n## Instructions"} {
		if !strings.Contains(b, want) {
			t.Errorf("body lacks %q:\n%s", want, b)
		}
	}
}

// The title has at most 100 characters after sanitize, and it is
// sanitized.
func TestPRTitle(t *testing.T) {
	for in, want := range map[string]string{
		strings.Repeat("x", 150): strings.Repeat("x", 100),
		strings.Repeat("x", 100): strings.Repeat("x", 100),
		strings.Repeat("x", 101): strings.Repeat("x", 100),
		// Each "<" is 4 characters after sanitize.
		strings.Repeat("<", 25):  strings.Repeat("&lt;", 25),
		strings.Repeat("<", 26):  strings.Repeat("&lt;", 25),
		strings.Repeat("<", 100): strings.Repeat("&lt;", 25),
		// A code span that ends at character 100 stays. A cut code span is
		// no code span: its text is escaped, and the title gets shorter.
		strings.Repeat("x", 94) + " `<b>` and more": strings.Repeat("x", 94) + " `<b>`",
		strings.Repeat("x", 95) + " `<b>` and more": strings.Repeat("x", 95) + " `",
		"fix: thank @bo":                    "fix: thank @\u200bbo",
		"":                                  "Change by Magi",
		"![x](https://example.local/x.png)": "Change by Magi",
	} {
		got := prTitle(map[string]string{"title": in})
		if got != want {
			t.Errorf("title %q: %q, want %q", in, got, want)
		}
		if n := len([]rune(got)); n > 100 {
			t.Errorf("title %q: %d characters", in, n)
		}
	}
}

func TestSanitize(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"inline image", "See ![logo](https://example.local/a.png) here.", "See  here."},
		{"reference image", "A ![logo][l] B\n\n[l]: https://example.local/a.png", "A  B\n\n\\[l]: https://example.local/a.png"},
		{"img tag", `A <img src="https://example.local/t.png" width=1> B <IMG SRC=x>`, "A  B "},
		{"details", "<details><summary>Log</summary>x</details>", "&lt;details>&lt;summary>Log&lt;/summary>x&lt;/details>"},
		{"link", "Read [the docs](https://example.local/docs).", "Read [the docs (https://example.local/docs)](https://example.local/docs)."},
		{"link with a title", `[docs](https://example.local/d "Docs")`, "[docs (https://example.local/d)](https://example.local/d)"},
		{"link with a mention", "[@bo](https://example.local/bo)", "[@\u200bbo (https://example.local/bo)](https://example.local/bo)"},
		{"bare URL", "Read https://example.local/a/@bo?b=1&c=2 now.", "Read https://example.local/a/@bo?b=1&c=2 now."},
		{"user", "Thanks @bo.", "Thanks @\u200bbo."},
		{"team", "cc @acme/core", "cc @\u200bacme/core"},
		{"code span", "Use `List<T>` & `@x`.", "Use `List<T>` &amp; `@x`."},
		{"fence", "```python\n@decorator\ndef f(): return \"<b>\"\n```", "```python\n@decorator\ndef f(): return \"<b>\"\n```"},
		// Edges that must not open a hole.
		{"email", "Mail bo@example.local.", "Mail bo@example.local."},
		{"escaped mention", `\@bo`, "\\@\u200bbo"},
		{"entity", "&#64;bo &lt;", "&amp;#64;bo &amp;lt;"},
		{"quote", "> a -> b", "> a -> b"},
		{"escaped backtick", "\\`<b>`", "\\`&lt;b>`"},
		{"double backticks", "``a ` <b>`` `x", "``a ` <b>`` `x"},
		{"code span over two lines", "`a\n<b>`", "`a\n&lt;b>`"},
		{"link address with a backtick", "[a](x`y)<b>`", "\\[a](x`y)<b>`"},
		{"reference link", "[a][r]\n[r]: https://example.local", "\\[a]\\[r]\n\\[r]: https://example.local"},
		{"task list", "- [ ] <b>", "- \\[ ] &lt;b>"},
		{"fence with no end", "```\n<b>", "\\```\n&lt;b>"},
		{"indented fence", "- a\n  ```\n<b>\n  ```", "- a\n  ```\n&lt;b>\n  ```"},
		{"fence with a backtick in the info", "```a`\n<b>\n```", "```a`\n&lt;b>\n\\```"},
		{"tilde fence", "~~~~\n<b>\n~~~\n@x\n~~~~", "~~~~\n<b>\n~~~\n@x\n~~~~"},
	} {
		if got := sanitize(c.in); got != c.want {
			t.Errorf("%s: sanitize(%q)\n got %q\nwant %q", c.name, c.in, got, c.want)
		}
	}
}

// publishRepo makes the mirror of the runner and the merge bundle of a
// task, and gives the vars of the publish step.
func publishRepo(t *testing.T, r *Runner, fake *fakeMagi) map[string]string {
	t.Helper()
	vars, _ := publishUpstream(t, r, fake)
	return vars
}

// publishUpstream is publishRepo, and it also gives the directory of the
// upstream (a bare repository: the forge of the test).
func publishUpstream(t *testing.T, r *Runner, fake *fakeMagi) (map[string]string, string) {
	t.Helper()
	up := t.TempDir()
	git(t, up, "init", "-q", "--bare", "--initial-branch=main", up)
	work := t.TempDir()
	git(t, work, "clone", "-q", up, work)
	os.WriteFile(filepath.Join(work, "a.txt"), []byte("a\n"), 0o644)
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "start")
	git(t, work, "push", "-q", "origin", "HEAD:main")
	r.Source = &sourceserver.Service{Dir: t.TempDir(), AllowFileUpstream: true}
	if _, err := r.Source.CreateRepo(sourceCtx(context.Background()), sourceapi.CreateRepoRequest{Name: "r", DefaultBranch: ptr("main"), Upstream: ptr("file://" + up)}); err != nil {
		t.Fatal(err)
	}
	git(t, work, "checkout", "-q", "-b", candidate("run_1"))
	os.WriteFile(filepath.Join(work, "a.txt"), []byte("b\n"), 0o644)
	git(t, work, "commit", "-q", "-am", "change")
	bundle := filepath.Join(t.TempDir(), "merge.bundle")
	git(t, work, "bundle", "create", "-q", bundle, "origin/main.."+candidate("run_1"))
	b, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	fake.artifacts["sha256:merge"] = b
	return map[string]string{"repo": "r", "gate": GateCI, "merge.bundle": "sha256:merge", "merge.commit": git(t, work, "rev-parse", "HEAD"),
		"title":              "fix: thank @bo",
		"instructions":       "See ![x](https://example.local/x.png)<details>, ask @acme/core.",
		"apprentice.summary": "```go\n@decorator\n```\nKept `List<T>`.",
		"gate.findings":      "[docs](https://example.local/docs)"}, up
}

// The sanitized title and text of a task reach the forge in the real
// publish step.
var publishedText = []string{
	"## Instructions\n\nSee &lt;details>, ask @\u200bacme/core.\n\n",
	"## Summary of the apprentice\n\n```go\n@decorator\n```\nKept `List<T>`.\n\n",
	"## Checker\n\n[docs (https://example.local/docs)](https://example.local/docs)\n\n",
}

func TestPublishSanitizesThePullRequestOnGitHub(t *testing.T) {
	old := gh
	t.Cleanup(func() { gh = old })
	var created []string
	gh = func(_ context.Context, args ...string) ([]byte, error) {
		switch strings.Join(args[:2], " ") {
		case "pr list":
			return nil, nil
		case "pr create":
			created = args
			return []byte("https://github.com/o/r/pull/7\n"), nil
		}
		return nil, fmt.Errorf("unexpected gh %v", args)
	}
	r, fake := reportRunner(t, map[string]Repo{"r": {Upstream: "git@github.com:o/r.git", DefaultBranch: "main", Publish: true, PullRequests: true}})
	vars := publishRepo(t, r, fake)
	res, err := r.publish(context.Background(), magiapi.RunnerAssignment{Run: "run_1", Step: "publish", Vars: vars}, magiapi.RunnerStep{Run: "run_1", Step: "publish"})
	if err != nil || res.Outputs["pr.url"] != "https://github.com/o/r/pull/7" {
		t.Fatalf("publish: %+v, %v", res, err)
	}
	arg := func(name string) string {
		i := slices.Index(created, name)
		if i < 0 || i+1 >= len(created) {
			t.Fatalf("gh pr create has no %s: %q", name, created)
		}
		return created[i+1]
	}
	if got := arg("--title"); got != "fix: thank @\u200bbo" {
		t.Errorf("title %q", got)
	}
	for _, want := range publishedText {
		if body := arg("--body"); !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
}

func TestPublishSanitizesThePullRequestOnVCSStar(t *testing.T) {
	r, star, fake, _ := starRunner(t)
	repo := r.Cfg.Repos["r"]
	repo.Publish = true
	r.Cfg.Repos["r"] = repo
	vars := publishRepo(t, r, fake)
	res, err := r.publish(context.Background(), magiapi.RunnerAssignment{Run: "run_1", Step: "publish", Vars: vars}, magiapi.RunnerStep{Run: "run_1", Step: "publish"})
	if err != nil || res.Outputs["pr.url"] == "" || len(star.opened) != 1 {
		t.Fatalf("publish: %+v, %v, %d pull requests", res, err, len(star.opened))
	}
	in := star.opened[0]
	if in.Title != "fix: thank @\u200bbo" {
		t.Errorf("title %q", in.Title)
	}
	for _, want := range publishedText {
		if !strings.Contains(deref(in.Body), want) {
			t.Errorf("body lacks %q:\n%s", want, deref(in.Body))
		}
	}
}

// The hello tells the facts of the repositories: what the configuration
// says of each, and its gate.
func TestRepoFactsOfTheHello(t *testing.T) {
	got := repoFacts(map[string]Repo{
		"magi":    {Upstream: "git@github.com:o/magi.git"},
		"widgets": {Description: "The widgets shop.", TitlePattern: `^(feat|fix): `, TitleRule: "A conventional commit subject.", PullRequests: true, Checks: []string{"CI"}, Gate: GateCI},
		"docs":    {Description: "The handbook.", PullRequests: true},
	})
	if len(got) != 3 || got[0].Name != "docs" || got[1].Name != "magi" || got[2].Name != "widgets" {
		t.Fatalf("%+v", got)
	}
	if *got[0].Description != "The handbook." || got[0].TitlePattern != nil || got[0].TitleRule != nil {
		t.Fatalf("docs = %+v", got[0])
	}
	if *got[2].TitlePattern != `^(feat|fix): ` || *got[2].TitleRule != "A conventional commit subject." {
		t.Fatalf("widgets = %+v", got[2])
	}
	// The gate: a review on GitHub with pull requests, a person in Magi
	// without, and what the configuration says.
	for i, want := range []string{"review review,task", "task task", "ci ci,review,task"} {
		g := slices.Clone(got[i].Gates)
		slices.Sort(g)
		if have := *got[i].Gate + " " + strings.Join(g, ","); have != want {
			t.Errorf("%s: gate %q, want %q", got[i].Name, have, want)
		}
	}
}

// A title pattern that is no regular expression stops the runner at its
// start, not at the first task.
func TestLoadConfigRefusesABadTitlePattern(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	data := `{"server":"https://magi.example.local","name":"n","linkchain_url":"https://linkchain.example.local","credential_file":"/tmp/t","state_dir":"/tmp/s","repos":{"r":{"title_pattern":"("}}}`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "title_pattern") {
		t.Fatalf("err = %v", err)
	}
}
