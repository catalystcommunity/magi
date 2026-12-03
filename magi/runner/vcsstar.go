package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	rpctransport "github.com/catalystcommunity/csilgen/transports/go"
	vcs "github.com/catalystcommunity/vcsstar/clients/go"
)

// VCSStar is the second forge of a runner, next to GitHub. A repository
// whose upstream is on a host of Config.Forges has its pull requests
// there.
//
// The calls go from the runner to VCSStar, with the token of a file on
// this machine (Forge.TokenFile). They do not go through the sandbox of
// the task: all operations of VCSStar have one address, so the egress
// proxy cannot limit a token to the pull requests of one repository, as
// it does for GitHub by the path. The apprentice thus gets no VCSStar
// credential at all. Who can merge is still a grant of the task: Magi
// names the grant in the egress access of the task (Forge.Grant), and
// the runner merges only for a task that has it.

// Forge is one forge of a runner that is not GitHub.
type Forge struct {
	// Kind is "vcsstar".
	Kind string `json:"kind"`
	// TokenFile has the API token for the calls and for Git over HTTPS.
	TokenFile string `json:"token_file"`
	// Grant is the name of the variable of the egress secret rule that
	// permits a task to merge on this forge (for example VCSSTAR_TOKEN).
	// With no name, no task merges: the token of the runner is for each
	// task, and only the grant says which task may use it for a merge.
	Grant string `json:"grant"`
}

// vcsPR is the address of a pull request in the web pages of VCSStar.
var vcsPR = regexp.MustCompile(`^(https?://[^/]+)/([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)/pulls/(\d+)$`)

// vcsRepo is a repository on a VCSStar instance.
type vcsRepo struct {
	origin, org, name string
	forge             Forge
}

func (v vcsRepo) ref() vcs.RepoRef { return vcs.RepoRef{Org: v.org, Name: v.name} }

func (v vcsRepo) prURL(number uint64) string {
	return fmt.Sprintf("%s/%s/%s/pulls/%d", v.origin, v.org, v.name, number)
}

