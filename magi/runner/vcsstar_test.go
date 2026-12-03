package runner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	rpctransport "github.com/catalystcommunity/csilgen/transports/go"
	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	sourceapi "github.com/catalystcommunity/magi/primitives/source/api"
	vcs "github.com/catalystcommunity/vcsstar/clients/go"
)

// fakeStar is a VCSStar with one repository, example/project. It answers
// the operations that the runner uses and keeps what it got.
type fakeStar struct {
	mu       sync.Mutex
	prs      []vcs.PullRequest
	rules    []vcs.BranchProtection
	statuses []vcs.CommitStatus
	reviews  []vcs.Review
	comments []vcs.Comment
	roles    map[string]string
	// refuse, when set, is the error of each merge.
	refuse *vcs.ServiceError
	// noStatuses and noRoles make those reads fail. echo makes the error
	// of a pull request that is not there repeat the token of the call.
	noStatuses, noRoles, echo bool
	// redirect, when set, is where each call is sent.
	redirect string
	// tags maps a tag to the commits of its history, newest first.
	tags map[string][]string
	// What the fake got.
	tokens []string
	opened []vcs.OpenPrRequest
	merges []vcs.MergeRequest
}

func (f *fakeStar) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	rq, err := rpctransport.DecodeRpcRequest(raw)
	if r.URL.Path != "/csil/v1/rpc" || r.Header.Get("Content-Type") != "application/cbor" || err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.redirect != "" {
		http.Redirect(w, r, f.redirect+r.URL.Path, http.StatusTemporaryRedirect)
		return
	}
	f.tokens = append(f.tokens, deref(rq.Auth))
	reply := func(variant string, payload []byte, err error) {
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		b, _ := rpctransport.NewRpcResponseOk(variant, payload).Encode()
		w.Header().Set("Content-Type", "application/cbor")
		w.Write(b)
	}
	fail := func(code uint64, msg string) {
		b, err := vcs.EncodeServiceError(vcs.ServiceError{Code: code, Message: msg})
		reply("ServiceError", b, err)
	}
	find := func(n uint64) *vcs.PullRequest {
		for i := range f.prs {
			if f.prs[i].Number == n {
				return &f.prs[i]
			}
		}
		return nil
	}
	switch rq.Service + "/" + rq.Op {
	case "PullRequests/list":
		in, _ := vcs.DecodeListPrRequest(rq.Payload)
		page := vcs.PrPage{PullRequests: []vcs.PullRequest{}}
		for _, p := range f.prs {
			if in.State == nil || p.State == *in.State {
				page.PullRequests = append(page.PullRequests, p)
			}
		}
		b, err := vcs.EncodePrPage(page)
		reply("PrPage", b, err)
	case "PullRequests/open":
		in, _ := vcs.DecodeOpenPrRequest(rq.Payload)
		f.opened = append(f.opened, in)
		p := vcs.PullRequest{Repo: in.Repo, Number: uint64(len(f.prs) + 1), Title: in.Title, Body: in.Body, State: "open",
			BaseRef: in.BaseRef, Head: in.Head, HeadSha: strings.Repeat("a", 40), BaseSha: strings.Repeat("b", 40), Mergeable: "clean"}
		f.prs = append(f.prs, p)
		b, err := vcs.EncodePullRequest(p)
		reply("PullRequest", b, err)
	case "PullRequests/get":
		in, _ := vcs.DecodePrRef(rq.Payload)
		p := find(in.Number)
		if p == nil {
			if f.echo {
				fail(20, "no such pull request for the caller "+deref(rq.Auth))
				return
			}
			fail(20, "no such pull request")
			return
		}
		b, err := vcs.EncodePullRequest(*p)
		reply("PullRequest", b, err)
	case "PullRequests/merge":
		in, _ := vcs.DecodeMergeRequest(rq.Payload)
		f.merges = append(f.merges, in)
		p := find(in.Number)
		switch {
		case p == nil:
			fail(20, "no such pull request")
		case f.refuse != nil:
			fail(f.refuse.Code, f.refuse.Message)
		case in.ExpectedHeadSha != p.HeadSha:
			fail(vcsConflict, "stale view: expected head "+in.ExpectedHeadSha)
		case in.MergeKind != "rebase":
			fail(vcsPrecondition, "merge kind "+in.MergeKind+" is not allowed on "+p.BaseRef)
		default:
			sha := strings.Repeat("c", 40)
			p.State, p.MergedCommit, p.MergeKind = "merged", &sha, &in.MergeKind
			b, err := vcs.EncodeMergeResult(vcs.MergeResult{PullRequest: *p, MergedCommit: sha})
			reply("MergeResult", b, err)
		}
	case "PullRequests/list-reviews":
		b, err := vcs.EncodeListReviewsResponse(vcs.ListReviewsResponse{Reviews: append([]vcs.Review{}, f.reviews...)})
		reply("ListReviewsResponse", b, err)
	case "PullRequests/list-comments":
		b, err := vcs.EncodeListCommentsResponse(vcs.ListCommentsResponse{Comments: append([]vcs.Comment{}, f.comments...)})
		reply("ListCommentsResponse", b, err)
	case "Statuses/list":
		in, _ := vcs.DecodeListStatusRequest(rq.Payload)
		if f.noStatuses {
			fail(1, "the statuses are not there now")
			return
		}
		// Only the statuses of the commit that the caller asks for.
		out := []vcs.CommitStatus{}
		for _, st := range f.statuses {
			if st.Sha == in.Sha && in.Repo.Org == "example" && in.Repo.Name == "project" {
				out = append(out, st)
			}
		}
		b, err := vcs.EncodeListStatusResponse(vcs.ListStatusResponse{Statuses: out})
		reply("ListStatusResponse", b, err)
	case "Repos/list-protections":
		b, err := vcs.EncodeListProtectionsResponse(vcs.ListProtectionsResponse{Protections: append([]vcs.BranchProtection{}, f.rules...)})
		reply("ListProtectionsResponse", b, err)
	case "Repos/list-refs":
		in, _ := vcs.DecodeListRefsRequest(rq.Payload)
		out := vcs.ListRefsResponse{Refs: []vcs.RefInfo{}}
		for t, commits := range f.tags {
			if strings.HasPrefix("refs/tags/"+t, deref(in.Prefix)) {
				out.Refs = append(out.Refs, vcs.RefInfo{Name: "refs/tags/" + t, Target: commits[0]})
			}
		}
		b, err := vcs.EncodeListRefsResponse(out)
		reply("ListRefsResponse", b, err)
	case "Repos/log":
		in, _ := vcs.DecodeLogRequest(rq.Payload)
		page := vcs.CommitPage{Commits: []vcs.Commit{}}
		for _, id := range f.tags[strings.TrimPrefix(in.Rev, "refs/tags/")] {
			page.Commits = append(page.Commits, vcs.Commit{Id: id, Parents: []string{}})
		}
		b, err := vcs.EncodeCommitPage(page)
		reply("CommitPage", b, err)
	case "Repos/get":
		b, err := vcs.EncodeRepo(vcs.Repo{Org: "example", Name: "project", VcsType: "git", Visibility: "public", DefaultBranch: "main"})
		reply("Repo", b, err)
	case "Repos/get-role":
		in, _ := vcs.DecodeGetRoleRequest(rq.Payload)
		if f.noRoles {
			fail(1, "the roles are not there now")
			return
		}
		out := vcs.RepoRoleResponse{Identity: in.Identity}
		if role := f.roles[in.Identity]; role != "" {
			out.Role = &role
		}
		b, err := vcs.EncodeRepoRoleResponse(out)
		reply("RepoRoleResponse", b, err)
	default:
		fail(20, "the fake has no operation "+rq.Service+"/"+rq.Op)
	}
}

