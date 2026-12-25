package compose

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/catalystcommunity/magi/lib/rpc"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	releaseapi "github.com/catalystcommunity/magi/primitives/release/goapi"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

func TestUndeployedServices(t *testing.T) {
	tests := []struct {
		name  string
		files []string
		want  []string
	}{
		{"primitives/<name>/", []string{"primitives/conversation/server/post.go"}, []string{"conversation"}},
		{"contracts/<name>.csil", []string{"contracts/knowledge.csil"}, []string{"knowledge"}},
		{"contracts/magi.csil", []string{"contracts/magi.csil"}, nil},
		{"primitives/apprentice", []string{"primitives/apprentice/magi_apprentice/loop.py"}, []string{"apprentice"}},
		{"a client of the apprentice", []string{"clients/python/magi_workflow/client.py"}, []string{"apprentice"}},
		{"clients/python/magi_rpc.py", []string{"clients/python/magi_rpc.py"}, []string{"apprentice"}},
		{"the Dockerfile of the apprentice", []string{"primitives/apprentice/Dockerfile"}, []string{"apprentice"}},
		{"the tests of the apprentice", []string{"primitives/apprentice/tests/test_loop.py", "primitives/apprentice/README.md"}, nil},
		{"a name that starts like a client", []string{"clients/python/magi_workflows/x.py", "clients/python/magi_rpc.pyc"}, nil},
		{"primitives/inference", []string{"primitives/inference/server/x.go"}, nil},
		{"clients/python", []string{"clients/python/magi_conversation/client.py"}, nil},
		{"magi/", []string{"magi/compose/release.go"}, nil},
		{"lib/", []string{"lib/rpc/rpc.go"}, []string{"all services"}},
		{"lib/authn-rs", []string{"lib/authn-rs/src/linkchain.rs"}, []string{"egress", "release"}},
		{"lib/authn-rs and lib/", []string{"lib/authn-rs/Cargo.lock", "lib/authn/authn.go"}, []string{"all services", "egress", "release"}},
		{"primitives/egress", []string{"primitives/egress/src/proxy.rs"}, []string{"egress"}},
		{"contracts/<name>.wit", []string{"contracts/egress.wit"}, []string{"egress"}},
		{"two files of one service", []string{"primitives/conversation/server/post.go", "contracts/conversation.csil"}, []string{"conversation"}},
		{"two services, unsorted", []string{"primitives/workflow/a.go", "contracts/conversation.csil", "primitives/workflow/b.go"}, []string{"conversation", "workflow"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := undeployedServices(tt.files)
			if !slices.Equal(got, tt.want) {
				t.Errorf("undeployedServices(%v) = %v, want %v", tt.files, got, tt.want)
			}
		})
	}
}

// stepRelease is a release controller for the release step test.
type stepRelease struct {
	releaseapi.ReleaseService
	releases []releaseapi.Release
}

func (f *stepRelease) Get(_ context.Context, r releaseapi.GetReleaseRequest) (releaseapi.Release, error) {
	for _, rel := range f.releases {
		if rel.Id == r.Id {
			return rel, nil
		}
	}
	return releaseapi.Release{}, rpc.NotFound("release %s not found", r.Id)
}

func (f *stepRelease) List(_ context.Context, r releaseapi.ListReleasesRequest) (releaseapi.ListReleasesResponse, error) {
	return releaseapi.ListReleasesResponse{Releases: f.releases}, nil
}

func (f *stepRelease) Create(_ context.Context, r releaseapi.CreateReleaseRequest) (releaseapi.Release, error) {
	return releaseapi.Release{}, rpc.Unavailable("not used")
}

func (f *stepRelease) Rollback(_ context.Context, r releaseapi.RollbackRequest) (releaseapi.Release, error) {
	return releaseapi.Release{}, rpc.Unavailable("not used")
}

func (f *stepRelease) ListTargets(_ context.Context, r releaseapi.ListTargetsRequest) (releaseapi.ListTargetsResponse, error) {
	return releaseapi.ListTargetsResponse{}, nil
}