// vcsOf gives the VCSStar repository of an address: the upstream of a
// repository (https://host/org/name.git) or a pull request. ok is false
// when the host is not a VCSStar forge of this runner.
func (r *Runner) vcsOf(address string) (v vcsRepo, number uint64, ok bool) {
	if m := vcsPR.FindStringSubmatch(address); m != nil {
		number, _ = strconv.ParseUint(m[4], 10, 64)
		address = m[1] + "/" + m[2] + "/" + m[3]
	}
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || !(u.Scheme == "https" || (u.Scheme == "http" && loopback(u.Hostname()))) {
		// The token goes with each call: only HTTPS carries it. A test
		// instance on this machine is the one exception.
		return vcsRepo{}, 0, false
	}
	f, found := r.Cfg.Forges[u.Host]
	if !found || f.Kind != "vcsstar" {
		return vcsRepo{}, 0, false
	}
	parts := strings.Split(strings.Trim(strings.TrimSuffix(u.Path, ".git"), "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return vcsRepo{}, 0, false
	}
	return vcsRepo{origin: u.Scheme + "://" + u.Host, org: parts[0], name: parts[1], forge: f}, number, true
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// vcsTransport carries the calls of the VCSStar client: one POST of a
// CBOR envelope for each call. The token is read from its file for each
// call and goes in the envelope; it is in no log line and in no error.
type vcsTransport struct {
	origin, tokenFile string
	client            *http.Client
}

var _ vcs.Transport = (*vcsTransport)(nil)

// vcsError is an error that VCSStar gave for an operation.
type vcsError struct {
	op      string
	Code    uint64
	Message string
}

func (e *vcsError) Error() string { return fmt.Sprintf("VCSStar %s: %s", e.op, e.Message) }

// The error codes of VCSStar that the runner reads.
const (
	vcsForbidden    = 11
	vcsConflict     = 22
	vcsPrecondition = 23
)

func (t *vcsTransport) CallReply(ctx context.Context, service, op string, req []byte) (vcs.WireReply, error) {
	name := service + "/" + op
	rq := rpctransport.NewRpcRequest(service, op, req)
	token := ""
	if t.tokenFile != "" {
		b, err := os.ReadFile(expandHome(t.tokenFile))
		if err != nil {
			return vcs.WireReply{}, fmt.Errorf("VCSStar %s: the token file: %w", name, err)
		}
		if token = strings.TrimSpace(string(b)); token != "" {
			rq = rq.WithAuth(token)
		}
	}
	// No text of an error has the token, also when the other side sends
	// it back: an error goes to logs and to messages for the person.
	clean := func(text string) string {
		if token == "" {
			return text
		}
		return strings.ReplaceAll(text, token, "[token]")
	}
	fail := func(format string, args ...any) (vcs.WireReply, error) {
		return vcs.WireReply{}, errors.New(clean(fmt.Sprintf("VCSStar %s: ", name) + fmt.Sprintf(format, args...)))
	}
	body, err := rq.Encode()
	if err != nil {
		return fail("%v", err)
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, t.origin+"/csil/v1/rpc", bytes.NewReader(body))
	if err != nil {
		return fail("%v", err)
	}
	hr.Header.Set("Content-Type", "application/cbor")
	hr.Header.Set("Accept", "application/cbor")
	hr.Header.Set("User-Agent", "magi-runner")
	c := t.client
	if c == nil {
		// A redirect would send the body, with the token, to a different
		// address: the answer of a redirect is an error.
		c = &http.Client{Timeout: 60 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	resp, err := c.Do(hr)
	if err != nil {
		return fail("%v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fail("%v", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fail("HTTP %d", resp.StatusCode)
	}
	out, err := rpctransport.DecodeRpcResponse(raw)
	if err != nil {
		return fail("the answer cannot be read: %v", err)
	}
	if !out.Status.IsOk() {
		return fail("transport status %d: %s", out.Status.Code(), deref(out.Error))
	}
	if out.Variant != nil && *out.Variant == "ServiceError" {
		se, err := vcs.DecodeServiceError(out.Payload)
		if err != nil {
			return fail("an error that cannot be read: %v", err)
		}
		return vcs.WireReply{}, &vcsError{op: name, Code: se.Code, Message: clean(se.Message)}
	}
	return vcs.WireReply{Variant: out.Variant, Payload: out.Payload}, nil
}

func (t *vcsTransport) Call(ctx context.Context, service, op string, req []byte) ([]byte, error) {
	reply, err := t.CallReply(ctx, service, op, req)
	return reply.Payload, err
}

func expandHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return home + "/" + rest
		}
	}
	return p
}

func (v vcsRepo) transport() *vcsTransport {
	return &vcsTransport{origin: v.origin, tokenFile: v.forge.TokenFile}
}

func vcsCtx() vcs.Ctx { return vcs.Ctx{RequestId: fmt.Sprintf("magi-%d", time.Now().UnixNano())} }

func branchRef(b string) string {
	if strings.HasPrefix(b, "refs/") {
		return b
	}
	return "refs/heads/" + b
}

// vcsOpen gives the pull request of branch into base: the open one, or a
// new one. An earlier attempt of the step can have opened it already.
func (v vcsRepo) vcsOpen(ctx context.Context, branch, base, title, body string) (string, error) {
	prs := vcs.NewPullRequestsClient(v.transport())
	open := "open"
	page, err := prs.List(ctx, vcs.ListPrRequest{Ctx: vcsCtx(), Repo: v.ref(), State: &open})
	if err != nil {
		return "", err
	}
	for _, p := range page.PullRequests {
		if p.Head.Ref == branchRef(branch) && p.BaseRef == branchRef(base) && p.Head.Repo.Org == v.org && p.Head.Repo.Name == v.name {
			return v.prURL(p.Number), nil
		}
	}
	p, err := prs.Open(ctx, vcs.OpenPrRequest{Ctx: vcsCtx(), Repo: v.ref(), Title: title, Body: &body,
		BaseRef: branchRef(base), Head: vcs.PrHead{Repo: v.ref(), Ref: branchRef(branch)}})
	if err != nil {
		return "", err
	}
	return v.prURL(p.Number), nil
}

// vcsState gives the outcome of pr-check for the state of the pull
// request, as prCheckState does for GitHub.
func (v vcsRepo) vcsState(ctx context.Context, number uint64) (Result, vcs.PullRequest, error) {
	p, err := vcs.NewPullRequestsClient(v.transport()).Get(ctx, vcs.PrRef{Ctx: vcsCtx(), Repo: v.ref(), Number: number})
	if err != nil {
		return Result{}, p, err
	}
	switch p.State {
	case "merged":
		res := Result{Outcome: "merged", Outputs: map[string]string{"task.result": "published"}}
		if p.MergedCommit != nil {
			res.Outputs["publish.commit"] = *p.MergedCommit
		}
		return res, p, nil
	case "closed":
		return Result{Outcome: "closed", Outputs: map[string]string{"task.result": "pr-closed"}}, p, nil
	}
	return Result{Outcome: "open"}, p, nil
}

// who gives the name of an identity for a message: the handle, or the id.
func who(i vcs.Identity) string {
	if h := deref(i.Handle); h != "" {
		return h
	}
	return i.UserId + "@" + i.Domain
}

// vcsTime gives a time of VCSStar (milliseconds) in the form of the
// feedback code.
func vcsTime(t vcs.Timestamp) string {
	return time.UnixMilli(int64(t)).UTC().Format(time.RFC3339Nano)
}

// vcsFeedback reads the reviews and the comments of a pull request and
// gives the feedback for the apprentice, with the rules of feedbackOf. A
// review or a comment counts when its author can write to the repository
// and is not the author of the pull request: a text of a different person
// must not become instructions for the apprentice.
func (v vcsRepo) vcsFeedback(ctx context.Context, number uint64, after string, now time.Time) (feedback, error) {
	tr := v.transport()
	prs := vcs.NewPullRequestsClient(tr)
	ref := vcs.PrRef{Ctx: vcsCtx(), Repo: v.ref(), Number: number}
	p, err := prs.Get(ctx, ref)
	if err != nil {
		return feedback{}, err
	}
	revs, err := prs.ListReviews(ctx, ref)
	if err != nil {
		return feedback{}, err
	}
	coms, err := prs.ListComments(ctx, ref)
	if err != nil {
		return feedback{}, err
	}
	// The role of each author. An error is an error of the read: with a
	// guess, the text of a person who can write is lost, and the time of
	// the newest item moves past it.
	repos := vcs.NewReposClient(tr)
	roles := map[string]string{}
	var authors []vcs.Identity
	for _, rv := range revs.Reviews {
		authors = append(authors, rv.Reviewer)
	}
	for _, c := range coms.Comments {
		authors = append(authors, c.Author)
	}
	for _, i := range authors {
		id := i.UserId + "@" + i.Domain
		if _, ok := roles[id]; ok || id == p.Author.UserId+"@"+p.Author.Domain {
			continue
		}
		got, err := repos.GetRole(ctx, vcs.GetRoleRequest{Ctx: vcsCtx(), Repo: v.ref(), Identity: id})
		if err != nil {
			return feedback{}, err
		}
		roles[id] = deref(got.Role)
	}
	association := func(i vcs.Identity) string {
		switch roles[i.UserId+"@"+i.Domain] {
		case "write", "maintain", "admin", "owner":
			return "COLLABORATOR"
		}
		return "NONE"
	}
	var reviews []prReview
	for i, rv := range revs.Reviews {
		state := map[string]string{"approved": "APPROVED", "changes_requested": "CHANGES_REQUESTED", "comment": "COMMENTED"}[rv.State]
		if deref(rv.Invalidated) {
			// VCSStar took the decision away (a new commit, a new base).
			state = "DISMISSED"
		}
		reviews = append(reviews, prReview{ID: int64(i + 1), User: ghUser{Login: who(rv.Reviewer)}, Association: association(rv.Reviewer),
			State: state, Body: deref(rv.Body), CommitID: rv.HeadSha, SubmittedAt: vcsTime(rv.CreatedAt)})
	}
	var comments []prComment
	for _, c := range coms.Comments {
		body := c.Body
		if path := deref(c.Path); path != "" {
			where := path
			if c.Line != nil && *c.Line > 0 {
				where = fmt.Sprintf("%s line %d", path, *c.Line)
			}
			body = where + ": " + body
		}
		comments = append(comments, prComment{User: ghUser{Login: who(c.Author)}, Association: association(c.Author), Body: body, CreatedAt: vcsTime(c.CreatedAt)})
	}
	return feedbackOf(p.HeadSha, after, now, reviews, nil, comments), nil
}

// rulesFor gives the branch rules of VCSStar that apply to the base of a
// pull request. A rule applies when its pattern is the full ref, the short
// name, or "@default" for the default branch.
func (v vcsRepo) rulesFor(ctx context.Context, tr *vcsTransport, base string) ([]vcs.BranchProtection, error) {
	repos := vcs.NewReposClient(tr)
	req := vcs.GetRepoRequest{Ctx: vcsCtx(), Repo: v.ref()}
	all, err := repos.ListProtections(ctx, req)
	if err != nil {
		return nil, err
	}
	repo, err := repos.Get(ctx, req)
	if err != nil {
		return nil, err
	}
	def := repo.DefaultBranch
	short := strings.TrimPrefix(base, "refs/heads/")
	var out []vcs.BranchProtection
	for _, p := range all.Protections {
		if p.RefPattern == base || p.RefPattern == short || (p.RefPattern == "@default" && short == def) {
			out = append(out, p)
		}
	}
	return out, nil
}

// vcsCI reads the pull request and the statuses of its head commit. The
// required checks are those of the configuration of the runner and those
// of the branch rules of VCSStar.
func (v vcsRepo) vcsCI(ctx context.Context, number uint64, required []string) (ciState, vcs.PullRequest, error) {
	tr := v.transport()
	p, err := vcs.NewPullRequestsClient(tr).Get(ctx, vcs.PrRef{Ctx: vcsCtx(), Repo: v.ref(), Number: number})
	if err != nil {
		return ciState{}, p, err
	}
	if p.State == "merged" {
		return ciState{State: "merged", Sha: deref(p.MergedCommit)}, p, nil
	}
	rules, err := v.rulesFor(ctx, tr, p.BaseRef)
	if err != nil {
		return ciState{State: "unknown", Detail: tail(err.Error(), 300)}, p, nil
	}
	required = slices.Clone(required)
	for _, rule := range rules {
		for _, c := range rule.RequiredChecks {
			if !slices.Contains(required, c) {
				required = append(required, c)
			}
		}
	}
	st, err := vcs.NewStatusesClient(tr).List(ctx, vcs.ListStatusRequest{Ctx: vcsCtx(), Repo: v.ref(), Sha: p.HeadSha})
	if err != nil {
		return ciState{State: "unknown", Detail: tail(err.Error(), 300)}, p, nil
	}
	var checks []ciCheck
	for _, s := range st.Statuses {
		c := ciCheck{Name: s.Context, State: "failed", Detail: deref(s.Description)}
		switch s.State {
		case "success":
			c.State, c.Detail = "success", ""
		case "pending":
			c.State = "pending"
		}
		checks = append(checks, c)
	}
	out := ciOf(checks, required)
	out.Sha = p.HeadSha
	return out, p, nil
}

// mergeOrder is the order in which the runner tries the merge kinds that
// the rules of a branch permit. The merge commit is first: it keeps the
// commits of the task as they are.
var mergeOrder = []string{"merge", "rebase", "squash"}

// vcsMerge merges the pull request with the first merge kind that the
// branch rules permit. VCSStar checks the rules itself at the merge; a
// refusal for a check is a wait or a failed check, as for GitHub.
func (v vcsRepo) vcsMerge(ctx context.Context, p vcs.PullRequest) (mergeAnswer, error) {
	tr := v.transport()
	rules, err := v.rulesFor(ctx, tr, p.BaseRef)
	if err != nil {
		return mergeAnswer{}, err
	}
	kinds := mergeOrder
	for _, rule := range rules {
		kinds = slices.DeleteFunc(slices.Clone(kinds), func(k string) bool { return !slices.Contains(rule.AllowedMergeKinds, k) })
	}
	if len(kinds) == 0 {
		return mergeAnswer{Message: "the rules of the branch permit no merge kind"}, nil
	}
	prs := vcs.NewPullRequestsClient(tr)
	var last *vcsError
	for _, kind := range kinds {
		res, err := prs.Merge(ctx, vcs.MergeRequest{Ctx: vcsCtx(), Repo: v.ref(), Number: p.Number, ExpectedHeadSha: p.HeadSha, MergeKind: kind})
		if err == nil {
			return mergeAnswer{Merged: true, Sha: res.MergedCommit}, nil
		}
		var ve *vcsError
		if !errors.As(err, &ve) {
			return mergeAnswer{}, err
		}
		last = ve
		if !(ve.Code == vcsPrecondition && strings.Contains(ve.Message, "merge kind")) {
			break
		}
	}
	return mergeAnswer{Message: last.Message, vcs: true}, nil
}

// vcsChecks tells if VCSStar refused a merge for a required check:
// "pending" ("required check X is pending", "... has not reported for
// <commit>"), "failed" ("required check X is failure"), or "".
func vcsChecks(message string) string {
	msg := strings.ToLower(message)
	switch {
	case !strings.Contains(msg, "required check"):
		return ""
	case strings.Contains(msg, " is failure"), strings.Contains(msg, " is error"), strings.Contains(msg, "no trusted result"):
		return "failed"
	}
	return "pending"
}

// gitAskpass writes the helper that gives Git the token of a forge of
// this runner for a fetch or a push over HTTPS, and gives the variables
// for the Git commands. The helper has the path of each token file and
// not a token. It answers only the two questions of Git for the exact
// HTTPS address of a forge; each other host gets nothing from it and
// uses the credentials of the machine as before.
func (r *Runner) gitAskpass() ([]string, error) {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n# Written by the runner at its start. Git calls it with its question.\ncase \"$1\" in\n")
	n := 0
	for _, host := range slices.Sorted(maps.Keys(r.Cfg.Forges)) {
		f := r.Cfg.Forges[host]
		if f.TokenFile == "" || !askpassHost.MatchString(host) {
			continue
		}
		n++
		fmt.Fprintf(&b, "  \"Username for 'https://%[1]s': \") echo magi ;;\n  \"Password for 'https://magi@%[1]s': \") cat %[2]s ;;\n", host, shellQuote(expandHome(f.TokenFile)))
	}
	b.WriteString("esac\n")
	if n == 0 {
		return nil, nil
	}
	path := filepath.Join(r.Cfg.StateDir, "git-askpass.sh")
	if err := os.WriteFile(path, []byte(b.String()), 0o700); err != nil {
		return nil, err
	}
	return []string{"GIT_ASKPASS=" + path}, nil
}

// askpassHost is a host name that is safe in a shell pattern.
var askpassHost = regexp.MustCompile(`^[A-Za-z0-9.-]+(:[0-9]+)?$`)

// vcsStatus gives the state and the description of the status context
// name of a commit on VCSStar, or "" when the commit has no such status.
// The states are the states of GitHub: success, pending, failure, error.
func (v vcsRepo) vcsStatus(ctx context.Context, sha, name string) (state, description string, err error) {
	st, err := vcs.NewStatusesClient(v.transport()).List(ctx, vcs.ListStatusRequest{Ctx: vcsCtx(), Repo: v.ref(), Sha: sha})
	if err != nil {
		return "", "", err
	}
	for _, s := range st.Statuses {
		if s.Context == name {
			return s.State, deref(s.Description), nil
		}
	}
	return "", "", nil
}

// vcsTagsLooked is how many tags vcsReleaseWith reads, and vcsLogDepth
// how many commits of each: a release of a change comes soon after it.
const (
	vcsTagsLooked = 10
	vcsLogDepth   = 200
)

// vcsReleaseWith gives a tag of the repository whose history has the
// commit sha, or "". VCSStar has no releases apart from tags: a tag is the
// release. It reads the tags with the highest names (versions) first.
func (v vcsRepo) vcsReleaseWith(ctx context.Context, sha string) (string, error) {
	repos := vcs.NewReposClient(v.transport())
	prefix := "refs/tags/"
	refs, err := repos.ListRefs(ctx, vcs.ListRefsRequest{Ctx: vcsCtx(), Repo: v.ref(), Prefix: &prefix})
	if err != nil {
		return "", err
	}
	var tags []string
	for _, r := range refs.Refs {
		if t, ok := strings.CutPrefix(r.Name, prefix); ok && tagName.MatchString(t) {
			tags = append(tags, t)
		}
	}
	slices.SortFunc(tags, func(a, b string) int { return versionCompare(b, a) })
	limit := uint64(vcsLogDepth)
	for i, t := range tags {
		if i == vcsTagsLooked {
			break
		}
		page, err := repos.Log(ctx, vcs.LogRequest{Ctx: vcsCtx(), Repo: v.ref(), Rev: prefix + t, Page: &vcs.Page{Limit: &limit}})
		if err != nil {
			continue
		}
		for _, c := range page.Commits {
			if c.Id == sha {
				return t, nil
			}
		}
	}
	return "", nil
}

// versionCompare compares two tag names as versions: the runs of digits as
// numbers, so that v0.10.0 is after v0.9.3.
func versionCompare(a, b string) int {
	for a != "" && b != "" {
		da, db := leadingDigits(a), leadingDigits(b)
		if da != "" && db != "" {
			na, _ := strconv.ParseUint(da, 10, 64)
			nb, _ := strconv.ParseUint(db, 10, 64)
			if na != nb {
				if na < nb {
					return -1
				}
				return 1
			}
			a, b = a[len(da):], b[len(db):]
			continue
		}
		if a[0] != b[0] {
			if a[0] < b[0] {
				return -1
			}
			return 1
		}
		a, b = a[1:], b[1:]
	}
	return len(a) - len(b)
}

func leadingDigits(s string) string {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return s[:i]
}
