package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// MAGI_MODEL_KEY_<REF> gives the key of key_ref <ref> (in lower case), and
// MAGI_MODEL_KEY_<REF>_FILE reads it from a file. Other variables are not
// keys.
func TestModelKeys(t *testing.T) {
	f := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(f, []byte("file-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, err := modelKeys([]string{"MAGI_MODEL_KEY_GEMINI=magi-secret-gemini", "MAGI_MODEL_KEY_ZEN_FILE=" + f,
		"MAGI_MODEL_API_KEY=other", "HOME=/home/x"})
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || keys["gemini"] != "magi-secret-gemini" || keys["zen"] != "file-key" {
		t.Fatalf("keys %v", keys)
	}
	for _, c := range []struct {
		env  []string
		want string
	}{
		{[]string{"MAGI_MODEL_KEY_GEMINI=a", "MAGI_MODEL_KEY_GEMINI_FILE=" + f}, "set one"},
		{[]string{"MAGI_MODEL_KEY_GEMINI_FILE=" + filepath.Join(t.TempDir(), "none")}, "MAGI_MODEL_KEY_GEMINI_FILE"},
		{[]string{"MAGI_MODEL_KEY_GEMINI= "}, "empty"},
		{[]string{"MAGI_MODEL_KEY_PROVIDER=a"}, "own key"},
		{[]string{"MAGI_MODEL_KEY_INFERENCE=a"}, "own key"},
		{[]string{"MAGI_MODEL_KEY_=a"}, "no key_ref"},
	} {
		if _, err := modelKeys(c.env); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.env, err, c.want)
		}
	}
}
