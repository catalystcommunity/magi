package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	magiapi "github.com/catalystcommunity/magi/magi/api"
	"golang.org/x/mod/module"
)

// The runner downloads only exact module versions that a summary names in
// "NEED MODULE" lines or in GOPROXY=off errors. Junk, "latest", branch
// names, and versions that are not canonical stay out.
func TestNeededModules(t *testing.T) {
	summary := "I added the import.\n" +
		"NEED MODULE: example.local/a@v1.2.3\n" +
		"- NEED MODULE: `example.local/b/v2@v2.0.1`\n" +
		"  * NEED MODULE: example.local/c@v0.0.0-20260101120000-abcdefabcdef\n" +
		"NEED MODULE: example.local/d@v4.0.0+incompatible\n" +
		"go: example.local/e@v0.3.0: module lookup disabled by GOPROXY=off\n" +
		"NEED MODULE: example.local/a@v1.2.3\n" + // the same module again
		"The text NEED MODULE: example.local/junk@v1.0.0 in a sentence.\n" +
		"NEED MODULE: example.local/f@latest\n" +
		"NEED MODULE: example.local/g@master\n" +
		"NEED MODULE: example.local/h@v1.2\n" +
		"NEED MODULE: example.local/i@1.2.3\n" +
		"NEED MODULE: example.local/j\n" +
		"NEED MODULE: -x.example.local/k@v1.0.0\n" +
		"NEED MODULE: example.local/l/v2@v1.0.0\n" +
		"NEED MODULE: example.local/m@v1.0.0 and more words\n"
	mods, bad := neededModules(summary)
	want := []module.Version{
		{Path: "example.local/a", Version: "v1.2.3"},
		{Path: "example.local/b/v2", Version: "v2.0.1"},
		{Path: "example.local/c", Version: "v0.0.0-20260101120000-abcdefabcdef"},
		{Path: "example.local/d", Version: "v4.0.0+incompatible"},
		{Path: "example.local/e", Version: "v0.3.0"},
	}
	if !slices.Equal(mods, want) {
		t.Errorf("modules = %v, want %v", mods, want)
	}
	for _, name := range []string{"example.local/f@latest", "example.local/g@master", "example.local/h@v1.2", "example.local/i@1.2.3",
		"example.local/j", "-x.example.local/k@v1.0.0", "example.local/l/v2@v1.0.0"} {
		if !slices.ContainsFunc(bad, func(b string) bool { return strings.HasPrefix(b, name+": ") }) {
			t.Errorf("no refusal of %s: %q", name, bad)
		}
	}
	if len(bad) != 7 {
		t.Errorf("refusals = %q", bad)
	}
	for _, b := range bad {
		if strings.Contains(b, "junk") || strings.Contains(b, "example.local/m@") {
			t.Errorf("a line that is not a NEED MODULE line gave %q", b)
		}
	}
	// The reasons are the errors of module.Check.
	for name, why := range map[string]string{"example.local/f@latest": "not a semantic version", "example.local/h@v1.2": "not canonical",
		"-x.example.local/k@v1.0.0": "leading dash", "example.local/j": "no version"} {
		i := slices.IndexFunc(bad, func(b string) bool { return strings.HasPrefix(b, name+": ") })
		if i < 0 || !strings.Contains(bad[i], why) {
			t.Errorf("the refusal of %s has no %q: %q", name, why, bad)
		}
	}
	if mods, bad := neededModules("Wrote the greeting.\nNo module was missing."); len(mods) != 0 || len(bad) != 0 {
		t.Errorf("a summary with no module: %v, %q", mods, bad)
	}
}

// At most 20 modules for each round.
func TestNeededModulesLimit(t *testing.T) {
	var b strings.Builder
	for i := range 23 {
		fmt.Fprintf(&b, "NEED MODULE: example.local/m%d@v1.0.%d\n", i, i)
	}
	mods, bad := neededModules(b.String())
	if len(mods) != maxModuleFetch || mods[0].Path != "example.local/m0" || mods[19].Path != "example.local/m19" {
		t.Fatalf("modules = %v", mods)
	}
	if len(bad) != 1 || bad[0] != "3 more modules: the limit is 20 for each round" {
		t.Fatalf("refusals = %q", bad)
	}
}