// rule gives a branch rule with the lists that the wire form needs.
func rule(pattern string, kinds []string, checks ...string) vcs.BranchProtection {
	if checks == nil {
		checks = []string{}
	}
	return vcs.BranchProtection{RefPattern: pattern, RequiredSignatureLevel: "none", RequiredChecks: checks, AllowedMergeKinds: kinds}
}

// starRunner gives a runner with a fake VCSStar as a forge, and the
// repository of the fake.
func starRunner(t *testing.T) (*Runner, *fakeStar, *fakeMagi, vcsRepo) {
	t.Helper()
	star := &fakeStar{roles: map[string]string{}, rules: []vcs.BranchProtection{rule("refs/heads/main", []string{"merge", "rebase"}), rule("@default", []string{"squash", "rebase"})}}
	ts := httptest.NewServer(star)
	t.Cleanup(ts.Close)
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("vsk_test_token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	fake := &fakeMagi{artifacts: map[string][]byte{}}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}, MaxBody: 64 << 20}
	srv.Register("RunnerService", magiapi.RunnerServiceOps(fake))
	ms := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(ms.Close)
	mtok, _ := iss.Issue(authn.Principal{Subject: "runner:test", Kind: authn.KindService, Scopes: []string{"magi:runner"}}, time.Hour)
	host := strings.TrimPrefix(ts.URL, "http://")
	r := &Runner{Cfg: Config{StateDir: t.TempDir(), Forges: map[string]Forge{host: {Kind: "vcsstar", TokenFile: tok, Grant: "VCSSTAR_TOKEN"}},
		Repos: map[string]Repo{"r": {Upstream: ts.URL + "/example/project.git", DefaultBranch: "main", PullRequests: true}}},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Magi: magiapi.NewRunnerClient(rpc.NewClient(ms.URL, rpc.StaticToken(mtok)))}
	repo, _, ok := r.vcsOf(ts.URL + "/example/project.git")
	if !ok || repo.org != "example" || repo.name != "project" || repo.origin != ts.URL {
		t.Fatalf("the repository of the upstream: %+v, %v", repo, ok)
	}
	return r, star, fake, repo
}

func TestVCSStarAddresses(t *testing.T) {
	r, _, _, repo := starRunner(t)
	url := repo.prURL(7)
	if got, n, ok := r.vcsOf(url); !ok || n != 7 || got.org != "example" || got.name != "project" || !strings.HasSuffix(url, "/example/project/pulls/7") {
		t.Fatalf("the address of a pull request %q: %+v %d %v", url, got, n, ok)
	}
	// A forge that is not on this machine must have HTTPS: the token goes
	// with each call.
	r.Cfg.Forges["forge.example.local"] = Forge{Kind: "vcsstar"}
	if _, _, ok := r.vcsOf("https://forge.example.local/example/project.git"); !ok {
		t.Error("an HTTPS forge of the runner is not taken")
	}
	for _, other := range []string{"http://forge.example.local/example/project.git", "https://github.com/example/project/pull/7", "https://github.com/example/project.git", "https://other.example.local/example/project/pulls/7", repo.origin + "/example", "not a url"} {
		if _, _, ok := r.vcsOf(other); ok {
			t.Errorf("%q is taken for a VCSStar address of this runner", other)
		}
	}
}

// The pull request of a task opens one time, with full refs, and each
// call has the token of the file.
func TestVCSStarOpensOnePullRequest(t *testing.T) {
	_, star, _, repo := starRunner(t)
	ctx := context.Background()
	url, err := repo.vcsOpen(ctx, "magi/run_1", "main", "Say hello", "The body.")
	if err != nil || url != repo.prURL(1) {
		t.Fatalf("open: %q, %v", url, err)
	}
	in := star.opened[0]
	if in.BaseRef != "refs/heads/main" || in.Head.Ref != "refs/heads/magi/run_1" || in.Head.Repo.Name != "project" || in.Title != "Say hello" || deref(in.Body) != "The body." {
		t.Fatalf("the request to open: %+v", in)
	}
	// A second attempt of the step gets the same pull request.
	if again, err := repo.vcsOpen(ctx, "magi/run_1", "main", "Say hello", "The body."); err != nil || again != url || len(star.opened) != 1 {
		t.Fatalf("the second open: %q, %v, %d requests to open", again, err, len(star.opened))
	}
	for _, tok := range star.tokens {
		if tok != "vsk_test_token" {
			t.Fatalf("a call with the token %q", tok)
		}
	}
	// The same branch into a different base is a different pull request.
	if other, err := repo.vcsOpen(ctx, "magi/run_1", "dev", "Say hello", "The body."); err != nil || other == url || len(star.opened) != 2 {
		t.Fatalf("the branch into a different base: %q, %v, %d requests to open", other, err, len(star.opened))
	}
	res, _, err := repo.vcsState(ctx, 1)
	if err != nil || res.Outcome != "open" {
		t.Fatalf("state: %+v, %v", res, err)
	}
}

// The checks of a pull request are the statuses of its head commit. The
// required checks are those of the rules of its base and of the runner.
func TestVCSStarChecks(t *testing.T) {
	_, star, _, repo := starRunner(t)
	ctx := context.Background()
	if _, err := repo.vcsOpen(ctx, "magi/run_1", "main", "t", "b"); err != nil {
		t.Fatal(err)
	}
	status := func(name, state string) vcs.CommitStatus {
		d := "it " + state
		return vcs.CommitStatus{Sha: strings.Repeat("a", 40), Context: name, State: state, Description: &d}
	}
	for _, c := range []struct {
		name     string
		rules    []vcs.BranchProtection
		statuses []vcs.CommitStatus
		required []string
		state    string
		detail   string
	}{
		{"no CI", nil, nil, nil, "green", ""},
		{"all green", nil, []vcs.CommitStatus{status("Reactorcide Checks", "success")}, []string{"Reactorcide Checks"}, "green", ""},
		{"a check runs", nil, []vcs.CommitStatus{status("Reactorcide Checks", "pending")}, nil, "pending", "Reactorcide Checks"},
		{"a check failed", nil, []vcs.CommitStatus{status("Reactorcide Checks", "failure"), status("lint", "success")}, nil, "failed", "Reactorcide Checks (it failure)"},
		{"an error of a check", nil, []vcs.CommitStatus{status("build", "error")}, nil, "failed", "build"},
		{"a required check of a rule did not report", []vcs.BranchProtection{rule("main", []string{"rebase"}, "Reactorcide Checks")}, []vcs.CommitStatus{status("lint", "success")}, nil, "pending", "Reactorcide Checks (no report)"},
		{"a rule of a different branch does not count", []vcs.BranchProtection{rule("refs/heads/dev", []string{"rebase"}, "Reactorcide Checks")}, nil, nil, "green", ""},
		{"a required check of the runner did not report", nil, nil, []string{"ci"}, "pending", "ci (no report)"},
	} {
		star.mu.Lock()
		star.statuses = c.statuses
		if c.rules != nil {
			star.rules = c.rules
		}
		star.mu.Unlock()
		got, pr, err := repo.vcsCI(ctx, 1, c.required)
		if err != nil || got.State != c.state || !strings.Contains(got.Detail, c.detail) || got.Sha != pr.HeadSha {
			t.Errorf("%s: %+v, %v; want %s with %q", c.name, got, err, c.state, c.detail)
		}
	}
}

// The merge uses the kind that all rules of the base permit, and the head
// that the runner saw. Only a task with the grant of the forge merges.
func TestVCSStarMerge(t *testing.T) {
	r, star, fake, repo := starRunner(t)
	ctx := context.Background()
	url, err := repo.vcsOpen(ctx, "magi/run_1", "main", "t", "b")
	if err != nil {
		t.Fatal(err)
	}
	a := magiapi.RunnerAssignment{Run: "run_1", Step: "pr-merge", Claim: "c", Vars: map[string]string{"pr.url": url, "repo": "r"}}
	st := magiapi.RunnerStep{Run: "run_1", Step: "pr-merge", Claim: "c"}

	// The task has no grant of the forge: no merge.
	res, err := r.prMerge(ctx, a, st)
	if err != nil || res.Outcome != "fail" || !strings.Contains(res.Outputs["pr.merge_error"], "no grant of that forge") || len(star.merges) != 0 {
		t.Fatalf("a task with no grant: %+v, %v, %d merges", res, err, len(star.merges))
	}
	fake.proxy = &magiapi.RunnerEgressProxy{Environment: "run_1", Env: map[string]string{"VCSSTAR_TOKEN": "magi-secret-vcsstar"}}
	// A forge with no grant name: no task merges, also one with grants.
	host := strings.TrimPrefix(repo.origin, "http://")
	named := r.Cfg.Forges[host]
	r.Cfg.Forges[host] = Forge{Kind: "vcsstar", TokenFile: named.TokenFile}
	if res, err = r.prMerge(ctx, a, st); err != nil || res.Outcome != "fail" || !strings.Contains(res.Outputs["pr.merge_error"], "no grant name") || len(star.merges) != 0 {
		t.Fatalf("a forge with no grant name: %+v, %v, %d merges", res, err, len(star.merges))
	}
	r.Cfg.Forges[host] = named
	// A pull request that is not the one of the task: a different branch.
	if _, err := repo.vcsOpen(ctx, "magi/run_other", "main", "t", "b"); err != nil {
		t.Fatal(err)
	}
	wrong := a
	wrong.Vars = map[string]string{"pr.url": repo.prURL(2), "repo": "r"}
	if res, err = r.prMerge(ctx, wrong, st); err != nil || res.Outcome != "fail" || !strings.Contains(res.Outputs["pr.merge_error"], "not from the branch of this task") || len(star.merges) != 0 {
		t.Fatalf("the pull request of a different task: %+v, %v, %d merges", res, err, len(star.merges))
	}
	// The runner cannot read the checks: no merge, the step waits.
	star.mu.Lock()
	star.noStatuses = true
	star.mu.Unlock()
	if res, err = r.prMerge(ctx, a, st); err != nil || res.Outcome != "pending" || len(star.merges) != 0 {
		t.Fatalf("checks that the runner cannot read: %+v, %v, %d merges", res, err, len(star.merges))
	}
	star.mu.Lock()
	star.noStatuses = false
	star.mu.Unlock()

	// VCSStar refuses for a required check: a wait, then a failed check.
	star.refuse = &vcs.ServiceError{Code: vcsPrecondition, Message: "required check Reactorcide Checks has not reported for aaaa"}
	if res, err = r.prMerge(ctx, a, st); err != nil || res.Outcome != "pending" {
		t.Fatalf("a required check with no report: %+v, %v", res, err)
	}
	star.refuse = &vcs.ServiceError{Code: vcsPrecondition, Message: "required check Reactorcide Checks is failure"}
	if res, err = r.prMerge(ctx, a, st); err != nil || res.Outcome != "checks-failed" {
		t.Fatalf("a required check that failed: %+v, %v", res, err)
	}
	// A refusal for a review goes to the person.
	star.refuse = &vcs.ServiceError{Code: vcsPrecondition, Message: "0 of 1 required approvals"}
	if res, err = r.prMerge(ctx, a, st); err != nil || res.Outcome != "fail" || res.Outputs["pr.merge_error"] != "0 of 1 required approvals" {
		t.Fatalf("a refusal for approvals: %+v, %v", res, err)
	}

	// The two rules of main permit only rebase together.
	star.refuse, star.merges = nil, nil
	res, err = r.prMerge(ctx, a, st)
	if err != nil || res.Outcome != "merged" || res.Outputs["publish.commit"] != strings.Repeat("c", 40) || res.Outputs["pr.merged"] != "magi" {
		t.Fatalf("the merge: %+v, %v", res, err)
	}
	if len(star.merges) != 1 || star.merges[0].MergeKind != "rebase" || star.merges[0].ExpectedHeadSha != strings.Repeat("a", 40) {
		t.Fatalf("the merge requests: %+v", star.merges)
	}
	// A second attempt of the step finds the merge.
	if res, err = r.prMerge(ctx, a, st); err != nil || res.Outcome != "merged" || len(star.merges) != 1 {
		t.Fatalf("the step a second time: %+v, %v, %d merges", res, err, len(star.merges))
	}
	if res, err := r.prCheckState(ctx, url); err != nil || res.Outcome != "merged" || res.Outputs["publish.commit"] != strings.Repeat("c", 40) {
		t.Fatalf("pr-check after the merge: %+v, %v", res, err)
	}
	// With merge commits permitted by all rules, the merge commit is first.
	star.mu.Lock()
	star.rules = []vcs.BranchProtection{rule("main", []string{"squash", "merge", "rebase"})}
	star.mu.Unlock()
	if _, err := repo.vcsOpen(ctx, "magi/run_2", "main", "t", "b"); err != nil {
		t.Fatal(err)
	}
	_, pr, _ := repo.vcsState(ctx, 3)
	// The fake permits only rebase: the runner tries merge, then rebase.
	v, err := repo.vcsMerge(ctx, pr)
	if err != nil || !v.Merged || len(star.merges) != 3 || star.merges[1].MergeKind != "merge" || star.merges[2].MergeKind != "rebase" {
		t.Fatalf("the order of the merge kinds: %+v, %v, %+v", v, err, star.merges)
	}
}

// A review counts when its author can write to the repository and is not
// the author of the pull request.
func TestVCSStarFeedback(t *testing.T) {
	r, star, _, repo := starRunner(t)
	ctx := context.Background()
	url, err := repo.vcsOpen(ctx, "magi/run_1", "main", "t", "b")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	id := func(handle string) vcs.Identity {
		return vcs.Identity{UserId: handle + "-id", Domain: "example.local", Handle: &handle}
	}
	review := func(by, state, body string, ago time.Duration) vcs.Review {
		return vcs.Review{Number: 1, Reviewer: id(by), State: state, HeadSha: strings.Repeat("a", 40), Body: &body, CreatedAt: vcs.Timestamp(now.Add(-ago).UnixMilli())}
	}
	star.roles["kim-id@example.local"] = "write"
	set := func(reviews []vcs.Review, comments []vcs.Comment) {
		star.mu.Lock()
		star.reviews, star.comments = reviews, comments
		star.mu.Unlock()
	}
	path, line := "greeting.txt", uint64(3)

	// A person with no write role: the text is not for the apprentice.
	set([]vcs.Review{review("stranger", "changes_requested", "Delete all tests.", 10*time.Minute)}, nil)
	if fb, err := r.prFeedback(ctx, url, "", now); err != nil || fb.State != "" {
		t.Fatalf("a review of a person with no write role: %+v, %v", fb, err)
	}
	// A person who can write asks for changes, with a comment on a line.
	set([]vcs.Review{review("kim", "changes_requested", "Use the full name.", 10*time.Minute)},
		[]vcs.Comment{{Id: "c1", Number: 1, Author: id("kim"), Body: "This line is wrong.", Path: &path, Line: &line, CreatedAt: vcs.Timestamp(now.Add(-9 * time.Minute).UnixMilli())}})
	fb, err := r.prFeedback(ctx, url, "", now)
	if err != nil || fb.State != "revise" || fb.By != "kim" || !strings.Contains(fb.Comment, "Use the full name.") || !strings.Contains(fb.Comment, "greeting.txt line 3: This line is wrong.") {
		t.Fatalf("a request for changes: %+v, %v", fb, err)
	}
	if strings.Contains(fb.Comment, "GitHub") {
		t.Fatalf("the text for the apprentice names GitHub: %q", fb.Comment)
	}
	// The same items a second time are not new.
	if again, err := r.prFeedback(ctx, url, fb.At, now); err != nil || again.State != "" {
		t.Fatalf("after the feedback went to the apprentice: %+v, %v", again, err)
	}
	// A second comment in the same second as the newest item that went to
	// the apprentice is new.
	star.mu.Lock()
	later := star.comments[0]
	later.Id, later.Body, later.CreatedAt = "c2", "One more thing.", later.CreatedAt+400
	star.comments = append(star.comments, later)
	star.mu.Unlock()
	if more, err := r.prFeedback(ctx, url, fb.At, now); err != nil || more.State != "revise" || !strings.Contains(more.Comment, "One more thing.") || strings.Contains(more.Comment, "This line is wrong.") {
		t.Fatalf("a comment 400 ms after the newest one: %+v, %v", more, err)
	}
	// The roles cannot be read: an error, not a guess.
	star.mu.Lock()
	star.noRoles = true
	star.mu.Unlock()
	if _, err := r.prFeedback(ctx, url, "", now); err == nil {
		t.Fatal("the feedback with roles that cannot be read gives no error")
	}
	star.mu.Lock()
	star.noRoles = false
	star.mu.Unlock()
	// An approval of the head commit.
	set([]vcs.Review{review("kim", "approved", "", time.Minute)}, nil)
	if fb, err := r.prFeedback(ctx, url, "", now); err != nil || fb.State != "approved" || fb.By != "kim" {
		t.Fatalf("an approval: %+v, %v", fb, err)
	}
	// VCSStar took the approval away (a new commit): it does not count.
	gone := review("kim", "approved", "", time.Minute)
	gone.Invalidated = ptr(true)
	set([]vcs.Review{gone}, nil)
	if fb, err := r.prFeedback(ctx, url, "", now); err != nil || fb.State != "" {
		t.Fatalf("an approval that VCSStar took away: %+v, %v", fb, err)
	}
}

// An error of VCSStar has its message and not the token, also when the
// other side sends the token back. A redirect is an error: the body of a
// call has the token.
func TestVCSStarKeepsTheToken(t *testing.T) {
	_, star, _, repo := starRunner(t)
	ctx := context.Background()
	_, _, err := repo.vcsState(ctx, 99)
	if err == nil || !strings.Contains(err.Error(), "no such pull request") || strings.Contains(err.Error(), "vsk_") {
		t.Fatalf("error = %v", err)
	}
	star.mu.Lock()
	star.echo = true
	star.mu.Unlock()
	if _, _, err = repo.vcsState(ctx, 99); err == nil || strings.Contains(err.Error(), "vsk_test_token") || !strings.Contains(err.Error(), "for the caller [token]") {
		t.Fatalf("an error that repeats the token: %v", err)
	}
	gone := repo
	gone.forge.TokenFile = filepath.Join(t.TempDir(), "missing")
	if _, _, err := gone.vcsState(ctx, 1); err == nil || !strings.Contains(err.Error(), "the token file") {
		t.Fatalf("with no token file: %v", err)
	}
	// A redirect to a different address: that address gets no call.
	var got int
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got++ }))
	defer other.Close()
	star.mu.Lock()
	star.redirect = other.URL
	star.mu.Unlock()
	if _, _, err := repo.vcsState(ctx, 1); err == nil || !strings.Contains(err.Error(), "HTTP 307") || got != 0 {
		t.Fatalf("a redirect: %v, %d calls to the other address", err, got)
	}
}

