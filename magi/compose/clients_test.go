package compose

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The deploy guide mints the service token of Magi with the scopes that
// Magi needs: a new scope changes both lists.
func TestDeployGuideHasTheServiceScopes(t *testing.T) {
	b, err := os.ReadFile("../../deploy/README.md")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`--subject service:magi [^\n]*\\\n\s*--scopes (\S+)`).FindAllStringSubmatch(string(b), -1)
	if len(m) != 1 {
		t.Fatalf("deploy/README.md has %d commands that mint the token of service:magi, want 1", len(m))
	}
	got, want := m[0][1], strings.Join(serviceScopes, ",")
	if got != want {
		t.Fatalf("scopes of service:magi in deploy/README.md:\n%s\nwant (serviceScopes):\n%s", got, want)
	}
}
