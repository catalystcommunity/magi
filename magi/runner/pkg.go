package runner

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/catalystcommunity/magi/lib/selfupdate"
)

// Program is a program of the fleet that Magi updates on the machines
// (lib/selfupdate). The merge step builds its packages, and the rollout
// step of Magi makes them its release.
type Program struct {
	// Name is the value of -program of cmd/runner-package, and the prefix
	// of the task variables of its packages ("<name>.version",
	// "<name>.packages").
	Name string
	// Binary is the program file in a package (".exe" on Windows).
	Binary string
	// Platforms are the "<os>/<arch>" that a release has packages for.
	Platforms []string
	pack      func(src, goos, arch, tmp string) (map[string]string, error)
}

var (
	// RunnerProgram: magi-runner, with the apprentice and the Python
	// clients.
	RunnerProgram = Program{Name: "runner", Binary: "magi-runner",
		Platforms: []string{"linux/amd64", "linux/arm64", "darwin/arm64"}, pack: runnerFiles}
	// InferenceProgram: magi-inference, the inference host
	// (primitives/inference).
	InferenceProgram = Program{Name: "inference", Binary: "magi-inference",
		Platforms: []string{"linux/amd64", "linux/arm64", "darwin/arm64", "windows/amd64"}, pack: inferenceFiles}
	// Programs by name.
	Programs = map[string]Program{RunnerProgram.Name: RunnerProgram, InferenceProgram.Name: InferenceProgram}
)

// File is the file name of the package of the program for goos/arch.
func (p Program) File(goos, arch string) string {
	return fmt.Sprintf("%s-%s-%s.tar.gz", p.Binary, goos, arch)
}

// Pack writes the package of the program for goos/arch, built from the
// repository at src, to w. The same source and Go toolchain give the same
// bytes, so equal digests mean equal releases.
func (p Program) Pack(src, goos, arch string, w io.Writer) error {
	tmp, err := os.MkdirTemp("", "magi-pack-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	files, err := p.pack(src, goos, arch, tmp)
	if err != nil {
		return err
	}
	return selfupdate.Pack(w, files, selfupdate.ProgramFile(p.Binary, goos))
}

// PackBytes is Pack into memory.
func (p Program) PackBytes(src, goos, arch string) ([]byte, error) {
	var b bytes.Buffer
	err := p.Pack(src, goos, arch, &b)
	return b.Bytes(), err
}

// goBuild builds the Go command pkg of the module in dir for goos/arch as
// a static file out.
func goBuild(dir, pkg, goos, arch, out string) error {
	cmd := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w", "-o", out, pkg)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+arch)
	if b, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build %s %s/%s: %v\n%s", pkg, goos, arch, err, b)
	}
	return nil
}

// runnerFiles: magi-runner and apprentice/ (the harness and the Python
// clients).
func runnerFiles(src, goos, arch, tmp string) (map[string]string, error) {
	bin := filepath.Join(tmp, "magi-runner")
	if err := goBuild(filepath.Join(src, "magi"), "./cmd/magi-runner", goos, arch, bin); err != nil {
		return nil, err
	}
	files := map[string]string{"magi-runner": bin} // name in the package -> host path
	add := func(root, prefix string) error {
		return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == "__pycache__" {
				return filepath.SkipDir
			}
			if d.Type().IsRegular() && strings.HasSuffix(p, ".py") {
				rel, _ := filepath.Rel(root, p)
				files[path.Join(prefix, filepath.ToSlash(rel))] = p
			}
			return nil
		})
	}
	if err := add(filepath.Join(src, "primitives", "apprentice", "magi_apprentice"), "apprentice/magi_apprentice"); err != nil {
		return nil, err
	}
	clients, _ := filepath.Glob(filepath.Join(src, "clients", "python", "magi_*"))
	for _, c := range clients {
		if st, err := os.Stat(c); err == nil && st.IsDir() {
			if err := add(c, "apprentice/"+filepath.Base(c)); err != nil {
				return nil, err
			}
		} else if strings.HasSuffix(c, ".py") {
			files["apprentice/"+filepath.Base(c)] = c
		}
	}
	return files, nil
}

// inferenceFiles: magi-inference only.
func inferenceFiles(src, goos, arch, tmp string) (map[string]string, error) {
	name := selfupdate.ProgramFile("magi-inference", goos)
	bin := filepath.Join(tmp, name)
	if err := goBuild(filepath.Join(src, "primitives", "inference"), "./cmd/magi-inference", goos, arch, bin); err != nil {
		return nil, err
	}
	return map[string]string{name: bin}, nil
}
