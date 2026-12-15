package server_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	api "github.com/catalystcommunity/magi/primitives/execution/api"
	"github.com/catalystcommunity/magi/primitives/execution/backend"
	"github.com/catalystcommunity/magi/primitives/execution/envd"
)

// The owner opens a terminal in an environment; another person cannot.
func TestPTYRoute(t *testing.T) {
	ptyRoute(t, localBackend(t))
}

// ptyRoute runs the checks of TestPTYRoute with local and returns the ID
// of the environment.
func ptyRoute(t *testing.T, local *backend.Local) string {
	h := newHarness(t, map[string]backend.Backend{"local": local}, "local")
	ctx := context.Background()
	env, err := h.client(alice).Create(ctx, api.CreateRequest{Spec: api.EnvironmentSpec{}, WaitReadyMs: u64(10000)})
	if err != nil {
		t.Fatal(err)
	}
	path := "/v1/pty?cols=90&rows=20&environment=" + env.Id
	if c, err := envd.DialUpgrade(ctx, h.url, path, h.keys.Token(t, bob)); err == nil || !strings.Contains(err.Error(), "403") {
		if c != nil {
			c.Close()
		}
		t.Fatalf("another person: %v", err)
	}
	if _, err := envd.DialUpgrade(ctx, h.url, "/v1/pty?environment=env_none", h.keys.Token(t, alice)); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("unknown environment: %v", err)
	}
	c, err := envd.DialUpgrade(ctx, h.url, path, h.keys.Token(t, alice))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	envd.WriteFrame(c, envd.FrameData, []byte("echo size-$(stty size | tr ' ' x); exit 5\n"))
	var out strings.Builder
	c.SetReadDeadline(time.Now().Add(20 * time.Second))
	for {
		typ, p, err := envd.ReadFrame(c)
		if err != nil {
			t.Fatalf("read: %v; output %q", err, out.String())
		}
		if typ == envd.FrameData {
			out.Write(p)
		}
		if typ == envd.FrameExit {
			if code, _ := envd.ParseExit(p); code != 5 || !strings.Contains(out.String(), "size-20x90") {
				t.Fatalf("exit %d; output %q", code, out.String())
			}
			return env.Id
		}
	}
}

// After the PTY route test ends, no envd of that test runs. The test does
// not destroy its environment; the local backend of the test stops envd.
func TestPTYRouteLeavesNoEnvd(t *testing.T) {
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		t.Skip("no /proc to find processes:", err)
	}
	var token string
	ok := t.Run("pty", func(t *testing.T) {
		local := localBackend(t)
		token = filepath.Join(local.Root, ptyRoute(t, local), "token")
		// The search must find envd while it runs, or the check after the
		// test proves nothing.
		if pids := envdWithTokenFile(t, token); len(pids) != 1 {
			t.Fatalf("envd with token file %s before the end of the test: %v, want one process", token, pids)
		}
	})
	if !ok {
		return
	}
	if token == "" {
		t.Skip("the PTY route did not run")
	}
	if pids := envdWithTokenFile(t, token); len(pids) != 0 {
		t.Fatalf("envd with token file %s runs after the test: %v", token, pids)
	}
}

// envdWithTokenFile returns the IDs of the processes with the arguments
// "-token-file token".
func envdWithTokenFile(t *testing.T, token string) []string {
	t.Helper()
	dirs, err := filepath.Glob("/proc/[0-9]*")
	if err != nil {
		t.Fatal(err)
	}
	var pids []string
	for _, d := range dirs {
		b, err := os.ReadFile(filepath.Join(d, "cmdline"))
		if err != nil {
			continue // the process exited
		}
		args := bytes.Split(b, []byte{0})
		for i := 0; i+1 < len(args); i++ {
			if string(args[i]) == "-token-file" && string(args[i+1]) == token {
				pids = append(pids, filepath.Base(d))
			}
		}
	}
	return pids
}
