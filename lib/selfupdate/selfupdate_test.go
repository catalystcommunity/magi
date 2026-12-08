package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func tarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	tw := tar.NewWriter(zw)
	for n, body := range files {
		tw.WriteHeader(&tar.Header{Name: n, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	zw.Close()
	return b.Bytes()
}

// The same files give the same package, and the package unpacks to them.
func TestPackUnpack(t *testing.T) {
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "prog"), []byte("#!/bin/sh\n"), 0o755)
	os.MkdirAll(filepath.Join(src, "lib"), 0o755)
	os.WriteFile(filepath.Join(src, "lib", "a.py"), []byte("a = 1\n"), 0o644)
	files := map[string]string{"prog": filepath.Join(src, "prog"), "lib/a.py": filepath.Join(src, "lib", "a.py")}
	var a, b bytes.Buffer
	if err := Pack(&a, files, "prog"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if err := Pack(&b, files, "prog"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Fatal("two packs of the same files differ")
	}
	d := Dir{State: t.TempDir(), Program: "prog"}
	if runtime.GOOS == "windows" {
		t.Skip("the package has no prog.exe")
	}
	if err := d.Install("v1", a.Bytes()); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"prog", "VERSION", "lib/a.py"} {
		if _, err := os.Stat(filepath.Join(d.Releases(), "v1", f)); err != nil {
			t.Errorf("installed release: %v", err)
		}
	}
	if st, _ := os.Stat(d.Exe("v1")); st == nil || st.Mode()&0o111 == 0 {
		t.Errorf("the program is not executable: %v", st)
	}
	if d.Current() != "v1" {
		t.Fatalf("current = %q", d.Current())
	}
}

