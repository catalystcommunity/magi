package compose

import (
	"fmt"
	"strconv"
	"strings"
)

// A change merges onto the newest default branch. When other tasks merged
// first and changed the same code, the merge has a conflict. The approved
// work is not lost: the merge step puts the newest default branch in the
// work directory with the change of the task applied as far as it applies
// (ConflictScript), and the task goes back to the work step. The rebased
// change then goes through the checks and the review again, and the review
// shows what changed against the approved patch (RebaseNote). After
// MaxConflictRounds rounds, a person decides.

// MaxConflictRounds is the count of work rounds after a merge conflict
// that a task gets with no person.
const MaxConflictRounds = 3

// Limits of the facts of a conflict in the brief of the work round.
const (
	conflictHunkBytes   = 6000
	conflictCommitBytes = 3000
)

// conflictMark starts a line that names a section of the output of
// ConflictScript. No line of git diff or git log starts with it.
const conflictMark = "#magi-conflict#"

// ConflictScript gives the shell script that prepares the work round after
// a merge conflict, in the repository of the task. The branch of the task
// moves to the commit upstream (the newest default branch), and the change
// base..head is applied on it with a three-way merge: a file with a
// conflict gets conflict markers. When the three-way merge cannot start,
// the hunks that apply are applied, and the others are in the output: the
// rejected hunks, and the change of each file that git apply could not
// open (the default branch removed it). The ref keep keeps the change
// head: the script moves the branch away from it. After a merge conflict
// it is refs/magi/approved, for RangeDiffScript. The script writes that
// change to the file patch. Its output is the input of MergeConflict and
// of RoundConflict. After a merge conflict, head is the checked commit
// (the var head_commit), not the branch: the script moves the branch, and
// a second attempt of the step must apply the same change.
// The work round on this tree is the same for each worker: it edits the
// files and runs no git command, so a worker with no git directory can do it.
func ConflictScript(base, head, branch, upstream, patch, keep string) string {
	return fmt.Sprintf(`set -e
base=$(git rev-parse --verify %[1]s^{commit})
head=$(git rev-parse --verify %[8]s^{commit})
up=$(git rev-parse --verify %[3]s^{commit})
patch=%[4]s
git update-ref %[9]s "$head"
git diff --binary --no-color "$base" "$head" > "$patch"
echo '%[5]s new-base'
echo "$up"
echo '%[5]s approved'
echo "$head"
echo '%[5]s commits'
git log --no-color --format='%%n%%h %%s' --name-only "$base..$up" | head -c %[6]d
echo
git checkout -q -f -B %[2]s "$up"
errors=$(mktemp)
if ! git apply --3way --whitespace=nowarn "$patch" 2>/dev/null && [ -z "$(git ls-files -u)" ]; then
  git apply --reject --whitespace=nowarn "$patch" 2>"$errors" || true
fi
rejected=$(git diff --name-only "$base" "$head" | while IFS= read -r f; do if [ -f "$f.rej" ]; then printf '%%s\n' "$f"; fi; done)
missing=$(sed -n 's/^error: \([^:]*\): .*/\1/p' "$errors" | grep -v '^patch failed$' || true)
rm -f "$errors"
echo '%[5]s files'
{ git ls-files -u | cut -f2; printf '%%s\n%%s\n' "$rejected" "$missing"; } | sed '/^$/d' | sort -u
echo '%[5]s hunks'
{
  git diff --no-color --diff-filter=U
  printf '%%s\n' "$rejected" | while IFS= read -r f; do
    if [ -n "$f" ]; then echo "The hunks of $f that did not apply:"; cat "$f.rej"; fi
  done
  printf '%%s\n' "$missing" | while IFS= read -r f; do
    if [ -n "$f" ]; then echo "The change of $f did not apply: the file is not there. Its change in the approved patch:"; git diff --no-color "$base" "$head" -- "$f"; fi
  done
} | head -c %[7]d
# Out of the pipe: head can end it early, and a .rej file that stays goes
# into the commit of the check.
printf '%%s\n' "$rejected" | while IFS= read -r f; do if [ -n "$f" ]; then rm -f "$f.rej"; fi; done
git reset -q`, shellQuote(base), shellQuote(branch), shellQuote(upstream), shellQuote(patch), conflictMark, conflictCommitBytes, conflictHunkBytes, shellQuote(head), shellQuote(keep))
}

