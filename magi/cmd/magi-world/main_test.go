package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn/tokens/tokenstest"
)

// The tool gets its service token from linkchain when it has the linkchain
// URL and the credential file, also when it has a token file. Without
// them, it reads the token file as before. One linkchain value alone stops
// it.
func TestServiceToken(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token-magi")
	os.WriteFile(file, []byte("magi1.file.sig\n"), 0o600)
	lc := tokenstest.Start(t, "service:magi", false)
	now := time.Now()
	cred := lc.WriteCredential(t, now, now.Add(90*24*time.Hour))
	ctx := context.Background()

	src, err := serviceToken(lc.URL, cred, file, nil)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := src.Token(ctx)
	if err != nil || len(lc.Issued()) != 1 || tok != lc.Issued()[0] {
		t.Fatalf("token %q, %v; want the linkchain token of %q", tok, err, lc.Issued())
	}

	src, err = serviceToken("", "", file, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tok, err := src.Token(ctx); err != nil || tok != "magi1.file.sig" {
		t.Fatalf("token file: %q, %v", tok, err)
	}

	for _, half := range [][2]string{{lc.URL, ""}, {"", cred}} {
		if _, err := serviceToken(half[0], half[1], file, nil); err == nil || !strings.Contains(err.Error(), "set both -linkchain-url and -credential-file, or neither") {
			t.Errorf("%q: %v", half, err)
		}
	}
	if _, err := serviceToken("", "", "", nil); err == nil || !strings.Contains(err.Error(), "is required") {
		t.Errorf("no token: %v", err)
	}
	if _, err := serviceToken("", "", filepath.Join(t.TempDir(), "none"), nil); err == nil || !strings.Contains(err.Error(), "token file: open") {
		t.Errorf("missing token file: %v", err)
	}
}