func (f *stepRelease) HealthStatus(_ context.Context, r releaseapi.HealthStatusRequest) (releaseapi.HealthStatusResponse, error) {
	return releaseapi.HealthStatusResponse{}, nil
}

func (f *stepRelease) ListIncidents(_ context.Context, r releaseapi.ListIncidentsRequest) (releaseapi.ListIncidentsResponse, error) {
	return releaseapi.ListIncidentsResponse{}, nil
}

func (f *stepRelease) Diagnose(_ context.Context, r releaseapi.DiagnoseRequest) (releaseapi.Diagnosis, error) {
	return releaseapi.Diagnosis{}, nil
}

func (f *stepRelease) RestartWorkload(_ context.Context, r releaseapi.RestartWorkloadRequest) (releaseapi.RestartWorkloadResponse, error) {
	return releaseapi.RestartWorkloadResponse{}, nil
}

// releaseTestEnv builds a system with a turnWorld, eventWorkflow, and a
// stepRelease, and returns the system, the world, and the release controller.
func releaseTestEnv(t *testing.T, rel *stepRelease) (*System, *turnWorld, *stepRelease) {
	t.Helper()
	w := &turnWorld{keys: map[string]string{}, runs: map[string]workflowapi.Run{}}
	w.utts = []conversationapi.Utterance{{Id: "utt_1", Stream: "str_1", Seq: 1, Author: "user:a@example.local", AuthorKind: "human", Modality: "text",
		Text: "A change.", Attachments: []conversationapi.Ref{}}}
	sys, _, _ := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ConversationService": safeOps(conversationapi.ConversationServiceOps(w)),
		"WorkflowService":     safeOps(workflowapi.WorkflowServiceOps(turnWorkflow{w: w})),
		"ReleaseService":      safeOps(releaseapi.ReleaseServiceOps(rel)),
	})
	return sys, w, rel
}

// releaseAssignment builds an assignment for the release step.
func releaseAssignment(runID string, patchFiles string) workflowapi.Assignment {
	return workflowapi.Assignment{
		Run: runID, Step: "release", Attempt: 0, Owner: "user:a@example.local",
		Vars: map[string]string{
			"stream":      "str_1",
			"patch.files": patchFiles,
		},
	}
}

func TestReleaseStepNotifiesUndeployed(t *testing.T) {
	rel := &stepRelease{releases: []releaseapi.Release{
		{Id: "rel_1", Status: "succeeded", Reason: ptr("run:run_r"), Items: []releaseapi.ReleaseItem{}},
	}}
	sys, w, _ := releaseTestEnv(t, rel)
	sys.ReleaseCfg.Registry = "registry.example.local"
	sys.ReleaseCfg.Target = "magi"
	sys.ReleaseCfg.BaseImage = "base:latest"
	sys.ReleaseCfg.Username = "u"
	sys.ReleaseCfg.Password = "p"

	a := releaseAssignment("run_r", `[{"path":"contracts/conversation.csil","additions":3,"deletions":1}]`)
	res, err := sys.release(sys.AsService(context.Background()), a, func(s string) {
		w.mu.Lock()
		w.utts = append(w.utts, conversationapi.Utterance{Text: s})
		w.mu.Unlock()
	})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if res.Outcome != "done" {
		t.Fatalf("outcome = %q, want done", res.Outcome)
	}
	if res.Outputs["task.result"] != "released" {
		t.Fatalf("task.result = %q, want released", res.Outputs["task.result"])
	}
	if res.Outputs["release.id"] != "rel_1" {
		t.Fatalf("release.id = %q, want rel_1", res.Outputs["release.id"])
	}
	if res.Outputs["release.status"] != "succeeded" {
		t.Fatalf("release.status = %q, want succeeded", res.Outputs["release.status"])
	}
	if res.Outputs["release.undeployed"] != "conversation" {
		t.Fatalf("release.undeployed = %q, want conversation", res.Outputs["release.undeployed"])
	}

	// Check the utterance from s.post
	w.mu.Lock()
	utts := make([]conversationapi.Utterance, len(w.utts))
	copy(utts, w.utts)
	w.mu.Unlock()
	found := false
	for _, u := range utts {
		if strings.Contains(u.Text, "This change also changes conversation. The release did not roll it out: deploy conversation to make the change live.") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no post utterance found in:\n%v", utts)
	}

	// Check the note
	foundNote := false
	for _, u := range utts {
		if strings.Contains(u.Text, "conversation") && strings.Contains(u.Text, "Not rolled out") {
			foundNote = true
		}
	}
	if !foundNote {
		t.Fatalf("no note with conversation found in:\n%v", utts)
	}
}

