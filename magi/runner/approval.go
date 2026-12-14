package runner

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"slices"
	"strings"

	"github.com/catalystcommunity/magi/magi/compose"
)

// notApprovedLine is the log line at the start of a runner that is not
// approved, and the note of a step that does no release build for that
// reason.
const notApprovedLine = "the runner token has no scope " + compose.ScopePublish +
	": this runner does no release builds and no publish steps (see Runners in magi/README.md)"

// approved reports whether the token of the runner has the scope
// compose.ScopePublish (decision record 0026, decision 10). Only an
// approved runner does release builds and the publish step: Magi refuses
// them to a runner without it. The renewal of a token keeps its scopes.
func (r *Runner) approved() bool {
	return tokenHas(r.Cfg.TokenFile, compose.ScopePublish)
}

// tokenHas reports whether the token in file has scope. It reads the claims
// without a signature check: the result only keeps the runner from work
// that Magi refuses. Magi checks the token at each call. A file that is
// not there, or that has no Magi token, has no scope.
func tokenHas(file, scope string) bool {
	b, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	tok := strings.TrimSpace(string(b))
	body, _, ok := strings.Cut(strings.TrimPrefix(tok, "magi1."), ".")
	if !ok || !strings.HasPrefix(tok, "magi1.") {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return false
	}
	var claims struct {
		Scopes []string `json:"scopes"`
	}
	return json.Unmarshal(raw, &claims) == nil && slices.Contains(claims.Scopes, scope)
}
