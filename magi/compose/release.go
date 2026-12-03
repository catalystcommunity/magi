package compose

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	executionapi "github.com/catalystcommunity/magi/primitives/execution/api"
	releaseapi "github.com/catalystcommunity/magi/primitives/release/goapi"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// ReleaseConfig selects where Magi pushes its own images and which release
// target receives them. An empty Registry turns the release step off.
type ReleaseConfig struct {
	Registry     string // push address, such as registry.magi.svc:5000
	PullRegistry string // address in image references, such as localhost:30500
	Username     string
	Password     string
	BaseImage    string
	Target       string // release target name of the magi Deployment
}

// release builds the merged magi-server in the task environment, pushes an
// image, and asks the release controller to roll it out. The environment
// gets no registry credential: Magi reads the binary and pushes it itself.
//
// The rollout replaces the process that runs this step. The step is safe to
// resume: a second attempt finds the release by its reason and waits for it.
func (s *System) release(ctx context.Context, a workflowapi.Assignment, note func(string)) (Result, error) {
	rc := s.ReleaseCfg
	if rc.Registry == "" || s.Release == nil {
		return Result{Outcome: "skipped"}, nil
	}
	// A person approved a change with the gate "task" before the release
	// step. A change with another gate (the checks or a review of its pull
	// request) releases only after the merge of the pull request, at the
	// step pr-release.
	if !releasesAt(a.Step, a.Vars["gate"]) {
		return Result{Outcome: "skipped"}, nil
	}
	reason := "run:" + a.Run
	if rel, ok := s.findRelease(ctx, reason); ok {
		note("Resuming release " + rel.Id)
		return s.waitRelease(ctx, a, rel.Id, note)
	}
	var body []byte
	if a.Vars["runner"] != "" {
		// The runner built magi-server from the merged change and uploaded it.
		d := a.Vars["build.binary"]
		if d == "" {
			return Result{Outcome: "skipped"}, nil
		}
		got, err := s.Artifacts.Get(ctx, artifactsapi.GetRequest{Digest: d})
		if err != nil {
			return Result{}, fmt.Errorf("read build %s: %w", d, err)
		}
		// The merge step built this binary. The release can come much
		// later (the gate of a pull request). A release of Magi that
		// succeeded after the build has code that this build does not
		// have: the build must not replace it.
		if newer, ok := s.releasedAfter(ctx, got.Artifact.CreatedMs); ok {
			note(fmt.Sprintf("Release %s succeeded after this build. The release stays.", newer.Id))
			s.post(ctx, a, fmt.Sprintf("I did not release this change: a newer version of Magi (release %s) runs now, and it was built from code that this change does not have. The change is in the default branch, and the next release of Magi has it.", newer.Id))
			return Result{Outcome: "skipped", Outputs: map[string]string{"release.kept": newer.Id}}, nil
		}
		body = got.Body
	} else {
		envID, workdir := a.Vars["environment"], a.Vars["workdir"]
		note("Building magi-server from the merged change.")
		r, err := s.exec(ctx, envID, workdir, BuildScript("/work"), 15*60000)
		if err != nil {
			return Result{}, err
		}
		if r.ExitCode != 0 {
			s.report(ctx, a, "normal", "Release failed", "The release build failed. Nothing was released.")
			return Result{Outcome: "build-failed", Outputs: map[string]string{"release.output": tail(string(r.Stdout)+string(r.Stderr), 4000)}}, nil
		}
		bin, err := s.Execution.ReadFile(ctx, executionapi.ReadFileRequest{Environment: envID, Path: "/work/out/app", MaxBytes: ptr(uint64(64 << 20))})
		if err != nil || bin.Truncated {
			return Result{}, fmt.Errorf("read binary: %v (truncated %v)", err, bin.Truncated)
		}
		body = bin.Body
	}
	tag := fmt.Sprintf("run-%s-%d", strings.TrimPrefix(a.Run, "run_"), time.Now().Unix())
	digest, err := pushImage(ctx, rc, "magi/magi", tag, body)
	if err != nil {
		return Result{}, fmt.Errorf("push image: %w", err)
	}
	image := fmt.Sprintf("%s/magi/magi:%s@%s", rc.PullRegistry, tag, digest)
	note("Releasing " + image)
	rel, err := s.Release.Create(ctx, releaseapi.CreateReleaseRequest{
		Images: []releaseapi.TargetImage{{Target: rc.Target, Image: image}}, Reason: ptr(reason),
	})
	if err != nil {
		return Result{}, fmt.Errorf("create release: %w", err)
	}
	s.post(ctx, a, fmt.Sprintf("I built the merged change and started release %s. If the new version fails its health check, the controller rolls it back.", rel.Id))
	return s.waitRelease(ctx, a, rel.Id, note)
}

// releasesAt tells if a change with the gate releases at the step: at
// "release" for the gate "task" (and for a run with no gate), and at
// "pr-release" for the other gates.
func releasesAt(step, gate string) bool {
	return (gate == "ci" || gate == "review") == (step == "pr-release")
}

// BuildScript builds magi-server for the cluster (linux/amd64) into
// <work>/out/app from the repository in the working directory. A runner
// uses the same script, on any platform.
func BuildScript(work string) string {
	return fmt.Sprintf(`set -e
mkdir -p %[1]s/out
cd magi && GOWORK=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o %[1]s/out/app ./cmd/magi-server`, work)
}

