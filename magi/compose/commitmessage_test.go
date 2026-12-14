package compose

import (
	"context"
	"strings"
	"sync"
	"testing"

	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
	sourceapi "github.com/catalystcommunity/magi/primitives/source/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

const (
	robTrailer = "Co-authored-by: Rob Weaver <3752123+roboweaver@users.noreply.github.com>"
	annTrailer = "Co-authored-by: Ann Example <ann@example.local>"
)

// Each Co-authored-by line of the instructions becomes a trailer at the
// end of the message, once, in the order of the instructions. Other lines
// that name a co-author are not trailers.
func TestCommitMessageTrailers(t *testing.T) {
	cases := []struct {
		name, instructions, summary, want string
	}{
		{"no trailer", "Fix the worker.\nThe work is co-authored by someone.", "I fixed it.",
			"Fix the worker\n\nI fixed it."},
		{"one trailer", "Carry the work forward.\n" + robTrailer + "\nEnd the message with the line above.", "I fixed it.",
			"Fix the worker\n\nI fixed it.\n\n" + robTrailer},
		{"two trailers in order", annTrailer + "\nCarry the work forward.\n  co-authored-by:   Rob Weaver   <3752123+roboweaver@users.noreply.github.com>  ", "I fixed it.",
			"Fix the worker\n\nI fixed it.\n\n" + annTrailer + "\n" + robTrailer},
		{"each trailer once", robTrailer + "\n" + annTrailer + "\nCO-AUTHORED-BY: Rob Weaver <3752123+roboweaver@users.noreply.github.com>", "I fixed it.",
			"Fix the worker\n\nI fixed it.\n\n" + robTrailer + "\n" + annTrailer},
		{"prose and forms with no email are not trailers",
			"co-authored by someone\nCo-authored-by: Rob Weaver\nCo-authored-by: Rob Weaver rob@example.local\nCo-authored-by: <rob@example.local>\n" +
				"Add the line Co-authored-by: Rob Weaver <rob@example.local> to the message.\nCo-authored-by: Rob <not an email>",
			"I fixed it.", "Fix the worker\n\nI fixed it."},
		{"no summary", robTrailer, "", "Fix the worker\n\n" + robTrailer},
		{"a summary that copies the trailer has it once", robTrailer, "I fixed it.\n\nco-authored-by: Rob Weaver <3752123+roboweaver@users.noreply.github.com>\n",
			"Fix the worker\n\nI fixed it.\n\n" + robTrailer},
	}
	for _, c := range cases {
		got := CommitMessage(map[string]string{"title": "Fix the worker", "instructions": c.instructions, "apprentice.summary": c.summary})
		if got != c.want {
			t.Errorf("%s: message =\n%q\nwant\n%q", c.name, got, c.want)
		}
	}
}

// A revise or a rework gives a new summary: the trailers stay, and the
// body starts with the summary as the worker wrote it.
func TestCommitMessageNewSummaryKeepsTrailers(t *testing.T) {
	vars := map[string]string{"title": "Fix the worker", "instructions": "Fix it.\n" + robTrailer + "\n" + annTrailer,
		"apprentice.summary": "**What I changed**\n\nThe first round."}
	if got, want := CommitMessage(vars), "Fix the worker\n\n**What I changed**\n\nThe first round.\n\n"+robTrailer+"\n"+annTrailer; got != want {
		t.Fatalf("first round: %q, want %q", got, want)
	}
	vars["apprentice.summary"] = "**What I changed**\n\nThe revise round."
	if got, want := CommitMessage(vars), "Fix the worker\n\n**What I changed**\n\nThe revise round.\n\n"+robTrailer+"\n"+annTrailer; got != want {
		t.Fatalf("revise round: %q, want %q", got, want)
	}
}

// scriptExecution is a checkExecution that keeps each script.
type scriptExecution struct {
	checkExecution
	smu     sync.Mutex
	scripts []string
}

func (f *scriptExecution) Exec(ctx context.Context, r executionapi.ExecRequest) (executionapi.ExecResult, error) {
	f.smu.Lock()
	f.scripts = append(f.scripts, r.Argv[len(r.Argv)-1])
	f.smu.Unlock()
	return f.checkExecution.Exec(ctx, r)
}

// Without runners, the check step of Magi commits with the message of
// CommitMessage: the trailers of the instructions are at its end.
func TestCheckCommitsWithTrailers(t *testing.T) {
	ex := &scriptExecution{}
	arts := &fakeArtifacts{body: map[string][]byte{}}
	sys, _, _ := adminEnv(t, Config{CheckCommand: "./tools/check.sh"}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ExecutionService": executionapi.ExecutionServiceOps(ex),
		"ArtifactService":  artifactsapi.ArtifactServiceOps(arts),
		"SourceService":    sourceapi.SourceServiceOps(bundleSource{}),
	})
	ctx := sys.AsService(context.Background())
	a := workflowapi.Assignment{Run: "run_1", Step: "check", Owner: "user:a@example.local", Vars: map[string]string{
		"repo": "magi", "title": "Fix the worker", "environment": "env_1", "workdir": "/work/repo",
		"branch": "magi/run_1", "base_commit": "0123456789abcdef",
		"instructions": "Fix it.\n" + robTrailer, "apprentice.summary": "**What I changed**\n\nI fixed it."}}
	if res, err := sys.check(ctx, a, func(string) {}); err != nil || res.Outcome != "pass" {
		t.Fatalf("check: %+v, %v", res, err)
	}
	want := "<<'MAGI_MSG'\nFix the worker\n\n**What I changed**\n\nI fixed it.\n\n" + robTrailer + "\nMAGI_MSG\n"
	for _, s := range ex.scripts {
		if strings.Contains(s, "git commit") {
			if !strings.Contains(s, want) {
				t.Fatalf("the commit script has no message %q:\n%s", want, s)
			}
			return
		}
	}
	t.Fatalf("no commit script in %q", ex.scripts)
}
