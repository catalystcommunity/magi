package compose

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
	sourceapi "github.com/catalystcommunity/magi/primitives/source/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
	workflowserver "github.com/catalystcommunity/magi/primitives/workflow/server"
)

// A merge conflict sends the task back to the work step, and the rebased
// change goes through the check and the review again. After the limit of
// rounds, a person decides. The definition is valid for the workflow
// service in both forms.
func TestCodeChangeConflictGoesBackToWork(t *testing.T) {
	for _, runners := range []bool{true, false} {
		d := codeChangeDefinition(runners)
		if err := workflowserver.Validate(d); err != nil {
			t.Fatalf("runners %v: %v", runners, err)
		}
		steps := map[string]workflowapi.Step{}
		for _, st := range d.Steps {
			steps[st.Id] = st
		}
		m := steps["merge"].Next
		if m["conflict"] != "work" || m["blocked"] != "blocked" || m["done"] != "release" {
			t.Fatalf("runners %v: merge next = %v", runners, m)
		}
		if steps["work"].Next["done"] != "check" || steps["check"].Next["pass"] != "review" || steps["review"].Next["approve"] != "merge-turn" {
			t.Fatalf("runners %v: the rebased change does not go through check and review: work %v, check %v", runners, steps["work"].Next, steps["check"].Next)
		}
		if b := steps["blocked"]; b.Next["resume"] != "work" || !strings.Contains(deref(b.Prompt), "conflict") {
			t.Fatalf("runners %v: blocked = %+v", runners, b)
		}
	}
}

// localExecution runs the scripts of one environment with bash in a
// directory of the test. The path /work of the environment is that
// directory.
type localExecution struct {
	executionapi.ExecutionService
	dir string
}

func (f *localExecution) path(p string) string {
	if rest, ok := strings.CutPrefix(p, "/work"); ok {
		return f.dir + rest
	}
	return p
}

func (f *localExecution) Exec(ctx context.Context, r executionapi.ExecRequest) (executionapi.ExecResult, error) {
	args := append([]string{}, r.Argv...)
	args[len(args)-1] = strings.ReplaceAll(args[len(args)-1], "/work/", f.dir+"/")
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Dir = f.path(deref(r.Cwd))
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	res := executionapi.ExecResult{}
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return res, err
		}
		res.ExitCode = int64(ee.ExitCode())
	}
	res.Stdout, res.Stderr = out.Bytes(), errb.Bytes()
	return res, nil
}

func (f *localExecution) WriteFile(_ context.Context, r executionapi.WriteFileRequest) (executionapi.WriteFileResponse, error) {
	return executionapi.WriteFileResponse{}, os.WriteFile(f.path(r.Path), r.Body, 0o600)
}

func (f *localExecution) ReadFile(_ context.Context, r executionapi.ReadFileRequest) (executionapi.FileContent, error) {
	b, err := os.ReadFile(f.path(r.Path))
	return executionapi.FileContent{Path: r.Path, Body: b}, err
}

// conflictSource has no upstream, refuses each merge with a conflict, and
// gives the bundle of the newest default branch.
type conflictSource struct {
	sourceapi.SourceService
	bundle []byte
}

func (conflictSource) Sync(context.Context, sourceapi.SyncRequest) (sourceapi.SyncResult, error) {
	return sourceapi.SyncResult{Status: "up-to-date"}, nil
}

func (conflictSource) Merge(context.Context, sourceapi.MergeRequest) (sourceapi.MergeResult, error) {
	return sourceapi.MergeResult{Merged: false, Message: ptr("conflict in a.go")}, nil
}

func (f conflictSource) Bundle(context.Context, sourceapi.BundleRequest) (sourceapi.BundleResponse, error) {
	return sourceapi.BundleResponse{Bundle: f.bundle}, nil
}

func (conflictSource) PushBundle(context.Context, sourceapi.PushBundleRequest) (sourceapi.PushBundleResponse, error) {
	return sourceapi.PushBundleResponse{Updated: []sourceapi.Ref{}}, nil
}

// noticeConversation keeps the posts, and takes the notice and the
// annotations of a post.
type noticeConversation struct{ postConversation }

func (*noticeConversation) Notify(context.Context, conversationapi.NotifyRequest) (conversationapi.Notice, error) {
	return conversationapi.Notice{}, nil
}

