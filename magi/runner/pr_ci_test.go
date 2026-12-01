package runner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
)

const headSha = "0123456789abcdef0123456789abcdef01234567"

// fakeGitHub answers the requests of githubCall for one pull request.
type fakeGitHub struct {
	pull     string            // the answer for the pull request
	statuses string            // the statuses array of the head commit
	runs     []string          // the check runs of the head commit, as JSON objects
	merge    map[string]string // merge method -> answer
	asked    []string
}

func (g *fakeGitHub) install(t *testing.T) {
	t.Helper()
	old := githubCall
	t.Cleanup(func() { githubCall = old })
	githubCall = func(_ *Runner, _ context.Context, _ magiapi.RunnerAssignment, method, path, body string) (ghAnswer, error) {
		g.asked = append(g.asked, method+" "+path)
		answer := func(s string) (ghAnswer, error) { return ghAnswer{Body: []byte(s), Text: s}, nil }
		switch {
		case method == "GET" && path == "repos/o/r/pulls/7":
			return answer(g.pull)
		case method == "GET" && strings.HasPrefix(path, "repos/o/r/commits/"+headSha+"/status"):
			return answer(`{"state":"x","statuses":` + g.statuses + `}`)
		case method == "GET" && strings.HasPrefix(path, "repos/o/r/commits/"+headSha+"/check-runs"):
			var page int
			fmt.Sscanf(path[strings.Index(path, "&page=")+6:], "%d", &page)
			from, to := min((page-1)*25, len(g.runs)), min(page*25, len(g.runs))
			return answer(fmt.Sprintf(`{"total_count":%d,"check_runs":[%s]}`, len(g.runs), strings.Join(g.runs[from:to], ",")))
		case method == "PUT" && path == "repos/o/r/pulls/7/merge":
			for m, a := range g.merge {
				if strings.Contains(body, `"`+m+`"`) {
					return answer(a)
				}
			}
			return answer(`{"message":"no answer for ` + body + `"}`)
		}
		return ghAnswer{Text: "unexpected " + method + " " + path, Exit: 22}, nil
	}
}

func (g *fakeGitHub) merges() int {
	n := 0
	for _, a := range g.asked {
		if strings.HasPrefix(a, "PUT ") {
			n++
		}
	}
	return n
}

// reportRunner gives a runner that reports to a fake Magi through the real
// HTTP transport. It has no sandbox: the tests replace githubCall and gh.
func reportRunner(t *testing.T, repos map[string]Repo) (*Runner, *fakeMagi) {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	iss := &authn.Issuer{Name: "test", KeyID: "k1", Key: priv}
	fake := &fakeMagi{artifacts: map[string][]byte{}}
	srv := &rpc.Server{Verifier: &authn.Verifier{Issuer: "test", Keys: map[string]ed25519.PublicKey{"k1": pub}}}
	srv.Register("RunnerService", magiapi.RunnerServiceOps(fake))
	ts := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(ts.Close)
	tok, _ := iss.Issue(authn.Principal{Subject: "runner:test", Kind: authn.KindService, Scopes: []string{"magi:runner"}}, time.Hour)
	return &Runner{Cfg: Config{Repos: repos}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Magi: magiapi.NewRunnerClient(rpc.NewClient(ts.URL, rpc.StaticToken(tok)))}, fake
}

func openPull() string { return `{"merged":false,"head":{"sha":"` + headSha + `"}}` }

func mergeRun(t *testing.T, g *fakeGitHub, repo Repo, vars map[string]string) (Result, *fakeMagi) {
	t.Helper()
	g.install(t)
	r, fake := reportRunner(t, map[string]Repo{"r": repo})
	all := map[string]string{"repo": "r", "pr.url": "https://github.com/o/r/pull/7", "environment": "run_1", "workdir": "/work/repo"}
	for k, v := range vars {
		all[k] = v
	}
	res, err := r.prMerge(context.Background(), magiapi.RunnerAssignment{Run: "run_1", Step: "pr-merge", Vars: all}, magiapi.RunnerStep{Run: "run_1", Step: "pr-merge"})
	if err != nil {
		t.Fatal(err)
	}
	return res, fake
}

const merged = `{"merged":true,"sha":"aaaa456789abcdef0123456789abcdef01234567"}`