// ApprovedRef keeps the approved change after a merge conflict.
const ApprovedRef = "refs/magi/approved"

// RoundStartRef keeps the tree of the task (its commits and its
// uncommitted work) before the rebase at the start of a work round met a
// conflict.
const RoundStartRef = "refs/magi/round-start"

// conflictSections splits the output of ConflictScript into its sections.
func conflictSections(output string) map[string]string {
	sec := map[string]string{}
	name := ""
	for _, line := range strings.SplitAfter(output, "\n") {
		if n, ok := strings.CutPrefix(strings.TrimRight(line, "\n"), conflictMark+" "); ok {
			name = n
			continue
		}
		if name != "" {
			sec[name] += line
		}
	}
	return sec
}

// ConflictRound is the result of a merge step that met a conflict.
type ConflictRound struct {
	// Outcome is "conflict" (a new work round) or "blocked" (a person
	// decides: the task had MaxConflictRounds rounds).
	Outcome string
	Outputs map[string]string
	// Title and Text are the notice for the person.
	Title, Text string
}

// MergeConflict gives the result of the merge step from the output of
// ConflictScript. The task gives back the turn of its repository: the
// rebase round can take hours, and other tasks merge in that time.
// task.result stays "conflict" for a run of an older definition, which
// ends after a conflict.
func MergeConflict(vars map[string]string, defaultBranch, output string) ConflictRound {
	sec := conflictSections(output)
	files := conflictFiles(sec)
	newBase, approved := strings.TrimSpace(sec["new-base"]), strings.TrimSpace(sec["approved"])
	rounds, _ := strconv.Atoi(vars["conflict.rounds"])
	rounds++
	text := fmt.Sprintf("I could not merge %s onto the newest %s (%.12s): there is a conflict in %s.", vars["branch"], defaultBranch, newBase, clip(strings.Join(files, ", "), 500))
	if len(files) == 0 {
		text = fmt.Sprintf("I could not merge %s onto the newest %s (%.12s): the rebase met a conflict in a commit of the change, but the whole change applies now.", vars["branch"], defaultBranch, newBase)
	}
	out := map[string]string{
		"base_commit": newBase, "conflict.rounds": strconv.Itoa(rounds), "conflict.files": strings.Join(files, "\n"),
		"conflict.approved_base": vars["base_commit"], "conflict.approved_head": approved,
		"conflict.brief": conflictBrief(
			fmt.Sprintf("THE MERGE MET A CONFLICT (conflict round %d of %d). The change of this task passed its review, but %s moved after the task started, "+
				"and the change does not merge onto the newest %s.", rounds, MaxConflictRounds, defaultBranch, defaultBranch),
			fmt.Sprintf("The ref %s keeps the change that passed its review (its base is commit %.12s). "+
				"After this round, the change goes through the checks and the review again.", ApprovedRef, vars["base_commit"]),
			defaultBranch, newBase, files, sec),
		"task.result": "conflict", turnHeld: "",
	}
	if rounds > MaxConflictRounds {
		why := fmt.Sprintf("The merge met a conflict %d times, and Magi starts at most %d rounds for conflicts with no person.", rounds, MaxConflictRounds)
		out["apprentice.blocked"], out["apprentice.status"], out["apprentice.error"] = "true", "merge-conflict", why
		return ConflictRound{Outcome: "blocked", Outputs: out, Title: "Task blocked",
			Text: text + " " + why + " The work directory has the newest " + defaultBranch + " with the change applied as far as it applies. Decide on the task: resume starts another round that rebases the change, reject ends the task."}
	}
	return ConflictRound{Outcome: "conflict", Outputs: out, Title: "Merge failed", Text: text}
}

// RoundConflict gives the vars of a work round whose rebase onto the
// newest default branch met a conflict at its start, from the output of
// ConflictScript: the new base_commit, and the brief of the round
// (conflict.brief). It also gives the files with a conflict. The round is
// not a round after a merge conflict: it has no conflict round, and the
// change did not pass a review.
func RoundConflict(defaultBranch, oldBase, output string) (vars map[string]string, files []string) {
	sec := conflictSections(output)
	files = conflictFiles(sec)
	newBase := strings.TrimSpace(sec["new-base"])
	brief := conflictBrief(
		fmt.Sprintf("%[1]s MOVED, AND THE REBASE OF THIS TASK MET A CONFLICT. Commits landed on %[1]s after the base of this task (%.12[2]s). "+
			"At the start of this round, the runner tried to rebase the change of this task onto the newest %[1]s, and the rebase met a conflict.",
			defaultBranch, oldBase),
		"Then do the other work of this round.", defaultBranch, newBase, files, sec)
	return map[string]string{"base_commit": newBase, "conflict.brief": brief}, files
}

