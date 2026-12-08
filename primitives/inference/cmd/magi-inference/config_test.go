package main

import (
	"path/filepath"
	"testing"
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
