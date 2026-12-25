package compose

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/catalystcommunity/magi/lib/rpc"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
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
	BaseImage    string // the base of each image: static binaries only
	Target       string // release target name of the magi Deployment
}

// defaultImageBase is the static base of the images that a release makes
// (MAGI_IMAGE_BASE). It is also the base of the last stage of
// primitives/execution/Dockerfile: the image of execution keeps its base.
const defaultImageBase = "gcr.io/distroless/static-debian12:nonroot"

// controllerService is the release controller (primitives/release). A
// change of it builds its image like a Go service, and the release rolls
// it out last: the controller rolls out itself. Of lib/ it uses only
// lib/authn-rs, so "all services" does not name it.
const controllerService = "release"

// egressService is the egress proxy (primitives/egress), a Rust program
// and a server of Magi. A change of it builds its proxy binary like the
// release controller, and the release rolls it out before Magi
// (egressImage). Of lib/ it uses only lib/authn-rs, so "all services" does
// not name it.
// An installation with no egress proxy has no release target for it: then
// the release leaves it out.
const egressService = "egress"

// apprenticeService is the coding harness (primitives/apprentice), a
// Python program. Its build is an archive of its Python files
// (apprenticeCopies), and its image is the image that it runs now with
// these files in place of the old ones (apprenticeImage). Of lib/ it uses
// nothing, so "all services" does not name it.
const apprenticeService = "apprentice"

// apprenticeDockerfile builds the first image of the apprentice. Its path
// is not one of apprenticeCopies, but a change of it touches the
// apprentice: the release leaves a change of its base or its build steps
// to a person (HandBuilds).
const apprenticeDockerfile = "primitives/apprentice/Dockerfile"

// apprenticeCopies are the COPY lines of primitives/apprentice/Dockerfile:
// a path of the repository, and its path in the image.
// TestApprenticeImageFollowsTheDockerfile keeps the two equal.
var apprenticeCopies = []struct{ from, to string }{
	{"clients/python/magi_workflow", "/app/clients/magi_workflow"},
	{"clients/python/magi_execution", "/app/clients/magi_execution"},
	{"clients/python/magi_artifacts", "/app/clients/magi_artifacts"},
	{"clients/python/magi_linkchain", "/app/clients/magi_linkchain"},
	{"clients/python/magi_rpc.py", "/app/clients/magi_rpc.py"},
	{"primitives/apprentice/magi_apprentice", "/app/magi_apprentice"},
}

// apprenticeMain is the module that the entrypoint of the image runs
// (python -m magi_apprentice). A build without it would not start.
const apprenticeMain = "/app/magi_apprentice/__main__.py"

// egressPluginInputs are the inputs of the plugins of the egress proxy.
// The policy grants each plugin by the SHA-256 of its file, and the proxy
// does not start with a plugin of another digest. Thus a release keeps the
// plugins of the running proxy, and a change of these inputs leaves egress
// to a person, who also changes the grants.
var egressPluginInputs = []string{"primitives/egress/plugins/", "contracts/egress.wit"}

// layeredDockerfiles are the Dockerfiles of the services whose image the
// release makes with no docker build: it puts a layer of the new files on
// a base image (apprenticeImage, executionFiles, sourceImage, egressImage).
// copies are the COPY lines (without "COPY") that this layer follows. The
// tests of each image keep them equal to the Dockerfile. The release does
// not run the other lines (FROM, RUN, ENV, USER, ENTRYPOINT, a new stage),
// so a change of one of them leaves the service to a person (HandBuilds).
var layeredDockerfiles = []struct {
	service, path string
	copies        []string
}{
	{apprenticeService, apprenticeDockerfile, func() []string {
		var out []string
		for _, c := range apprenticeCopies {
			out = append(out, c.from+" "+c.to)
		}
		return out
	}()},
	{executionService, "primitives/execution/Dockerfile", []string{"--from=build /out/execution " + executionBinary, "--from=build /out/envd/ " + executionEnvd}},
	{sourceService, "primitives/source/Dockerfile", []string{"--from=build /out/source " + sourceBinary}},
	{egressService, "primitives/egress/Dockerfile", []string{"--from=build /src/primitives/egress/target/release/magi-egress " + egressBinary,
		"--from=build /out/plugins " + strings.TrimSuffix(egressPlugins, "/")}},
}

// HandBuildVar is the run variable of the merge step with the services
// (comma separated) whose Dockerfile the change changes in more than the
// COPY lines that the release follows (HandBuilds). The release leaves
// them to a person, as a change of the plugins of egress.
const HandBuildVar = "merge.hand_build"

// DockerfileDiffScript prints the diff of the Dockerfiles of
// layeredDockerfiles from base to commit, with no lines of context, for
// HandBuilds.
func DockerfileDiffScript(base, commit string) string {
	var paths []string
	for _, d := range layeredDockerfiles {
		paths = append(paths, shellQuote(d.path))
	}
	return fmt.Sprintf("git diff --no-color --no-ext-diff --no-renames --unified=0 %s %s -- %s", shellQuote(base), shellQuote(commit), strings.Join(paths, " "))
}

