package runner

import (
	"context"
	"encoding/base64"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/catalystcommunity/magi/lib/authn/authntest"
	"github.com/catalystcommunity/magi/lib/rpc"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
)

// The loopback execution API accepts only the bearer secret of the file
// of the apprentice: 32 random bytes, new at each start, in a file of
// mode 600. A wrong secret, no token, a magi1 token, and even a valid
// linkchain token get 401 through the HTTP transport.
func TestExecNeedsTheSecret(t *testing.T) {
	r := &Runner{Cfg: Config{StateDir: t.TempDir()}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	stop, err := r.startExec()
	if err != nil {
		t.Fatal(err)
	}
	file := r.execTokenFile
	st, err := os.Stat(file)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("secret file: %v %v", st, err)
	}
	b, _ := os.ReadFile(file)
	secret := string(b)
	if raw, err := base64.RawURLEncoding.DecodeString(secret); err != nil || len(raw) != 32 {
		t.Fatalf("secret %q: %d bytes, %v", secret, len(raw), err)
	}
	ctx := context.Background()
	call := func(tok string) error {
		var src func() string
		if tok != "" {
			src = rpc.StaticToken(tok)
		}
		_, err := executionapi.NewExecutionClient(rpc.NewClient(r.execURL, src)).Create(ctx, executionapi.CreateRequest{})
		return err
	}
	// Create is not on a runner: 501 shows that the secret got through.
	if err := call(secret); rpc.CodeOf(err) != http.StatusNotImplemented {
		t.Fatalf("with the secret: %v, want 501", err)
	}
	wrong := []byte(secret)
	wrong[len(wrong)-1] ^= 1 // still a base64url character
	iss := authntest.New(t)
	for name, tok := range map[string]string{
		"no token":        "",
		"wrong secret":    string(wrong),
		"longer secret":   secret + "A",
		"magi1 token":     authntest.Magi1("runner:test", "execution:use"),
		"linkchain token": iss.Token(t, "runner:test", "execution:use"),
	} {
		if err := call(tok); rpc.CodeOf(err) != http.StatusUnauthorized || !strings.Contains(err.Error(), "invalid token") {
			t.Errorf("%s: %v, want 401", name, err)
		}
	}
	stop()
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("the secret file stays after the stop: %v", err)
	}
	stop2, err := r.startExec()
	if err != nil {
		t.Fatal(err)
	}
	defer stop2()
	if b, _ := os.ReadFile(r.execTokenFile); string(b) == secret {
		t.Fatal("a new start gave the same secret")
	}
}