// fetchWorker gives a worker with module_fetch, and a fake go command in
// its PATH that writes its environment, its arguments, its directory,
// and the files of its directory to files in log. It prints reply.
func fetchWorker(t *testing.T, reply string, exit int) (Worker, string) {
	t.Helper()
	bin, log := t.TempDir(), t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nenv > %[1]s/env\necho \"$@\" > %[1]s/args\npwd > %[1]s/pwd\nls -A > %[1]s/ls\ncat <<'EOF'\n%[2]s\nEOF\nexit %[3]d\n",
		log, reply, exit)
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	w := Worker{AgentCommand: AgentCommand{Command: []string{"claude"},
		Env: map[string]string{"PATH": "/nonexistent:" + bin + ":/usr/bin:/bin", "GOMODCACHE": "~/cache/gomod", "GOPROXY": "off"}},
		ModuleFetch: &ModuleFetch{GoProxy: "https://proxy.example.local", GoSumDB: "sum.example.local"}}
	return w, log
}

// The download gets only its own variables: no variable of the runner
// (a token, a GOFLAGS or GONOSUMDB of the person) goes to it. GOPROXY and
// GOSUMDB come from module_fetch, GOMODCACHE from the worker.
func TestModuleDownloadCommandEnv(t *testing.T) {
	t.Setenv("MAGI_SECRET_TOKEN", "secret-value")
	t.Setenv("GOFLAGS", "-insecure")
	t.Setenv("GONOSUMDB", "example.local")
	t.Setenv("GOPROXY", "https://other.example.local")
	w, _ := fetchWorker(t, "{}", 0)
	home, _ := os.UserHomeDir()
	bin := strings.Split(w.Env["PATH"], ":")[1]
	cmd, err := moduleDownloadCommand(context.Background(), w, "/tmp/empty", module.Version{Path: "example.local/m", Version: "v1.2.3"})
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Path != filepath.Join(bin, "go") || !slices.Equal(cmd.Args[1:], []string{"mod", "download", "-json", "example.local/m@v1.2.3"}) || cmd.Dir != "/tmp/empty" {
		t.Errorf("command = %s %q in %s", cmd.Path, cmd.Args, cmd.Dir)
	}
	env := slices.Clone(cmd.Env)
	sort.Strings(env)
	want := []string{"GOFLAGS=-mod=mod", "GOINSECURE=", "GOMODCACHE=" + filepath.Join(home, "cache/gomod"), "GONOSUMDB=", "GOPRIVATE=",
		"GOPROXY=https://proxy.example.local", "GOSUMDB=sum.example.local", "GOTOOLCHAIN=local", "GOWORK=off", "PATH=" + bin + ":/usr/bin:/bin"}
	if !slices.Equal(env, want) {
		t.Errorf("env =\n%q\nwant\n%q", env, want)
	}
	// A worker with no GOMODCACHE or no go gets no command.
	noCache := w
	noCache.Env = map[string]string{"PATH": w.Env["PATH"]}
	if _, err := moduleDownloadCommand(context.Background(), noCache, "/tmp/empty", module.Version{Path: "example.local/m", Version: "v1.2.3"}); err == nil ||
		!strings.Contains(err.Error(), "GOMODCACHE") {
		t.Errorf("no GOMODCACHE: %v", err)
	}
	noGo := w
	noGo.Env = map[string]string{"PATH": "/nonexistent", "GOMODCACHE": "/cache"}
	if _, err := moduleDownloadCommand(context.Background(), noGo, "/tmp/empty", module.Version{Path: "example.local/m", Version: "v1.2.3"}); err == nil ||
		!strings.Contains(err.Error(), "no go command") {
		t.Errorf("no go: %v", err)
	}
}