// HandBuilds gives the services, sorted, whose Dockerfile the diff (of
// DockerfileDiffScript) changes in a line that the image layering of the
// release cannot carry: a line that is not a COPY line, or a COPY line
// that is not in the copies of the service. A blank line and a comment do
// not change the image. Without a docker build, the release would roll out
// the old base with the new files.
func HandBuilds(diff string) []string {
	var out []string
	cur, inHunk := -1, false
	for _, l := range strings.Split(diff, "\n") {
		if strings.HasPrefix(l, "diff --git ") {
			cur, inHunk = -1, false
			for i, d := range layeredDockerfiles {
				if l == "diff --git a/"+d.path+" b/"+d.path {
					cur = i
				}
			}
			continue
		}
		if strings.HasPrefix(l, "@@") {
			inHunk = true
			continue
		}
		if cur < 0 || !inHunk || (!strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "-")) {
			continue
		}
		d := layeredDockerfiles[cur]
		f := strings.Fields(l[1:])
		if len(f) == 0 || strings.HasPrefix(f[0], "#") || (strings.EqualFold(f[0], "COPY") && slices.Contains(d.copies, strings.Join(f[1:], " "))) {
			continue
		}
		out = append(out, d.service)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// handBuilt reports whether the merge step found a change of the
// Dockerfile of the service n that the layering of its image cannot carry
// (HandBuildVar).
func handBuilt(vars map[string]string, n string) bool {
	return slices.Contains(strings.Split(vars[HandBuildVar], ","), n)
}

// leftToPerson reports whether the release leaves the service n of the
// change to a person: a change of the plugins of egress
// (egressPluginsChanged), or a change of the Dockerfile of n that the
// layering of its image cannot carry (handBuilt).
func leftToPerson(vars map[string]string, n string) bool {
	return (n == egressService && egressPluginsChanged(vars)) || handBuilt(vars, n)
}

// roleFile has the Role of the release controller. The controller cannot
// change its own Role (that needs the verb escalate): a person applies it.
const roleFile = "primitives/release/deploy/rbac.yaml"

// releaseAway is how long the release step waits for a release controller
// that does not answer. The controller is away for some seconds when it
// rolls out itself.
var releaseAway = 10 * time.Minute

// releasePoll is the time between two reads of a release.
var releasePoll = 3 * time.Second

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
	reason := releaseReason(a.Vars, a.Run)
	// The rollout of Magi replaces this process, and the next process
	// resumes here: a controller that does not answer must not give a
	// second release.
	var rel releaseapi.Release
	var found bool
	reached, err := s.reachRelease(ctx, note, func() (err error) {
		rel, found, err = s.findRelease(ctx, reason)
		return err
	})
	if err != nil {
		return Result{}, fmt.Errorf("find the release: %w", err)
	}
	if !reached {
		return s.releaseUnknown(ctx, a, "", note), nil
	}
	if found {
		note("Resuming release " + rel.Id)
		return s.waitRelease(ctx, a, rel.Id, note)
	}
	var body []byte
	// The render of the released commit: its release targets give the
	// image list, and the release controller applies its objects. Only a
	// runner build has it.
	var manifests string
	var rendered map[string]bool
	if a.Vars["runner"] != "" {
		// The runner built magi-server from the merged change and uploaded it.
		d := a.Vars["build.binary"]
		if d == "" {
			return Result{Outcome: "skipped"}, nil
		}
		// The bytes of the build are read after the images of the services:
		// the release holds the bytes of one image at a time.
		got, err := s.Artifacts.Stat(ctx, artifactsapi.StatRequest{Digest: d})
		if err != nil {
			return Result{}, fmt.Errorf("read build %s: %w", d, err)
		}
		if why := unapprovedBuild(got); why != "" {
			msg := "I did not release this change: the build of magi-server " + why + " Nothing was released or published."
			s.report(ctx, a, "normal", "Release failed", msg)
			return Result{Outcome: "build-failed", Outputs: map[string]string{"release.output": msg, "task.result": "build-failed"}}, nil
		}
		// The merge step built this binary. The release can come much
		// later (the gate of a pull request). A release of Magi that
		// succeeded after the build has code that this build does not
		// have: the build must not replace it.
		if newer, ok := s.releasedAfter(ctx, got.CreatedMs); ok {
			note(fmt.Sprintf("Release %s succeeded after this build. The release stays.", newer.Id))
			msg := fmt.Sprintf("I did not release this build: release %s of Magi succeeded after it, and this build could take out what that release has. The running Magi has this change only when release %s has it. A later build of the default branch that has this change releases it.", newer.Id, newer.Id)
			out := map[string]string{"release.kept": newer.Id}
			// The next release of Magi does not build a service that its
			// own change does not touch: the person must deploy it.
			if names := strings.Join(concreteServices(ChangedServices(a.Vars)), ", "); names != "" {
				msg += " This change also changes " + names + ": deploy " + names + " to make the change live."
				out["release.undeployed"] = names
			}
			s.post(ctx, a, msg)
			s.leftOutEvent(ctx, a, concreteServices(ChangedServices(a.Vars)))
			s.roleNotice(ctx, a, out, note)
			return Result{Outcome: "skipped", Outputs: out}, nil
		}
		var refused string
		if manifests, rendered, refused, err = s.releaseRender(ctx, a); err != nil {
			return Result{}, err
		} else if refused != "" {
			msg := "I did not release this change: " + refused + " Nothing was released or published."
			s.report(ctx, a, "normal", "Release failed", msg)
			return Result{Outcome: "build-failed", Outputs: map[string]string{"release.output": msg, "task.result": "build-failed",
				"release.cause": "Magi did not release the change: " + refused}}, nil
		}
	} else {
		envID, workdir := a.Vars["environment"], a.Vars["workdir"]
		note("Building magi-server from the merged change.")
		r, err := s.exec(ctx, envID, workdir, BuildScript("/work"), 15*60000)
		if err != nil {
			return Result{}, err
		}
		if r.ExitCode != 0 {
			s.report(ctx, a, "normal", "Release failed", "The release build failed. Nothing was released.")
			return Result{Outcome: "build-failed", Outputs: map[string]string{"release.output": tail(string(r.Stdout)+string(r.Stderr), 4000),
				"release.cause": "the release build failed"}}, nil
		}
		bin, err := s.Execution.ReadFile(ctx, executionapi.ReadFileRequest{Environment: envID, Path: "/work/out/app", MaxBytes: ptr(uint64(64 << 20))})
		if err != nil || bin.Truncated {
			return Result{}, fmt.Errorf("read binary: %v (truncated %v)", err, bin.Truncated)
		}
		body = bin.Body
	}
	tag := fmt.Sprintf("run-%s-%d", strings.TrimPrefix(a.Run, "run_"), time.Now().Unix())
	// The services that the change touches and that the runner built go
	// first: Magi is their client, and the preflight of Magi runs against
	// them (primitives/release: "List a server before its clients").
	images, refused, err := s.serviceImages(ctx, rc, a, tag, rendered, note)
	if err != nil {
		return Result{}, err
	}
	if refused != "" {
		msg := "I did not release this change: " + refused + " Nothing was released or published."
		s.report(ctx, a, "normal", "Release failed", msg)
		return Result{Outcome: "build-failed", Outputs: map[string]string{"release.output": msg, "task.result": "build-failed",
			"release.cause": "Magi did not release the change: " + refused}}, nil
	}
	if d := a.Vars["build.binary"]; a.Vars["runner"] != "" {
		got, err := s.Artifacts.Get(ctx, artifactsapi.GetRequest{Digest: d})
		if err != nil {
			return Result{}, fmt.Errorf("read build %s: %w", d, err)
		}
		body = got.Body
	}
	digest, err := pushImage(ctx, rc, rc.BaseImage, "magi/magi", tag, body)
	if err != nil {
		return Result{}, fmt.Errorf("push image: %w", err)
	}
	image := fmt.Sprintf("%s/magi/magi:%s@%s", rc.PullRegistry, tag, digest)
	images = append(images, releaseapi.TargetImage{Target: rc.Target, Image: image})
	note("Releasing " + image)
	req := releaseapi.CreateReleaseRequest{Images: images, Reason: ptr(reason)}
	if manifests != "" {
		req.Manifests = ptr(manifests)
	}
	rel, err = s.Release.Create(ctx, req)
	if err != nil {
		return Result{}, fmt.Errorf("create release: %w", err)
	}
	s.post(ctx, a, fmt.Sprintf("I built the merged change and started release %s. If the new version fails its health check, the controller rolls it back.", rel.Id))
	return s.waitRelease(ctx, a, rel.Id, note)
}

