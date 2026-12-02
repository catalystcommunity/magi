package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// The review of a pull request on GitHub (the gate "review"). pr-check
// reads the reviews and the comments with the gh command of this machine,
// as it reads the state of the pull request.
//
// A person is an owner, a member, or a collaborator of the repository.
// Reviews and comments of other accounts and of bots do not count: any
// account can write on a pull request of a public repository.
//
//   - An approving review of the head commit accepts the change.
//   - A review that asks for changes, a review with comments, or a comment
//     sends the change back to the apprentice. The account that opened the
//     pull request cannot approve it on GitHub, so a comment of its owner
//     is the way to ask for changes, and a merge is the way to accept.

type ghUser struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

// prReview is a review of a pull request (GET pulls/N/reviews).
type prReview struct {
	ID          int64  `json:"id"`
	User        ghUser `json:"user"`
	Body        string `json:"body"`
	State       string `json:"state"`
	SubmittedAt string `json:"submitted_at"`
	CommitID    string `json:"commit_id"`
	Association string `json:"author_association"`
}

// prComment is a comment on a pull request (GET issues/N/comments), or a
// comment on a line of its diff (GET pulls/N/comments), which belongs to
// a review.
type prComment struct {
	User        ghUser `json:"user"`
	Body        string `json:"body"`
	CreatedAt   string `json:"created_at"`
	Association string `json:"author_association"`
	Path        string `json:"path"`
	Line        int    `json:"line"`
	ReviewID    int64  `json:"pull_request_review_id"`
}

// feedback is what the people said on a pull request. State is "approved",
// "revise", or "" (nothing new). By names who said it. Comment is the text
// for the apprentice, and At the time of the newest item in it.
type feedback struct{ State, By, Comment, At string }

// feedbackQuiet is how long Magi waits after the newest comment: a person
// often writes more than one.
const feedbackQuiet = 90 * time.Second

// feedbackMax limits the text that goes to the apprentice.
const feedbackMax = 8000

func isPerson(u ghUser, association string) bool {
	switch association {
	case "OWNER", "MEMBER", "COLLABORATOR":
		return u.Type != "Bot" && !strings.HasSuffix(u.Login, "[bot]")
	}
	return false
}

func ghTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// feedbackOf gives the feedback on a pull request with the head commit
// head. after is the time of the newest item that went to the apprentice
// already ("" for none).
func feedbackOf(head, after string, now time.Time, reviews []prReview, inline, comments []prComment) feedback {
	since := ghTime(after)
	lines := map[int64][]prComment{}
	for _, c := range inline {
		lines[c.ReviewID] = append(lines[c.ReviewID], c)
	}
	type item struct {
		at   time.Time
		by   string
		text string
	}
	var asks []item
	// The newest decision of each person: an approval or a request for
	// changes, with its commit and its time.
	type decision struct {
		state, commit string
		at            time.Time
	}
	decided := map[string]decision{}
	for _, rv := range reviews {
		if !isPerson(rv.User, rv.Association) {
			continue
		}
		at := ghTime(rv.SubmittedAt)
		switch rv.State {
		case "APPROVED", "CHANGES_REQUESTED":
			if d, ok := decided[rv.User.Login]; !ok || !at.Before(d.at) {
				decided[rv.User.Login] = decision{rv.State, rv.CommitID, at}
			}
		case "DISMISSED":
			delete(decided, rv.User.Login)
		}
		if rv.State == "APPROVED" || rv.State == "PENDING" || !at.After(since) {
			continue
		}
		var b strings.Builder
		if body := strings.TrimSpace(rv.Body); body != "" {
			b.WriteString(body + "\n")
		}
		for _, c := range lines[rv.ID] {
			where := c.Path
			if c.Line > 0 {
				where = fmt.Sprintf("%s line %d", c.Path, c.Line)
			}
			fmt.Fprintf(&b, "- %s: %s\n", where, strings.TrimSpace(c.Body))
		}
		if b.Len() == 0 && rv.State != "CHANGES_REQUESTED" {
			continue
		}
		kind := "Review"
		if rv.State == "CHANGES_REQUESTED" {
			kind = "Review that asks for changes"
		}
		asks = append(asks, item{at, rv.User.Login, fmt.Sprintf("%s by %s:\n%s", kind, rv.User.Login, b.String())})
	}
	for _, c := range comments {
		at := ghTime(c.CreatedAt)
		if !isPerson(c.User, c.Association) || !at.After(since) || strings.TrimSpace(c.Body) == "" {
			continue
		}
		asks = append(asks, item{at, c.User.Login, fmt.Sprintf("Comment by %s:\n%s\n", c.User.Login, strings.TrimSpace(c.Body))})
	}
	var approvedAt time.Time
	approver := ""
	for who, d := range decided {
		if d.commit != head {
			// A decision on an older commit says nothing about this one.
			continue
		}
		if d.state == "CHANGES_REQUESTED" {
			approver = ""
			approvedAt = time.Time{}
			break
		}
		if d.at.After(approvedAt) {
			approver, approvedAt = who, d.at
		}
	}
	var newest time.Time
	for _, a := range asks {
		if a.at.After(newest) {
			newest = a.at
		}
	}
	if approver != "" && !newest.After(approvedAt) {
		return feedback{State: "approved", By: approver}
	}
	if len(asks) == 0 || now.Sub(newest) < feedbackQuiet {
		return feedback{}
	}
	var b strings.Builder
	by := []string{}
	for _, a := range asks {
		b.WriteString(a.text + "\n")
		if !strings.Contains(" "+strings.Join(by, " ")+" ", " "+a.by+" ") {
			by = append(by, a.by)
		}
	}
	return feedback{State: "revise", By: strings.Join(by, ", "),
		Comment: "The review of the pull request asks for these changes. Do each one.\n\n" + cut(strings.TrimSpace(b.String()), feedbackMax),
		At:      newest.UTC().Format(time.RFC3339Nano)}
}

// ghList reads all pages of a list of the GitHub API with the gh command
// of this machine. gh prints one JSON array for each page.
func ghList[T any](ctx context.Context, path string) ([]T, error) {
	out, err := gh(ctx, "api", "--paginate", path)
	if err != nil {
		return nil, err
	}
	var all []T
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var page []T
		if err := dec.Decode(&page); err == io.EOF {
			return all, nil
		} else if err != nil {
			return nil, fmt.Errorf("gh api %s: %w", path, err)
		}
		all = append(all, page...)
	}
}

// prFeedback reads the reviews and the comments of the pull request.
func (r *Runner) prFeedback(ctx context.Context, url, after string, now time.Time) (feedback, error) {
	if star, number, ok := r.vcsOf(url); ok {
		return star.vcsFeedback(ctx, number, after, now)
	}
	m := prURL.FindStringSubmatch(url)
	if m == nil {
		return feedback{}, fmt.Errorf("the task has no GitHub pull request URL")
	}
	base := fmt.Sprintf("repos/%s/%s/", m[1], m[2])
	out, err := gh(ctx, "api", base+"pulls/"+m[3])
	if err != nil {
		return feedback{}, err
	}
	var pr struct {
		Head struct {
			Sha string `json:"sha"`
		} `json:"head"`
	}
	if err := json.Unmarshal(out, &pr); err != nil || !commitSHA.MatchString(pr.Head.Sha) {
		return feedback{}, fmt.Errorf("gh api %spulls/%s: no head commit", base, m[3])
	}
	reviews, err := ghList[prReview](ctx, base+"pulls/"+m[3]+"/reviews?per_page=100")
	if err != nil {
		return feedback{}, err
	}
	inline, err := ghList[prComment](ctx, base+"pulls/"+m[3]+"/comments?per_page=100")
	if err != nil {
		return feedback{}, err
	}
	comments, err := ghList[prComment](ctx, base+"issues/"+m[3]+"/comments?per_page=100")
	if err != nil {
		return feedback{}, err
	}
	return feedbackOf(pr.Head.Sha, after, now, reviews, inline, comments), nil
}
