// Package selfupdate keeps the releases of a program that Magi updates on
// the machines of its fleet: a runner (magi/runner) and an inference host
// (primitives/inference).
//
// A state directory has the releases and the record of an update:
//
//	releases/<version>/   the files of one release, with VERSION
//	current               the release to run
//	trial                 the update that is not healthy yet (JSON)
//	healthy               the version that said hello to Magi last
//	update-error          why the last update failed
//
// Each release has its own directory, so an update never writes the file
// of a program that runs. On Windows, that file cannot be replaced.
//
// An update goes so:
//
//  1. The program learns the release that it must run from Magi.
//  2. It downloads the package, checks its digest (CheckDigest), unpacks
//     it (Dir.Unpack), and tests it.
//  3. It waits until it has no work, starts the trial (Dir.Begin), and
//     exits with ExitRestart.
//  4. The supervisor (Supervisor) starts the new release. The new release
//     marks itself healthy after its first hello to Magi (Dir.MarkHealthy).
//     If it exits twice before that, or is not healthy in the trial time,
//     the supervisor goes back to the old release and records the error.
//     The program sends the error in its hello, and Magi does not offer
//     that release to it again.
package selfupdate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// ExitRestart is the exit code that asks the supervisor to start current.
const ExitRestart = 75

// ErrRestart ends a program so that the supervisor starts the new release.
var ErrRestart = errors.New("restart into the new release")

// linkCurrent: current is a symbolic link to releases/<version>. On
// Windows a link needs a privilege, so current is a file with the version.
// A test changes it.
var linkCurrent = runtime.GOOS != "windows"

var versionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Dir is the state directory of one supervised program.
type Dir struct {
	State string
	// Program is the name of the program file in a package, without
	// ".exe" (ProgramFile).
	Program string
}

// Trial is the record of an update that is not healthy yet.
type Trial struct {
	Version  string `json:"version"`
	Previous string `json:"previous"`
	Failures int    `json:"failures"`
}

// ProgramFile is the file name of program in a package for goos.
func ProgramFile(program, goos string) string {
	if goos == "windows" {
		return program + ".exe"
	}
	return program
}

func (d Dir) Releases() string { return filepath.Join(d.State, "releases") }

func (d Dir) path(name string) string { return filepath.Join(d.State, name) }

// Exe is the program file of a release.
func (d Dir) Exe(version string) string {
	return filepath.Join(d.Releases(), version, ProgramFile(d.Program, runtime.GOOS))
}

// Current gives the release that the supervisor runs, or "".
func (d Dir) Current() string {
	if linkCurrent {
		t, err := os.Readlink(d.path("current"))
		if err != nil {
			return ""
		}
		return filepath.Base(t)
	}
	b, err := os.ReadFile(d.path("current"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Switch makes version the current release, atomically.
func (d Dir) Switch(version string) error {
	if !versionRE.MatchString(version) {
		return fmt.Errorf("bad version %q", version)
	}
	tmp := d.path("current.new")
	os.Remove(tmp)
	var err error
	if linkCurrent {
		err = os.Symlink(filepath.Join("releases", version), tmp)
	} else {
		err = os.WriteFile(tmp, []byte(version+"\n"), 0o644)
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, d.path("current"))
}

// Unpack unpacks a package as release version, with a VERSION file. It
// replaces a release directory of the same version that is there; it does
// not change current.
func (d Dir) Unpack(version string, pkg []byte) error {
	if !versionRE.MatchString(version) {
		return fmt.Errorf("bad version %q", version)
	}
	if err := os.MkdirAll(d.Releases(), 0o700); err != nil {
		return err
	}
	dir := filepath.Join(d.Releases(), version)
	tmp := dir + ".new"
	os.RemoveAll(tmp)
	if err := Unpack(pkg, tmp, ProgramFile(d.Program, runtime.GOOS)); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, "VERSION"), []byte(version+"\n"), 0o644); err != nil {
		return err
	}
	os.RemoveAll(dir)
	return os.Rename(tmp, dir)
}

// Install unpacks a package as release version and makes it current. It
// is for a first install; updates go through the trial (Begin).
func (d Dir) Install(version string, pkg []byte) error {
	if err := d.Unpack(version, pkg); err != nil {
		return err
	}
	return d.Switch(version)
}

// Begin starts the trial of release version, which Unpack put there: it
// writes the trial record and makes version current. The caller then
// exits with ExitRestart. It gives the release before.
func (d Dir) Begin(version string) (string, error) {
	prev := d.Current()
	if err := writeJSON(d.path("trial"), Trial{Version: version, Previous: prev}); err != nil {
		return "", err
	}
	if err := d.Switch(version); err != nil {
		os.Remove(d.path("trial"))
		return "", err
	}
	os.Remove(d.path("update-error"))
	d.Prune(version, prev)
	return prev, nil
}

// Prune removes the releases other than keep. A release whose program
// runs cannot be removed on Windows; it goes at a later prune.
func (d Dir) Prune(keep ...string) {
	entries, _ := os.ReadDir(d.Releases())
	for _, e := range entries {
		if e.IsDir() && !contains(keep, e.Name()) {
			os.RemoveAll(filepath.Join(d.Releases(), e.Name()))
		}
	}
}

// Trial gives the trial record, if there is one.
func (d Dir) Trial() (Trial, bool) {
	var t Trial
	return t, readJSON(d.path("trial"), &t)
}

// UpdateError gives why the last update failed, or "".
func (d Dir) UpdateError() string {
	b, _ := os.ReadFile(d.path("update-error"))
	return strings.TrimSpace(string(b))
}

// SetUpdateError records why an update to version failed.
func (d Dir) SetUpdateError(version, reason string) {
	os.WriteFile(d.path("update-error"), []byte(fmt.Sprintf("update to %s failed: %s", version, reason)), 0o600)
}

// MarkHealthy records that version works: it reached Magi.
func (d Dir) MarkHealthy(version string) {
	os.WriteFile(d.path("healthy"), []byte(version), 0o600)
}

func (d Dir) healthy(version string) bool {
	b, _ := os.ReadFile(d.path("healthy"))
	return strings.TrimSpace(string(b)) == version
}

// Version gives the release of the running program: the VERSION file next
// to the executable, or "dev".
func Version() string {
	exe, err := os.Executable()
	if err != nil {
		return "dev"
	}
	if r, err := filepath.EvalSymlinks(exe); err == nil {
		exe = r
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(exe), "VERSION"))
	if err != nil {
		return "dev"
	}
	return strings.TrimSpace(string(b))
}

func readJSON(p string, v any) bool {
	b, err := os.ReadFile(p)
	return err == nil && json.Unmarshal(b, v) == nil
}

func writeJSON(p string, v any) error {
	b, _ := json.Marshal(v)
	tmp := p + ".new"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