// IsCommit reports whether s is a Git commit id: 7 to 40 hex characters,
// the short and the full form. A runner checks a base again before it goes
// into a shell script.
func IsCommit(s string) bool {
	if len(s) < 7 || len(s) > 40 {
		return false
	}
	for _, c := range s {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

// releasedAfter gives a release that succeeded after the time ms, when
// there is one. A release that the controller does not know (a deployment
// by hand) is not seen.
func (s *System) releasedAfter(ctx context.Context, ms uint64) (releaseapi.Release, bool) {
	res, err := s.Release.List(ctx, releaseapi.ListReleasesRequest{Limit: ptr(uint64(50))})
	if err != nil || ms == 0 {
		return releaseapi.Release{}, false
	}
	for _, r := range res.Releases {
		if r.Status == "succeeded" && r.CreatedMs > ms {
			return r, true
		}
	}
	return releaseapi.Release{}, false
}

func (s *System) findRelease(ctx context.Context, reason string) (releaseapi.Release, bool) {
	res, err := s.Release.List(ctx, releaseapi.ListReleasesRequest{Limit: ptr(uint64(50))})
	if err != nil {
		return releaseapi.Release{}, false
	}
	for _, r := range res.Releases {
		if deref(r.Reason) == reason {
			return r, true
		}
	}
	return releaseapi.Release{}, false
}

func (s *System) waitRelease(ctx context.Context, a workflowapi.Assignment, id string, note func(string)) (Result, error) {
	for {
		rel, err := s.Release.Get(ctx, releaseapi.GetReleaseRequest{Id: id})
		if err != nil {
			return Result{}, err
		}
		out := map[string]string{"release.id": id, "release.status": rel.Status}
		switch rel.Status {
		case "succeeded":
			s.report(ctx, a, "low", "Released", fmt.Sprintf("Release %s succeeded. The new version is running.", id))
			out["task.result"] = "released"
			names := undeployedNames(a.Vars)
			if names != "" {
				note("Not rolled out: " + names + ". Deploy by hand.")
				s.post(ctx, a, "This change also changes "+names+". The release rolled out only Magi: deploy "+names+" to make the change live.")
				out["release.undeployed"] = names
			}
			return Result{Outcome: "done", Outputs: out}, nil
		case "rolled-back", "failed":
			msg := ""
			for _, it := range rel.Items {
				msg += deref(it.Message) + " "
			}
			s.report(ctx, a, "normal", "Release failed", fmt.Sprintf("Release %s did not pass and is %s: %s", id, rel.Status, strings.TrimSpace(msg)))
			out["task.result"] = "release-" + rel.Status
			return Result{Outcome: "rolled-back", Outputs: out}, nil
		}
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// pushImage writes base + one layer with /app as the entrypoint.
func pushImage(ctx context.Context, rc ReleaseConfig, repo, tag string, binary []byte) (string, error) {
	baseRef, err := name.ParseReference(rc.BaseImage)
	if err != nil {
		return "", err
	}
	base, err := remote.Image(baseRef, remote.WithContext(ctx), remote.WithPlatform(v1.Platform{OS: "linux", Architecture: "amd64"}))
	if err != nil {
		return "", fmt.Errorf("base image: %w", err)
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "app", Mode: 0o755, Size: int64(len(binary)), Uid: 0, Gid: 0, ModTime: time.Unix(0, 0)})
	tw.Write(binary)
	tw.Close()
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(buf.Bytes())), nil })
	if err != nil {
		return "", err
	}
	img, err := mutate.AppendLayers(base, layer)
	if err != nil {
		return "", err
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return "", err
	}
	cfg = cfg.DeepCopy()
	cfg.Config.Entrypoint, cfg.Config.Cmd = []string{"/app"}, nil
	if img, err = mutate.ConfigFile(img, cfg); err != nil {
		return "", err
	}
	ref, err := name.NewTag(fmt.Sprintf("%s/%s:%s", rc.Registry, repo, tag), name.Insecure)
	if err != nil {
		return "", err
	}
	auth := remote.WithAuth(&authn.Basic{Username: rc.Username, Password: rc.Password})
	if err := remote.Write(ref, img, auth, remote.WithContext(ctx)); err != nil {
		return "", err
	}
	d, err := img.Digest()
	return d.String(), err
}

// patchPaths reads the patch.files variable from a run and returns the file
// paths. It returns nil on an empty or invalid variable.
func patchPaths(vars map[string]string) []string {
	raw := vars["patch.files"]
	if raw == "" {
		return nil
	}
	var files []struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(raw), &files); err != nil {
		return nil
	}
	out := make([]string, 0, len(files))
	for _, f := range files {
		if f.Path != "" {
			out = append(out, f.Path)
		}
	}
	return out
}

// undeployedServices returns the services that a change touches but the
// release does not roll out. It deduplicates and sorts alphabetically.
func undeployedServices(patchFiles []string) []string {
	set := make(map[string]bool)
	for _, p := range patchFiles {
		parts := strings.Split(p, "/")
		switch {
		// primitives/<name>/... touches <name>, except apprentice and inference.
		case len(parts) >= 3 && parts[0] == "primitives" && parts[1] != "apprentice" && parts[1] != "inference":
			set[parts[1]] = true
		// contracts/<name>.csil touches <name>, except magi.
		case len(parts) == 2 && strings.HasSuffix(parts[1], ".csil") && parts[1] != "magi.csil":
			set[strings.TrimSuffix(parts[1], ".csil")] = true
		// lib/ touches all services.
		case len(parts) >= 2 && parts[0] == "lib":
			set["all services"] = true
			// clients/ and magi/ touch nothing.
		}
	}
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for name := range set {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// undeployedNames returns the comma-separated names of undeployed services,
// or an empty string when the list is empty.
func undeployedNames(vars map[string]string) string {
	names := strings.Join(undeployedServices(patchPaths(vars)), ", ")
	if names == "" {
		return ""
	}
	return names
}
