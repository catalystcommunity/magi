package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn/authntest"
	"github.com/catalystcommunity/magi/primitives/inference/host"
)

// The hash cache is in state_dir, else next to the credential of connect,
// else the host has no cache file.
func TestHashCache(t *testing.T) {
	for _, c := range []struct {
		cfg  config
		want string
	}{
		{config{StateDir: "/srv/state", Connect: &connect{CredentialFile: "/etc/magi/host-credential"}}, filepath.Join("/srv/state", "model-files.json")},
		{config{Connect: &connect{CredentialFile: "/etc/magi/host-credential"}}, filepath.Join("/etc/magi", "model-files.json")},
		{config{}, ""},
	} {
		if got := c.cfg.hashCache(); got != c.want {
			t.Errorf("hashCache(%+v) = %q, want %q", c.cfg, got, c.want)
		}
	}
}

// The releases of the host are in host/ of the state directory, apart
// from the cache and the credential.
func TestReleasesDir(t *testing.T) {
	for _, c := range []struct {
		cfg  config
		want string
	}{
		{config{StateDir: "/srv/state", Connect: &connect{CredentialFile: "/etc/magi/host-credential"}}, filepath.Join("/srv/state", "host")},
		{config{Connect: &connect{CredentialFile: "/etc/magi/host-credential"}}, filepath.Join("/etc/magi", "host")},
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
// configuration: a JWKS URL that the verifier refuses, a configuration
// with no linkchain issuer, or a configuration with no engine.
func TestSelfTestConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := func(issuer, jwks string) string {
		return `{"linkchain_issuer": ` + strconv.Quote(issuer) + `, "linkchain_jwks": ` + strconv.Quote(jwks) +
			`, "engine": {"command": ["llama-server"], "port": 18091, "model": "m"}}`
	}
	// The verifier gets the keys at the start, as the services do.
	iss := authntest.New(t)
	if err := selfTestConfig(write("ok.json", cfg(iss.URL, iss.JWKS))); err != nil {
		t.Fatalf("a good configuration: %v", err)
	}
	if err := selfTestConfig(write("a.json", cfg("https://linkchain.example.local", "http://linkchain.example.local/jwks/magi.json"))); err == nil || !strings.Contains(err.Error(), "linkchain_jwks") {
		t.Fatalf("a JWKS URL with no TLS: %v", err)
	}
	for name, body := range map[string]string{
		"no linkchain": `{"engine": {"command": ["llama-server"], "port": 18091, "model": "m"}}`,
		"auth_keys":    `{"auth_keys": ["k"], "engine": {"command": ["llama-server"], "port": 18091, "model": "m"}}`,
		"no engine":    `{"linkchain_issuer": "https://linkchain.example.local", "linkchain_jwks": "https://linkchain.example.local/jwks/magi.json"}`,
	} {
		if err := selfTestConfig(write("b.json", body)); err == nil || !strings.Contains(err.Error(), "linkchain_issuer, linkchain_jwks, engine.command") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// No code reads keep_warm: the placement of Magi keeps the models of the
// roles loaded, and the first engine stops for idle time and for a load as
// the other engines do. A host config of an earlier release with keep_warm
// still loads, and the key changes nothing.
func TestNoKeepWarm(t *testing.T) {
	for _, typ := range []reflect.Type{reflect.TypeOf(config{}), reflect.TypeOf(host.Config{})} {
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if f.Name == "KeepWarm" || strings.HasPrefix(f.Tag.Get("json"), "keep_warm") {
				t.Errorf("%s has the field %s %q", typ, f.Name, f.Tag)
			}
		}
	}
	p := filepath.Join(t.TempDir(), "host.json")
	body := `{"linkchain_issuer": "https://linkchain.example.local", "linkchain_jwks": "https://linkchain.example.local/jwks/magi.json", "engine": {"command": ["llama-server"], "port": 18091, "model": "m"}, "keep_warm": true}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := load(p)
	if err != nil {
		t.Fatalf("a config with keep_warm: %v", err)
	}
	if time.Duration(cfg.IdleStop) != 15*time.Minute {
		t.Fatalf("idle_stop of a config with keep_warm = %v, want the default 15m", time.Duration(cfg.IdleStop))
	}
}

// ignore_units has the units of a Magi runner by default. An empty list
// turns it off, and a bad glob pattern is an error.
func TestIgnoreUnits(t *testing.T) {
	for _, c := range []struct {
		units string
		want  []string
		err   string
	}{
		{"", []string{"magi-runner@*.service"}, ""},
		{`, "ignore_units": []`, []string{}, ""},
		{`, "ignore_units": ["magi-runner@*.service", "magi-check.service"]`, []string{"magi-runner@*.service", "magi-check.service"}, ""},
		{`, "ignore_units": ["magi-runner@[.service"]`, nil, `ignore_units: "magi-runner@[.service": syntax error in pattern`},
	} {
		p := filepath.Join(t.TempDir(), "host.json")
		body := `{"linkchain_issuer": "https://linkchain.example.local", "linkchain_jwks": "https://linkchain.example.local/jwks/magi.json", "engine": {"command": ["llama-server"], "port": 18091, "model": "m"}` + c.units + `}`
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := load(p)
		if c.err != "" {
			if err == nil || err.Error() != c.err {
				t.Errorf("load with%s: %v, want the error %q", c.units, err, c.err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(cfg.IgnoreUnits, c.want) {
			t.Errorf("load with%s: ignore_units %q, %v; want %q", c.units, cfg.IgnoreUnits, err, c.want)
		}
	}
}