// goModDownload runs the command with only its variables, in a new empty
// directory that it removes after the command.
func TestGoModDownloadRunsInAnEmptyDirectory(t *testing.T) {
	t.Setenv("MAGI_SECRET_TOKEN", "secret-value")
	w, log := fetchWorker(t, `{"Path": "example.local/m", "Version": "v1.2.3", "Zip": "/cache/m.zip"}`, 0)
	if err := goModDownload(context.Background(), w, module.Version{Path: "example.local/m", Version: "v1.2.3"}); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(log, name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	env := read("env")
	if strings.Contains(env, "MAGI_SECRET_TOKEN") || strings.Contains(env, "HOME=") || !strings.Contains(env, "GOPROXY=https://proxy.example.local\n") {
		t.Errorf("the env of the command:\n%s", env)
	}
	if args := read("args"); args != "mod download -json example.local/m@v1.2.3" {
		t.Errorf("args = %q", args)
	}
	if ls := read("ls"); ls != "" {
		t.Errorf("the directory of the command had %q", ls)
	}
	if _, err := os.Stat(read("pwd")); !os.IsNotExist(err) {
		t.Errorf("the directory of the command stays: %v", err)
	}
}

// The error of a download is the first line of "Error" in the JSON of go.
func TestGoModDownloadError(t *testing.T) {
	w, _ := fetchWorker(t, `{"Path": "example.local/m", "Version": "v1.2.3", "Error": "example.local/m@v1.2.3: reading https://proxy.example.local/example.local/m/@v/v1.2.3.info: 404 Not Found\n\tserver response: not found"}`, 1)
	err := goModDownload(context.Background(), w, module.Version{Path: "example.local/m", Version: "v1.2.3"})
	if err == nil || !strings.Contains(err.Error(), "404 Not Found") {
		t.Fatalf("err = %v", err)
	}
	if got := firstLine(err.Error()); strings.Contains(got, "server response") || !strings.HasSuffix(got, "404 Not Found") {
		t.Errorf("first line = %q", got)
	}
	// A command that fails with no JSON gives its exit status.
	w, _ = fetchWorker(t, "not json", 2)
	if err := goModDownload(context.Background(), w, module.Version{Path: "example.local/m", Version: "v1.2.3"}); err == nil || !strings.Contains(err.Error(), "exit status 2") {
		t.Errorf("err = %v", err)
	}
}

// fakeDownloads replaces moduleDownload: the modules in fail fail with
// their error. It gives the modules that the runner asked for.
func fakeDownloads(t *testing.T, fail map[string]string) func() []string {
	t.Helper()
	var mu sync.Mutex
	var asked []string
	old := moduleDownload
	moduleDownload = func(ctx context.Context, w Worker, m module.Version) error {
		mu.Lock()
		defer mu.Unlock()
		name := m.Path + "@" + m.Version
		asked = append(asked, name)
		if w.ModuleFetch == nil {
			t.Errorf("a download for a worker with no module_fetch")
		}
		if e, ok := fail[name]; ok {
			return errors.New(e)
		}
		return nil
	}
	t.Cleanup(func() { moduleDownload = old })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(asked)
	}
}

// fakeRounds is a round of an outside worker with no environment: it
// gives the summaries in order and keeps the vars of each round.
type fakeRounds struct {
	summaries []string
	vars      []map[string]string
}

func (f *fakeRounds) round(_ context.Context, a magiapi.RunnerAssignment, _ magiapi.RunnerStep, _ string, _ Worker) (Result, string, error) {
	n := len(f.vars)
	f.vars = append(f.vars, a.Vars)
	return Result{Outcome: "done", Outputs: map[string]string{"apprentice.summary": f.summaries[n]}}, f.summaries[n], nil
}

