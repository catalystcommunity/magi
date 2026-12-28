package runner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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