// unapprovedBuild tells why a runner build must not be released, or ""
// when it can be. Runners.PutArtifact stores a release artifact only from
// a runner with ScopePublish and labels it; this check holds also when a
// run variable names another artifact.
func unapprovedBuild(a artifactsapi.Artifact) string {
	if a.Labels["kind"] != "build" || a.Labels[labelApproved] == "" {
		return fmt.Sprintf("(%s) is not a release build of a runner with the scope %s.", a.Digest, ScopePublish)
	}
	return ""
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

// ChangedServices gives the services that the change of a run touches
// (the run variable patch.files): the names of primitives/<name>, "all
// services" for a change of lib/, release and egress for a change of
// lib/authn-rs, and the apprentice for a change of its Python files or its
// Dockerfile.
// Magi itself is not in the list.
func ChangedServices(vars map[string]string) []string {
	return undeployedServices(patchPaths(vars))
}

// autoServices are the services that a release of Magi rolls out when a
// change touches them: the Go services, each with a release target
// (deploy/render.py). Most are one static binary on the static base.
// execution and source have their own image layout (executionImage,
// sourceImage). The release also rolls out the release controller
// (controllerService), the egress proxy (egressService), and the
// apprentice (apprenticeService).
var autoServices = []string{"artifacts", "conversation", "credentials", "execution", "identity", "knowledge", "models", "source", "speech", "workflow"}

// concreteServices replaces "all services" (a change of lib/) with the
// names of the services that use lib/.
func concreteServices(names []string) []string {
	var out []string
	for _, n := range names {
		if n == "all services" {
			out = append(out, autoServices...)
		} else {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// renderedServices are the services of the change that the release must
// roll out with Magi when the release has the render of its commit: each
// one with a target in the ConfigMap release-targets of the render
// (rendered). The render of the released commit knows a primitive that the
// change adds; autoServices of the running Magi and the live targets do not
// (run_2VIh). Magi itself has its own item. A change of the plugins of the
// egress proxy, or of a Dockerfile that the image layering cannot carry,
// leaves the service to a person (leftToPerson).
func renderedServices(vars map[string]string, rendered map[string]bool, self string) []string {
	var out []string
	for _, n := range concreteServices(ChangedServices(vars)) {
		if rendered[n] && n != self && !leftToPerson(vars, n) {
			out = append(out, n)
		}
	}
	return out
}

// releaseRender gives the render of the released commit (the run variable
// build.render, from RenderScript on the runner) and the names of its
// release targets. A build with no render gives "" and nil: then the
// release rolls out images only, with the live targets. refused tells why
// the release must not start.
func (s *System) releaseRender(ctx context.Context, a workflowapi.Assignment) (manifests string, targets map[string]bool, refused string, err error) {
	d := a.Vars["build.render"]
	if d == "" {
		return "", nil, "", nil
	}
	got, err := s.Artifacts.Get(ctx, artifactsapi.GetRequest{Digest: d})
	if err != nil {
		return "", nil, "", fmt.Errorf("read the render %s: %w", d, err)
	}
	if why := unapprovedBuild(got.Artifact); why != "" {
		return "", nil, "the render of the deploy manifests " + why, nil
	}
	targets, err = renderTargets(got.Body)
	if err != nil {
		return "", nil, "the render of the deploy manifests (" + d + ") " + err.Error() + ".", nil
	}
	return string(got.Body), targets, "", nil
}

// renderTargets gives the names of the targets of the ConfigMap
// release-targets of a render (deploy/render.py).
func renderTargets(b []byte) (map[string]bool, error) {
	var list struct {
		Items []struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Data map[string]string `json:"data"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("is not a JSON List: %v", err)
	}
	for _, o := range list.Items {
		if o.Kind != "ConfigMap" || o.Metadata.Name != "release-targets" {
			continue
		}
		var ts struct {
			Targets []struct {
				Name string `json:"name"`
			} `json:"targets"`
		}
		if err := json.Unmarshal([]byte(o.Data["targets.json"]), &ts); err != nil {
			return nil, fmt.Errorf("has a ConfigMap release-targets with no valid targets.json: %v", err)
		}
		out := map[string]bool{}
		for _, t := range ts.Targets {
			out[t.Name] = true
		}
		return out, nil
	}
	return nil, errors.New("has no ConfigMap release-targets")
}

// requiredServices are the services of the change that the release must
// roll out with Magi. The release controller, the egress proxy, and the
// apprentice are three of them: "all services" does not name them. A
// change of the plugins of the egress proxy, or of a Dockerfile that the
// image layering cannot carry, leaves the service to a person
// (leftToPerson).
func requiredServices(vars map[string]string) []string {
	var out []string
	for _, n := range concreteServices(ChangedServices(vars)) {
		if (slices.Contains(autoServices, n) || n == controllerService || n == apprenticeService || n == egressService) && !leftToPerson(vars, n) {
			out = append(out, n)
		}
	}
	return out
}

// egressPluginsChanged reports whether the change of a run touches the
// plugins of the egress proxy.
func egressPluginsChanged(vars map[string]string) bool {
	for _, p := range patchPaths(vars) {
		for _, in := range egressPluginInputs {
			if p == in || (strings.HasSuffix(in, "/") && strings.HasPrefix(p, in)) {
				return true
			}
		}
	}
	return false
}

// serviceName is the form of a service name that goes into a script, an
// image name, and a release target.
var serviceName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,40}$`)

// RustTarget is a Rust target that a build of the magi repository needs.
type RustTarget struct {
	Name string
	// Why tells which build needs the target.
	Why string
	// Release: only a runner that builds the releases of the magi
	// repository needs the target. Each runner that checks the magi
	// repository needs the other targets.
	Release bool
}

// muslTarget is the target of the release controller (ServiceBuildScript).
const muslTarget = "x86_64-unknown-linux-musl"

// RustTargets is the one list of the Rust targets that the magi repository
// builds. The Rust toolchain of the runner tools must have each one:
// tools/install-runner.sh adds them (magi-runner rust-targets), and the
// self-test of a runner checks them (RustTargetCheck).
var RustTargets = []RustTarget{
	{Name: muslTarget, Release: true,
		Why: "the release step builds the release controller (primitives/release) and the egress proxy (primitives/egress) as static binaries for it: their images have no C library"},
	{Name: "wasm32-wasip2",
		Why: "the check (tools/check.sh) builds the egress plugins (primitives/egress/plugins) for it"},
}

// RustTargetCheck is a shell script that fails when rustc cannot build for
// one of targets, with the cause and the fix for each. The guest root of a
// task VM is a view of the host /usr. Without the PATH and RUSTUP_HOME of
// the runner tools, rustc was the rustc of the host (a package of the
// distribution, with no standard library for musl), and the build of a
// merged change failed at its release.
func RustTargetCheck(targets ...RustTarget) string {
	var b strings.Builder
	b.WriteString(`rust_target() {
  rc=$(command -v rustc || echo "not on PATH")
  ls "$(rustc --print target-libdir --target "$1" 2>/dev/null)"/libstd-*.rlib >/dev/null 2>&1 && return 0
  ru=$(command -v rustup || true)
  if [ -n "$ru" ] && [ "${rc%/*}" = "${ru%/*}" ] && rustc --version >/dev/null 2>&1; then
    echo "The Rust toolchain of rustup ($rc) has no target $1. Run tools/install-runner.sh again: it adds the Rust targets of the repository. The target is necessary because $2." >&2
  else
    echo "rustc is $rc, which has no $1; put TOOLS/cargo/bin first on sandbox.env.PATH and set RUSTUP_HOME (magi/README.md, \"Runner tools\"). The target is necessary because $2." >&2
  fi
  return 1
}
rust_ok=true
`)
	for _, t := range targets {
		fmt.Fprintf(&b, "rust_target %s %s || rust_ok=false\n", shellQuote(t.Name), shellQuote(t.Why))
	}
	b.WriteString("$rust_ok || exit 1\n")
	return b.String()
}

// ServiceBuildScript builds the Go services of names for the cluster
// (linux/amd64), each into <work>/out/svc-<name>, from the repository in
// the working directory, and prints the name of each one that it built. A
// service is a Go primitive with primitives/<name>/cmd/<name>; a different
// name is not built (the person deploys it). "all services" builds each Go
// primitive. The release controller ("release") and the egress proxy
// ("egress") are Rust programs: cargo builds each one only when it is
// named, as a static binary for x86_64-unknown-linux-musl. Their images
// have the static base of the Go services, with no C library. A build
// against the C library of the host would not start on that base, or on a
// base with an older C library. The egress build is only the proxy binary
// magi-egress: its image keeps the plugins of the running proxy
// (egressImage). The build of execution is a gzip tar archive of the files
// of its image (executionFiles): the service and envd for each of
// executionArches. The artifact limit of 64 MiB is too small for the three
// binaries without compression. The build of the apprentice is a gzip tar
// archive of its Python files at their paths in the image
// (apprenticeCopies), with no __pycache__.
func ServiceBuildScript(work string, names []string) string {
	var list []string
	for _, n := range names {
		if n == "all services" {
			list = append(list, "ALL")
		} else if serviceName.MatchString(n) {
			list = append(list, n)
		}
	}
	return fmt.Sprintf(`set -e
work=%[1]s
mkdir -p "$work/out"
names="%[2]s"
musl=%[3]s
rust=""
case " $names " in *" release "*) [ -f primitives/release/Cargo.toml ] && rust="$rust release" ;; esac
case " $names " in *" egress "*) [ -f primitives/egress/Cargo.toml ] && rust="$rust egress" ;; esac
if [ -n "$rust" ]; then
%[4]s
  # ring has C code. With no musl-gcc, the C compiler of the host builds it.
  command -v musl-gcc >/dev/null || export CC_x86_64_unknown_linux_musl="${CC_x86_64_unknown_linux_musl:-cc}"
fi
for n in $rust; do
  bin=magi-$n
  (cd "primitives/$n" && cargo build -q --release --locked --target $musl --bin $bin \
    && cp "${CARGO_TARGET_DIR:-target}/$musl/release/$bin" "$work/out/svc-$n")
  echo "BUILT $n"
done
# "all services" does not name the apprentice: it uses nothing of lib/.
case " $names " in *" apprentice "*)
  if [ -d primitives/apprentice/magi_apprentice ]; then
    img="$work/out/img-apprentice"
    rm -rf "$img" && mkdir -p "$img"
%[9]s    find "$img" -name __pycache__ -prune -exec rm -rf {} +
    tar -C "$img" -czf "$work/out/svc-apprentice" app
    rm -rf "$img"
    echo "BUILT apprentice"
  fi ;;
esac
case " $names " in *" ALL "*) names=$(cd primitives && for d in */; do echo "${d%%/}"; done) ;; esac
gobuild() {
  arch=$1; shift
  GOWORK=off CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -buildvcs=false -trimpath -ldflags="-s -w" "$@"
}
for n in $names; do
  case "$n" in apprentice|inference|ALL) continue ;; esac
  [ -f "primitives/$n/go.mod" ] && [ -d "primitives/$n/cmd/$n" ] || continue
  if [ "$n" = execution ]; then
    img="$work/out/img-execution"
    rm -rf "$img" && mkdir -p "$img"%[5]s "$img"%[6]s
    (cd primitives/execution && gobuild amd64 -o "$img"%[7]s ./cmd/execution \
      && for a in %[8]s; do gobuild "$a" -o "$img"%[6]s"envd-linux-$a" ./cmd/envd || exit 1; done)
    tar -C "$img" -czf "$work/out/svc-execution" .
    rm -rf "$img"
  else
    (cd "primitives/$n" && gobuild amd64 -o "$work/out/svc-$n" ./cmd/$n)
  fi
  echo "BUILT $n"
done`, shellQuote(work), strings.Join(list, " "), muslTarget, RustTargetCheck(rustTarget(muslTarget)),
		shellQuote(path.Dir(executionBinary)), shellQuote(executionEnvd), shellQuote(executionBinary), strings.Join(executionArches, " "),
		apprenticeCopyScript())
}

// apprenticeCopyScript copies each path of apprenticeCopies to its path
// in the image below "$img".
func apprenticeCopyScript() string {
	var b strings.Builder
	for _, c := range apprenticeCopies {
		fmt.Fprintf(&b, "    mkdir -p \"$img\"%s && cp -R %s \"$img\"%s\n", shellQuote(path.Dir(c.to)), shellQuote(c.from), shellQuote(c.to))
	}
	return b.String()
}

// RenderScript renders the deploy manifests of the repository in the
// working directory into <work>/out/render.json, with the values file
// <work>/render-values.env and the placeholder images of `render.py
// --release`, and prints RENDERED. It removes the values file. A tree with
// no render.py, or with a render.py that has no --release, prints nothing:
// then the release rolls out images only.
func RenderScript(work string) string {
	return fmt.Sprintf(`set -e
work=%[1]s
trap 'rm -f "$work/render-values.env"' EXIT
[ -f deploy/render.py ] && grep -q -- '"--release"' deploy/render.py || exit 0
mkdir -p "$work/out"
python3 deploy/render.py --release --values "$work/render-values.env" > "$work/out/render.json"
echo RENDERED`, shellQuote(work))
}

// rustTarget is the target name of RustTargets.
func rustTarget(name string) RustTarget {
	for _, t := range RustTargets {
		if t.Name == name {
			return t
		}
	}
	panic("no Rust target " + name)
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

// serviceImages pushes an image of each service that the runner built
// from the change (the run variables build.services and
// build.service.<name>) and that the release controller has a target for.
// The targets are those of the render of the released commit (rendered),
// else the live targets of the controller. A service with no target is not
// released: the notice after the release names it.
//
// The release controller sorts its own item last (primitives/release,
// "The release of the controller itself").
//
// Each service of requiredServices must have a build and a target: a
// release of Magi alone would put a new client in front of an old service,
// and the release controller cannot roll back an item that it never got.
// The egress proxy is the exception: with no target (an installation with
// no egress proxy), or with no running image that the release can take the
// plugins from, the release leaves it out, and the health event of the
// release names it (leftOutEvent). The builds of cargo (the release
// controller, the egress proxy) must be static binaries (staticBinary).
// The build of execution must have each file of its image
// (executionFiles), and source must run an image of the registry of Magi
// (sourceImage). refused tells why the release must not start; nothing was
// pushed then.
//
// The step holds the bytes of at most one build at a time. A change of
// lib/ releases each Go service: with all builds in memory at once, Magi
// ran out of memory (OOMKilled at 512Mi). A first pass checks each build
// before the first push and keeps no bytes: the labels of each build
// (unapprovedBuild), and the bytes of each build in checkedBuilds
// (buildCheck). A second pass reads one build, pushes its image, and lets
// the bytes go before it reads the next build. The second pass pushes a
// build of checkedBuilds first and checks it before that push: the step
// reads that build only once. The images go into the release in the order
// of names.
func (s *System) serviceImages(ctx context.Context, rc ReleaseConfig, a workflowapi.Assignment, tag string, rendered map[string]bool, note func(string)) (images []releaseapi.TargetImage, refused string, err error) {
	names := requiredServices(a.Vars)
	if rendered != nil {
		names = renderedServices(a.Vars, rendered, rc.Target)
	}
	if len(names) == 0 {
		return nil, "", nil
	}
	known := rendered
	if known == nil {
		ts, err := s.Release.ListTargets(ctx, releaseapi.ListTargetsRequest{})
		if err != nil {
			return nil, "", fmt.Errorf("release targets: %w", err)
		}
		known = map[string]bool{}
		for _, t := range ts.Targets {
			known[t.Name] = true
		}
	}
	var egressFrom string
	if slices.Contains(names, egressService) {
		var why string
		if !known[egressService] {
			why = "the release controller has no target for it"
		} else if egressFrom, why, err = s.runningImage(ctx, rc, egressService); err != nil {
			return nil, "", err
		}
		if why != "" {
			note("The release leaves egress out: " + why + ".")
			names = slices.DeleteFunc(names, func(n string) bool { return n == egressService })
			if len(names) == 0 {
				return nil, "", nil
			}
		}
	}
	var lacks []string
	for _, n := range names {
		switch {
		case a.Vars["build.service."+n] == "":
			lacks = append(lacks, n+" (no build)")
		case !known[n]:
			lacks = append(lacks, n+" (no release target)")
		}
	}
	if len(lacks) > 0 {
		return nil, "it changes services that the release cannot roll out with Magi: " + strings.Join(lacks, ", ") +
			". Magi alone would be a new client of an old service.", nil
	}
	var sourceFrom string
	if slices.Contains(names, sourceService) {
		var why string
		if sourceFrom, why, err = s.runningImage(ctx, rc, sourceService); err != nil {
			return nil, "", err
		}
		if why != "" {
			return nil, "the image of source must have the base of the image that source runs now, but " + why + ".", nil
		}
	}
	var apprenticeFrom string
	if slices.Contains(names, apprenticeService) {
		var why string
		if apprenticeFrom, why, err = s.runningImage(ctx, rc, apprenticeService); err != nil {
			return nil, "", err
		}
		if why != "" {
			return nil, "the image of the apprentice must have the base of the image that the apprentice runs now (Python), but " + why + ".", nil
		}
	}
	isChecked := func(n string) bool { return slices.Contains(checkedBuilds, n) }
	push := slices.Clone(names)
	if i := slices.IndexFunc(push, isChecked); i > 0 {
		push = slices.Insert(slices.Delete(push, i, i+1), 0, names[i])
	}
	for _, n := range names {
		d := a.Vars["build.service."+n]
		art, err := s.Artifacts.Stat(ctx, artifactsapi.StatRequest{Digest: d})
		if err != nil {
			return nil, "", fmt.Errorf("read build of %s: %w", n, err)
		}
		if why := unapprovedBuild(art); why != "" {
			return nil, "the build of " + n + " " + why, nil
		}
		if n == push[0] || !isChecked(n) {
			continue
		}
		got, err := s.Artifacts.Get(ctx, artifactsapi.GetRequest{Digest: d})
		if err != nil {
			return nil, "", fmt.Errorf("read build of %s: %w", n, err)
		}
		if why := buildCheck(n, got.Body); why != "" {
			return nil, why, nil
		}
	}
	pushed := map[string]string{}
	for _, n := range push {
		got, err := s.Artifacts.Get(ctx, artifactsapi.GetRequest{Digest: a.Vars["build.service."+n]})
		if err != nil {
			return nil, "", fmt.Errorf("read build of %s: %w", n, err)
		}
		if n == push[0] {
			if why := buildCheck(n, got.Body); why != "" {
				return nil, why, nil
			}
		}
		var digest string
		switch n {
		case egressService:
			digest, err = egressImage(ctx, rc, egressFrom, tag, got.Body)
		case executionService:
			// The static base of the Go services is the base of
			// primitives/execution/Dockerfile.
			digest, err = pushFiles(ctx, rc, rc.BaseImage, "magi/"+n, tag, func(add addFile) error { return executionFiles(got.Body, add) }, func(c *v1.Config) {
				c.Entrypoint, c.Cmd = []string{executionBinary}, nil
				setEnv(c, []string{executionEnv})
			})
		case sourceService:
			digest, err = sourceImage(ctx, rc, sourceFrom, tag, got.Body)
		case apprenticeService:
			digest, err = apprenticeImage(ctx, rc, apprenticeFrom, tag, got.Body)
		default:
			digest, err = pushImage(ctx, rc, rc.BaseImage, "magi/"+n, tag, got.Body)
		}
		if err != nil {
			return nil, "", fmt.Errorf("push image of %s: %w", n, err)
		}
		note("Releasing " + n)
		pushed[n] = fmt.Sprintf("%s/magi/%s:%s@%s", rc.PullRegistry, n, tag, digest)
	}
	var out []releaseapi.TargetImage
	for _, n := range names {
		out = append(out, releaseapi.TargetImage{Target: n, Image: pushed[n]})
	}
	return out, "", nil
}

// checkedBuilds are the services with a check of the bytes of their build
// (buildCheck).
var checkedBuilds = []string{controllerService, egressService, executionService, apprenticeService}

// buildCheck tells why the build b of the service n must not be released,
// or "" when it can be. The other services are Go programs that the build
// script builds with CGO_ENABLED=0. The controller and the egress proxy are
// built by cargo: a build against the C library of the host would fail at
// start on the static base, and then each rollout of it would roll back.
func buildCheck(n string, b []byte) string {
	switch n {
	case controllerService, egressService:
		what := "the release controller"
		if n == egressService {
			what = "the egress proxy"
		}
		if err := staticBinary(b); err != nil {
			return fmt.Sprintf("the build of %s is not a static linux/amd64 binary (%v). The image base has no C library, so it would not start. Build it for %s: tools/install-runner.sh adds that Rust target to a runner.", what, err, muslTarget)
		}
	case executionService:
		if err := executionFiles(b, nil); err != nil {
			return "the build of execution " + err.Error() + "."
		}
	case apprenticeService:
		if err := apprenticeFiles(b, nil); err != nil {
			return "the build of the apprentice " + err.Error() + "."
		}
	}
	return ""
}

// runningImage gives the image that the release target runs now, as a
// reference in the registry where Magi pushes (rc.Registry). why tells why
// the release cannot read that image: then the release leaves egress out,
// and it does not start for source.
func (s *System) runningImage(ctx context.Context, rc ReleaseConfig, target string) (ref, why string, err error) {
	ts, err := s.Release.ListTargets(ctx, releaseapi.ListTargetsRequest{Name: ptr(target)})
	if err != nil {
		return "", "", fmt.Errorf("the image of %s: %w", target, err)
	}
	if len(ts.Targets) != 1 || deref(ts.Targets[0].Image) == "" {
		return "", "the release controller does not tell the image that " + target + " runs now", nil
	}
	running := *ts.Targets[0].Image
	rest, ok := strings.CutPrefix(running, rc.PullRegistry+"/")
	if !ok {
		return "", fmt.Sprintf("%s runs %s, which is not an image of the registry of Magi (%s)", target, running, rc.PullRegistry), nil
	}
	return rc.Registry + "/" + rest, "", nil
}

// pullRunning reads the linux/amd64 image at ref (from runningImage) from
// the registry of Magi.
func pullRunning(ctx context.Context, rc ReleaseConfig, ref string) (v1.Image, error) {
	r, err := name.ParseReference(ref, name.Insecure)
	if err != nil {
		return nil, err
	}
	return remote.Image(r, remote.WithContext(ctx), remote.WithAuth(&authn.Basic{Username: rc.Username, Password: rc.Password}),
		remote.WithPlatform(v1.Platform{OS: "linux", Architecture: "amd64"}))
}

// The services with an image layout of their own, and that layout: the
// last stage of primitives/execution/Dockerfile and of
// primitives/source/Dockerfile. TestExecutionAndSourceImagesFollowTheDockerfiles
// keeps them equal.
const (
	executionService = "execution"
	executionBinary  = "/usr/local/bin/execution"
	// executionEnvd has envd-linux-<arch> for each of executionArches.
	// Environments download envd from execution (GET /envd/linux-<arch>).
	executionEnvd = "/usr/local/lib/magi/envd/"
	executionEnv  = "MAGI_EXEC_ENVD_DIR=/usr/local/lib/magi/envd"
	sourceService = "source"
	sourceBinary  = "/usr/local/bin/source"
)

var executionArches = []string{"amd64", "arm64"}

// executionFiles gives the files of the image of execution from its build
// (svc-execution of ServiceBuildScript) to add, as it reads them from the
// archive: a gzip tar archive that has executionBinary and envd for each
// of executionArches, and no other file. An image with no envd for one
// architecture would start, and each environment on that architecture
// would fail later. With a nil add, it only checks the archive.
func executionFiles(archive []byte, add addFile) error {
	zr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return fmt.Errorf("is not a gzip archive: %v", err)
	}
	want := map[string]bool{executionBinary: true}
	for _, a := range executionArches {
		want[executionEnvd+"envd-linux-"+a] = true
	}
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("is not a valid tar archive: %v", err)
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		p := "/" + strings.TrimPrefix(strings.TrimPrefix(h.Name, "./"), "/")
		if h.Typeflag != tar.TypeReg || !want[p] {
			return fmt.Errorf("has %s, which is not a file of the image", p)
		}
		delete(want, p)
		if add == nil {
			continue
		}
		if err := add(p, 0o755, h.Size, tr); err != nil {
			return err
		}
	}
	if len(want) > 0 {
		return fmt.Errorf("has no %s", strings.Join(slices.Sorted(maps.Keys(want)), ", "))
	}
	return nil
}

// sourceImage pushes an image of source: the image at from (the image
// that source runs now) with the new binary at sourceBinary. The static
// base has no git, so the release keeps the base of the running image:
// debian with git, the user 10001, and its environment
// (primitives/source/Dockerfile). The last COPY of the Dockerfile and each
// earlier release make a top layer with only the binary. The release
// replaces that layer, so the image does not get one more layer with each
// release.
func sourceImage(ctx context.Context, rc ReleaseConfig, from, tag string, binary []byte) (string, error) {
	img, err := pullRunning(ctx, rc, from)
	if err != nil {
		return "", fmt.Errorf("the image that source runs: %w", err)
	}
	base, err := runningBase(img, from, func(l v1.Layer) (bool, error) { return onlyFile(l, sourceBinary) })
	if err != nil {
		return "", err
	}
	return pushOn(ctx, rc, base, "magi/"+sourceService, tag, filesOf([]layerFile{{path: sourceBinary, mode: 0o755, body: binary}}), func(c *v1.Config) {
		c.Entrypoint, c.Cmd = []string{sourceBinary}, nil
	})
}

// runningBase gives the running image img (at from) as the base of a new
// image: its layers and its configuration, without its top layer when
// release says that an earlier release made that layer. Then each release
// replaces that layer, and the image does not get one more layer with
// each release.
func runningBase(img v1.Image, from string, release func(v1.Layer) (bool, error)) (v1.Image, error) {
	layers, err := img.Layers()
	if err != nil {
		return nil, err
	}
	if n := len(layers); n > 1 {
		only, err := release(layers[n-1])
		if err != nil {
			return nil, fmt.Errorf("the top layer of %s: %w", from, err)
		}
		if only {
			layers = layers[:n-1]
		}
	}
	cf, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	mt, err := img.MediaType()
	if err != nil {
		return nil, err
	}
	// The layers keep their media types: the manifest keeps its own too.
	base := mutate.MediaType(empty.Image, mt)
	if mt == types.OCIManifestSchema1 {
		base = mutate.ConfigMediaType(base, types.OCIConfigJSON)
	}
	if base, err = mutate.AppendLayers(base, layers...); err != nil {
		return nil, err
	}
	bc, err := base.ConfigFile()
	if err != nil {
		return nil, err
	}
	bc = bc.DeepCopy()
	bc.Config, bc.OS, bc.Architecture, bc.Variant = cf.Config, cf.OS, cf.Architecture, cf.Variant
	return mutate.ConfigFile(base, bc)
}

// apprenticeImage pushes an image of the apprentice: the image at from
// (the image that the apprentice runs now) with the Python files of the
// build in place of the old ones. The static base has no Python, so the
// release keeps the base of the running image, its user, and its
// environment (primitives/apprentice/Dockerfile). A whiteout hides each
// old file that the build does not have, so that a module that the change
// removes is not in the image. The layer of an earlier release is
// replaced (runningBase).
func apprenticeImage(ctx context.Context, rc ReleaseConfig, from, tag string, archive []byte) (string, error) {
	img, err := pullRunning(ctx, rc, from)
	if err != nil {
		return "", fmt.Errorf("the image that the apprentice runs: %w", err)
	}
	base, err := runningBase(img, from, onlyApprentice)
	if err != nil {
		return "", err
	}
	fresh := map[string]bool{}
	if err := apprenticeFiles(archive, func(p string, _, _ int64, _ io.Reader) error { fresh[p] = true; return nil }); err != nil {
		return "", err
	}
	old, err := imageFiles(base, "/app/")
	if err != nil {
		return "", fmt.Errorf("the files of %s: %w", from, err)
	}
	var gone []string
	for _, f := range old {
		if inApprentice(f.path) && !fresh[f.path] {
			gone = append(gone, path.Join(path.Dir(f.path), whiteoutPrefix+path.Base(f.path)))
		}
	}
	files := func(add addFile) error {
		for _, g := range gone {
			if err := add(g, 0o644, 0, bytes.NewReader(nil)); err != nil {
				return err
			}
		}
		return apprenticeFiles(archive, add)
	}
	return pushOn(ctx, rc, base, "magi/"+apprenticeService, tag, files, func(*v1.Config) {})
}

// whiteoutPrefix starts the name of a file of a layer that hides the file
// of the rest of the name in the lower layers (OCI image layer
// specification).
const whiteoutPrefix = ".wh."

// inApprentice reports whether p is a path of apprenticeCopies in the
// image.
func inApprentice(p string) bool {
	return slices.ContainsFunc(apprenticeCopies, func(c struct{ from, to string }) bool {
		return p == c.to || strings.HasPrefix(p, c.to+"/")
	})
}

// apprenticeFiles gives the files of the image of the apprentice from its
// build (svc-apprentice of ServiceBuildScript) to add: a gzip tar archive
// with only files below the paths of apprenticeCopies, and with
// apprenticeMain. With a nil add, it only checks the archive.
func apprenticeFiles(archive []byte, add addFile) error {
	zr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return fmt.Errorf("is not a gzip archive: %v", err)
	}
	tr := tar.NewReader(zr)
	found := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("is not a valid tar archive: %v", err)
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		p := "/" + strings.TrimPrefix(strings.TrimPrefix(h.Name, "./"), "/")
		if h.Typeflag != tar.TypeReg || !inApprentice(p) || path.Clean(p) != p {
			return fmt.Errorf("has %s, which is not a file of the image", p)
		}
		found = found || p == apprenticeMain
		if add == nil {
			continue
		}
		if err := add(p, 0o644, h.Size, tr); err != nil {
			return err
		}
	}
	if !found {
		return fmt.Errorf("has no %s", apprenticeMain)
	}
	return nil
}

// apprenticeSource reports whether the file p of the repository goes into
// the image of the apprentice (apprenticeCopies).
func apprenticeSource(p string) bool {
	return slices.ContainsFunc(apprenticeCopies, func(c struct{ from, to string }) bool {
		return p == c.from || strings.HasPrefix(p, c.from+"/")
	})
}

// onlyApprentice reports whether each entry of the layer l that is not a
// directory is a path of apprenticeCopies: the layer of an earlier
// release.
func onlyApprentice(l v1.Layer) (bool, error) {
	rc, err := l.Uncompressed()
	if err != nil {
		return false, err
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	found := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return found, nil
		}
		if err != nil {
			return false, err
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg || !inApprentice("/"+strings.TrimPrefix(strings.TrimPrefix(h.Name, "./"), "/")) {
			return false, nil
		}
		found = true
	}
}

// onlyFile reports whether the file p is the only entry of the layer l
// that is not a directory.
func onlyFile(l v1.Layer, p string) (bool, error) {
	rc, err := l.Uncompressed()
	if err != nil {
		return false, err
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	found := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return found, nil
		}
		if err != nil {
			return false, err
		}
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg || "/"+strings.TrimPrefix(strings.TrimPrefix(h.Name, "./"), "/") != p {
			return false, nil
		}
		found = true
	}
}

// setEnv sets each variable of env (NAME=value) in c, in place of an
// earlier value of that variable.
func setEnv(c *v1.Config, env []string) {
	for _, e := range env {
		k, _, _ := strings.Cut(e, "=")
		c.Env = slices.DeleteFunc(c.Env, func(old string) bool { return strings.HasPrefix(old, k+"=") })
		c.Env = append(c.Env, e)
	}
}

// The layout of the image of the egress proxy: the last stage of
// primitives/egress/Dockerfile. TestEgressImageFollowsTheDockerfile keeps
// the two equal.
const (
	egressBinary  = "/usr/local/bin/magi-egress"
	egressPlugins = "/opt/magi/plugins/"
	egressUser    = "65532:65532"
)

var (
	egressEnv   = []string{"MAGI_LISTEN=:8080", "MAGI_EGRESS_PROXY_LISTEN=:3128"}
	egressPorts = []string{"8080/tcp", "3128/tcp"}
)

// egressImage pushes an image of the egress proxy: the static base, the
// new proxy binary, and the files of egressPlugins (the plugins and
// SHA256SUMS) from the image at from, the image that the proxy runs now.
// The policy grants each plugin by its digest, so the plugins must keep
// their bytes: a new build of a plugin has another digest, and the proxy
// would not start.
func egressImage(ctx context.Context, rc ReleaseConfig, from, tag string, binary []byte) (string, error) {
	img, err := pullRunning(ctx, rc, from)
	if err != nil {
		return "", fmt.Errorf("the image that egress runs: %w", err)
	}
	files, err := imageFiles(img, egressPlugins)
	if err != nil {
		return "", fmt.Errorf("the plugins of %s: %w", from, err)
	}
	if len(files) == 0 {
		return "", fmt.Errorf("%s has no files in %s", from, egressPlugins)
	}
	files = append(files, layerFile{path: egressBinary, mode: 0o755, body: binary})
	return pushFiles(ctx, rc, rc.BaseImage, "magi/"+egressService, tag, filesOf(files), func(c *v1.Config) {
		c.Entrypoint, c.Cmd, c.User = []string{egressBinary}, nil, egressUser
		setEnv(c, egressEnv)
		if c.ExposedPorts == nil {
			c.ExposedPorts = map[string]struct{}{}
		}
		for _, p := range egressPorts {
			c.ExposedPorts[p] = struct{}{}
		}
	})
}

// imageFiles gives the regular files of img below the directory dir, in
// the order of the file system of the image.
func imageFiles(img v1.Image, dir string) ([]layerFile, error) {
	rc := mutate.Extract(img)
	defer rc.Close()
	tr := tar.NewReader(rc)
	var out []layerFile
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		p := "/" + strings.TrimPrefix(strings.TrimPrefix(h.Name, "./"), "/")
		if h.Typeflag != tar.TypeReg || !strings.HasPrefix(p, dir) || strings.Contains(p, "/../") {
			continue
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		out = append(out, layerFile{path: p, mode: h.Mode & 0o777, body: b})
	}
}

// staticBinary checks that b is an x86-64 ELF executable that needs no
// dynamic loader and no shared library: it has no PT_INTERP segment and no
// DT_NEEDED entry. A static PIE (the default of the musl target of Rust)
// has a dynamic section with no DT_NEEDED entry, and passes.
func staticBinary(b []byte) error {
	f, err := elf.NewFile(bytes.NewReader(b))
	if err != nil {
		return fmt.Errorf("not an ELF file: %w", err)
	}
	if f.Class != elf.ELFCLASS64 || f.Machine != elf.EM_X86_64 {
		return fmt.Errorf("an ELF file for %s %s, not for x86-64", f.Class, f.Machine)
	}
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return fmt.Errorf("it has a program interpreter (PT_INTERP): it is dynamically linked")
		}
	}
	libs, err := f.ImportedLibraries()
	if err != nil {
		return fmt.Errorf("read the dynamic section: %w", err)
	}
	if len(libs) > 0 {
		return fmt.Errorf("it needs the shared libraries %s (DT_NEEDED)", strings.Join(libs, ", "))
	}
	return nil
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