func (*noticeConversation) Annotate(context.Context, conversationapi.AnnotateRequest) (conversationapi.Annotation, error) {
	return conversationapi.Annotation{}, nil
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=T", "GIT_AUTHOR_EMAIL=t@example.local", "GIT_COMMITTER_NAME=T", "GIT_COMMITTER_EMAIL=t@example.local")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeIn(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The merge step of Magi meets a conflict: the work directory gets the
// newest default branch with the change applied as far as it applies, the
// work round gets the facts of the conflict, the check after it shows the
// range diff to the reviewer, and the fourth conflict waits for a person.
// The calls go through the HTTP transport to the fake services.
func TestMergeConflictRound(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	const before = "package a\n\nconst Limit = 3\n\nfunc A() int { return Limit }\n"
	up := t.TempDir()
	gitIn(t, up, "init", "-q", "-b", "main")
	writeIn(t, up, "a.go", before)
	gitIn(t, up, "add", "-A")
	gitIn(t, up, "commit", "-q", "-m", "start")
	base := gitIn(t, up, "rev-parse", "HEAD")

	// The task changed the limit and added a file. Its checks passed.
	work := t.TempDir()
	gitIn(t, work, "clone", "-q", up, "repo")
	repo := filepath.Join(work, "repo")
	gitIn(t, repo, "config", "user.name", "Magi")
	gitIn(t, repo, "config", "user.email", "magi@example.local")
	gitIn(t, repo, "checkout", "-q", "-b", "task/run_1")
	writeIn(t, repo, "a.go", strings.Replace(before, "Limit = 3", "Limit = 5", 1))
	writeIn(t, repo, "b.go", "package a\n\nfunc B() int { return 2 * Limit }\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "Raise the limit")
	head := gitIn(t, repo, "rev-parse", "HEAD")

	// A different task merged first and changed the same line.
	writeIn(t, up, "a.go", strings.Replace(before, "Limit = 3", "Limit = 4", 1))
	writeIn(t, up, "c.go", "package a\n\nfunc C() {}\n")
	gitIn(t, up, "add", "-A")
	gitIn(t, up, "commit", "-q", "-m", "Raise the limit of the queue")
	newBase := gitIn(t, up, "rev-parse", "HEAD")
	bundle := filepath.Join(t.TempDir(), "main.bundle")
	gitIn(t, up, "bundle", "create", "-q", bundle, "main")
	body, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}

	conv := &noticeConversation{}
	arts := &fakeArtifacts{body: map[string][]byte{}}
	sys, _, _ := adminEnv(t, Config{CheckCommand: "true"}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ExecutionService":    executionapi.ExecutionServiceOps(&localExecution{dir: work}),
		"ArtifactService":     artifactsapi.ArtifactServiceOps(arts),
		"SourceService":       sourceapi.SourceServiceOps(conflictSource{bundle: body}),
		"ConversationService": conversationapi.ConversationServiceOps(conv),
	})
	ctx := sys.AsService(context.Background())
	vars := map[string]string{"repo": "magi", "title": "Raise the limit", "environment": "env_1", "workdir": "/work/repo",
		"branch": "task/run_1", "default_branch": "main", "base_commit": base, "head_commit": head, turnHeld: "magi"}
	step := func(name string, h Handler) Result {
		t.Helper()
		res, err := h(ctx, workflowapi.Assignment{Run: "run_1", Step: name, Owner: "user:a@example.local", Vars: vars}, func(string) {})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for k, v := range res.Outputs {
			vars[k] = v
		}
		return res
	}
	posted := func(want string) bool {
		conv.mu.Lock()
		defer conv.mu.Unlock()
		for _, p := range conv.posts {
			if strings.Contains(p.Text, want) {
				return true
			}
		}
		return false
	}

	res := step("merge", sys.merge)
	if res.Outcome != "conflict" {
		t.Fatalf("merge = %+v", res)
	}
	// The run gives back the turn of its repository. A run of an older
	// definition ends at the conflict, and its result stays "conflict".
	if vars[turnHeld] != "" || vars["task.result"] != "conflict" || vars["conflict.rounds"] != "1" {
		t.Fatalf("outputs = %v", res.Outputs)
	}
	if vars["base_commit"] != newBase || vars["conflict.approved_base"] != base || vars["conflict.approved_head"] != head || vars["conflict.files"] != "a.go" {
		t.Fatalf("outputs = %v", res.Outputs)
	}
	if !posted("there is a conflict in a.go") {
		t.Fatalf("no notice of the conflict: %+v", conv.posts)
	}
	// The work directory has the newest default branch, the change applied
	// as far as it applies, and conflict markers where it does not.
	if got := gitIn(t, repo, "rev-parse", "HEAD", "task/run_1", "refs/magi/approved"); got != newBase+"\n"+newBase+"\n"+head {
		t.Fatalf("HEAD, branch, approved = %q", got)
	}
	a, _ := os.ReadFile(filepath.Join(repo, "a.go"))
	if !strings.Contains(string(a), "<<<<<<<") || !strings.Contains(string(a), "Limit = 4") || !strings.Contains(string(a), "Limit = 5") {
		t.Fatalf("a.go = %q", a)
	}
	for _, f := range []string{"b.go", "c.go"} {
		if _, err := os.Stat(filepath.Join(repo, f)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	if u := gitIn(t, repo, "ls-files", "-u"); u != "" {
		t.Fatalf("the index has entries of the merge: %q", u)
	}
	// The work round gets the files, the hunks, the commits of the default
	// branch with their files, and the instruction.
	brief := vars["conflict.brief"]
	for _, want := range []string{"conflict round 1 of 3", "Files with a conflict:\n- a.go\n", "+<<<<<<<", "Raise the limit of the queue", "c.go",
		"Rebase the change onto the newest main. Keep the intent of the change.", "The ref refs/magi/approved keeps the change that passed its review (its base is commit " + base[:12] + ").",
		"Do not merge a generated file by hand."} {
		if !strings.Contains(brief, want) {
			t.Fatalf("the brief has no %q:\n%s", want, brief)
		}
	}
	// An outside worker has no git directory: the brief tells it to run no
	// git command.
	if strings.Contains(brief, "`git ") {
		t.Fatalf("the brief names a git command:\n%s", brief)
	}

	// The work round resolves the conflict. The check then shows the range
	// diff of the approved patch and the new patch to the reviewer.
	writeIn(t, repo, "a.go", strings.Replace(before, "Limit = 3", "Limit = 5", 1))
	res = step("check", sys.check)
	if res.Outcome != "pass" || vars["conflict.brief"] != "" || vars["task.result"] != "" {
		t.Fatalf("check = %+v", res)
	}
	g, err := arts.Get(ctx, artifactsapi.GetRequest{Digest: vars["rebase.range_diff"]})
	if err != nil {
		t.Fatalf("range diff artifact: %v", err)
	}
	rd := string(g.Body)
	if !strings.Contains(rd, "-const Limit = 3") || !strings.Contains(rd, "-const Limit = 4") {
		t.Fatalf("range diff = %q", rd)
	}
	if !posted("This is a rebase after a merge conflict (conflict round 1 of 3)") || !posted(strings.TrimSpace(rd)) {
		t.Fatalf("the review request has no rebase note with the range diff: %+v", conv.posts)
	}

	// The fourth conflict of the task waits for a person, with the reason.
	vars["conflict.rounds"] = "3"
	res = step("merge", sys.merge)
	if res.Outcome != "blocked" || vars["apprentice.blocked"] != "true" || !strings.Contains(vars["apprentice.error"], "a conflict 4 times") {
		t.Fatalf("merge after 3 rounds = %+v", res)
	}
	if !posted("Decide on the task: resume starts another round that rebases the change") {
		t.Fatalf("no notice of the block: %+v", conv.posts)
	}
}

// When the three-way merge cannot start (the default branch removed a file
// that the change changed), the parts that apply are applied. The brief
// names the removed file with its change in the approved patch, and each
// file with a hunk that did not apply, with the hunk. No .rej file stays
// for the commit of the check.
func TestConflictScriptWithARemovedFile(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q", "-b", "main")
	writeIn(t, repo, "keep.txt", "a\nb\n")
	writeIn(t, repo, "gone.txt", "hello\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "start")
	base := gitIn(t, repo, "rev-parse", "HEAD")
	gitIn(t, repo, "checkout", "-q", "-b", "task/run_1")
	writeIn(t, repo, "keep.txt", "a\nB\n")
	writeIn(t, repo, "gone.txt", "hello there\n")
	writeIn(t, repo, "new.txt", "new\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "Change the files")
	head := gitIn(t, repo, "rev-parse", "HEAD")
	gitIn(t, repo, "checkout", "-q", "main")
	gitIn(t, repo, "rm", "-q", "gone.txt")
	writeIn(t, repo, "keep.txt", "a\nc\n")
	gitIn(t, repo, "commit", "-q", "-am", "Remove gone.txt")
	gitIn(t, repo, "checkout", "-q", "task/run_1")

	cmd := exec.Command("bash", "-c", ConflictScript(base, head, "task/run_1", "main", filepath.Join(t.TempDir(), "approved.patch"), ApprovedRef))
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("script: %v", err)
	}
	c := MergeConflict(map[string]string{"branch": "task/run_1", "base_commit": base}, "main", string(out))
	if c.Outcome != "conflict" || c.Outputs["conflict.files"] != "gone.txt\nkeep.txt" {
		t.Fatalf("result = %+v", c)
	}
	brief := c.Outputs["conflict.brief"]
	for _, want := range []string{"The change of gone.txt did not apply: the file is not there.", "+hello there", "The hunks of keep.txt that did not apply:", "+B"} {
		if !strings.Contains(brief, want) {
			t.Fatalf("the brief has no %q:\n%s", want, brief)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "new.txt")); string(b) != "new\n" {
		t.Fatalf("new.txt = %q: the part that applies must be applied", b)
	}
	if _, err := os.Stat(filepath.Join(repo, "keep.txt.rej")); !os.IsNotExist(err) {
		t.Fatalf("keep.txt.rej stays: %v", err)
	}
}

// A work round whose rebase onto the newest default branch met a conflict
// at its start gets the vars of the tree of ConflictScript: the new base,
// and a brief of the same kind as after a merge conflict. The brief has no
// conflict round and no approved change, and it names no git command.
func TestRoundConflict(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q", "-b", "main")
	writeIn(t, repo, "a.go", "package a\n\nconst Limit = 3\n")
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "start")
	base := gitIn(t, repo, "rev-parse", "HEAD")
	gitIn(t, repo, "checkout", "-q", "-b", "task/run_1")
	writeIn(t, repo, "a.go", "package a\n\nconst Limit = 5\n")
	gitIn(t, repo, "commit", "-q", "-am", "Raise the limit")
	head := gitIn(t, repo, "rev-parse", "HEAD")
	gitIn(t, repo, "checkout", "-q", "main")
	writeIn(t, repo, "a.go", "package a\n\nconst Limit = 4\n")
	gitIn(t, repo, "commit", "-q", "-am", "Raise the limit of the queue")
	up := gitIn(t, repo, "rev-parse", "HEAD")
	gitIn(t, repo, "checkout", "-q", "task/run_1")

	cmd := exec.Command("bash", "-c", ConflictScript(base, "HEAD", "task/run_1", "main", filepath.Join(t.TempDir(), "round.patch"), RoundStartRef))
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("script: %v", err)
	}
	vars, files := RoundConflict("main", base, string(out))
	if vars["base_commit"] != up || strings.Join(files, ",") != "a.go" || len(vars) != 2 {
		t.Fatalf("vars %v, files %q", vars, files)
	}
	if got := gitIn(t, repo, "rev-parse", "HEAD", RoundStartRef); got != up+"\n"+head {
		t.Fatalf("HEAD, the ref of the round start = %q", got)
	}
	if b, _ := os.ReadFile(filepath.Join(repo, "a.go")); !strings.Contains(string(b), "<<<<<<<") {
		t.Fatalf("a.go = %q", b)
	}
	brief := vars["conflict.brief"]
	for _, want := range []string{
		"main MOVED, AND THE REBASE OF THIS TASK MET A CONFLICT. Commits landed on main after the base of this task (" + base[:12] + ").",
		"The work directory now has the newest main (commit " + up[:12] + ") with the change of the task applied as far as it applies.",
		"Rebase the change onto the newest main. Keep the intent of the change. Keep the changes of the commits below. Remove each conflict marker.",
		"Edit the files: you do not need a git command for this.",
		"Do not merge a generated file by hand. Resolve the conflict in its source (for example a contract). " +
			"Then make the generated files again with the command of the repository that generates them, if it has one.",
		"Then do the other work of this round.",
		"Files with a conflict:\n- a.go\n", "+<<<<<<<", "Raise the limit of the queue",
	} {
		if !strings.Contains(brief, want) {
			t.Fatalf("the brief has no %q:\n%s", want, brief)
		}
	}
	for _, not := range []string{"`git ", "conflict round", "passed its review", ApprovedRef} {
		if strings.Contains(brief, not) {
			t.Fatalf("the brief has %q:\n%s", not, brief)
		}
	}
}

// The checker learns the base of the tree, and the commits of the default
// branch that the tree does not have, so that it does not call their code
// missing.
func TestCheckerBaseNote(t *testing.T) {
	base := "1111111111111111111111111111111111111111"
	got := CheckerBaseNote("main", base, "8202877 a sandbox with no proxy route fails closed\nabc1234 Raise the limit\n", "")
	want := "The tree of the change starts at commit 111111111111 of main. The diff shows only the change of the task against that commit. " +
		"These commits landed on main after that base, and the tree does not have them (short hash and subject):\n" +
		"8202877 a sandbox with no proxy route fails closed\nabc1234 Raise the limit\n" +
		"Do not report that code is missing, or that a statement about one of these commits is false, when one of these commits has that code. " +
		"Do not report the content of these commits as a defect of the change."
	if got != want {
		t.Fatalf("note =\n%s\nwant\n%s", got, want)
	}
	if got := CheckerBaseNote("main", base, "\n", ""); got != "The tree of the change starts at commit 111111111111 of main. "+
		"The diff shows only the change of the task against that commit. The tree has each commit of the newest main." {
		t.Fatalf("no newer commit: %q", got)
	}
	if got := CheckerBaseNote("main", base, "", "no bundle"); !strings.HasSuffix(got, " The runner could not read the newest main (no bundle), so the tree can lack commits that landed after its base.") {
		t.Fatalf("a failure: %q", got)
	}
}
