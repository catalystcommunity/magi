package runner

import (
	"context"
	"fmt"
	"strings"
	"testing"

	magiapi "github.com/catalystcommunity/magi/magi/api"
)

const mergedSha = "aaaa456789abcdef0123456789abcdef01234567"

// fakeReleases answers the gh calls of the deploy step.
type fakeReleases struct {
	status   string            // the statuses array of the merged commit
	releases string            // the releases array
	compare  map[string]string // tag -> status of the comparison
	asked    []string
}

func deployRun(t *testing.T, g *fakeReleases, repo Repo, vars map[string]string) (Result, *fakeMagi) {
	t.Helper()
	old := gh
	t.Cleanup(func() { gh = old })
	gh = func(_ context.Context, args ...string) ([]byte, error) {
		g.asked = append(g.asked, strings.Join(args, " "))
		path := args[1]
		switch {
		case strings.HasPrefix(path, "repos/o/r/commits/"+mergedSha+"/status"):
			return []byte(`{"statuses":` + g.status + `}`), nil
		case strings.HasPrefix(path, "repos/o/r/releases"):
			return []byte(g.releases), nil
		case strings.HasPrefix(path, "repos/o/r/compare/"+mergedSha+"..."):
			if s, ok := g.compare[strings.TrimPrefix(path, "repos/o/r/compare/"+mergedSha+"...")]; ok {
				return []byte(s + "\n"), nil
			}
			return nil, fmt.Errorf("gh api: Not Found")
		}
		return nil, fmt.Errorf("unexpected gh %v", args)
	}
	repo.Upstream = "git@github.com:o/r.git"
	r, fake := reportRunner(t, map[string]Repo{"r": repo})
	all := map[string]string{"repo": "r", "title": "fix: no gaps", "publish.commit": mergedSha}
	for k, v := range vars {
		all[k] = v
	}
	res, err := r.deploy(context.Background(), magiapi.RunnerAssignment{Run: "run_1", Step: "deploy", Vars: all}, magiapi.RunnerStep{Run: "run_1", Step: "deploy"})
	if err != nil {
		t.Fatal(err)
	}
	return res, fake
}

// A repository with no deployment, or a task with no merged commit: the
// step does nothing and asks GitHub nothing.
func TestDeploySkips(t *testing.T) {
	g := &fakeReleases{}
	if res, _ := deployRun(t, g, Repo{}, nil); res.Outcome != "skipped" || len(g.asked) != 0 {
		t.Fatalf("%+v, asked %v", res, g.asked)
	}
	if res, _ := deployRun(t, g, Repo{Deploy: &Deploy{Release: true}}, map[string]string{"publish.commit": ""}); res.Outcome != "skipped" || len(g.asked) != 0 {
		t.Fatalf("%+v, asked %v", res, g.asked)
	}
}

// The release that has the merged commit is the proof of the deployment.
// A release from before the merge, and a draft, are not.
func TestDeployByRelease(t *testing.T) {
	d := &Deploy{Release: true, Status: "CI Jobs", Where: "https://app.example.local"}
	g := &fakeReleases{status: `[{"context":"CI Jobs","state":"pending","description":"Workflow running (1/3 done)"}]`,
		releases: `[{"tag_name":"v9.9.9","draft":true},{"tag_name":"v0.4.1","draft":false}]`,
		compare:  map[string]string{"v0.4.1": "behind", "v9.9.9": "ahead"}}
	res, fake := deployRun(t, g, Repo{Deploy: d}, map[string]string{"deploy.waits": "2"})
	if res.Outcome != "pending" || res.Outputs["deploy.waits"] != "3" || len(fake.posts) != 0 {
		t.Fatalf("%+v, posts %q", res, fake.posts)
	}
	for _, tag := range map[string]string{"the commit": "identical", "a later commit": "ahead"} {
		g = &fakeReleases{status: `[]`, releases: `[{"tag_name":"v0.4.2","draft":false},{"tag_name":"v0.4.1","draft":false}]`,
			compare: map[string]string{"v0.4.2": tag, "v0.4.1": "behind"}}
		res, fake = deployRun(t, g, Repo{Deploy: d}, nil)
		if res.Outcome != "done" || res.Outputs["deploy.release"] != "v0.4.2" || res.Outputs["deploy.state"] != "deployed" {
			t.Fatalf("%s: %+v", tag, res)
		}
		if !hasNote(fake.posts, `The change "fix: no gaps" is deployed at https://app.example.local: it is in the release v0.4.2.`) {
			t.Fatalf("posts %q", fake.posts)
		}
	}
}

// The status of the deployment failed: the person learns it, and Magi
// does not wait for a release.
func TestDeployFailed(t *testing.T) {
	g := &fakeReleases{status: `[{"context":"CI Jobs","state":"failure","description":"Workflow failed (deploy)"}]`, releases: `[]`}
	res, fake := deployRun(t, g, Repo{Deploy: &Deploy{Release: true, Status: "CI Jobs"}}, nil)
	if res.Outcome != "failed" || !hasNote(fake.posts, `its deployment failed: CI Jobs reports "Workflow failed (deploy)"`) {
		t.Fatalf("%+v, posts %q", res, fake.posts)
	}
	for _, a := range g.asked {
		if strings.Contains(a, "releases") {
			t.Fatalf("asked for the releases after a failure: %v", g.asked)
		}
	}
}

// Without Release, the success of the status is the deployment.
func TestDeployByStatus(t *testing.T) {
	d := &Deploy{Status: "deploy"}
	g := &fakeReleases{status: `[{"context":"other","state":"success"}]`}
	if res, _ := deployRun(t, g, Repo{Deploy: d}, nil); res.Outcome != "pending" {
		t.Fatalf("%+v", res)
	}
	g = &fakeReleases{status: `[{"context":"deploy","state":"success","description":"rolled out"}]`}
	res, fake := deployRun(t, g, Repo{Deploy: d}, nil)
	if res.Outcome != "done" || !hasNote(fake.posts, `is deployed: deploy reports "rolled out"`) {
		t.Fatalf("%+v, posts %q", res, fake.posts)
	}
}

// No proof in the time of the repository: the person learns that Magi
// did not see the deployment.
func TestDeployTimeLimit(t *testing.T) {
	g := &fakeReleases{releases: `[]`}
	d := &Deploy{Release: true, Minutes: 10}
	if res, _ := deployRun(t, g, Repo{Deploy: d}, map[string]string{"deploy.waits": "4"}); res.Outcome != "pending" {
		t.Fatalf("%+v", res)
	}
	res, fake := deployRun(t, g, Repo{Deploy: d}, map[string]string{"deploy.waits": "5"})
	if res.Outcome != "timeout" || !hasNote(fake.posts, "I did not see its deployment in 10 minutes: no release has the merged commit") {
		t.Fatalf("%+v, posts %q", res, fake.posts)
	}
}
