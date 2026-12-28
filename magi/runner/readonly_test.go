package runner

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/compose"
)

// LoadConfig reads read_only of a repository; the default is false. The
// hello tells Magi only of a read-only repository.
func TestLoadConfigRepoReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	data := `{"server":"https://magi.example.local","name":"n","linkchain_url":"https://linkchain.example.local","credential_file":"/tmp/t","state_dir":"/tmp/s",
		"repos":{"handbook":{"read_only":true},"shop":{}}}`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Repos["handbook"].ReadOnly || c.Repos["shop"].ReadOnly {
		t.Fatalf("read_only: handbook %v, shop %v", c.Repos["handbook"].ReadOnly, c.Repos["shop"].ReadOnly)
	}
	got := repoFacts(c.Repos)
	if len(got) != 2 || got[0].Name != "handbook" || got[1].Name != "shop" {
		t.Fatalf("facts = %+v", got)
	}
	if got[0].ReadOnly == nil || !*got[0].ReadOnly || got[1].ReadOnly != nil {
		t.Fatalf("read_only of the hello: handbook %v, shop %v", got[0].ReadOnly, got[1].ReadOnly)
	}
}

// The prepare step refuses a code change on a read-only repository, also
// when Magi started it. A question (an investigation or a study) gets its
// environment, and the upstream of the repository with no password.
func TestPrepareReadOnlyRepository(t *testing.T) {
	up, _, _ := evalUpstream(t)
	readOnly := func(r *Runner, _ *fakeMagi) {
		r.Cfg.Sandbox.AllowHostNetwork = true
		repo := r.Cfg.Repos["r"]
		repo.ReadOnly = true
		r.Cfg.Repos["r"] = repo
	}
	_, _, fake, err := prepareWith(t, up, map[string]string{"repo": "r", "title": "Change it"}, readOnly)
	if err == nil || !strings.Contains(err.Error(), "the repository r is read-only on runner test: it is for investigations and studies only") {
		t.Fatalf("a code change on a read-only repository: %v", err)
	}
	if len(fake.posts) != 0 {
		t.Fatalf("the refused change posted: %q", fake.posts)
	}
	_, out, _, err := prepareWith(t, up, map[string]string{"repo": "r", "title": "Study of r", "mode": "question"}, readOnly)
	if err != nil {
		t.Fatal(err)
	}
	if out["environment"] != "run_1" || out["upstream"] != "file://"+up {
		t.Fatalf("outputs = %v", out)
	}
	// A code change on a repository that is not read-only has no upstream
	// in its outputs.
	_, out, _, err = prepareVars(t, up, map[string]string{"repo": "r", "title": "Change it"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := out["upstream"]; ok {
		t.Fatalf("a code change got the upstream: %v", out)
	}
}

// The step study is a question: the apprentice runs in question mode with
// the limits of a question (60 model calls, 15 minutes), also with no
// mode var.
func TestStudyStep(t *testing.T) {
	if !slices.Contains(Steps, "study") || !updateGivesBack["study"] {
		t.Fatalf("the runner does not run the step study: %v", Steps)
	}
	var cfg Config
	cfg.Apprentice.MaxSteps = 400
	res, fake, args, env := apprenticeStep(t, "study",
		`{"status": "finished", "outcome": "done", "summary": "## What it is\nA shop.", "steps": 5, "tool_calls": 9}`,
		map[string]string{"title": "Study of shop", "instructions": "Study this repository."}, cfg)
	if res.Outcome != "done" || res.Outputs["apprentice.summary"] != "## What it is\nA shop." {
		t.Fatalf("result = %+v", res)
	}
	if !strings.Contains(args, "--question") {
		t.Errorf("arguments = %q", args)
	}
	if !strings.Contains(env, "MAGI_APPRENTICE_MAX_STEPS=60") || !strings.Contains(env, "MAGI_APPRENTICE_MAX_SECONDS=900") {
		t.Errorf("limits = %q", env)
	}
	if len(fake.posts) != 0 {
		t.Errorf("the runner posted to the person: %q", fake.posts)
	}
}

// The study step reads the brief from BRIEF.md in the repository clone
// before the cleanup. The final message of the worker is short, and a brief
// of more than 4000 characters reaches the learn step whole. With no file,
// study.brief is the summary. The runner cuts the file at 100 KB, at the
// start of a line, and tells it in a note.
func TestStudyStepReadsBriefFile(t *testing.T) {
	needView(t)
	up, _, _ := evalUpstream(t)
	r, out, fake, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Study of r", "mode": "question"})
	if err != nil {
		t.Fatal(err)
	}
	r.Cfg.Apprentice.Python, r.Cfg.Apprentice.Path = fakeApprentice(t, `{"status": "finished", "outcome": "done", "summary": "I wrote BRIEF.md.", "steps": 5, "tool_calls": 9}`)
	vars := map[string]string{"repo": "r", "title": "Study of r", "mode": "question", "instructions": "Study this repository."}
	for k, v := range out {
		vars[k] = v
	}
	ctx := context.Background()
	step := func() Result {
		t.Helper()
		res, err := r.study(ctx, magiapi.RunnerAssignment{Run: "run_1", Step: "study", Claim: "c", Vars: vars}, magiapi.RunnerStep{Run: "run_1", Step: "study", Claim: "c"})
		if err != nil || res.Outcome != "done" || res.Outputs["apprentice.summary"] != "I wrote BRIEF.md." {
			t.Fatalf("study step: %+v, %v", res, err)
		}
		return res
	}
	write := func(body string) {
		t.Helper()
		if err := r.writeFile(ctx, vars["environment"], vars["workdir"]+"/"+compose.BriefFile, []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if res := step(); res.Outputs["study.brief"] != "I wrote BRIEF.md." || !hasNote(fake.notes, "The worker wrote no BRIEF.md.") {
		t.Fatalf("no file: study.brief = %q, notes %q", res.Outputs["study.brief"], fake.notes)
	}
	long := "## What it is\nWidgets is a shop.\n\n## Parts\n" + strings.Repeat("- widgets-part: a part of the shop that does one thing.\n", 120) + "## Files\n- api/: the HTTP service.\n"
	if len(long) <= 4000 {
		t.Fatalf("the brief has %d bytes: the test needs more than 4000", len(long))
	}
	write(long)
	if got := step().Outputs["study.brief"]; got != long {
		t.Fatalf("a long brief: study.brief has %d bytes, want %d", len(got), len(long))
	}
	line := strings.Repeat("x", 99) + "\n"
	at := strings.Repeat(line, 1024)
	if len(at) != studyBriefBytes {
		t.Fatalf("the brief at the limit has %d bytes", len(at))
	}
	write(at)
	if got := step().Outputs["study.brief"]; got != at || hasNote(fake.notes, "more than the limit") {
		t.Fatalf("a brief at the limit: %d bytes, notes %q", len(got), fake.notes)
	}
	write(at + line)
	if got := step().Outputs["study.brief"]; got != at ||
		!hasNote(fake.notes, "BRIEF.md has 102500 bytes, more than the limit of 102400. The learn step gets only its first 102400 bytes.") {
		t.Fatalf("a brief past the limit: %d bytes, notes %q", len(got), fake.notes)
	}
}