func fetchRounds(t *testing.T, w Worker, vars map[string]string, summaries ...string) (Result, *fakeRounds, *fakeMagi) {
	t.Helper()
	r, fake := reportRunner(t, nil)
	rounds := &fakeRounds{summaries: summaries}
	res, err := r.workerRounds(context.Background(), magiapi.RunnerAssignment{Run: "run_1", Step: "work", Vars: vars},
		magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"}, "claude-agent", w, rounds.round)
	if err != nil {
		t.Fatal(err)
	}
	return res, rounds, fake
}

var withFetch = Worker{AgentCommand: AgentCommand{Command: []string{"claude"}, Env: map[string]string{"GOMODCACHE": "/cache/gomod"}},
	ModuleFetch: &ModuleFetch{GoProxy: "https://proxy.example.local", GoSumDB: "sum.example.local"}}

// A summary that names modules gives a download and one more round. The
// prompt of that round names the modules, and the round counts as a
// failed check does. The note has each module and its result.
func TestOutsideWorkerFetchesModulesAndGetsAnotherRound(t *testing.T) {
	asked := fakeDownloads(t, map[string]string{"example.local/bad@v0.1.0": "example.local/bad@v0.1.0: 404 Not Found\nmore text"})
	res, rounds, fake := fetchRounds(t, withFetch, map[string]string{"title": "Use a module", "check.attempts": "0"},
		"Added the import.\nNEED MODULE: example.local/m@v1.2.3\nNEED MODULE: example.local/bad@v0.1.0\nNEED MODULE: example.local/x@latest",
		"Wrote the rest.")
	if got := asked(); !slices.Equal(got, []string{"example.local/m@v1.2.3", "example.local/bad@v0.1.0"}) {
		t.Fatalf("downloads = %q", got)
	}
	if len(rounds.vars) != 2 {
		t.Fatalf("%d rounds, want 2", len(rounds.vars))
	}
	if res.Outputs["apprentice.summary"] != "Wrote the rest." || res.Outputs["check.attempts"] != "1" {
		t.Errorf("result = %+v", res)
	}
	if rounds.vars[0][modulesVar] != "" || rounds.vars[1][modulesVar] != "example.local/m@v1.2.3" || rounds.vars[1]["check.attempts"] != "1" {
		t.Errorf("vars of the rounds = %v", rounds.vars)
	}
	task := workerTask(magiapi.RunnerAssignment{Vars: rounds.vars[1]}, "")
	if !strings.Contains(task, "\nThe runner downloaded these modules: example.local/m@v1.2.3. ") {
		t.Errorf("the prompt of the next round:\n%s", task)
	}
	if !hasNote(fake.notes, "example.local/m@v1.2.3: downloaded\nexample.local/bad@v0.1.0: example.local/bad@v0.1.0: 404 Not Found\n"+
		"example.local/x@latest: ") || hasNote(fake.notes, "more text") {
		t.Errorf("notes = %q", fake.notes)
	}
	if !hasNote(fake.notes, "gets another round with the downloaded modules (round 2 of 3)") {
		t.Errorf("notes = %q", fake.notes)
	}
}

// A summary with no module, or modules that do not download, gives no
// other round: the check step tells the failure.
func TestOutsideWorkerWithNoDownloadGetsNoOtherRound(t *testing.T) {
	asked := fakeDownloads(t, map[string]string{"example.local/m@v1.2.3": "404 Not Found"})
	res, rounds, fake := fetchRounds(t, withFetch, map[string]string{"title": "Say hello"}, "Wrote the greeting.")
	if len(rounds.vars) != 1 || len(asked()) != 0 || len(fake.notes) != 0 {
		t.Fatalf("a summary with no module: %d rounds, downloads %q, notes %q", len(rounds.vars), asked(), fake.notes)
	}
	if _, ok := res.Outputs["check.attempts"]; ok {
		t.Errorf("result = %+v", res)
	}
	res, rounds, fake = fetchRounds(t, withFetch, map[string]string{"title": "Use a module"}, "NEED MODULE: example.local/m@v1.2.3")
	if len(rounds.vars) != 1 || !slices.Equal(asked(), []string{"example.local/m@v1.2.3"}) {
		t.Fatalf("a module that does not download: %d rounds, downloads %q", len(rounds.vars), asked())
	}
	if _, ok := res.Outputs["check.attempts"]; ok || !hasNote(fake.notes, "example.local/m@v1.2.3: 404 Not Found") {
		t.Errorf("result = %+v, notes %q", res, fake.notes)
	}
}

// A worker with no module_fetch downloads nothing (as before module_fetch).
func TestOutsideWorkerWithNoModuleFetchDownloadsNothing(t *testing.T) {
	asked := fakeDownloads(t, nil)
	w := withFetch
	w.ModuleFetch = nil
	res, rounds, fake := fetchRounds(t, w, map[string]string{"title": "Use a module"}, "NEED MODULE: example.local/m@v1.2.3")
	if len(rounds.vars) != 1 || len(asked()) != 0 || len(fake.notes) != 0 || res.Outputs["apprentice.summary"] != "NEED MODULE: example.local/m@v1.2.3" {
		t.Fatalf("%d rounds, downloads %q, notes %q, result %+v", len(rounds.vars), asked(), fake.notes, res)
	}
}

// The round for the modules counts against the limit of rounds: at the
// limit, the work goes to the checks with no other round.
func TestOutsideWorkerModuleRoundsHaveALimit(t *testing.T) {
	asked := fakeDownloads(t, nil)
	res, rounds, fake := fetchRounds(t, withFetch, map[string]string{"title": "Use a module", "check.attempts": "2"},
		"NEED MODULE: example.local/m@v1.2.3")
	if len(rounds.vars) != 1 || len(asked()) != 1 || res.Outputs["check.attempts"] != "3" {
		t.Fatalf("%d rounds, downloads %q, result %+v", len(rounds.vars), asked(), res)
	}
	if !hasNote(fake.notes, "The task had 3 rounds; the limit is 3.") {
		t.Errorf("notes = %q", fake.notes)
	}
}

// A worker round through the real copy and the real view: the first
// round names a module, and the runner gives a second round from the tree
// with the work of the first round, with the downloaded module in its
// prompt.
func TestOutsideWorkerModuleRoundFlow(t *testing.T) {
	asked := fakeDownloads(t, nil)
	body := `n=$(cat "$(dirname "$0")/rounds" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "$(dirname "$0")/rounds"
cat greeting.txt > "$(dirname "$0")/seen.before.$n" 2>/dev/null
printf 'round %s\n' $n > greeting.txt
if [ $n = 1 ]; then printf '%s\n' '{"type":"result","is_error":false,"num_turns":3,"result":"Added the import.\nNEED MODULE: example.local/m@v1.2.3"}'; exit 0; fi`
	r, vars, seen, fake := workerSetup(t, body, 0, nil)
	w := r.Cfg.Workers["claude-agent"]
	w.Env = map[string]string{"GOMODCACHE": "/cache/gomod"}
	w.ModuleFetch = &ModuleFetch{GoProxy: "https://proxy.example.local", GoSumDB: "sum.example.local"}
	r.Cfg.Workers["claude-agent"] = w
	res, err := r.work(context.Background(), magiapi.RunnerAssignment{Run: "run_1", Step: "work", Claim: "c", Vars: vars},
		magiapi.RunnerStep{Run: "run_1", Step: "work", Claim: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := os.ReadFile(filepath.Join(filepath.Dir(seen), "rounds")); strings.TrimSpace(string(n)) != "2" {
		t.Fatalf("rounds = %q", n)
	}
	if !slices.Equal(asked(), []string{"example.local/m@v1.2.3"}) {
		t.Errorf("downloads = %q", asked())
	}
	if res.Outcome != "done" || res.Outputs["apprentice.summary"] != "Wrote the greeting." || res.Outputs["check.attempts"] != "1" {
		t.Errorf("result = %+v", res)
	}
	if b, _ := os.ReadFile(filepath.Join(filepath.Dir(seen), "seen.before.2")); string(b) != "round 1\n" {
		t.Errorf("the second round started from %q", b)
	}
	if b, _ := r.readFile(context.Background(), vars["environment"], vars["workdir"]+"/greeting.txt", 1<<20); string(b) != "round 2\n" {
		t.Errorf("greeting.txt in the task: %q", b)
	}
	task, _ := os.ReadFile(seen + ".task")
	if !strings.Contains(string(task), "The runner downloaded these modules: example.local/m@v1.2.3.") {
		t.Errorf("the task of the second round:\n%s", task)
	}
	if !hasNote(fake.notes, "example.local/m@v1.2.3: downloaded") {
		t.Errorf("notes = %q", fake.notes)
	}
}

// module_fetch is optional. A worker with it needs a GOMODCACHE and a
// module proxy: a download to another cache gives the worker nothing.
func TestLoadConfigModuleFetch(t *testing.T) {
	dir := t.TempDir()
	load := func(worker string) (Config, error) {
		p := filepath.Join(dir, "runner.json")
		body := `{"server": "https://magi.example.local", "name": "r", "token_file": "/t", "state_dir": "/s", "workers": {"a": ` + worker + `}}`
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return LoadConfig(p)
	}
	c, err := load(`{"command": ["claude"], "env": {"GOMODCACHE": "~/.cache/gomod", "GOPROXY": "off"},
		"module_fetch": {"goproxy": "https://proxy.golang.org", "gosumdb": "sum.golang.org"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if f := c.Workers["a"].ModuleFetch; f == nil || f.GoProxy != "https://proxy.golang.org" || f.GoSumDB != "sum.golang.org" {
		t.Errorf("module_fetch = %+v", f)
	}
	if c, err := load(`{"command": ["claude"]}`); err != nil || c.Workers["a"].ModuleFetch != nil {
		t.Errorf("no module_fetch: %+v, %v", c.Workers["a"].ModuleFetch, err)
	}
	if _, err := load(`{"command": ["claude"], "module_fetch": {"goproxy": "https://proxy.golang.org"}}`); err == nil ||
		!strings.Contains(err.Error(), "GOMODCACHE") {
		t.Errorf("module_fetch with no GOMODCACHE: %v", err)
	}
	if _, err := load(`{"command": ["claude"], "env": {"GOMODCACHE": "/cache"}, "module_fetch": {"gosumdb": "sum.golang.org"}}`); err == nil ||
		!strings.Contains(err.Error(), "module_fetch.goproxy is required") {
		t.Errorf("module_fetch with no goproxy: %v", err)
	}
}
