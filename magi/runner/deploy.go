package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// The deployment of a merged change (Repo.Deploy). Magi does not deploy
// such a repository: its CI does, after the merge. The step deploy looks
// for the proof that the change is deployed on the forge of the
// repository: on GitHub with the gh command of this machine, on VCSStar
// with the token of the forge (a tag is a release there). While there is no proof, the outcome is
// "pending" and the workflow calls the step again after a wait (the step
// deploy-wait).

// deployWaitMinutes is the wait of the step deploy-wait of the workflow.
const deployWaitMinutes = 2

var tagName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/+-]*$`)

func (r *Runner) deploy(ctx context.Context, a magiapi.RunnerAssignment, st magiapi.RunnerStep) (Result, error) {
	repo := r.Cfg.Repos[a.Vars["repo"]]
	d, full, sha := repo.Deploy, githubRepo(repo.Upstream), a.Vars["publish.commit"]
	// The proof of the deployment is on the forge of the repository.
	statusOf := func(ctx context.Context, sha, name string) (string, string, error) {
		return commitStatus(ctx, full, sha, name)
	}
	releaseOf := func(ctx context.Context, sha string) (string, error) { return releaseWith(ctx, full, sha) }
	if star, _, ok := r.vcsOf(repo.Upstream); ok {
		full, statusOf, releaseOf = star.org+"/"+star.name, star.vcsStatus, star.vcsReleaseWith
	}
	if d == nil || full == "" || !commitSHA.MatchString(sha) || (!d.Release && d.Status == "") {
		return Result{Outcome: "skipped"}, nil
	}
	title, where := strings.TrimSpace(a.Vars["title"]), ""
	if d.Where != "" {
		where = " at " + d.Where
	}
	state, desc := "", ""
	if d.Status != "" {
		var err error
		if state, desc, err = statusOf(ctx, sha, d.Status); err != nil {
			return Result{}, err
		}
	}
	if state == "failure" || state == "error" {
		msg := fmt.Sprintf("The change %q is merged, but its deployment failed: %s reports %q.", title, d.Status, desc)
		r.report(ctx, st, "normal", "Deploy failed", msg)
		return Result{Outcome: "failed", Outputs: map[string]string{"deploy.state": "failed", "deploy.error": desc}}, nil
	}
	if d.Release {
		tag, err := releaseOf(ctx, sha)
		if err != nil {
			return Result{}, err
		}
		if tag != "" {
			r.report(ctx, st, "normal", "Deployed", fmt.Sprintf("The change %q is deployed%s: it is in the release %s.", title, where, tag))
			return Result{Outcome: "done", Outputs: map[string]string{"deploy.release": tag, "deploy.state": "deployed"}}, nil
		}
	} else if state == "success" {
		r.report(ctx, st, "normal", "Deployed", fmt.Sprintf("The change %q is deployed%s: %s reports %q.", title, where, d.Status, desc))
		return Result{Outcome: "done", Outputs: map[string]string{"deploy.state": "deployed"}}, nil
	}
	waits, _ := strconv.Atoi(a.Vars["deploy.waits"])
	minutes := d.Minutes
	if minutes <= 0 {
		minutes = 60
	}
	if waits*deployWaitMinutes >= minutes {
		what := "no release has the merged commit"
		if !d.Release {
			what = fmt.Sprintf("%s did not report a success", d.Status)
		}
		r.report(ctx, st, "normal", "Not deployed", fmt.Sprintf("The change %q is merged, but I did not see its deployment in %d minutes: %s.", title, minutes, what))
		return Result{Outcome: "timeout", Outputs: map[string]string{"deploy.state": "not seen"}}, nil
	}
	r.note(ctx, st, fmt.Sprintf("The change is merged as %.12s. Magi waits for its deployment.", sha))
	return Result{Outcome: "pending", Outputs: map[string]string{"deploy.state": "waiting", "deploy.waits": strconv.Itoa(waits + 1)}}, nil
}

// commitStatus gives the newest state of one status context of a commit
// ("success", "pending", "failure", "error"), or "" when the commit has no
// such status.
func commitStatus(ctx context.Context, full, sha, name string) (state, description string, err error) {
	out, err := gh(ctx, "api", "repos/"+full+"/commits/"+sha+"/status?per_page=100")
	if err != nil {
		return "", "", err
	}
	var v struct {
		Statuses []struct {
			Context     string `json:"context"`
			State       string `json:"state"`
			Description string `json:"description"`
		} `json:"statuses"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return "", "", fmt.Errorf("gh api status: %w", err)
	}
	for _, s := range v.Statuses {
		if s.Context == name {
			return s.State, s.Description, nil
		}
	}
	return "", "", nil
}

// releaseWith gives the tag of a release of the repository that has the
// commit, or "". It looks at the newest releases only: the release of a
// change comes after its merge.
func releaseWith(ctx context.Context, full, sha string) (string, error) {
	out, err := gh(ctx, "api", "repos/"+full+"/releases?per_page=5")
	if err != nil {
		return "", err
	}
	var rels []struct {
		Tag   string `json:"tag_name"`
		Draft bool   `json:"draft"`
	}
	if err := json.Unmarshal(out, &rels); err != nil {
		return "", fmt.Errorf("gh api releases: %w", err)
	}
	for _, rel := range rels {
		if rel.Draft || !tagName.MatchString(rel.Tag) {
			continue
		}
		// The tag has the commit when it is the commit or is ahead of it.
		// A commit that GitHub does not know in this comparison gives an
		// error: the next release can still have it.
		out, err := gh(ctx, "api", "repos/"+full+"/compare/"+sha+"..."+rel.Tag, "--jq", ".status")
		if err != nil {
			continue
		}
		if s := strings.TrimSpace(string(out)); s == "identical" || s == "ahead" {
			return rel.Tag, nil
		}
	}
	return "", nil
}
