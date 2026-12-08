package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The hash cache is in state_dir, else next to the token of connect, else
// the host has no cache file.
func TestHashCache(t *testing.T) {
	for _, c := range []struct {
		cfg  config
		want string
	}{
		{config{StateDir: "/srv/state", Connect: &connect{TokenFile: "/etc/magi/host-token"}}, filepath.Join("/srv/state", "model-files.json")},
		{config{Connect: &connect{TokenFile: "/etc/magi/host-token"}}, filepath.Join("/etc/magi", "model-files.json")},
		{config{}, ""},
	} {
		if got := c.cfg.hashCache(); got != c.want {
			t.Errorf("hashCache(%+v) = %q, want %q", c.cfg, got, c.want)
		}
	}
}

// The releases of the host are in host/ of the state directory, apart
// from the cache and the token.
func TestReleasesDir(t *testing.T) {
	for _, c := range []struct {
		cfg  config
		want string
	}{
		{config{StateDir: "/srv/state", Connect: &connect{TokenFile: "/etc/magi/host-token"}}, filepath.Join("/srv/state", "host")},
		{config{Connect: &connect{TokenFile: "/etc/magi/host-token"}}, filepath.Join("/etc/magi", "host")},
		{config{}, ""},
	} {
		d := c.cfg.releases()
		if d.State != c.want || d.Program != "magi-inference" {
			t.Errorf("releases(%+v) = %+v, want %q", c.cfg, d, c.want)
		}
	}
}

// At a stop, systemd sends SIGTERM only to the launcher. The launcher
// stops the host, and systemd waits for the launcher.
func TestServiceUnitStop(t *testing.T) {
	b, err := os.ReadFile("../../../../deploy/inference/magi-inference.service")
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok && !strings.HasPrefix(l, "#") {
			set[k] = v
		}
	}
	if set["KillMode"] != "mixed" || !strings.Contains(set["ExecStart"], "magi-inference supervise -config") {
		t.Errorf("KillMode=%q ExecStart=%q", set["KillMode"], set["ExecStart"])
	}
	sec, err := time.ParseDuration(set["TimeoutStopSec"] + "s")
	if err != nil {
		t.Fatalf("TimeoutStopSec=%q: %v", set["TimeoutStopSec"], err)
	}
	if superviseStopWait >= sec {
		t.Errorf("the launcher waits %s, systemd %s: the launcher must wait less", superviseStopWait, sec)
	}
}

// The self-test of a release fails when the host could not start with the
// configuration: a missing key file, or a configuration with no engine.
func TestSelfTestConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := func(key string) string {
		return `{"auth_keys": [` + strconv.Quote(key) + `], "engine": {"command": ["llama-server"], "port": 18091, "model": "m"}}`
	}
	if err := selfTestConfig(write("a.json", cfg(filepath.Join(dir, "missing.json")))); err == nil || !strings.Contains(err.Error(), "missing.json") {
		t.Fatalf("a missing key file: %v", err)
	}
	if err := selfTestConfig(write("b.json", `{"auth_keys": ["k"]}`)); err == nil || !strings.Contains(err.Error(), "engine.command") {
		t.Fatalf("no engine: %v", err)
	}
}
