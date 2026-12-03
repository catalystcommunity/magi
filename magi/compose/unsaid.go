package compose

import (
	"fmt"
	"regexp"
	"strings"
)

// A reply that says less than the turn did: the persona closed a
// Longhouse task, and its reply spoke only of a queue. The person did not
// learn of the change. A record that changed is a fact, so code finds the
// changes that the reply does not name.

// changedRecord reads the title from the result of a tool that made or
// changed a record ("Changed: <title> [done] ...", "Created: <title> [open]
// ...").
var changedRecord = regexp.MustCompile(`^(Changed|Created): (.+?) \[`)

// unsaid gives the first line of each result of this turn that made or
// changed a record whose title the reply does not name. The calls of the
// note taker and of Magi itself do not count.
func unsaid(reply string, calls []map[string]any) []string {
	var out []string
	for _, c := range calls {
		if by, _ := c["by"].(string); by != "" || c["refused"] == true {
			continue
		}
		res, _ := c["result"].(string)
		m := changedRecord.FindStringSubmatch(res)
		if m == nil || names(reply, m[2]) {
			continue
		}
		out = append(out, strings.TrimSpace(strings.SplitN(res, "\n", 2)[0]))
	}
	return out
}

// names tells if reply names the title: the whole title, or most of its
// long words ("the gate task" for "magi runners shows the gate of each
// repository" is not enough; "the task about the gate of each repository"
// is).
func names(reply, title string) bool {
	r, t := strings.ToLower(reply), strings.ToLower(title)
	if strings.Contains(r, t) {
		return true
	}
	var long, found int
	for _, w := range strings.FieldsFunc(t, func(c rune) bool { return !('a' <= c && c <= 'z' || '0' <= c && c <= '9') }) {
		if len(w) < 4 {
			continue
		}
		long++
		if strings.Contains(r, w) {
			found++
		}
	}
	return long > 0 && found*3 >= long*2
}

// unsaidNote is the correction for a reply that does not name changes.
func unsaidNote(changes []string) string {
	if len(changes) > 3 {
		changes = append(changes[:3:3], fmt.Sprintf("and %d more", len(changes)-3))
	}
	return "(Magi check) Your reply does not tell the person about these changes of this turn: " + strings.Join(changes, "; ") +
		". Write your reply again, and tell the person each change in a short sentence. Do not apologize, and do not mention this check."
}

// alsoDone is the line that Magi adds when the reply still does not name
// the changes. It is a fact, not a check note: the history keeps it.
func alsoDone(changes []string) string {
	return "\n\n(Also done: " + strings.Join(changes, "; ") + ")"
}
