package runner

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/selfupdate"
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
