package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeTools makes the directories of the runner tools in home: the Rust
// toolchain of rustup and the others of names.
func fakeTools(t *testing.T, home string, rust bool, names ...string) string {
	t.Helper()
	tools := filepath.Join(home, ".local", "share", "magi-runner-tools")
	for _, n := range names {
		if err := os.MkdirAll(filepath.Join(tools, n, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if rust {
		os.MkdirAll(filepath.Join(tools, "cargo", "bin"), 0o755)
		os.MkdirAll(filepath.Join(tools, "rustup", "toolchains"), 0o755)
		if err := os.WriteFile(filepath.Join(tools, "cargo", "bin", "rustup"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return tools
}

// newRunnerConfig writes the configuration of a new runner in home and
// reads it back as JSON.
func newRunnerConfig(t *testing.T, home string) (string, Config) {
	t.Helper()
	path := filepath.Join(home, "magi.example.local.json")
	wrote, err := WriteNewConfig(path, NewConfig{Host: "magi.example.local", Name: "box", Upstream: "https://example.local/magi.git", Publish: true, Home: home})
	if err != nil || !wrote {
		t.Fatalf("write: %v %v", wrote, err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	return path, c
}

// The configuration of a new runner gives the sandbox the Rust toolchain
// of the runner tools: TOOLS/cargo/bin first on PATH, RUSTUP_HOME in
// TOOLS, CARGO_HOME in a cache that the sandbox can write, and the two
// directories of the toolchain read-only. A second write keeps the file.
func TestNewConfigUsesTheRustOfTheRunnerTools(t *testing.T) {
	home := t.TempDir()
	tools := fakeTools(t, home, true, "go", "postgres", "csilgen", "python")
	os.WriteFile(filepath.Join(tools, "python", "bin", "python3"), []byte("#!/bin/sh\n"), 0o755)
	cache := filepath.Join(home, ".cache", "magi-runner", "magi.example.local")
	path, c := newRunnerConfig(t, home)

	env := c.Sandbox.Env
	if !strings.HasPrefix(env["PATH"], filepath.Join(tools, "cargo", "bin")+":") || !strings.HasSuffix(env["PATH"], ":/usr/local/bin:/usr/bin:/bin") {
		t.Fatalf("PATH %q", env["PATH"])
	}
	for _, d := range []string{"go", "postgres", "csilgen", "python"} {
		if !slices.Contains(strings.Split(env["PATH"], ":"), filepath.Join(tools, d, "bin")) || !slices.Contains(c.Sandbox.ReadOnly, filepath.Join(tools, d)) {
			t.Errorf("%s: PATH %q, read_only %v", d, env["PATH"], c.Sandbox.ReadOnly)
		}
	}
	if env["RUSTUP_HOME"] != filepath.Join(tools, "rustup") || env["CARGO_HOME"] != filepath.Join(cache, "cargo") {
		t.Fatalf("RUSTUP_HOME %q, CARGO_HOME %q", env["RUSTUP_HOME"], env["CARGO_HOME"])
	}
	if !slices.Contains(c.Sandbox.Shared, filepath.Join(cache, "cargo")) {
		t.Fatalf("shared %v", c.Sandbox.Shared)
	}
	if !slices.Contains(c.Sandbox.ReadOnly, filepath.Join(tools, "cargo")) || !slices.Contains(c.Sandbox.ReadOnly, filepath.Join(tools, "rustup")) {
		t.Fatalf("read_only %v", c.Sandbox.ReadOnly)
	}
	if c.Apprentice.Python != filepath.Join(tools, "python", "bin", "python3") || c.Server != "https://magi.example.local" || c.Name != "box" {
		t.Fatalf("config %+v", c)
	}
	if r := c.Repos["magi"]; !r.Build || !r.Publish || r.Upstream != "https://example.local/magi.git" || r.DefaultBranch != "main" {
		t.Fatalf("repo %+v", r)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", fi.Mode(), err)
	}
	if _, err := LoadConfig(path); err != nil {
		t.Fatal(err)
	}

	// A configuration that exists stays as it is.
	before, _ := os.ReadFile(path)
	os.WriteFile(path, append(before[:len(before)-2], []byte(", \"work_loops\": 2}\n")...), 0o600)
	changed, _ := os.ReadFile(path)
	if wrote, err := WriteNewConfig(path, NewConfig{Host: "magi.example.local", Name: "other", Home: home}); err != nil || wrote {
		t.Fatalf("second write: %v %v", wrote, err)
	}
	if after, _ := os.ReadFile(path); string(after) != string(changed) {
		t.Fatalf("the second write changed the file:\n%s", after)
	}
}

// Without the Rust toolchain of the runner tools, the configuration has
// no Rust settings: the self-test of the runner then tells the fix.
func TestNewConfigWithoutTheRunnerTools(t *testing.T) {
	home := t.TempDir()
	_, c := newRunnerConfig(t, home)
	env := c.Sandbox.Env
	if env["PATH"] != "/usr/local/bin:/usr/bin:/bin" || env["RUSTUP_HOME"] != "" || env["CARGO_HOME"] != "" || len(c.Sandbox.ReadOnly) != 0 {
		t.Fatalf("sandbox %+v", c.Sandbox)
	}
	if c.Apprentice.Python != "python3" {
		t.Fatalf("python %q", c.Apprentice.Python)
	}
}

// The checker and each outside worker get the Rust settings of the
// sandbox, so that their checks build with the same toolchain. A worker
// with its own RUSTUP_HOME keeps its settings.
func TestCheckerAndWorkersGetTheRustOfTheSandbox(t *testing.T) {
	home := t.TempDir()
	tools := fakeTools(t, home, true)
	path, _ := newRunnerConfig(t, home)
	var raw map[string]any
	b, _ := os.ReadFile(path)
	json.Unmarshal(b, &raw)
	raw["checker"] = map[string]any{"command": []string{"claude", "-p"}, "env": map[string]string{"PATH": "/opt/agent/bin:/usr/bin:/bin"}}
	raw["workers"] = map[string]any{
		"agent": map[string]any{"command": []string{"agent"}, "read_only": []string{"/opt/agent"}},
		"own":   map[string]any{"command": []string{"own"}, "env": map[string]string{"RUSTUP_HOME": "/opt/rustup", "PATH": "/opt/rust/bin:/usr/bin"}},
	}
	b, _ = json.Marshal(raw)
	os.WriteFile(path, b, 0o600)
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	bin, rustup := filepath.Join(tools, "cargo", "bin"), filepath.Join(tools, "rustup")
	cargo := filepath.Join(home, ".cache", "magi-runner", "magi.example.local", "cargo")
	for name, a := range map[string]AgentCommand{"checker": c.Checker, "worker": c.Workers["agent"].AgentCommand} {
		if a.Env["RUSTUP_HOME"] != rustup || a.Env["CARGO_HOME"] != cargo || !strings.HasPrefix(a.Env["PATH"], bin+":") {
			t.Fatalf("%s env %v", name, a.Env)
		}
		if !slices.Contains(a.ReadOnly, bin) || !slices.Contains(a.ReadOnly, rustup) || !slices.Contains(a.Writable, cargo) {
			t.Fatalf("%s read_only %v, writable %v", name, a.ReadOnly, a.Writable)
		}
		env, err := checkerEnv(home, a.Env, nil)
		if err != nil || !slices.Contains(env, "RUSTUP_HOME="+rustup) {
			t.Fatalf("%s: the environment of the command %v %v", name, env, err)
		}
	}
	if p := c.Checker.Env["PATH"]; p != bin+":/opt/agent/bin:/usr/bin:/bin" {
		t.Fatalf("checker PATH %q", p)
	}
	if p := c.Workers["agent"].Env["PATH"]; p != bin+":"+agentPath {
		t.Fatalf("worker PATH %q", p)
	}
	if own := c.Workers["own"]; own.Env["RUSTUP_HOME"] != "/opt/rustup" || own.Env["PATH"] != "/opt/rust/bin:/usr/bin" || own.Env["CARGO_HOME"] != "" || len(own.ReadOnly) != 0 {
		t.Fatalf("a worker with its own RUSTUP_HOME: %+v", own.AgentCommand)
	}
	if c.Planner.Env != nil {
		t.Fatalf("no planner, but env %v", c.Planner.Env)
	}
}