// conflictFiles gives the files with a conflict of the output of
// ConflictScript.
func conflictFiles(sec map[string]string) []string {
	var files []string
	for _, f := range strings.Split(sec["files"], "\n") {
		if f != "" {
			files = append(files, f)
		}
	}
	return files
}

// conflictBrief is the text for the work round on the tree of
// ConflictScript (sections sec). why tells what met the conflict, and more
// is the end of the instructions. The round is the same for each worker: an
// outside worker has no git directory, so the brief names no git command.
// A generated file with a conflict is made again from its source: a merge
// by hand can differ from the output of the generator. The brief names no
// command for it: each repository has its own.
func conflictBrief(why, more, defaultBranch, newBase string, files []string, sec map[string]string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s The work directory now has the newest %s (commit %.12s) "+
		"with the change of the task applied as far as it applies. A file with a conflict has conflict markers.\n\n",
		why, defaultBranch, newBase)
	fmt.Fprintf(&b, "Rebase the change onto the newest %s. Keep the intent of the change. Keep the changes of the commits below. "+
		"Remove each conflict marker. Edit the files: you do not need a git command for this. "+
		"Do not merge a generated file by hand. Resolve the conflict in its source (for example a contract). "+
		"Then make the generated files again with the command of the repository that generates them, if it has one. "+
		"The instructions of the repository or its check command name such a command. %s\n\n", defaultBranch, more)
	hunks, commits := sec["hunks"], sec["commits"]
	if len(files) == 0 {
		b.WriteString("No file has a conflict now. Make sure that the change still fits the commits below.\n")
	} else {
		b.WriteString("Files with a conflict:\n")
		for _, f := range files {
			b.WriteString("- " + f + "\n")
		}
	}
	if h := strings.TrimSpace(hunks); h != "" {
		fmt.Fprintf(&b, "\nThe conflict hunks (at most %d bytes):\n%s\n", conflictHunkBytes, h)
	}
	if c := strings.TrimSpace(commits); c != "" {
		fmt.Fprintf(&b, "\nThe commits of %s since the base of the task, with the files that each changed (at most %d bytes):\n%s\n", defaultBranch, conflictCommitBytes, c)
	}
	return b.String()
}

// RangeDiffScript gives the shell script that compares the approved change
// with the rebased change (HEAD): git range-diff of one commit for each
// change, so that the reviewer reads the difference of the two patches.
func RangeDiffScript(vars map[string]string) string {
	return fmt.Sprintf(`set -e
old=$(git commit-tree %[2]s^{tree} -p %[1]s -m change)
new=$(git commit-tree HEAD^{tree} -p %[3]s -m change)
git range-diff --no-color --creation-factor=100 %[1]s..$old %[3]s..$new`,
		shellQuote(vars["conflict.approved_base"]), shellQuote(vars["conflict.approved_head"]), shellQuote(vars["base_commit"]))
}

// RebaseNote is the part of the review request of a change that a work
// round rebased after a merge conflict. It tells the reviewer, and it
// shows the range diff between the approved patch and the new one (or the
// error of the range diff). It is "" when no merge conflict sent the
// change back.
func RebaseNote(vars map[string]string, rangeDiff string, err error) string {
	if vars["conflict.approved_head"] == "" {
		return ""
	}
	diff := clip(strings.TrimSpace(rangeDiff), 6000)
	if err != nil {
		diff = "The range diff failed: " + err.Error()
	}
	return fmt.Sprintf("\n\nThis is a rebase after a merge conflict (conflict round %s of %d). The default branch moved after the approval, "+
		"so the apprentice rebased the change onto the newest default branch. The change can differ from the approved one. "+
		"The range diff between the approved patch and the new patch:\n%s", vars["conflict.rounds"], MaxConflictRounds, diff)
}