func TestReleaseStepNoNotifyWhenEmpty(t *testing.T) {
	rel := &stepRelease{releases: []releaseapi.Release{
		{Id: "rel_1", Status: "succeeded", Reason: ptr("run:run_r"), Items: []releaseapi.ReleaseItem{}},
	}}
	sys, w, _ := releaseTestEnv(t, rel)
	sys.ReleaseCfg.Registry = "registry.example.local"
	sys.ReleaseCfg.Target = "magi"
	sys.ReleaseCfg.BaseImage = "base:latest"
	sys.ReleaseCfg.Username = "u"
	sys.ReleaseCfg.Password = "p"

	a := releaseAssignment("run_r", `[{"path":"magi/compose/release.go","additions":1,"deletions":0}]`)
	res, err := sys.release(sys.AsService(context.Background()), a, func(s string) {
		w.mu.Lock()
		w.utts = append(w.utts, conversationapi.Utterance{Text: s})
		w.mu.Unlock()
	})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if res.Outcome != "done" {
		t.Fatalf("outcome = %q, want done", res.Outcome)
	}
	if _, ok := res.Outputs["release.undeployed"]; ok {
		t.Fatalf("release.undeployed should not be set")
	}

	w.mu.Lock()
	utts := make([]conversationapi.Utterance, len(w.utts))
	copy(utts, w.utts)
	w.mu.Unlock()
	for _, u := range utts {
		if strings.Contains(u.Text, "This change also changes") {
			t.Fatalf("unexpected post utterance: %q", u.Text)
		}
		if strings.Contains(u.Text, "Not rolled out") {
			t.Fatalf("unexpected note: %q", u.Text)
		}
	}
}

func TestReleaseStepNoNotifyWhenFailed(t *testing.T) {
	rel := &stepRelease{releases: []releaseapi.Release{
		{Id: "rel_1", Status: "failed", Reason: ptr("run:run_r"), Items: []releaseapi.ReleaseItem{}},
	}}
	sys, w, _ := releaseTestEnv(t, rel)
	sys.ReleaseCfg.Registry = "registry.example.local"
	sys.ReleaseCfg.Target = "magi"
	sys.ReleaseCfg.BaseImage = "base:latest"
	sys.ReleaseCfg.Username = "u"
	sys.ReleaseCfg.Password = "p"

	a := releaseAssignment("run_r", `[{"path":"contracts/conversation.csil","additions":3,"deletions":1}]`)
	res, err := sys.release(sys.AsService(context.Background()), a, func(s string) {
		w.mu.Lock()
		w.utts = append(w.utts, conversationapi.Utterance{Text: s})
		w.mu.Unlock()
	})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if res.Outcome != "rolled-back" {
		t.Fatalf("outcome = %q, want rolled-back", res.Outcome)
	}
	if _, ok := res.Outputs["release.undeployed"]; ok {
		t.Fatalf("release.undeployed should not be set")
	}

	w.mu.Lock()
	utts := make([]conversationapi.Utterance, len(w.utts))
	copy(utts, w.utts)
	w.mu.Unlock()
	for _, u := range utts {
		if strings.Contains(u.Text, "This change also changes") {
			t.Fatalf("unexpected post utterance: %q", u.Text)
		}
		if strings.Contains(u.Text, "Not rolled out") {
			t.Fatalf("unexpected note: %q", u.Text)
		}
	}
}

