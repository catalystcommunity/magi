package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	magiapi "github.com/catalystcommunity/magi/magi/api"
	"golang.org/x/mod/module"
)

// An outside worker has no network: its view has GOPROXY=off and the
// module cache of the runner, read-only. A change that needs a Go module
// version that is not in the cache names it in the summary ("NEED MODULE:
// <path>@<version>"). With module_fetch in the configuration of the worker,
// the runner downloads these modules on the host after the round, and the
// worker gets another round. Without it, an operator had to download each
// module by hand. Decision record 0023 tells why.

// ModuleFetch is the module_fetch configuration of an outside worker: the
// module proxy and the checksum database of the downloads.
type ModuleFetch struct {
	GoProxy string `json:"goproxy"`
	GoSumDB string `json:"gosumdb"`
}

// maxModuleFetch is the most modules that the runner downloads after one
// round: a worker that writes many lines cannot fill the cache.
const maxModuleFetch = 20

// moduleFetchTime is the time of the downloads after one round. One
// deadline for all of them: twenty slow modules do not stop the task for
// hours.
const moduleFetchTime = 5 * time.Minute

var (
	// needModuleLine is the line of the prompt. Markdown can put the line in
	// a list or the module in backticks.
	needModuleLine = regexp.MustCompile("(?m)^[ \\t>*-]*NEED MODULE:[ \\t]*`?([^`\\s]+)`?[ \\t]*$")
	// proxyOffLine is the error of go build or go mod for a module that is
	// not in the cache when GOPROXY=off.
	proxyOffLine = regexp.MustCompile("([^\\s@:\"'`]+@[^\\s@:\"'`]+): module lookup disabled by GOPROXY=off")
)

// neededModules gives the module versions that a summary names, at most
// maxModuleFetch of them, and a line for each name that the runner does
// not download (not a valid module version, or over the limit). Only a
// canonical semantic version or a pseudo-version is valid: "latest" or a
// branch name could give a different module at each download.
func neededModules(summary string) ([]module.Version, []string) {
	var names []string
	for _, m := range needModuleLine.FindAllStringSubmatch(summary, -1) {
		names = append(names, m[1])
	}
	for _, m := range proxyOffLine.FindAllStringSubmatch(summary, -1) {
		names = append(names, m[1])
	}
	var mods []module.Version
	var bad []string
	seen := map[string]bool{}
	over := 0
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		path, version, ok := strings.Cut(name, "@")
		if !ok {
			bad = append(bad, name+": no version; write <module path>@<version>")
			continue
		}
		if err := module.Check(path, version); err != nil {
			bad = append(bad, name+": "+firstLine(err.Error()))
			continue
		}
		// module.Check also takes a version such as v1.2 or v1.2.3-pre+meta:
		// the download must be the version that go.mod names.
		if module.CanonicalVersion(version) != version {
			bad = append(bad, name+": the version is not canonical")
			continue
		}
		if len(mods) == maxModuleFetch {
			over++
			continue
		}
		mods = append(mods, module.Version{Path: path, Version: version})
	}
	if over > 0 {
		bad = append(bad, fmt.Sprintf("%d more modules: the limit is %d for each round", over, maxModuleFetch))
	}
	return mods, bad
}

// firstLine gives the first line of s, at most 300 bytes.
func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	if len(s) > 300 {
		s = s[:300] + "..."
	}
	return s
}

// moduleDownload downloads one module version for the worker w. Tests
// replace it: they use no network.
var moduleDownload = goModDownload

// goModDownload runs go mod download on the host in a new empty
// directory. The empty directory has no go.mod and no go.work of a task.
func goModDownload(ctx context.Context, w Worker, m module.Version) error {
	dir, err := os.MkdirTemp("", "magi-module-fetch-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	cmd, err := moduleDownloadCommand(ctx, w, dir, m)
	if err != nil {
		return err
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	runErr := cmd.Run()
	// go mod download -json gives the error of the module in "Error", also
	// with exit status 1.
	var res struct{ Error string }
	if json.Unmarshal(out.Bytes(), &res) == nil && res.Error != "" {
		return errors.New(res.Error)
	}
	if runErr != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("go mod download: %w", ctx.Err())
		}
		return fmt.Errorf("go mod download: %v: %s", runErr, tail(errb.String(), 300))
	}
	return nil
}

// moduleDownloadCommand gives the command of goModDownload. It has only
// the variables of the download: the variables of the runner (tokens,
// agent sockets, a GOFLAGS or GONOSUMDB of the person) do not go to it. The
// modules go to the module cache of the worker (its GOMODCACHE), and the
// go command is the go of the worker. The sumdb client of the go command
// keeps its state in GOPATH, and a go command with no GOPATH and no HOME
// stops before the download. GOPATH, GOCACHE, and HOME are in dir: the
// runner removes dir after the download, and no go env file or GOPATH of
// the person goes to the command.
func moduleDownloadCommand(ctx context.Context, w Worker, dir string, m module.Version) (*exec.Cmd, error) {
	if w.ModuleFetch == nil {
		return nil, errors.New("the worker has no module_fetch")
	}
	cache := expandHome(w.Env["GOMODCACHE"])
	if !filepath.IsAbs(cache) {
		return nil, fmt.Errorf("the GOMODCACHE of the worker is %q; module_fetch needs an absolute path", cache)
	}
	goBin, err := workerGo(w)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, goBin, "mod", "download", "-json", m.Path+"@"+m.Version)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + filepath.Dir(goBin) + ":/usr/bin:/bin",
		"HOME=" + dir,
		"GOPATH=" + filepath.Join(dir, "gopath"),
		"GOCACHE=" + filepath.Join(dir, "gocache"),
		"GOMODCACHE=" + cache,
		"GOPROXY=" + w.ModuleFetch.GoProxy,
		"GOSUMDB=" + w.ModuleFetch.GoSumDB,
		"GOFLAGS=-mod=mod",
		"GOWORK=off",
		"GOTOOLCHAIN=local",
		"GONOSUMDB=",
		"GOPRIVATE=",
		"GOINSECURE=",
	}
	return cmd, nil
}

// workerGo gives the go command of the PATH of the worker.
func workerGo(w Worker) (string, error) {
	path := w.Env["PATH"]
	if path == "" {
		path = agentPath
	}
	for _, d := range filepath.SplitList(path) {
		if !filepath.IsAbs(d) {
			continue
		}
		p := filepath.Join(d, "go")
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("no go command in the PATH of the worker (%s)", path)
}

// fetchModules downloads the modules that the summary of a worker round
// names, and writes a note with each module and its result. It gives the
// modules that downloaded. The note has no content of a download.
func (r *Runner) fetchModules(ctx context.Context, st magiapi.RunnerStep, w Worker, summary string) []string {
	mods, bad := neededModules(summary)
	if len(mods) == 0 && len(bad) == 0 {
		return nil
	}
	fctx, done := context.WithTimeout(ctx, moduleFetchTime)
	defer done()
	var got, lines []string
	for _, m := range mods {
		name := m.Path + "@" + m.Version
		if err := moduleDownload(fctx, w, m); err != nil {
			lines = append(lines, name+": "+firstLine(err.Error()))
			continue
		}
		got = append(got, name)
		lines = append(lines, name+": downloaded")
	}
	for _, b := range bad {
		lines = append(lines, b+" (not downloaded)")
	}
	r.note(ctx, st, "The runner fetched the Go modules that the outside worker needs:\n"+strings.Join(lines, "\n"))
	return got
}