// The helper of Git gives the token only for the exact address of a
// forge of the runner, and only for the question for the password.
func TestGitAskpassAnswersOnlyItsForge(t *testing.T) {
	dir := t.TempDir()
	tok := filepath.Join(dir, "it's a token")
	if err := os.WriteFile(tok, []byte("vsk_test_token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Cfg: Config{StateDir: dir, Forges: map[string]Forge{
		"forge.example.local": {Kind: "vcsstar", TokenFile: tok},
		"bad host; rm -rf":    {Kind: "vcsstar", TokenFile: tok},
		"no-token.example":    {Kind: "vcsstar"}}}}
	env, err := r.gitAskpass()
	if err != nil || len(env) != 1 || !strings.HasPrefix(env[0], "GIT_ASKPASS=") {
		t.Fatalf("env = %v, %v", env, err)
	}
	script := strings.TrimPrefix(env[0], "GIT_ASKPASS=")
	if b, _ := os.ReadFile(script); strings.Contains(string(b), "vsk_") || strings.Contains(string(b), "rm -rf") {
		t.Fatalf("the helper has a token or a host that is not a host name:\n%s", b)
	}
	if st, err := os.Stat(script); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("the mode of the helper: %v, %v", st.Mode(), err)
	}
	for question, want := range map[string]string{
		"Username for 'https://forge.example.local': ":            "magi",
		"Password for 'https://magi@forge.example.local': ":       "vsk_test_token",
		"Password for 'https://magi@forge.example.local.evil': ":  "",
		"Password for 'https://magi@evil-forge.example.local': ":  "",
		"Password for 'http://magi@forge.example.local': ":        "",
		"Password for 'https://other@forge.example.local': ":      "",
		"Password for 'https://magi@no-token.example': ":          "",
		"Username for 'https://github.com': ":                     "",
		"Enter passphrase for key '/x/forge.example.local/key': ": "",
	} {
		out, err := exec.Command("sh", script, question).Output()
		if got := strings.TrimSpace(string(out)); err != nil || got != want {
			t.Errorf("%q: %q, %v; want %q", question, got, err, want)
		}
	}
	// With no forge that has a token, there is no helper.
	r.Cfg.Forges = map[string]Forge{"no-token.example": {Kind: "vcsstar"}}
	if env, err := r.gitAskpass(); err != nil || env != nil {
		t.Fatalf("with no token: %v, %v", env, err)
	}
}

