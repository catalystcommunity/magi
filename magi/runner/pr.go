package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	magiapi "github.com/catalystcommunity/magi/magi/api"
	"github.com/catalystcommunity/magi/magi/compose"
	sourceapi "github.com/catalystcommunity/magi/primitives/source/api"
)

// Pull requests (Repo.PullRequests). The publish step pushes the merged
// commit to the branch magi/<run> and opens a pull request with gh. The
// workflow then waits (pr-wait) and this runner checks the pull request
// (pr-check) until a person merges or closes it.

// ghRepo is OWNER/NAME of a GitHub upstream, or "".
var ghRepo = regexp.MustCompile(`^(?:git@github\.com:|ssh://git@github\.com/|https://github\.com/)([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+?)(?:\.git)?/?$`)

func githubRepo(upstream string) string {
	if m := ghRepo.FindStringSubmatch(strings.TrimSpace(upstream)); m != nil {
		return m[1]
	}
	return ""
}

// gh runs the gh command of this machine.
var gh = func(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("gh %s: %v: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return out.Bytes(), nil
}

// pushMerged pushes the merged commit of a task (merge.commit, from the
// merge bundle) to branch of the upstream with this machine's Git
// credentials. A push again replaces the branch only when it is still the
// commit that this runner pushed before. Publish uses it for the branch of
// a pull request, and keep for the branch that keeps the change after a
// failed release.
func (r *Runner) pushMerged(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep, branch string) (sourceapi.PublishResult, error) {
	name, commit := a.Vars["repo"], a.Vars["merge.commit"]
	mb, err := r.Magi.GetArtifact(ctx, magiapi.RunnerGetArtifactRequest{Step: st, Digest: a.Vars["merge.bundle"]})
	if err != nil {
		return sourceapi.PublishResult{}, fmt.Errorf("get merge bundle: %w", err)
	}
	if _, err := r.Source.PushBundle(sourceCtx(ctx), sourceapi.PushBundleRequest{Repo: name, Bundle: mb.Body, Force: ptr(true)}); err != nil {
		return sourceapi.PublishResult{}, fmt.Errorf("store merge: %w", err)
	}
	return r.Source.Publish(sourceCtx(ctx), sourceapi.PublishRequest{Repo: name, Branch: &branch, Commit: &commit})
}

func (r *Runner) proposePR(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep, repo Repo) (Result, error) {
	commit := a.Vars["merge.commit"]
	full := githubRepo(repo.Upstream)
	star, _, onStar := r.vcsOf(repo.Upstream)
	if full == "" && !onStar {
		return Result{}, fmt.Errorf("pull requests need an upstream on GitHub or on a forge of this runner; %s is not one", repo.Upstream)
	}
	branch := compose.KeptBranch(st.Run)
	p, err := r.pushMerged(ctx, a, st, branch)
	if err != nil {
		return Result{}, err
	}
	if !p.Pushed {
		r.report(ctx, st, "normal", "Push failed", "I could not push the branch "+branch+": "+deref(p.Message))
		return Result{Outcome: "rejected", Outputs: map[string]string{"publish.error": deref(p.Message)}}, nil
	}
	url := a.Vars["pr.url"]
	if url == "" && onStar {
		// It gives the open pull request of an earlier attempt, or a new one.
		if url, err = star.vcsOpen(ctx, branch, repo.DefaultBranch, prTitle(a.Vars), prBody(a.Vars, st.Run, commit)); err != nil {
			return Result{}, err
		}
	}
	if url == "" {
		// An earlier attempt can have opened it already.
		if out, err := gh(ctx, "pr", "list", "--repo", full, "--head", branch, "--state", "open", "--json", "url", "--jq", ".[0].url"); err == nil {
			url = strings.TrimSpace(string(out))
		}
	}
	if url == "" {
		out, err := gh(ctx, "pr", "create", "--repo", full, "--head", branch, "--base", repo.DefaultBranch,
			"--title", prTitle(a.Vars), "--body", prBody(a.Vars, st.Run, commit))
		if err != nil {
			return Result{}, err
		}
		url = strings.TrimSpace(string(out))
		if i := strings.LastIndex(url, "\n"); i >= 0 {
			url = strings.TrimSpace(url[i+1:])
		}
	}
	text, outcome := proposal(a.Vars, url)
	r.report(ctx, st, "normal", "Pull request", text)
	return Result{Outcome: outcome, Outputs: map[string]string{"pr.url": url, "pr.branch": branch, "publish.commit": commit, "task.result": "proposed"}}, nil
}

// proposal gives the notice for the pull request at url and the outcome
// of publish. vars are the vars before this publish: with a pull request
// in them, a review on GitHub sent the change back, and this push is the
// new change. With the gate "review" the task waits for a person on
// GitHub ("awaits-review"); else Magi merges when the checks are green.
func proposal(vars map[string]string, url string) (text, outcome string) {
	gate := vars["gate"]
	switch {
	case vars["pr.url"] != "":
		text = fmt.Sprintf("I updated the pull request with the changes that the review asked for: %s %s", url, gateText(gate))
	case gate == GateCI || gate == GateReview:
		text = fmt.Sprintf("I opened a pull request: %s %s", url, gateText(gate))
	default:
		text = fmt.Sprintf("The release stayed healthy, so I opened a pull request: %s", url)
	}
	if gate == GateReview {
		return text, "awaits-review"
	}
	return text, "proposed"
}

// prCheck reads the state of the pull request.
func (r *Runner) prCheck(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (Result, error) {
	url := a.Vars["pr.url"]
	if url == "" {
		return Result{}, fmt.Errorf("the task has no pull request")
	}
	res, err := r.prCheckState(ctx, url)
	if err != nil {
		return res, err
	}
	switch res.Outcome {
	case "merged":
		// pr-merge told the person already when Magi merged it.
		if a.Vars["pr.merged"] == "" {
			r.report(ctx, st, "normal", "Merged", "The pull request is merged: "+url)
		}
	case "closed":
		r.report(ctx, st, "normal", "Closed", "The pull request was closed without a merge: "+url)
	case "open":
		if a.Vars["gate"] != GateReview {
			break
		}
		fb, err := r.prFeedback(ctx, url, a.Vars["pr.feedback_at"], time.Now())
		if err != nil {
			// The task looks again in 2 minutes: an error of GitHub must not
			// end a task that waits for a person.
			r.note(ctx, st, "I could not read the reviews of the pull request: "+tail(err.Error(), 300))
			return res, nil
		}
		switch fb.State {
		case "approved":
			r.report(ctx, st, "low", "Approved", fmt.Sprintf("%s approved the pull request %s. I merge it when its checks are green.", fb.By, url))
			return Result{Outcome: "approved", Outputs: map[string]string{"pr.approved_by": fb.By}}, nil
		case "revise":
			r.report(ctx, st, "normal", "Changes requested", fmt.Sprintf("%s asked for changes on the pull request %s. I sent the review to the apprentice.", fb.By, url))
			return Result{Outcome: "revise", Outputs: map[string]string{"review.comment": fb.Comment, "pr.feedback_at": fb.At,
				compose.ReviewCommentsVar: compose.AddReviewComment(a.Vars[compose.ReviewCommentsVar], compose.ReviewComment{Decision: "revise", Text: fb.Comment}),
				"apprentice.blocked":      "", "task.result": ""}}, nil
		}
	}
	return res, nil
}

var prURL = regexp.MustCompile(`^https://github\.com/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/pull/(\d+)$`)

// ghAnswer is the answer to one request of githubCall: the body, the body
// with the error text of curl, and the exit code of the script.
type ghAnswer struct {
	Body []byte
	Text string
	Exit int
}

// githubCall is one request to the GitHub API from the sandbox of the
// task. The sandbox reaches GitHub only through the egress proxy, and the
// request has only a placeholder in GH_TOKEN; the proxy puts the token in
// for a task of a persona that the egress rules permit (the engineering
// persona), at a step that calls GitHub. The sandbox itself has no
// GH_TOKEN without the per-task grant, so the script gets the placeholder
// that Magi gives for this step. The runner's own GitHub login is not
// used. It is a variable for the tests.
var githubCall = func(r *Runner, ctx context.Context, a magiapi.RunnerAssignment, method, path, body string) (ghAnswer, error) {
	acc, err := r.Magi.EgressAccess(ctx, magiapi.RunnerStep{Run: a.Run, Step: a.Step, Claim: a.Claim})
	if err != nil {
		return ghAnswer{}, fmt.Errorf("egress access: %w", err)
	}
	token := ""
	if acc.Proxy != nil {
		token = acc.Proxy.Env["GH_TOKEN"]
	}
	args := ""
	if method != "GET" {
		args = "-X " + shellQuote(method) + " "
	}
	if body != "" {
		args += "-d " + shellQuote(body) + " "
	}
	script := `set -e
GH_TOKEN=` + shellQuote(token) + `
if [ -z "$GH_TOKEN" ]; then echo "no GH_TOKEN: this task may not use the GitHub token"; exit 3; fi
curl -sS --max-time 60 ` + args + `-H "Authorization: Bearer $GH_TOKEN" -H "Accept: application/vnd.github+json" ` + shellQuote("https://api.github.com/"+path)
	res, err := r.exec(ctx, a.Vars["environment"], a.Vars["workdir"], script, 120000)
	if err != nil {
		return ghAnswer{}, err
	}
	return ghAnswer{Body: res.Stdout, Text: strings.TrimSpace(string(res.Stdout) + string(res.Stderr)), Exit: int(res.ExitCode)}, nil
}

// prCIWaits is how many times pr-merge waits for the checks of a pull
// request. The workflow waits one minute each time (the step pr-ci).
const prCIWaits = 60

// prMerge merges the pull request through the GitHub API when its checks
// are green. While a check runs, the outcome is "pending" and the workflow
// calls the step again after a wait. A failed check gives "checks-failed":
// the person learns which checks failed, and the pull request waits.
func (r *Runner) prMerge(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (Result, error) {
	if star, number, ok := r.vcsOf(a.Vars["pr.url"]); ok {
		return r.starMerge(ctx, a, st, star, number)
	}
	m := prURL.FindStringSubmatch(a.Vars["pr.url"])
	if m == nil {
		return Result{}, fmt.Errorf("the task has no pull request address of a forge of this runner")
	}
	ci, err := r.prCI(ctx, a, m[1], m[2], m[3], r.Cfg.Repos[a.Vars["repo"]].Checks)
	if err != nil {
		return Result{}, err
	}
	switch ci.State {
	case "merged":
		// A person merged it while Magi waited.
		r.report(ctx, st, "normal", "Merged", "The pull request is merged: "+a.Vars["pr.url"])
		return Result{Outcome: "merged", Outputs: map[string]string{"publish.commit": ci.Sha, "pr.merged": "person"}}, nil
	case "failed":
		return r.prChecksFailed(ctx, a, st, ci.Detail), nil
	case "pending":
		return r.prChecksPending(ctx, a, st, ci.Detail), nil
	}
	// A repository permits some merge methods only. The merge commit is
	// first: it keeps the commits of the task as they are.
	var v mergeAnswer
	var out string
	for _, method := range []string{"merge", "rebase", "squash"} {
		res, err := githubCall(r, ctx, a, "PUT", fmt.Sprintf("repos/%s/%s/pulls/%s/merge", m[1], m[2], m[3]), `{"merge_method":"`+method+`"}`)
		if err != nil {
			return Result{}, err
		}
		out = res.Text
		v = mergeAnswer{}
		json.Unmarshal(res.Body, &v)
		if res.Exit != 0 {
			v.Merged = false
		}
		if v.Merged || !v.otherMethod() {
			break
		}
	}
	if !v.Merged {
		// GitHub knows the rules of the repository better than the list of
		// checks that Magi read: a refusal for a status check is a wait or
		// a failed check, not a failed merge.
		switch v.checks() {
		case "pending":
			return r.prChecksPending(ctx, a, st, v.Message), nil
		case "failed":
			return r.prChecksFailed(ctx, a, st, v.Message), nil
		}
		msg := v.Message
		if msg == "" {
			msg = tail(out, 300)
		}
		r.report(ctx, st, "normal", "Merge failed", "I could not merge the pull request "+a.Vars["pr.url"]+": "+msg)
		return Result{Outcome: "fail", Outputs: map[string]string{"pr.merge_error": msg, "pr.ci_waits": "0"}}, nil
	}
	r.report(ctx, st, "normal", "Merged", "I merged the pull request: "+a.Vars["pr.url"])
	return Result{Outcome: "merged", Outputs: map[string]string{"publish.commit": v.Sha, "pr.merged": "magi"}}, nil
}

func (r *Runner) prChecksFailed(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep, detail string) Result {
	r.report(ctx, st, "normal", "Checks failed", "I did not merge the pull request "+a.Vars["pr.url"]+", because its checks failed: "+detail)
	return Result{Outcome: "checks-failed", Outputs: map[string]string{"pr.ci": detail, "pr.ci_waits": "0"}}
}

func (r *Runner) prChecksPending(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep, detail string) Result {
	waits, _ := strconv.Atoi(a.Vars["pr.ci_waits"])
	if waits >= prCIWaits {
		r.report(ctx, st, "normal", "Checks not done", fmt.Sprintf("I did not merge the pull request %s: its checks did not finish in %d minutes. %s",
			a.Vars["pr.url"], prCIWaits, detail))
		return Result{Outcome: "ci-timeout", Outputs: map[string]string{"pr.ci": detail, "pr.ci_waits": "0"}}
	}
	r.note(ctx, st, "The pull request waits for its checks: "+detail)
	return Result{Outcome: "pending", Outputs: map[string]string{"pr.ci": detail, "pr.ci_waits": strconv.Itoa(waits + 1)}}
}

// ciCheck is one check of a commit: a commit status or a check run.
// State is "success", "pending", or "failed".
type ciCheck struct{ Name, State, Detail string }

// ciState is the state of the checks of a pull request. State is "green",
// "pending", "failed", "merged" (the pull request is merged already), or
// "unknown" (Magi could not read the checks; GitHub decides at the merge).
type ciState struct{ State, Detail, Sha string }

var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// prCI reads the pull request and the checks of its head commit.
func (r *Runner) prCI(ctx context.Context, a magiapi.RunnerAssignment, owner, repo, number string, required []string) (ciState, error) {
	base := fmt.Sprintf("repos/%s/%s/", owner, repo)
	res, err := githubCall(r, ctx, a, "GET", base+"pulls/"+number, "")
	if err != nil {
		return ciState{}, err
	}
	var pr struct {
		Merged         bool   `json:"merged"`
		MergeCommitSha string `json:"merge_commit_sha"`
		Head           struct {
			Sha string `json:"sha"`
		} `json:"head"`
	}
	json.Unmarshal(res.Body, &pr)
	if pr.Merged {
		return ciState{State: "merged", Sha: pr.MergeCommitSha}, nil
	}
	if res.Exit != 0 || !commitSHA.MatchString(pr.Head.Sha) {
		return ciState{State: "unknown", Detail: tail(res.Text, 300)}, nil
	}
	var checks []ciCheck
	res, err = githubCall(r, ctx, a, "GET", base+"commits/"+pr.Head.Sha+"/status?per_page=100", "")
	if err != nil {
		return ciState{}, err
	}
	var st struct {
		Statuses []struct {
			Context     string `json:"context"`
			State       string `json:"state"`
			Description string `json:"description"`
		} `json:"statuses"`
	}
	if res.Exit != 0 || json.Unmarshal(res.Body, &st) != nil {
		return ciState{State: "unknown", Detail: tail(res.Text, 300)}, nil
	}
	for _, s := range st.Statuses {
		c := ciCheck{Name: s.Context, State: "failed", Detail: s.Description}
		switch s.State {
		case "success":
			c.State = "success"
		case "pending":
			c.State = "pending"
		}
		checks = append(checks, c)
	}
	// A check run is large in the answer of GitHub, and the output of a
	// command in the sandbox has a limit: small pages.
	for page := 1; page <= 5; page++ {
		res, err = githubCall(r, ctx, a, "GET", fmt.Sprintf("%scommits/%s/check-runs?per_page=25&page=%d", base, pr.Head.Sha, page), "")
		if err != nil {
			return ciState{}, err
		}
		var runs struct {
			Total     int `json:"total_count"`
			CheckRuns []struct {
				Name       string `json:"name"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
			} `json:"check_runs"`
		}
		if res.Exit != 0 || json.Unmarshal(res.Body, &runs) != nil {
			return ciState{State: "unknown", Detail: tail(res.Text, 300)}, nil
		}
		for _, c := range runs.CheckRuns {
			checks = append(checks, checkRun(c.Name, c.Status, c.Conclusion))
		}
		if len(runs.CheckRuns) == 0 || page*25 >= runs.Total {
			break
		}
		if page == 5 {
			// More check runs than Magi reads: GitHub decides.
			return ciState{State: "unknown", Detail: "the commit has more than 125 check runs"}, nil
		}
	}
	out := ciOf(checks, required)
	out.Sha = pr.Head.Sha
	return out, nil
}

// checkRun gives the check of a check run of GitHub.
func checkRun(name, status, conclusion string) ciCheck {
	c := ciCheck{Name: name, State: "failed", Detail: conclusion}
	switch {
	case status != "completed":
		c.State, c.Detail = "pending", strings.ReplaceAll(status, "_", " ")
	case conclusion == "success" || conclusion == "neutral" || conclusion == "skipped":
		c.State = "success"
	}
	return c
}

// ciOf gives the state of the checks. A required check that did not
// report is not done. With no check and no required check, the state is
// green: the repository has no CI.
func ciOf(checks []ciCheck, required []string) ciState {
	name := func(c ciCheck) string {
		if c.Detail == "" {
			return c.Name
		}
		return c.Name + " (" + c.Detail + ")"
	}
	var failed, pending []string
	seen := map[string]bool{}
	for _, c := range checks {
		seen[c.Name] = true
		switch c.State {
		case "failed":
			failed = append(failed, name(c))
		case "pending":
			pending = append(pending, name(c))
		}
	}
	for _, n := range required {
		if !seen[n] {
			pending = append(pending, n+" (no report)")
		}
	}
	switch {
	case len(failed) > 0:
		return ciState{State: "failed", Detail: strings.Join(failed, "; ")}
	case len(pending) > 0:
		return ciState{State: "pending", Detail: fmt.Sprintf("%d not done: %s", len(pending), strings.Join(pending, "; "))}
	}
	return ciState{State: "green"}
}

// mergeAnswer is the answer of a forge to a merge of a pull request.
type mergeAnswer struct {
	Merged  bool   `json:"merged"`
	Sha     string `json:"sha"`
	Message string `json:"message"`
	// vcs: the answer is of VCSStar, which has its own words for a refusal.
	vcs bool
}

// starMerge merges a pull request on VCSStar when its checks are green.
// It gives the outcomes of prMerge. Only a task with the grant of the
// forge merges: the runner has the token for each task, and Magi says
// which task may use it.
func (r *Runner) starMerge(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep, star vcsRepo, number uint64) (Result, error) {
	url := a.Vars["pr.url"]
	refuse := func(msg string) (Result, error) {
		r.report(ctx, st, "normal", "Merge failed", "I could not merge the pull request "+url+": "+msg)
		return Result{Outcome: "fail", Outputs: map[string]string{"pr.merge_error": msg, "pr.ci_waits": "0"}}, nil
	}
	if star.forge.Grant == "" {
		return refuse("the runner has no grant name for " + star.origin + ", so no task merges there (the setting \"grant\" of the forge)")
	}
	ok, err := r.hasGrant(ctx, st, star.forge.Grant)
	if err != nil {
		return Result{}, err
	}
	if !ok {
		return refuse("this task may not merge on " + star.origin + ": it has no grant of that forge")
	}
	// The token of the runner merges only the pull request of this task:
	// in the repository of the task, from its branch, into the default
	// branch.
	repo := r.Cfg.Repos[a.Vars["repo"]]
	if own, _, isStar := r.vcsOf(repo.Upstream); !isStar || own.origin != star.origin || own.org != star.org || own.name != star.name {
		return refuse("the pull request is not in the repository of the task")
	}
	ci, pr, err := star.vcsCI(ctx, number, repo.Checks)
	if err != nil {
		return Result{}, err
	}
	if ci.State == "merged" {
		r.report(ctx, st, "normal", "Merged", "The pull request is merged: "+url)
		return Result{Outcome: "merged", Outputs: map[string]string{"publish.commit": ci.Sha, "pr.merged": "person"}}, nil
	}
	if pr.Head.Ref != branchRef("magi/"+st.Run) || pr.BaseRef != branchRef(repo.DefaultBranch) || pr.Head.Repo.Org != star.org || pr.Head.Repo.Name != star.name {
		return refuse(fmt.Sprintf("the pull request is from %s into %s, not from the branch of this task into %s", pr.Head.Ref, pr.BaseRef, repo.DefaultBranch))
	}
	switch ci.State {
	case "green":
	case "failed":
		return r.prChecksFailed(ctx, a, st, ci.Detail), nil
	default:
		// "pending", and "unknown": the runner could not read the checks.
		// Only checks that the runner read as green permit the merge.
		return r.prChecksPending(ctx, a, st, firstNonEmpty(ci.Detail, "the checks could not be read")), nil
	}
	v, err := star.vcsMerge(ctx, pr)
	if err != nil {
		return Result{}, err
	}
	if !v.Merged {
		switch v.checks() {
		case "pending":
			return r.prChecksPending(ctx, a, st, v.Message), nil
		case "failed":
			return r.prChecksFailed(ctx, a, st, v.Message), nil
		}
		r.report(ctx, st, "normal", "Merge failed", "I could not merge the pull request "+url+": "+v.Message)
		return Result{Outcome: "fail", Outputs: map[string]string{"pr.merge_error": v.Message, "pr.ci_waits": "0"}}, nil
	}
	r.report(ctx, st, "normal", "Merged", "I merged the pull request: "+url)
	return Result{Outcome: "merged", Outputs: map[string]string{"publish.commit": v.Sha, "pr.merged": "magi"}}, nil
}

// hasGrant tells if the task of the step has the grant whose variable is
// name. Magi gives the variables of the grants of a task with its egress
// access.
func (r *Runner) hasGrant(ctx context.Context, st magiapi.RunnerStep, name string) (bool, error) {
	res, err := r.Magi.EgressAccess(ctx, st)
	if err != nil {
		return false, fmt.Errorf("egress access: %w", err)
	}
	return res.Proxy != nil && res.Proxy.Env[name] != "", nil
}

// otherMethod is true when GitHub refused the merge method, not the merge:
// "Merge commits are not allowed on this repository." A different method
// can then merge the same pull request.
func (v mergeAnswer) otherMethod() bool {
	return !v.Merged && strings.Contains(v.Message, "not allowed on this repository")
}

// checks tells if GitHub refused the merge for a status check: "pending"
// ("Required status check "ci" is expected.", "2 of 3 required status
// checks are in progress."), "failed" ("... is failing."), or "".
func (v mergeAnswer) checks() string {
	if v.vcs {
		return vcsChecks(v.Message)
	}
	msg := strings.ToLower(v.Message)
	switch {
	case v.Merged || !strings.Contains(msg, "status check"):
		return ""
	case strings.Contains(msg, "fail"):
		return "failed"
	}
	return "pending"
}

// prCheckState gives the outcome of pr-check for the state of the pull
// request on its forge.
func (r *Runner) prCheckState(ctx context.Context, url string) (Result, error) {
	if star, number, ok := r.vcsOf(url); ok {
		res, _, err := star.vcsState(ctx, number)
		return res, err
	}
	out, err := gh(ctx, "pr", "view", url, "--json", "state,mergeCommit")
	if err != nil {
		return Result{}, err
	}
	var v struct {
		State       string `json:"state"`
		MergeCommit *struct {
			Oid string `json:"oid"`
		} `json:"mergeCommit"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return Result{}, fmt.Errorf("gh pr view: %w", err)
	}
	switch v.State {
	case "MERGED":
		res := Result{Outcome: "merged", Outputs: map[string]string{"task.result": "published"}}
		if v.MergeCommit != nil {
			res.Outputs["publish.commit"] = v.MergeCommit.Oid
		}
		return res, nil
	case "CLOSED":
		return Result{Outcome: "closed", Outputs: map[string]string{"task.result": "pr-closed"}}, nil
	}
	return Result{Outcome: "open"}, nil
}

func prTitle(vars map[string]string) string {
	// The escapes make a title longer. A cut after sanitize could break a
	// code span or an escape: a shorter cut of the title is sanitized
	// again.
	t := []rune(strings.TrimSpace(vars["title"]))
	n := min(len(t), 100)
	for len([]rune(sanitize(string(t[:n])))) > 100 {
		n--
	}
	// A title of an image only is empty after sanitize.
	if s := strings.TrimSpace(sanitize(string(t[:n]))); s != "" {
		return s
	}
	return "Change by Magi"
}

func prBody(vars map[string]string, run, commit string) string {
	var b strings.Builder
	switch vars["gate"] {
	case GateCI:
		b.WriteString("A change by a Magi apprentice. It passed the checks of its task. Magi merges it when the checks of this pull request are green. No person reviews it.\n\n")
	case GateReview:
		b.WriteString("A change by a Magi apprentice. It passed the checks of its task. It waits for a review.\n\n" +
			"- To accept it, merge it or approve it. After an approval, Magi merges it when the checks are green.\n" +
			"- To ask for changes, write a review or a comment. Magi sends it to the apprentice and updates this pull request.\n" +
			"- To reject it, close it.\n\n")
	default:
		b.WriteString("A change by a Magi apprentice. A person reviewed it in Magi, it passed the checks, and its release stayed healthy.\n\n")
	}
	// The check step wrote this line (ownCheck); a file path in it can come
	// from the apprentice.
	if v := sanitize(strings.TrimSpace(vars["check.own"])); v != "" {
		fmt.Fprintf(&b, "%s\n\n", v)
	}
	if v := sanitize(strings.TrimSpace(vars["instructions"])); v != "" {
		fmt.Fprintf(&b, "## Instructions\n\n%s\n\n", v)
	}
	if v := sanitize(strings.TrimSpace(vars["apprentice.summary"])); v != "" {
		fmt.Fprintf(&b, "## Summary of the apprentice\n\n%s\n\n", v)
	}
	if v := sanitize(strings.TrimSpace(vars["gate.findings"])); v != "" && vars["gate"] != GateTask && vars["gate"] != "" {
		fmt.Fprintf(&b, "## Checker\n\n%s\n\n", v)
	}
	fmt.Fprintf(&b, "Magi task: `%s`. Commit: `%.12s`.\n", run, commit)
	return b.String()
}

// zwsp, a zero-width space after "@", breaks a mention: the forge does
// not notify the name after it.
const zwsp = "\u200b"

var (
	// fenceOpen is the first line of a code fence at the start of a line.
	// The info string of a backtick fence has no backtick.
	fenceOpen = regexp.MustCompile("^(?:(`{3,})[^`]*|(~{3,}).*)$")
	// mdImage is an inline image or a reference image.
	mdImage = regexp.MustCompile(`^!\[[^\]]*\](?:\([^)]*\)|\[[^\]]*\])`)
	imgTag  = regexp.MustCompile(`(?i)^<img\b[^>]*>`)
	// mdLink is an inline link whose address has no character that can
	// end it early or start a different construct. The title goes away.
	mdLink  = regexp.MustCompile("^\\[([^\\]]*)\\]\\(([^\\s()<>\\[\\]`\\\\]+)(?:\\s+\"[^\"`\\\\]*\")?\\)")
	bareURL = regexp.MustCompile("^https?://[^\\s<>\\[\\]`\\\\]+")
)

// sanitize makes a text of a task safe for the title and the body of a
// pull request. A person, the apprentice, or the checker wrote it, and the
// apprentice can repeat a text of the repository or of a web page. The
// result shows no image (an image can be a tracker), has no HTML, and
// notifies nobody. Code spans and code fences stay as they are. A link
// stays, and its text shows its full address.
func sanitize(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		// Only a fence at column 0 is surely at the top level: a fence in
		// a list item ends at the first line with less indentation, and
		// its text would be HTML after it.
		if m := fenceOpen.FindStringSubmatch(lines[i]); m != nil {
			marker := m[1] + m[2]
			end := -1
			for j := i + 1; j < len(lines) && end < 0; j++ {
				t := strings.TrimLeft(lines[j], " ")
				rest := strings.TrimLeft(t, marker[:1])
				if len(lines[j])-len(t) <= 3 && len(t)-len(rest) >= len(marker) && strings.TrimRight(rest, " \t") == "" {
					end = j
				}
			}
			if end >= 0 {
				out = append(out, lines[i:end+1]...)
				i = end
				continue
			}
			// A fence with no end would make the next parts of the body
			// code: the backslash stops it.
			lines[i] = `\` + lines[i]
		}
		out = append(out, sanitizeLine(lines[i]))
	}
	return strings.Join(out, "\n")
}

// sanitizeLine sanitizes one line out of a code fence. A code span ends
// on its line here: a span over lines can end at a block that Markdown
// starts on the next line. A "[" that starts no link that this function
// knows is escaped: then Markdown makes no link, reference, or definition
// that it did not check. A ">" stays: it starts no tag alone, and a quote
// needs it.
func sanitizeLine(s string) string {
	var b strings.Builder
	prev := ' '
	for i := 0; i < len(s); {
		rest, n := s[i:], 0
		switch c := s[i]; {
		case c == '\\' && i+1 < len(s) && strings.IndexByte("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", s[i+1]) >= 0:
			n = 2
			b.WriteString(rest[:n])
			if s[i+1] == '@' && mentionName(rest[n:]) {
				b.WriteString(zwsp)
			}
		case c == '`':
			run := len(rest) - len(strings.TrimLeft(rest, "`"))
			n = run
			if end := closingRun(rest[run:], run); end >= 0 {
				n = run + end + run
			}
			b.WriteString(rest[:n])
		case c == '!' && mdImage.MatchString(rest):
			n = len(mdImage.FindString(rest))
		case c == '<' && imgTag.MatchString(rest):
			n = len(imgTag.FindString(rest))
		case c == '[':
			if m := mdLink.FindStringSubmatch(rest); m != nil {
				n = len(m[0])
				fmt.Fprintf(&b, "[%s (%s)](%s)", sanitizeLine(m[1]), m[2], m[2])
			} else {
				n = 1
				b.WriteString(`\[`)
			}
		case c == 'h' && strings.ContainsRune(" \t*_~(", prev) && bareURL.MatchString(rest):
			n = len(bareURL.FindString(rest))
			b.WriteString(rest[:n])
		case c == '&':
			n = 1
			b.WriteString("&amp;")
		case c == '<':
			n = 1
			b.WriteString("&lt;")
		case c == '@':
			n = 1
			b.WriteByte('@')
			if !unicode.IsLetter(prev) && !unicode.IsDigit(prev) && prev != '_' && mentionName(rest[n:]) {
				b.WriteString(zwsp)
			}
		default:
			_, n = utf8.DecodeRuneInString(rest)
			b.WriteString(rest[:n])
		}
		prev, _ = utf8.DecodeLastRuneInString(rest[:n])
		i += n
	}
	return b.String()
}

// closingRun gives the index in s of the first run of exactly n
// backticks, or -1.
func closingRun(s string, n int) int {
	for j := 0; j < len(s); {
		if s[j] != '`' {
			j++
			continue
		}
		k := j
		for k < len(s) && s[k] == '`' {
			k++
		}
		if k-j == n {
			return j
		}
		j = k
	}
	return -1
}

// mentionName tells if s starts with a name that an "@" before it would
// mention: an account, or an organization and a team.
func mentionName(s string) bool {
	return s != "" && (s[0] >= 'a' && s[0] <= 'z' || s[0] >= 'A' && s[0] <= 'Z' || s[0] >= '0' && s[0] <= '9')
}