// findRelease gives the release with the reason. found is false only when
// the controller answered and has no such release; a failed call is an
// error.
func (s *System) findRelease(ctx context.Context, reason string) (_ releaseapi.Release, found bool, _ error) {
	res, err := s.Release.List(ctx, releaseapi.ListReleasesRequest{Limit: ptr(uint64(50))})
	if err != nil {
		return releaseapi.Release{}, false, err
	}
	for _, r := range res.Releases {
		if deref(r.Reason) == reason {
			return r, true, nil
		}
	}
	return releaseapi.Release{}, false, nil
}

// reachRelease calls f until the release controller answers it. An error
// of the controller itself (rpc.FromService) is an answer: it goes to the
// caller. A call that does not reach the controller is not: the
// controller can be away while it rolls out itself. reached is false when
// the controller did not answer for releaseAway.
func (s *System) reachRelease(ctx context.Context, note func(string), f func() error) (reached bool, _ error) {
	var since time.Time
	for {
		err := f()
		if err == nil || rpc.FromService(err) {
			return true, err
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if since.IsZero() {
			since = time.Now()
			note("The release controller does not answer. It can be rolling out itself: I wait for it.")
		} else if time.Since(since) >= releaseAway {
			s.Log.Warn("the release controller does not answer", "for", releaseAway, "err", err)
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(releasePoll):
		}
	}
}

// releaseUnknown tells the person that the release controller did not
// answer for releaseAway. id is the release, or "" when the step did not
// find it.
func (s *System) releaseUnknown(ctx context.Context, a workflowapi.Assignment, id string, note func(string)) Result {
	what := "I do not know if a release of this change started."
	if id != "" {
		what = "I do not know the result of release " + id + "."
	}
	msg := fmt.Sprintf("The release controller did not answer for %s. %s Look at the Deployment \"release\" and its log. The change is not published.", releaseAway, what)
	s.report(ctx, a, "normal", "Release result not known", msg)
	out := map[string]string{"release.status": "unknown", "task.result": "release-unknown",
		"release.cause": fmt.Sprintf("the release controller did not answer for %s", releaseAway)}
	if id != "" {
		out["release.id"] = id
	}
	s.roleNotice(ctx, a, out, note)
	return Result{Outcome: "rolled-back", Outputs: out}
}

// roleNotice tells the person to apply the Role of the release
// controller when the change changed it. The image of the controller
// still rolls out with the release.
func (s *System) roleNotice(ctx context.Context, a workflowapi.Assignment, out map[string]string, note func(string)) {
	if !slices.Contains(patchPaths(a.Vars), roleFile) {
		return
	}
	msg := "The Role of the release controller changed: apply " + roleFile
	note(msg)
	s.post(ctx, a, msg)
	out["release.manual"] = "apply " + roleFile
}

// waitRelease waits for the end of release id and reports it. It waits
// for a release controller that does not answer (reachRelease).
func (s *System) waitRelease(ctx context.Context, a workflowapi.Assignment, id string, note func(string)) (Result, error) {
	for {
		var rel releaseapi.Release
		reached, err := s.reachRelease(ctx, note, func() (err error) {
			rel, err = s.Release.Get(ctx, releaseapi.GetReleaseRequest{Id: id})
			return err
		})
		if err != nil {
			return Result{}, err
		}
		if !reached {
			return s.releaseUnknown(ctx, a, id, note), nil
		}
		out := map[string]string{"release.id": id, "release.status": rel.Status}
		if isTerminalRelease(rel.Status) {
			s.renderNotes(ctx, a, rel, out, note)
		}
		switch rel.Status {
		case "succeeded":
			s.report(ctx, a, "low", "Released", fmt.Sprintf("Release %s succeeded. The new version is running.", id))
			out["task.result"] = "released"
			left := undeployedList(a.Vars, rel.Items)
			if names := strings.Join(left, ", "); names != "" {
				note("Not rolled out: " + names + ". Deploy by hand.")
				s.post(ctx, a, "This change also changes "+names+". The release did not roll it out: deploy "+names+" to make the change live.")
				out["release.undeployed"] = names
				s.leftOutEvent(ctx, a, left)
			}
			s.roleNotice(ctx, a, out, note)
			return Result{Outcome: "done", Outputs: out}, nil
		case "rolled-back", "failed":
			msg := ""
			for _, it := range rel.Items {
				msg += deref(it.Message) + " "
			}
			s.report(ctx, a, "normal", "Release failed", fmt.Sprintf("Release %s did not pass and is %s: %s", id, rel.Status, strings.TrimSpace(msg)))
			out["task.result"] = "release-" + rel.Status
			out["release.cause"] = fmt.Sprintf("release %s is %s", id, rel.Status)
			if m := strings.TrimSpace(msg); m != "" {
				out["release.cause"] += ": " + clip(m, 500)
			}
			s.roleNotice(ctx, a, out, note)
			return Result{Outcome: "rolled-back", Outputs: out}, nil
		}
		select {
		case <-ctx.Done():
			return Result{}, ctx.Err()
		case <-time.After(releasePoll):
		}
	}
}

// isTerminalRelease tells if a release is at its end.
func isTerminalRelease(status string) bool {
	return status == "succeeded" || status == "rolled-back" || status == "failed"
}

// renderNotes tells the person which rendered objects the release applied
// (a new Deployment, a new env, a new target) and which objects the render
// no longer has. A release does not delete objects: a person deletes them.
func (s *System) renderNotes(ctx context.Context, a workflowapi.Assignment, rel releaseapi.Release, out map[string]string, note func(string)) {
	if len(rel.Applied) > 0 {
		list := strings.Join(rel.Applied, ", ")
		out["release.applied"] = list
		note("Applied the render of the change: " + list + ".")
		s.post(ctx, a, fmt.Sprintf("Release %s applied the deploy manifests of the change before the images: %s.", rel.Id, list))
	}
	if len(rel.NotRendered) > 0 {
		list := strings.Join(rel.NotRendered, ", ")
		out["release.not_rendered"] = list
		note("Not in the render: " + list + ".")
		s.post(ctx, a, fmt.Sprintf("The installation has objects that the render of the change no longer has: %s. A release does not delete objects: delete them by hand when nothing uses them.", list))
	}
}

// pushImage writes the image base + one layer with /app as the entrypoint.
func pushImage(ctx context.Context, rc ReleaseConfig, base, repo, tag string, binary []byte) (string, error) {
	return pushFiles(ctx, rc, base, repo, tag, filesOf([]layerFile{{path: "/app", mode: 0o755, body: binary}}), func(c *v1.Config) {
		c.Entrypoint, c.Cmd = []string{"/app"}, nil
	})
}

// layerFile is a file of an image layer: an absolute path, owned by root.
type layerFile struct {
	path string
	mode int64
	body []byte
}

// addFile adds a file to an image layer: an absolute path, owned by root,
// its mode, its size, and its content.
type addFile func(path string, mode, size int64, body io.Reader) error

// layerFiles gives the files of an image layer to add, in order. The layer
// reads its files more than once (its digest, its diff id, the push), and
// each read calls layerFiles again: the tar of the layer and its gzip form
// are streams, not two more copies of the files in memory.
type layerFiles func(add addFile) error

// filesOf gives the files as layerFiles.
func filesOf(files []layerFile) layerFiles {
	return func(add addFile) error {
		for _, f := range files {
			if err := add(f.path, f.mode, int64(len(f.body)), bytes.NewReader(f.body)); err != nil {
				return err
			}
		}
		return nil
	}
}

// pushFiles writes the image base + one layer with files, with the
// configuration that config changes.
func pushFiles(ctx context.Context, rc ReleaseConfig, base, repo, tag string, files layerFiles, config func(*v1.Config)) (string, error) {
	baseRef, err := name.ParseReference(base)
	if err != nil {
		return "", err
	}
	baseImg, err := remote.Image(baseRef, remote.WithContext(ctx), remote.WithPlatform(v1.Platform{OS: "linux", Architecture: "amd64"}))
	if err != nil {
		return "", fmt.Errorf("base image: %w", err)
	}
	return pushOn(ctx, rc, baseImg, repo, tag, files, config)
}

// pushOn writes the image baseImg + one layer with files, with the
// configuration that config changes.
func pushOn(ctx context.Context, rc ReleaseConfig, baseImg v1.Image, repo, tag string, files layerFiles, config func(*v1.Config)) (string, error) {
	// Each read of the layer gets a new stream of its tar. A reader that
	// closes the stream early ends the writer with io.ErrClosedPipe.
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(writeLayer(pw, files)) }()
		return pr, nil
	})
	if err != nil {
		return "", err
	}
	img, err := mutate.AppendLayers(baseImg, layer)
	if err != nil {
		return "", err
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		return "", err
	}
	cfg = cfg.DeepCopy()
	config(&cfg.Config)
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

