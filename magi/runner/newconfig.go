package runner

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// NewConfig is what tools/install-runner.sh knows about a new runner.
type NewConfig struct {
	// Host is the Magi host, for example magi.example.local.
	Host     string
	Name     string
	Upstream string
	Publish  bool
	// LinkchainURL is the public URL of linkchain. The runner gets its
	// tokens there with the credential file <host>.credential.
	LinkchainURL string
	// Home is the home directory of the user of the runner. The files of
	// the runner and the runner tools are below it.
	Home string
}

// WriteNewConfig writes the configuration of a new runner to path, and
// gives true. A configuration that exists stays as it is, and it gives
// false: magi/README.md tells how to add new settings to it.
func WriteNewConfig(path string, n NewConfig) (bool, error) {
	if n.LinkchainURL == "" {
		return false, errors.New("the linkchain URL is required: the runner gets its tokens from linkchain")
	}
	b, err := newConfigJSON(n)
	if err != nil {
		return false, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(path)
		return false, err
	}
	return true, f.Close()
}

// newConfigJSON is the configuration of a new runner. The sandbox uses the
// toolchains of the runner tools (tools/install-runner-tools.sh in
// TOOLS, ~/.local/share/magi-runner-tools) that are there.
//
// The Rust settings are necessary: the guest root of a task VM is a view
// of the host /usr, so without them rustc and cargo are those of the host,
// with no standard library for the targets of the repository
// (compose.RustTargets). TOOLS/cargo/bin is first on PATH, RUSTUP_HOME is
// TOOLS/rustup, and CARGO_HOME is a cache that the sandbox can write.
// TOOLS/browser is read-only, and MAGI_TEST_BROWSER is TOOLS/browser/chrome.
func newConfigJSON(n NewConfig) ([]byte, error) {
	conf := filepath.Join(n.Home, ".config", "magi-runner")
	state := filepath.Join(n.Home, ".local", "share", "magi-runner", n.Host)
	cache := filepath.Join(n.Home, ".cache", "magi-runner", n.Host)
	tools := filepath.Join(n.Home, ".local", "share", "magi-runner-tools")
	in := func(p ...string) string { return filepath.Join(append([]string{tools}, p...)...) }
	has := func(p string) bool { _, err := os.Stat(p); return err == nil }

	type repo struct {
		Upstream      string `json:"upstream"`
		DefaultBranch string `json:"default_branch"`
		Build         bool   `json:"build"`
		Publish       bool   `json:"publish"`
	}
	var c struct {
		Server         string          `json:"server"`
		Name           string          `json:"name"`
		LinkchainURL   string          `json:"linkchain_url"`
		CredentialFile string          `json:"credential_file"`
		StateDir       string          `json:"state_dir"`
		Repos          map[string]repo `json:"repos"`
		Author         struct {
			Name  string `json:"name"`
			Email string `json:"email"`
		} `json:"author"`
		Apprentice struct {
			Python string `json:"python"`
		} `json:"apprentice"`
		Sandbox struct {
			ReadOnly []string          `json:"read_only"`
			Shared   []string          `json:"shared"`
			Env      map[string]string `json:"env"`
		} `json:"sandbox"`
	}
	c.Server, c.Name, c.StateDir = "https://"+n.Host, n.Name, state
	c.LinkchainURL, c.CredentialFile = n.LinkchainURL, filepath.Join(conf, n.Host+".credential")
	c.Repos = map[string]repo{"magi": {Upstream: n.Upstream, DefaultBranch: "main", Build: true, Publish: n.Publish}}
	c.Author.Name, c.Author.Email = "Magi", "magi@"+n.Host
	c.Apprentice.Python = "python3"
	path := []string{}
	ro := []string{}
	env := map[string]string{"GOMODCACHE": filepath.Join(cache, "gomod"), "GOCACHE": filepath.Join(cache, "gobuild"), "GOTOOLCHAIN": "local"}
	shared := []string{env["GOMODCACHE"], env["GOCACHE"]}
	if has(in("cargo", "bin", "rustup")) && has(in("rustup")) {
		path = append(path, in("cargo", "bin"))
		ro = append(ro, in("cargo"), in("rustup"))
		env["RUSTUP_HOME"], env["CARGO_HOME"], env["CARGO_TARGET_DIR"] = in("rustup"), filepath.Join(cache, "cargo"), filepath.Join(cache, "cargo-target")
		shared = append(shared, env["CARGO_HOME"], env["CARGO_TARGET_DIR"])
	}
	for _, d := range []string{"postgres", "csilgen", "go"} {
		if has(in(d)) {
			path = append(path, in(d, "bin"))
			ro = append(ro, in(d))
		}
	}
	// The browser of the browser tests of the web client: the guest root of a
	// task VM has no /opt, so the Chrome of the host does not run there.
	if has(in("browser", "chrome")) {
		ro = append(ro, in("browser"))
		env["MAGI_TEST_BROWSER"] = in("browser", "chrome")
	}
	if has(in("python", "bin", "python3")) {
		path = append(path, in("python", "bin"))
		ro = append(ro, in("python"))
		c.Apprentice.Python = in("python", "bin", "python3")
	}
	env["PATH"] = strings.Join(append(path, "/usr/local/bin", "/usr/bin", "/bin"), ":")
	c.Sandbox.ReadOnly, c.Sandbox.Shared, c.Sandbox.Env = ro, shared, env
	b, err := json.MarshalIndent(c, "", "  ")
	return append(b, '\n'), err
}