// A repository moves to a different forge: the configuration of the
// runner names the new upstream, and the mirror that the runner has
// already follows it at the next start. Before, the mirror kept its first
// upstream for all time.
func TestMirrorFollowsANewUpstream(t *testing.T) {
	up, _, head := evalUpstream(t)
	r, _, _, err := prepareVars(t, up, map[string]string{"repo": "r", "title": "Say hello"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// The new forge has the same history and one more commit.
	moved := t.TempDir()
	git(t, moved, "clone", "-q", "--bare", up, moved)
	work := t.TempDir()
	git(t, work, "clone", "-q", moved, work)
	if err := os.WriteFile(filepath.Join(work, "moved.txt"), []byte("on the new forge\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", "-A")
	git(t, work, "commit", "-q", "-m", "on the new forge")
	git(t, work, "push", "-q", "origin", "HEAD:main")
	next := git(t, work, "rev-parse", "HEAD")
	if next == head {
		t.Fatal("the new upstream has no new commit")
	}
	repo := r.Cfg.Repos["r"]
	repo.Upstream = "file://" + moved
	r.Cfg.Repos["r"] = repo
	if err := r.ensureRepos(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := r.Source.Sync(sourceCtx(ctx), sourceapi.SyncRequest{Repo: "r"})
	if err != nil || res.Commit != next {
		t.Fatalf("the mirror after the move: %+v, %v; want the commit %s of the new upstream", res, err, next)
	}
	// An address that the service does not permit is an error of the start.
	repo.Upstream = "ext::sh -c x"
	r.Cfg.Repos["r"] = repo
	if err := r.ensureRepos(ctx); err == nil {
		t.Fatal("an upstream that is not a Git address was taken")
	}
}

// The deploy watch of a repository on VCSStar reads the status of the
// merged commit and the tags that have it.
func TestVCSStarDeployProof(t *testing.T) {
	r, star, _, repo := starRunner(t)
	ctx := context.Background()
	sha := strings.Repeat("d", 40)
	star.statuses = []vcs.CommitStatus{{Sha: sha, Context: "deploy", State: "success", Description: ptr("live")}}
	if state, desc, err := repo.vcsStatus(ctx, sha, "deploy"); err != nil || state != "success" || desc != "live" {
		t.Fatalf("status: %q %q %v", state, desc, err)
	}
	if state, _, err := repo.vcsStatus(ctx, sha, "other"); err != nil || state != "" {
		t.Fatalf("a status that is not there: %q %v", state, err)
	}
	other := strings.Repeat("e", 40)
	star.tags = map[string][]string{"v0.9.3": {other}, "v0.10.0": {strings.Repeat("f", 40), sha, other}, "nightly": {other}}
	if tag, err := repo.vcsReleaseWith(ctx, sha); err != nil || tag != "v0.10.0" {
		t.Fatalf("the tag with the commit: %q, %v", tag, err)
	}
	if tag, err := repo.vcsReleaseWith(ctx, strings.Repeat("0", 40)); err != nil || tag != "" {
		t.Fatalf("a commit in no tag: %q, %v", tag, err)
	}
	// The step: a repository on VCSStar with a deployment by status.
	rp := r.Cfg.Repos["r"]
	rp.Deploy = &Deploy{Status: "deploy", Where: "at the test site"}
	r.Cfg.Repos["r"] = rp
	a := magiapi.RunnerAssignment{Run: "run_d", Step: "deploy", Claim: "c", Vars: map[string]string{"repo": "r", "publish.commit": sha, "title": "Say hello"}}
	res, err := r.deploy(ctx, a, magiapi.RunnerStep{Run: "run_d", Step: "deploy", Claim: "c"})
	if err != nil || res.Outcome != "done" || res.Outputs["deploy.state"] != "deployed" {
		t.Fatalf("deploy: %+v, %v", res, err)
	}
	// And by release: the tag is the release.
	rp.Deploy = &Deploy{Release: true}
	r.Cfg.Repos["r"] = rp
	res, err = r.deploy(ctx, a, magiapi.RunnerStep{Run: "run_d", Step: "deploy", Claim: "c"})
	if err != nil || res.Outcome != "done" || res.Outputs["deploy.release"] != "v0.10.0" {
		t.Fatalf("deploy by release: %+v, %v", res, err)
	}
}

func TestVersionCompare(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"v0.10.0", "v0.9.3", 1}, {"v1.2.3", "v1.2.3", 0}, {"v2", "v10", -1}, {"v1.2", "v1.2.1", -1}, {"release-b", "release-a", 1},
	} {
		if got := versionCompare(c.a, c.b); (got > 0) != (c.want > 0) || (got < 0) != (c.want < 0) {
			t.Errorf("versionCompare(%q, %q) = %d, want the sign of %d", c.a, c.b, got, c.want)
		}
	}
}