func TestUnpackRefusesBadEntries(t *testing.T) {
	for _, name := range []string{"../evil", "/etc/evil", "C:evil"} {
		pkg := tarGz(t, map[string]string{name: "x", "prog": "#!/bin/sh\n"})
		if err := Unpack(pkg, filepath.Join(t.TempDir(), "r"), "prog"); err == nil || !strings.Contains(err.Error(), "bad package entry") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := Unpack(tarGz(t, map[string]string{"README": "x"}), filepath.Join(t.TempDir(), "r"), "prog"); err == nil || !strings.Contains(err.Error(), "has no prog") {
		t.Errorf("a package without the program: %v", err)
	}
}

func TestCheckDigest(t *testing.T) {
	body := []byte("package")
	if err := CheckDigest(body, Digest(body)); err != nil {
		t.Fatal(err)
	}
	if err := CheckDigest(body, Digest([]byte("other"))); err == nil || !strings.Contains(err.Error(), "the package digest is") {
		t.Fatalf("a wrong digest: %v", err)
	}
}

// On Windows, current is a file with the version; a link needs a privilege
// there. The supervisor runs the program of the version directory, so an
// update never replaces the file of a program that runs.
func TestCurrentAsFile(t *testing.T) {
	linkCurrent = false
	defer func() { linkCurrent = runtime.GOOS != "windows" }()
	d := Dir{State: t.TempDir(), Program: "prog"}
	if err := d.Switch("v1"); err != nil {
		t.Fatal(err)
	}
	if err := d.Switch("v2"); err != nil {
		t.Fatal(err)
	}
	st, err := os.Lstat(filepath.Join(d.State, "current"))
	if err != nil || !st.Mode().IsRegular() {
		t.Fatalf("current: %v %v", st, err)
	}
	if d.Current() != "v2" {
		t.Fatalf("current = %q", d.Current())
	}
	if err := d.Switch("../x"); err == nil {
		t.Fatal("a bad version was accepted")
	}
}

// Begin writes the trial, makes the new release current, and keeps only
// the old and the new release.
func TestBegin(t *testing.T) {
	d := Dir{State: t.TempDir(), Program: "prog"}
	for _, v := range []string{"v0", "v1", "v2"} {
		os.MkdirAll(filepath.Join(d.Releases(), v), 0o755)
	}
	d.Switch("v1")
	d.SetUpdateError("v9", "broken")
	prev, err := d.Begin("v2")
	if err != nil || prev != "v1" {
		t.Fatalf("Begin = %q, %v", prev, err)
	}
	if tr, ok := d.Trial(); !ok || tr != (Trial{Version: "v2", Previous: "v1"}) {
		t.Fatalf("trial %+v %v", tr, ok)
	}
	if d.Current() != "v2" || d.UpdateError() != "" {
		t.Fatalf("current %q, update error %q", d.Current(), d.UpdateError())
	}
	if _, err := os.Stat(filepath.Join(d.Releases(), "v0")); err == nil {
		t.Fatal("v0 stays")
	}
}

func release(t *testing.T, d Dir, v, script string) {
	t.Helper()
	dir := filepath.Join(d.Releases(), v)
	os.MkdirAll(dir, 0o755)
	if err := os.WriteFile(filepath.Join(dir, d.Program), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func supervisor(d Dir) *Supervisor {
	return &Supervisor{Dir: d, Args: []string{"-config", "cfg.json"}, Log: quiet, RestartDelay: 10 * time.Millisecond}
}

// A trial release that exits before its first hello is rolled back, and
// the error is recorded for the next hello.
func TestSuperviseRollsBack(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	d := Dir{State: t.TempDir(), Program: "prog"}
	state := d.State
	// v1 is healthy: it marks itself and then runs until stopped.
	release(t, d, "v1", "echo -n v1 > "+state+"/healthy; echo ran >> "+state+"/v1.log; exec sleep 60")
	// v2 is broken: it exits at once.
	release(t, d, "v2", "echo ran >> "+state+"/v2.log; exit 3")
	if err := d.Switch("v2"); err != nil {
		t.Fatal(err)
	}
	writeJSON(filepath.Join(state, "trial"), Trial{Version: "v2", Previous: "v1"})
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- supervisor(d).Run(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if b, _ := os.ReadFile(filepath.Join(state, "v1.log")); len(b) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if v := d.Current(); v != "v1" {
		t.Fatalf("current = %s, want the rollback to v1", v)
	}
	if b, _ := os.ReadFile(filepath.Join(state, "v2.log")); strings.Count(string(b), "ran") != 2 {
		t.Fatalf("v2 ran %q times, want 2 before the rollback", b)
	}
	if e := d.UpdateError(); !strings.Contains(e, "update to v2 failed") || !strings.Contains(e, "back on v1") {
		t.Fatalf("update-error = %q", e)
	}
	if _, ok := d.Trial(); ok {
		t.Fatal("the trial record stays after the rollback")
	}
}

// A trial release that becomes healthy stays.
func TestSuperviseKeepsHealthyTrial(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	d := Dir{State: t.TempDir(), Program: "prog"}
	release(t, d, "v1", "exec sleep 60")
	release(t, d, "v2", "echo -n v2 > "+d.State+"/healthy; exec sleep 60")
	d.Switch("v2")
	writeJSON(filepath.Join(d.State, "trial"), Trial{Version: "v2", Previous: "v1"})
	s := supervisor(d)
	s.TrialTimeout = 300 * time.Millisecond
	ctx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if err := s.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if v := d.Current(); v != "v2" {
		t.Fatalf("current = %s, want v2", v)
	}
	if e := d.UpdateError(); e != "" {
		t.Fatalf("a healthy trial recorded an error: %s", e)
	}
}

// A trial release that runs but never says hello is rolled back after
// the trial time.
func TestSuperviseRollsBackHungTrial(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	d := Dir{State: t.TempDir(), Program: "prog"}
	release(t, d, "v1", "echo -n v1 > "+d.State+"/healthy; exec sleep 60")
	release(t, d, "v2", "exec sleep 60")
	d.Switch("v2")
	writeJSON(filepath.Join(d.State, "trial"), Trial{Version: "v2", Previous: "v1"})
	s := supervisor(d)
	s.TrialTimeout = 200 * time.Millisecond
	ctx, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	if err := s.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if v := d.Current(); v != "v1" {
		t.Fatalf("current = %s, want the rollback to v1", v)
	}
	if e := d.UpdateError(); !strings.Contains(e, "not healthy") {
		t.Fatalf("update-error = %q", e)
	}
}

// A healthy release that installs the next update: the new trial must
// survive the restart, and a broken next release must roll back to the
// healthy one. (A bug once removed the new trial record here.)
func TestSuperviseTwoUpdatesInARow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	d := Dir{State: t.TempDir(), Program: "prog"}
	state := d.State
	// v2 becomes healthy, then installs v3 as a trial and asks for a restart.
	release(t, d, "v2", `echo -n v2 > `+state+`/healthy
sleep 1.5
printf '{"version":"v3","previous":"v2"}' > `+state+`/trial
ln -sfn releases/v3 `+state+`/current
exit 75`)
	release(t, d, "v3", "echo ran >> "+state+"/v3.log; exit 3")
	release(t, d, "v1", "exec sleep 60")
	d.Switch("v2")
	writeJSON(filepath.Join(state, "trial"), Trial{Version: "v2", Previous: "v1"})
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- supervisor(d).Run(ctx) }()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && (d.Current() != "v2" || !strings.Contains(d.UpdateError(), "v3")) {
		time.Sleep(50 * time.Millisecond)
	}
	stop()
	<-done
	if v := d.Current(); v != "v2" {
		t.Fatalf("current = %s, want the rollback from v3 to v2", v)
	}
	if e := d.UpdateError(); !strings.Contains(e, "update to v3 failed") {
		t.Fatalf("update-error = %q", e)
	}
}

// At the end, the supervisor closes the standard input of the program, so
// that a program with no stop signal (Windows) stops by itself.
func TestSuperviseStopsByInput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell scripts")
	}
	d := Dir{State: t.TempDir(), Program: "prog"}
	// The program ignores SIGTERM and ends when its input ends.
	release(t, d, "v1", "trap '' TERM; echo -n v1 > "+d.State+"/healthy; cat >/dev/null; echo stopped > "+d.State+"/stop.log")
	d.Switch("v1")
	s := supervisor(d)
	s.StopWait = 10 * time.Second
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	for i := 0; i < 500; i++ {
		if _, err := os.Stat(filepath.Join(d.State, "healthy")); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("the stop took %s: the program did not see the end of its input", time.Since(start))
	}
	if b, _ := os.ReadFile(filepath.Join(d.State, "stop.log")); !strings.Contains(string(b), "stopped") {
		t.Fatal("the program did not stop by itself")
	}
}

func TestSuperviseNeedsARelease(t *testing.T) {
	d := Dir{State: t.TempDir(), Program: "prog"}
	s := supervisor(d)
	s.Hint = "run tools/install-x.sh"
	if err := s.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "no current release") || !strings.Contains(err.Error(), "install-x") {
		t.Fatalf("err = %v", err)
	}
}