// Green checks: Magi merges. A repository with no checks is green.
func TestPRMergeWhenTheChecksAreGreen(t *testing.T) {
	for name, g := range map[string]*fakeGitHub{
		"no checks": {pull: openPull(), statuses: `[]`, merge: map[string]string{"merge": merged}},
		"green": {pull: openPull(), statuses: `[{"context":"CI Checks","state":"success","description":"2 workflows passed"}]`,
			runs:  []string{`{"name":"build","status":"completed","conclusion":"success"}`, `{"name":"docs","status":"completed","conclusion":"skipped"}`},
			merge: map[string]string{"merge": `{"message":"Merge commits are not allowed on this repository."}`, "rebase": merged}},
	} {
		res, fake := mergeRun(t, g, Repo{}, nil)
		if res.Outcome != "merged" || res.Outputs["publish.commit"] != "aaaa456789abcdef0123456789abcdef01234567" {
			t.Fatalf("%s: %+v", name, res)
		}
		if !hasNote(fake.posts, "I merged the pull request") {
			t.Fatalf("%s: posts %q", name, fake.posts)
		}
	}
}

// A check that runs: no merge request, the outcome is "pending", and the
// count of the waits grows.
func TestPRMergeWaitsForChecks(t *testing.T) {
	for name, g := range map[string]*fakeGitHub{
		"status":    {pull: openPull(), statuses: `[{"context":"CI Jobs","state":"pending","description":"Workflow running (2/8 done)"},{"context":"CI Checks","state":"success"}]`},
		"check run": {pull: openPull(), statuses: `[]`, runs: []string{`{"name":"build","status":"in_progress","conclusion":null}`}},
	} {
		res, fake := mergeRun(t, g, Repo{}, map[string]string{"pr.ci_waits": "3"})
		if res.Outcome != "pending" || res.Outputs["pr.ci_waits"] != "4" {
			t.Fatalf("%s: %+v", name, res)
		}
		if g.merges() != 0 {
			t.Fatalf("%s: Magi asked for the merge while a check ran: %v", name, g.asked)
		}
		if len(fake.posts) != 0 || !hasNote(fake.notes, "waits for its checks") {
			t.Fatalf("%s: posts %q, notes %q", name, fake.posts, fake.notes)
		}
	}
	// The detail names the check and what it reports.
	g := &fakeGitHub{pull: openPull(), statuses: `[{"context":"CI Jobs","state":"pending","description":"Workflow running (2/8 done)"}]`}
	if res, _ := mergeRun(t, g, Repo{}, nil); res.Outputs["pr.ci"] != "1 not done: CI Jobs (Workflow running (2/8 done))" || res.Outputs["pr.ci_waits"] != "1" {
		t.Fatalf("%+v", res)
	}
}

// A check of the repository's list that did not report is not done: the
// CI did not start yet, or one of two workflows that share a context ended.
func TestPRMergeWaitsForARequiredCheckWithNoReport(t *testing.T) {
	g := &fakeGitHub{pull: openPull(), statuses: `[{"context":"CI Jobs","state":"success","description":"Workflow passed (1 jobs)"}]`}
	res, _ := mergeRun(t, g, Repo{Checks: []string{"CI Checks", "CI Jobs"}}, nil)
	if res.Outcome != "pending" || !strings.Contains(res.Outputs["pr.ci"], "CI Checks (no report)") || g.merges() != 0 {
		t.Fatalf("%+v, asked %v", res, g.asked)
	}
	g = &fakeGitHub{pull: openPull(), statuses: `[{"context":"CI Jobs","state":"success"},{"context":"CI Checks","state":"success"}]`, merge: map[string]string{"merge": merged}}
	if res, _ := mergeRun(t, g, Repo{Checks: []string{"CI Checks", "CI Jobs"}}, nil); res.Outcome != "merged" {
		t.Fatalf("%+v", res)
	}
}