// writeLayer writes the tar of a layer with files to w. Each write gives
// the same bytes: the digest of the layer must match its push.
func writeLayer(w io.Writer, files layerFiles) error {
	tw := tar.NewWriter(w)
	dirs := map[string]bool{}
	err := files(func(p string, mode, size int64, body io.Reader) error {
		rel := strings.TrimPrefix(p, "/")
		// The parent directories go first, so that the layer has them also
		// on a base that does not.
		for i := range rel {
			if d := rel[:i+1]; rel[i] == '/' && !dirs[d] {
				dirs[d] = true
				if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d, Mode: 0o755, ModTime: time.Unix(0, 0)}); err != nil {
					return err
				}
			}
		}
		if err := tw.WriteHeader(&tar.Header{Name: rel, Mode: mode, Size: size, Uid: 0, Gid: 0, ModTime: time.Unix(0, 0)}); err != nil {
			return err
		}
		_, err := io.Copy(tw, body)
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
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

// inferenceInputs are the parts of the repository that go into the
// inference host program (primitives/inference, cmd/magi-inference): its
// module and the modules of lib/ that it uses. A test keeps the list
// equal to the replace lines of primitives/inference/go.mod.
var inferenceInputs = []string{
	"primitives/inference/", "contracts/inference.csil",
	"lib/authn/", "lib/revconn/", "lib/rpc/", "lib/selfupdate/",
}

// InferenceChanged reports whether the change of a run (patch.files)
// touches the inference host program. Then the merge step builds the
// inference host packages, and the rollout makes them the inference host
// release.
func InferenceChanged(vars map[string]string) bool {
	for _, p := range patchPaths(vars) {
		for _, in := range inferenceInputs {
			if p == in || (strings.HasSuffix(in, "/") && strings.HasPrefix(p, in)) {
				return true
			}
		}
	}
	return false
}

// undeployedServices returns the services that a change touches but the
// release does not roll out. It deduplicates and sorts alphabetically.
func undeployedServices(patchFiles []string) []string {
	set := make(map[string]bool)
	for _, p := range patchFiles {
		parts := strings.Split(p, "/")
		switch {
		// The Python files of the image of the apprentice and its
		// Dockerfile touch it. Its tests and its other files do not go into
		// the image.
		case apprenticeSource(p) || p == apprenticeDockerfile:
			set[apprenticeService] = true
		// primitives/<name>/... touches <name>, except apprentice and inference.
		case len(parts) >= 3 && parts[0] == "primitives" && parts[1] != "apprentice" && parts[1] != "inference":
			set[parts[1]] = true
		// contracts/<name>.csil touches <name>, except magi.
		case len(parts) == 2 && strings.HasSuffix(parts[1], ".csil") && parts[1] != "magi.csil":
			set[strings.TrimSuffix(parts[1], ".csil")] = true
		// contracts/<name>.wit is a plugin interface: the egress proxy and
		// its plugins use contracts/egress.wit.
		case len(parts) == 2 && strings.HasSuffix(parts[1], ".wit"):
			set[strings.TrimSuffix(parts[1], ".wit")] = true
		// lib/authn-rs is the token verifier of the Rust services. The Go
		// services do not use it, so it touches only these two.
		case len(parts) >= 3 && parts[0] == "lib" && parts[1] == "authn-rs":
			set[controllerService] = true
			set[egressService] = true
		// lib/ touches all services.
		case len(parts) >= 2 && parts[0] == "lib":
			set["all services"] = true
			// The other files of clients/ and magi/ touch nothing.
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

// undeployedNames returns the comma-separated names of undeployedList, or
// an empty string when there are none.
func undeployedNames(vars map[string]string, released []releaseapi.ReleaseItem) string {
	return strings.Join(undeployedList(vars, released), ", ")
}

// undeployedList returns the services that the change touches and that
// the items of the release did not roll out, sorted. A change of lib/
// names each service that uses lib/.
func undeployedList(vars map[string]string, released []releaseapi.ReleaseItem) []string {
	done := map[string]bool{}
	for _, it := range released {
		done[it.Target] = true
	}
	var left []string
	for _, n := range concreteServices(undeployedServices(patchPaths(vars))) {
		if !done[n] {
			left = append(left, n)
		}
	}
	return left
}

// leftOutTitle starts the title of the health event about the services
// that a release left out. The names of the services follow it, so an
// open event tells which services it names (openLeftOut).
const leftOutTitle = "Deploy by hand: "

// leftOutUrgency is the urgency of that event. A person must act, but
// nothing is lost now: the old version of each service runs. The owner
// selected "normal" on 2026-12-13: not a page, and not a low entry that
// nobody reads (docs/decisions/0025-system-feed.md).
const leftOutUrgency = "normal"

// leftOutEvent sends a health event to the system feed of each admin
// (record 0025) about the services of names, which the release of the run
// left out, with the commands to deploy them by hand. Before this event, a
// message in the conversation of the task told it, and nobody read it: an
// image of egress stayed three weeks old. A service that an open event of
// the admin names is not in a second event while the admin did not
// acknowledge the first. Without admins, the owner of the task gets it.
// A failure is only in the log: the release itself is done.
func (s *System) leftOutEvent(ctx context.Context, a workflowapi.Assignment, names []string) {
	if len(names) == 0 {
		return
	}
	people := s.Cfg.Admins
	if len(people) == 0 && a.Owner != "" {
		people = []string{a.Owner}
	}
	sctx := s.AsService(ctx)
	for _, p := range people {
		open, err := s.openLeftOut(sctx, p)
		if err != nil {
			s.Log.Warn("left-out services: open events", "person", p, "err", err)
			continue
		}
		var left []string
		for _, n := range names {
			if !open[n] {
				left = append(left, n)
			}
		}
		if len(left) == 0 {
			continue
		}
		// The key makes a resumed step safe: it posts nothing new.
		_, err = s.sendNotice(sctx, noticeReq{owner: p, persona: SystemFeed, urgency: leftOutUrgency,
			title: leftOutTitle + strings.Join(left, ", "), text: leftOutText(a, left), key: "release-left-out:" + a.Run + "/" + p})
		if err != nil {
			s.Log.Warn("left-out services: event", "person", p, "err", err)
		}
	}
}

// openLeftOut gives the services that the open left-out events of person
// name. Only Magi posts in the system feed, so its titles are Magi's own.
func (s *System) openLeftOut(ctx context.Context, person string) (map[string]bool, error) {
	res, err := s.Conversation.ListNotices(ctx, conversationapi.ListNoticesRequest{Person: ptr(person), Persona: ptr(SystemFeed),
		Open: ptr(true), Limit: ptr(uint64(noticeLook))})
	if err != nil {
		return nil, err
	}
	open := map[string]bool{}
	for _, n := range res.Notices {
		if n.AckedMs != nil {
			continue
		}
		if rest, ok := strings.CutPrefix(n.Title, leftOutTitle); ok {
			for _, name := range strings.Split(rest, ", ") {
				open[name] = true
			}
		}
	}
	return open, nil
}

// leftOutText is the text of the event: the services, the release, and the
// commands that deploy them by hand (deploy/README.md, "Services that a
// release rolls out").
func leftOutText(a workflowapi.Assignment, names []string) string {
	list := strings.Join(names, ", ")
	task := a.Run
	if t := a.Vars["title"]; t != "" {
		task = fmt.Sprintf("%q (%s)", clip(neutralize(t), 120), a.Run)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "The change of task %s changes %s, and its release did not roll it out. The old version runs until a person deploys it. "+
		"Deploy it from a checkout of the default branch, with the values file of the installation:\n\n", task, list)
	fmt.Fprintf(&b, "tools/build-images.sh %s\npython3 deploy/render.py --images .build/images.env --values VALUES.env --only %s > out.json\nkubectl apply --server-side --field-manager=magi-release -f out.json\n",
		strings.Join(names, " "), strings.Join(names, ","))
	if slices.Contains(names, egressService) {
		if egressPluginsChanged(a.Vars) {
			b.WriteString("\nThe change has new plugins of egress. The policy grants each plugin by its digest: put the digests of /opt/magi/plugins/SHA256SUMS of the new image in the plugin grants (ConfigMap magi-egress-policy) before you apply.\n")
		} else if !handBuilt(a.Vars, egressService) {
			b.WriteString("\nLater releases roll out egress when the release controller has a target for it (deploy/render.py with EGRESS=true) and egress runs an image of the registry of Magi.\n")
		}
	}
	if built := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return !handBuilt(a.Vars, n) }); len(built) > 0 {
		fmt.Fprintf(&b, "\nThe change changes the Dockerfile of %s in more than the COPY lines that a release follows, for example the base image or a build step. "+
			"A release makes this image with no docker build: it puts the new files on the image that runs now. Only tools/build-images.sh makes the new image.\n", strings.Join(built, ", "))
	}
	b.WriteString("\ndeploy/README.md (\"Services that a release rolls out\") tells more.")
	return b.String()
}

// shellQuote quotes s as one word of a POSIX shell.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
