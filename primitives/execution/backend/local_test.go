package backend

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	api "github.com/catalystcommunity/magi/primitives/execution/api"
)

// fakeLocal is a Local whose envd is a script that only sleeps.
func fakeLocal(t *testing.T) *Local {
	t.Helper()
	bins := t.TempDir()
	if err := os.WriteFile(filepath.Join(bins, "envd-linux-"+runtime.GOARCH), []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	l := &Local{Root: t.TempDir(), Envd: &Binaries{Dir: bins}}
	t.Cleanup(func() { l.Close() })
	return l
}

// startEnvd creates environment id and returns the process ID of its envd.
func startEnvd(t *testing.T, l *Local, id string) int {
	t.Helper()
	if err := l.Create(context.Background(), id, api.EnvironmentSpec{}, "tok"); err != nil {
		t.Fatal(err)
	}
	pid, err := l.pid(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("envd of %s does not run: %v", id, err)
	}
	return pid
}

func wantExited(t *testing.T, pid int) {
	t.Helper()
	for i := 0; i < 250 && syscall.Kill(pid, 0) == nil; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("envd %d still runs", pid)
	}
}

// Destroy stops envd also when the directory with the PID file is gone.
func TestLocalDestroyWithoutDirectory(t *testing.T) {
	l := fakeLocal(t)
	pid := startEnvd(t, l, "env_a")
	if err := os.RemoveAll(l.dir("env_a")); err != nil {
		t.Fatal(err)
	}
	if err := l.Destroy(context.Background(), "env_a"); err != nil {
		t.Fatalf("destroy: %v", err)
	}
	wantExited(t, pid)
}

// Close stops each envd that the Local started and removes its directory.
func TestLocalClose(t *testing.T) {
	l := fakeLocal(t)
	a, b := startEnvd(t, l, "env_a"), startEnvd(t, l, "env_b")
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	wantExited(t, a)
	wantExited(t, b)
	for _, id := range []string{"env_a", "env_b"} {
		if _, err := os.Stat(l.dir(id)); !os.IsNotExist(err) {
			t.Fatalf("directory of %s remains: %v", id, err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatalf("close again: %v", err)
	}
}
