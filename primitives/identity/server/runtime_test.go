package server_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/catalystcommunity/magi/primitives/identity/server"
)

func loadRuntime(t *testing.T, fields map[string]any) (server.Runtime, error) {
	t.Helper()
	b, _ := json.Marshal(fields)
	path := filepath.Join(t.TempDir(), "runtime.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return server.LoadRuntime(path)
}

func runtimeFields(fingerprints []string) map[string]any {
	return map[string]any{"rp_domain": " Example.Local ", "tcp_address": "rp.example.local", "fingerprints": fingerprints, "api_key": "k"}
}

// The fingerprints are the fp= values of the DNS record of the RP domain:
// 64 hex characters each, in any case.
func TestRuntimePins(t *testing.T) {
	good := strings.Repeat("ab", 32)
	rt, err := loadRuntime(t, runtimeFields([]string{good, strings.ToUpper(good)}))
	if err != nil {
		t.Fatalf("hex pins: %v", err)
	}
	if rt.RPDomain != "example.local" || rt.TCPAddress != "rp.example.local:4987" || rt.APIKey != "k" || len(rt.Fingerprints) != 2 {
		t.Fatalf("runtime = %+v", rt)
	}
	for name, c := range map[string]struct {
		pins []string
		want string
	}{
		"empty list":    {nil, "fingerprints are required"},
		"short pin":     {[]string{good[:62]}, "not 64 hex characters"},
		"one non-hex":   {[]string{good[:63] + "g"}, "not hex"},
		"a second, bad": {[]string{good, "z" + good[1:]}, "not hex"},
	} {
		if _, err := loadRuntime(t, runtimeFields(c.pins)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
}

// Each field is required, and an error never contains the API key.
func TestRuntimeFields(t *testing.T) {
	good := []string{strings.Repeat("ab", 32)}
	for name, c := range map[string]struct {
		key, value string
		want       string
	}{
		"no domain":   {"rp_domain", "", "rp_domain is not a DNS name"},
		"one label":   {"rp_domain", "localhost", "rp_domain is not a DNS name"},
		"domain port": {"rp_domain", "example.local:4987", "rp_domain is not a DNS name"},
		"no address":  {"tcp_address", "", "tcp_address is required"},
		"no api key":  {"api_key", "", "api_key is required"},
	} {
		f := runtimeFields(good)
		f[c.key] = c.value
		if _, err := loadRuntime(t, f); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	f := runtimeFields(good)
	f["api_key"] = "secret-api-key"
	f["tcp_address"] = ""
	if _, err := loadRuntime(t, f); err == nil || strings.Contains(err.Error(), "secret-api-key") {
		t.Errorf("err = %v", err)
	}
}