// A failed check: no merge, the person learns which check failed, and the
// count of the waits starts again.
func TestPRMergeWithFailedChecks(t *testing.T) {
	for name, g := range map[string]*fakeGitHub{
		"status":    {pull: openPull(), statuses: `[{"context":"CI Jobs","state":"failure","description":"Workflow failed (test-web)"},{"context":"other","state":"pending"}]`},
		"error":     {pull: openPull(), statuses: `[{"context":"CI Jobs","state":"error","description":"Workflow failed (test-web)"}]`},
		"check run": {pull: openPull(), statuses: `[]`, runs: []string{`{"name":"CI Jobs","status":"completed","conclusion":"timed_out"}`}},
	} {
		res, fake := mergeRun(t, g, Repo{}, map[string]string{"pr.ci_waits": "9"})
		if res.Outcome != "checks-failed" || res.Outputs["pr.ci_waits"] != "0" || g.merges() != 0 {
			t.Fatalf("%s: %+v, asked %v", name, res, g.asked)
		}
		if !hasNote(fake.posts, "its checks failed: CI Jobs (") {
			t.Fatalf("%s: posts %q", name, fake.posts)
		}
	}
}

// The checks do not finish: after the last wait the person gets the pull
// request.
func TestPRMergeStopsTheWaitForChecks(t *testing.T) {
	g := &fakeGitHub{pull: openPull(), statuses: `[{"context":"CI Jobs","state":"pending"}]`}
	res, fake := mergeRun(t, g, Repo{}, map[string]string{"pr.ci_waits": fmt.Sprint(prCIWaits)})
	if res.Outcome != "ci-timeout" || res.Outputs["pr.ci_waits"] != "0" || !hasNote(fake.posts, "did not finish in 60 minutes") {
		t.Fatalf("%+v, posts %q", res, fake.posts)
	}
}

// A person merged the pull request while Magi waited.
func TestPRMergeOfAMergedPullRequest(t *testing.T) {
	g := &fakeGitHub{pull: `{"merged":true,"merge_commit_sha":"bbbb456789abcdef0123456789abcdef01234567","head":{"sha":"` + headSha + `"}}`}
	res, _ := mergeRun(t, g, Repo{}, nil)
	if res.Outcome != "merged" || res.Outputs["publish.commit"] != "bbbb456789abcdef0123456789abcdef01234567" || g.merges() != 0 {
		t.Fatalf("%+v, asked %v", res, g.asked)
	}
}

// Magi cannot read the checks (the token has no permission for them):
// GitHub decides at the merge. Its refusal for a status check is a wait or
// a failed check, and another refusal is a failed merge.
func TestPRMergeWhenGitHubDecides(t *testing.T) {
	for msg, want := range map[string]string{
		`Repository rule violations found\n\nRequired status check \"CI Checks\" is expected.`: "pending",
		`2 of 3 required status checks are in progress.`:                                       "pending",
		`Required status check \"CI Jobs\" is failing.`:                                        "checks-failed",
		`At least 1 approving review is required.`:                                             "fail",
	} {
		g := &fakeGitHub{pull: `{"message":"Resource not accessible by personal access token"}`, merge: map[string]string{"merge": `{"message":"` + msg + `"}`}}
		res, fake := mergeRun(t, g, Repo{}, nil)
		if res.Outcome != want || g.merges() != 1 {
			t.Fatalf("%s: %+v, asked %v", msg, res, g.asked)
		}
		if want == "fail" && !hasNote(fake.posts, "I could not merge the pull request") {
			t.Fatalf("posts %q", fake.posts)
		}
	}
	// The pull request is readable but the checks are not.
	g := &fakeGitHub{pull: openPull(), statuses: `{"message":"Resource not accessible"}`, merge: map[string]string{"merge": merged}}
	g.statuses = `"no array"`
	if res, _ := mergeRun(t, g, Repo{}, nil); res.Outcome != "merged" {
		t.Fatalf("%+v", res)
	}
}

// More check runs than one page: Magi reads each page.
func TestPRCheckRunPages(t *testing.T) {
	g := &fakeGitHub{pull: openPull(), statuses: `[]`, merge: map[string]string{"merge": merged}}
	for i := 0; i < 60; i++ {
		g.runs = append(g.runs, fmt.Sprintf(`{"name":"job %d","status":"completed","conclusion":"success"}`, i))
	}
	g.runs[57] = `{"name":"job 57","status":"queued","conclusion":null}`
	res, _ := mergeRun(t, g, Repo{}, nil)
	if res.Outcome != "pending" || res.Outputs["pr.ci"] != "1 not done: job 57 (queued)" {
		t.Fatalf("%+v, asked %v", res, g.asked)
	}
}

func TestMergeAnswerChecks(t *testing.T) {
	if got := (mergeAnswer{Merged: true, Message: "status check"}).checks(); got != "" {
		t.Fatalf("a merge that passed: %q", got)
	}
}
