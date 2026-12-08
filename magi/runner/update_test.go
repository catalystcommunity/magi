package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/selfupdate"
	"github.com/catalystcommunity/magi/magi/compose"
	"github.com/catalystcommunity/magi/primitives/execution/sandbox"
)

func TestPackUnpack(t *testing.T) {
	if testing.Short() {
		t.Skip("builds magi-runner")
	}
	src, _ := filepath.Abs("../..")
	a, err := RunnerProgram.PackBytes(src, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	b, err := RunnerProgram.PackBytes(src, runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Fatal("two packs of the same source differ")
	}
	state := t.TempDir()
	if err := Install(state, "v1", a); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"magi-runner", "VERSION", "apprentice/magi_apprentice/__main__.py", "apprentice/magi_rpc.py"} {
		if _, err := os.Stat(filepath.Join(state, "current", f)); err != nil {
			t.Errorf("installed release: %v", err)
		}
	}
	if v := releases(state).Current(); v != "v1" {
		t.Fatalf("current = %q", v)
	}
}

// The package of the inference host has the program only, with ".exe" on
// Windows, for each platform of the inference hosts.
func TestPackInference(t *testing.T) {
	if testing.Short() {
		t.Skip("builds magi-inference")
	}
	want := []string{"linux/amd64", "linux/arm64", "darwin/arm64", "windows/amd64"}
	if !slices.Equal(InferenceProgram.Platforms, want) {
		t.Fatalf("platforms %v, want %v", InferenceProgram.Platforms, want)
	}
	if Programs["inference"].Binary != "magi-inference" || Programs["runner"].Binary != "magi-runner" {
		t.Fatalf("programs %+v", Programs)
	}
	src, _ := filepath.Abs("../..")
	for _, pl := range []string{"windows/amd64", runtime.GOOS + "/" + runtime.GOARCH} {
		goos, arch, _ := strings.Cut(pl, "/")
		b, err := InferenceProgram.PackBytes(src, goos, arch)
		if err != nil {
			t.Fatal(err)
		}
		zr, err := gzip.NewReader(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		tr := tar.NewReader(zr)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, h.Name)
		}
		if exe := selfupdate.ProgramFile("magi-inference", goos); len(names) != 1 || names[0] != exe {
			t.Fatalf("%s: the package has %v, want %s", pl, names, exe)
		}
		if InferenceProgram.File(goos, arch) != "magi-inference-"+goos+"-"+arch+".tar.gz" {
			t.Fatalf("file name %s", InferenceProgram.File(goos, arch))
		}
	}
}

// At a stop, systemd sends SIGTERM only to the launcher, so that the task
// VMs run while the runner keeps the work of its steps. The launcher waits
// for the stop work of the runner, and systemd waits for the launcher.
func TestServiceUnitStop(t *testing.T) {
	b, err := os.ReadFile("../../deploy/runner/magi-runner@.service")
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok && !strings.HasPrefix(l, "#") {
			set[k] = v
		}
	}
	if set["KillMode"] != "mixed" {
		t.Errorf("KillMode=%q, want mixed", set["KillMode"])
	}
	sec, err := time.ParseDuration(set["TimeoutStopSec"] + "s")
	if err != nil {
		t.Fatalf("TimeoutStopSec=%q: %v", set["TimeoutStopSec"], err)
	}
	if !(stopWait < superviseStopWait && superviseStopWait < sec) {
		t.Errorf("stop times: runner %s, launcher %s, systemd %s; each must be less than the next", stopWait, superviseStopWait, sec)
	}
}

// A runner that checks the magi repository needs the targets of the check
// (wasm32-wasip2). Only a runner that builds and publishes its releases
// also needs the target of the release controller. A runner of other
// repositories needs none.
func TestRustTargetsOfARunner(t *testing.T) {
	names := func(repos map[string]Repo) []string {
		var out []string
		for _, rt := range rustTargets(repos) {
			out = append(out, rt.Name)
		}
		return out
	}
	for _, c := range []struct {
		repos map[string]Repo
		want  []string
	}{
		{map[string]Repo{"magi": {Build: true, Publish: true}}, []string{"x86_64-unknown-linux-musl", "wasm32-wasip2"}},
		{map[string]Repo{"magi": {Publish: true}}, []string{"wasm32-wasip2"}},
		{map[string]Repo{"magi": {Build: true}}, []string{"wasm32-wasip2"}},
		{map[string]Repo{"magi": {}}, []string{"wasm32-wasip2"}},
		{map[string]Repo{"assistant": {Build: true, Publish: true}, "site": {Publish: true}}, []string{"x86_64-unknown-linux-musl", "wasm32-wasip2"}},
		{map[string]Repo{"site": {Publish: true}}, nil},
		{nil, nil},
	} {
		if got := names(c.repos); !slices.Equal(got, c.want) {
			t.Errorf("%+v: %v, want %v", c.repos, got, c.want)
		}
	}
}

// The self-test of a runner that publishes the magi repository fails when
// rustc in its sandbox has no standard library for the targets. The
// error names that rustc, each target, and the fix. Before, this showed
// only at the release of a merged change. The test uses a fake rustc on
// the PATH of the sandbox.
func TestSelfTestNeedsTheRustTargets(t *testing.T) {
	box := sandbox.Config{}
	if p, err := exec.LookPath("bwrap"); err == nil {
		box.Bwrap = p
	} else if p, err := exec.LookPath("sandbox-exec"); err == nil {
		box.SandboxExec = p
	} else {
		t.Skip("neither bubblewrap nor sandbox-exec is installed")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "rustc"), []byte("#!/bin/sh\necho /no-such-dir\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	self, _ := os.Executable()
	state := t.TempDir()
	box.Root, box.Envd, box.EnvdArgs = filepath.Join(state, "envs"), self, []string{"envd"}
	box.ReadOnly, box.Env = []string{bin}, map[string]string{"PATH": bin + ":/usr/bin:/bin"}
	cfg := Config{Server: "http://127.0.0.1:1", Name: "test", StateDir: state,
		Repos: map[string]Repo{"magi": {Upstream: "https://example.local/magi.git", Build: true, Publish: true}}}
	r := &Runner{Cfg: cfg, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Boxes: &sandbox.Sandboxes{Cfg: box}}
	err := SelfTest(context.Background(), r)
	if err == nil || !strings.HasPrefix(err.Error(), "rust targets: ") {
		t.Fatalf("self-test: %v", err)
	}
	for _, rt := range compose.RustTargets {
		want := "rustc is " + filepath.Join(bin, "rustc") + ", which has no " + rt.Name + "; put TOOLS/cargo/bin first on sandbox.env.PATH and set RUSTUP_HOME"
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("self-test: %v\nwant: %s", err, want)
		}
	}
}
