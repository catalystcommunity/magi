package runner

// The gate of a change is what approves it for the default branch of the
// upstream. It is a rule of the repository (Repo.Gate), and a person can
// ask for a different gate for one task. Magi writes the gate of a task
// into the var "gate" at its start. The check step can change "ci" to
// "review" (steps.go).
const (
	// GateTask: a person approves the change at the review step of the
	// task, in Magi. Then Magi merges, releases, and publishes it.
	GateTask = "task"
	// GateCI: the checks of the pull request are the only gate. Magi opens
	// the pull request with no review of a person and merges it when the
	// checks are green.
	GateCI = "ci"
	// GateReview: a person reviews the pull request on GitHub. Magi opens
	// it and waits. A merge or an approving review accepts the change, a
	// review or a comment sends it back to the apprentice, and a close
	// rejects it.
	GateReview = "review"
)

// gates gives the gates that the repository permits. The checks can be
// the only gate when the configuration names them: with no name, a pull
// request with no CI would merge at once.
func (r Repo) gates() []string {
	out := []string{GateTask}
	if r.PullRequests {
		out = append(out, GateReview)
		if len(r.Checks) > 0 {
			out = append(out, GateCI)
		}
	}
	return out
}

// gate gives the gate of the repository.
func (r Repo) gate() string {
	switch {
	case r.Gate != "":
		return r.Gate
	case r.PullRequests:
		return GateReview
	}
	return GateTask
}

// gateNeeds tells what a gate needs of the configuration.
func gateNeeds(gate string) string {
	switch gate {
	case GateCI:
		return `"ci" needs pull_requests and the names of the checks (checks)`
	case GateReview:
		return `"review" needs pull_requests`
	}
	return `use "task", "ci", or "review"`
}

// gateOf gives the gate of a task: the var "gate". Magi writes it at the
// start of the run, from the rule of the repository on the runner that
// publishes it or from what the person asked for. This runner can do the
// work of a task with no knowledge of the pull requests of the
// repository, so it does not use its own configuration here. An eval run
// ends at the review step of the task: it never merges.
func gateOf(vars map[string]string) string {
	if g := vars["gate"]; vars["base"] == "" && (g == GateCI || g == GateReview) {
		return g
	}
	return GateTask
}

// gateText tells the person what approves the change.
func gateText(gate string) string {
	switch gate {
	case GateCI:
		return "I merge it when its checks on GitHub are green. No person reviews it."
	case GateReview:
		return "It waits for a review on GitHub. To accept it, merge it or approve it. To ask for changes, write a review or a comment on it. To reject it, close it."
	}
	return ""
}

// cut gives the first n characters of s.
func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}
