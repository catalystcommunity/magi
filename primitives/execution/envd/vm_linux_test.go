package envd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDevLinks(t *testing.T) {
	dev := t.TempDir()
	// A link that is there already is replaced, so a second start is no error.
	if err := os.Symlink("/nowhere", filepath.Join(dev, "fd")); err != nil {
		t.Fatal(err)
	}
	if err := devLinks(dev); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"fd": "/proc/self/fd", "stdin": "/proc/self/fd/0", "stdout": "/proc/self/fd/1", "stderr": "/proc/self/fd/2"} {
		got, err := os.Readlink(filepath.Join(dev, name))
		if err != nil || got != want {
			t.Fatalf("%s: %q, %v; want %q", name, got, err, want)
		}
	}
	// The link works: file descriptor 0 of this process is there.
	if _, err := os.Stat(filepath.Join(dev, "fd", "0")); err != nil {
		t.Fatal(err)
	}
}
