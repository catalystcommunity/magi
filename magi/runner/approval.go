package runner

import (
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"

	"github.com/catalystcommunity/magi/lib/authn"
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
	return tokenHas(r.token(), compose.ScopePublish)
}

// tokenHas reports whether the token has scope: a magi1 token in its
// scopes claim, a linkchain token in its scope claim (scopes with spaces
// between them). It reads the claims without a signature check: the result
// only keeps the runner from work that Magi refuses. Magi checks the token
// at each call. An empty token, or a token of another form, has no scope.
func tokenHas(tok, scope string) bool {
	var body string
	linkchain := authn.IsLinkchain(tok)
	if linkchain {
		_, rest, _ := strings.Cut(tok, ".")
		body, _, _ = strings.Cut(rest, ".")
	} else if rest, ok := strings.CutPrefix(tok, "magi1."); ok {
		body, _, ok = strings.Cut(rest, ".")
		if !ok {
			return false
		}
	} else {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return false
	}
	var claims struct {
		Scopes []string `json:"scopes"`
		Scope  string   `json:"scope"`
	}
	if json.Unmarshal(raw, &claims) != nil {
		return false
	}
	if linkchain {
		return slices.Contains(strings.Fields(claims.Scope), scope)
	}
	return slices.Contains(claims.Scopes, scope)
}