func TestReleaseStepNoNotifyWhenSkipped(t *testing.T) {
	rel := &stepRelease{releases: []releaseapi.Release{}}
	sys, _, _ := releaseTestEnv(t, rel)
	// Empty Registry means skipped.
	sys.ReleaseCfg.Registry = ""

	a := releaseAssignment("run_r", `[{"path":"contracts/conversation.csil","additions":3,"deletions":1}]`)
	res, err := sys.release(sys.AsService(context.Background()), a, func(s string) {})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if res.Outcome != "skipped" {
		t.Fatalf("outcome = %q, want skipped", res.Outcome)
	}
}

func TestReleaseStepEmptyPatchFiles(t *testing.T) {
	rel := &stepRelease{releases: []releaseapi.Release{
		{Id: "rel_1", Status: "succeeded", Reason: ptr("run:run_r"), Items: []releaseapi.ReleaseItem{}},
	}}
	sys, w, _ := releaseTestEnv(t, rel)
	sys.ReleaseCfg.Registry = "registry.example.local"
	sys.ReleaseCfg.Target = "magi"
	sys.ReleaseCfg.BaseImage = "base:latest"
	sys.ReleaseCfg.Username = "u"
	sys.ReleaseCfg.Password = "p"

	a := releaseAssignment("run_r", "")
	res, err := sys.release(sys.AsService(context.Background()), a, func(s string) {
		w.mu.Lock()
		w.utts = append(w.utts, conversationapi.Utterance{Text: s})
		w.mu.Unlock()
	})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if res.Outcome != "done" {
		t.Fatalf("outcome = %q, want done", res.Outcome)
	}
	if _, ok := res.Outputs["release.undeployed"]; ok {
		t.Fatalf("release.undeployed should not be set")
	}
}

func TestReleaseStepInvalidPatchFiles(t *testing.T) {
	rel := &stepRelease{releases: []releaseapi.Release{
		{Id: "rel_1", Status: "succeeded", Reason: ptr("run:run_r"), Items: []releaseapi.ReleaseItem{}},
	}}
	sys, w, _ := releaseTestEnv(t, rel)
	sys.ReleaseCfg.Registry = "registry.example.local"
	sys.ReleaseCfg.Target = "magi"
	sys.ReleaseCfg.BaseImage = "base:latest"
	sys.ReleaseCfg.Username = "u"
	sys.ReleaseCfg.Password = "p"

	a := releaseAssignment("run_r", "not json")
	res, err := sys.release(sys.AsService(context.Background()), a, func(s string) {
		w.mu.Lock()
		w.utts = append(w.utts, conversationapi.Utterance{Text: s})
		w.mu.Unlock()
	})
	if err != nil {
		t.Fatalf("release: %v", err)
	}
	if res.Outcome != "done" {
		t.Fatalf("outcome = %q, want done", res.Outcome)
	}
	if _, ok := res.Outputs["release.undeployed"]; ok {
		t.Fatalf("release.undeployed should not be set")
	}
}

func TestDescribeTaskUndeployed(t *testing.T) {
	run := workflowapi.Run{
		Id: "run_1", Definition: CodeChange, Status: "waiting", CurrentStep: "review",
		Vars: map[string]string{
			"title":              "Add the list",
			"release.undeployed": "conversation",
		},
		History: []workflowapi.StepState{},
	}
	got := describeTask(run)
	if !strings.Contains(got, "Not live yet: conversation (deploy by hand).") {
		t.Fatalf("missing undeployed line in:\n%s", got)
	}

	run.Vars = map[string]string{"title": "Add the list"}
	got = describeTask(run)
	if strings.Contains(got, "Not live yet") {
		t.Fatalf("should not contain 'Not live yet':\n%s", got)
	}
}
