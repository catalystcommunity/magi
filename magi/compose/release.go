package compose

import (
	"archive/tar"
	"bytes"
	"context"
	"debug/elf"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/catalystcommunity/magi/lib/rpc"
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
	BaseImage    string // the base of each image: static binaries only
	Target       string // release target name of the magi Deployment
}

// controllerService is the release controller (primitives/release). A
// change of it builds its image like a Go service, and the release rolls
// it out last: the controller rolls out itself.
const controllerService = "release"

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
			msg := fmt.Sprintf("I did not release this build: release %s of Magi succeeded after it, and this build could take out what that release has. The running Magi has this change only when release %s has it. A later build of the default branch that has this change releases it.", newer.Id, newer.Id)
			out := map[string]string{"release.kept": newer.Id}
			// The next release of Magi does not build a service that its
			// own change does not touch: the person must deploy it.
			if names := strings.Join(concreteServices(ChangedServices(a.Vars)), ", "); names != "" {
				msg += " This change also changes " + names + ": deploy " + names + " to make the change live."
				out["release.undeployed"] = names
			}
			s.post(ctx, a, msg)
			s.roleNotice(ctx, a, out, note)
			return Result{Outcome: "skipped", Outputs: out}, nil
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
	images, refused, err := s.serviceImages(ctx, rc, a, tag, note)
	if err != nil {
		return Result{}, err
	}
	if refused != "" {
		msg := "I did not release this change: " + refused + " Nothing was released or published."
		s.report(ctx, a, "normal", "Release failed", msg)
		return Result{Outcome: "build-failed", Outputs: map[string]string{"release.output": msg, "task.result": "build-failed",
			"release.cause": "Magi did not release the change: " + refused}}, nil
	}
	digest, err := pushImage(ctx, rc, rc.BaseImage, "magi/magi", tag, body)
	if err != nil {
		return Result{}, fmt.Errorf("push image: %w", err)
	}
	image := fmt.Sprintf("%s/magi/magi:%s@%s", rc.PullRegistry, tag, digest)
	images = append(images, releaseapi.TargetImage{Target: rc.Target, Image: image})
	note("Releasing " + image)
	rel, err = s.Release.Create(ctx, releaseapi.CreateReleaseRequest{Images: images, Reason: ptr(reason)})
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

// ChangedServices gives the services that the change of a run touches
// (the run variable patch.files): the names of primitives/<name>, and "all
// services" for a change of lib/. Magi itself is not in the list.
func ChangedServices(vars map[string]string) []string {
	return undeployedServices(patchPaths(vars))
}

// autoServices are the services that a release of Magi rolls out when a
// change touches them: Go services that are one static binary, each with a
// release target (deploy/render.py). handServices use lib/ too, but their
// images come from a Dockerfile: a person deploys them.
var (
	autoServices = []string{"artifacts", "conversation", "identity", "knowledge", "models", "speech", "workflow"}
	handServices = []string{"execution", "source"}
)

// concreteServices replaces "all services" (a change of lib/) with the
// names of the services that use lib/.
func concreteServices(names []string) []string {
	var out []string
	for _, n := range names {
		if n == "all services" {
			out = append(out, autoServices...)
			out = append(out, handServices...)
		} else {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// requiredServices are the services of the change that the release must
// roll out with Magi. The release controller is one of them: a change of
// it does not use lib/, so "all services" does not name it.
func requiredServices(vars map[string]string) []string {
	var out []string
	for _, n := range concreteServices(ChangedServices(vars)) {
		if slices.Contains(autoServices, n) || n == controllerService {
			out = append(out, n)
		}
	}
	return out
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
		Why: "the release step builds the release controller (primitives/release) as a static binary for it: its image has no C library"},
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
// primitive. The release controller ("release") is a Rust program: cargo
// builds it only when it is named, as a static binary for
// x86_64-unknown-linux-musl. Its image has the static base of the Go
// services, with no C library. A build against the C library of the host
// would not start on that base, or on a base with an older C library.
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
case " $names " in *" release "*)
  if [ -f primitives/release/Cargo.toml ]; then
    musl=%[3]s
%[4]s
    # ring has C code. With no musl-gcc, the C compiler of the host builds it.
    command -v musl-gcc >/dev/null || export CC_x86_64_unknown_linux_musl="${CC_x86_64_unknown_linux_musl:-cc}"
    (cd primitives/release && cargo build -q --release --locked --target $musl \
      && cp "${CARGO_TARGET_DIR:-target}/$musl/release/magi-release" "$work/out/svc-release")
    echo "BUILT release"
  fi ;;
esac
case " $names " in *" ALL "*) names=$(cd primitives && for d in */; do echo "${d%%/}"; done) ;; esac
for n in $names; do
  case "$n" in apprentice|inference|ALL) continue ;; esac
  [ -f "primitives/$n/go.mod" ] && [ -d "primitives/$n/cmd/$n" ] || continue
  [ -f "primitives/$n/Dockerfile" ] && continue
  (cd "primitives/$n" && GOWORK=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -buildvcs=false -trimpath -ldflags="-s -w" -o "$work/out/svc-$n" ./cmd/$n)
  echo "BUILT $n"
done`, shellQuote(work), strings.Join(list, " "), muslTarget, RustTargetCheck(rustTarget(muslTarget)))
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
// A service with no target is not released: the notice after the release
// names it.
//
// The release controller sorts its own item last (primitives/release,
// "The release of the controller itself").
//
// Each service of requiredServices must have a build and a target: a
// release of Magi alone would put a new client in front of an old service,
// and the release controller cannot roll back an item that it never got.
// The build of the release controller must be a static binary
// (staticBinary). refused tells why the release must not start; nothing
// was pushed then.
func (s *System) serviceImages(ctx context.Context, rc ReleaseConfig, a workflowapi.Assignment, tag string, note func(string)) (images []releaseapi.TargetImage, refused string, err error) {
	names := requiredServices(a.Vars)
	if len(names) == 0 {
		return nil, "", nil
	}
	ts, err := s.Release.ListTargets(ctx, releaseapi.ListTargetsRequest{})
	if err != nil {
		return nil, "", fmt.Errorf("release targets: %w", err)
	}
	known := map[string]bool{}
	for _, t := range ts.Targets {
		known[t.Name] = true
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
	bodies := map[string][]byte{}
	for _, n := range names {
		got, err := s.Artifacts.Get(ctx, artifactsapi.GetRequest{Digest: a.Vars["build.service."+n]})
		if err != nil {
			return nil, "", fmt.Errorf("read build of %s: %w", n, err)
		}
		bodies[n] = got.Body
	}
	// The other services are Go programs that the build script builds
	// with CGO_ENABLED=0. The controller is built by cargo: a build
	// against the C library of the host would fail at start on the static
	// base, and then each rollout of the controller would roll back.
	if b, ok := bodies[controllerService]; ok {
		if err := staticBinary(b); err != nil {
			return nil, fmt.Sprintf("the build of the release controller is not a static linux/amd64 binary (%v). The image base has no C library, so it would not start. Build it for %s: tools/install-runner.sh adds that Rust target to a runner.", err, muslTarget), nil
		}
	}
	var out []releaseapi.TargetImage
	for _, n := range names {
		digest, err := pushImage(ctx, rc, rc.BaseImage, "magi/"+n, tag, bodies[n])
		if err != nil {
			return nil, "", fmt.Errorf("push image of %s: %w", n, err)
		}
		note("Releasing " + n)
		out = append(out, releaseapi.TargetImage{Target: n, Image: fmt.Sprintf("%s/magi/%s:%s@%s", rc.PullRegistry, n, tag, digest)})
	}
	return out, "", nil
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
		switch rel.Status {
		case "succeeded":
			s.report(ctx, a, "low", "Released", fmt.Sprintf("Release %s succeeded. The new version is running.", id))
			out["task.result"] = "released"
			names := undeployedNames(a.Vars, rel.Items)
			if names != "" {
				note("Not rolled out: " + names + ". Deploy by hand.")
				s.post(ctx, a, "This change also changes "+names+". The release did not roll it out: deploy "+names+" to make the change live.")
				out["release.undeployed"] = names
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

// pushImage writes the image base + one layer with /app as the entrypoint.
func pushImage(ctx context.Context, rc ReleaseConfig, base, repo, tag string, binary []byte) (string, error) {
	baseRef, err := name.ParseReference(base)
	if err != nil {
		return "", err
	}
	baseImg, err := remote.Image(baseRef, remote.WithContext(ctx), remote.WithPlatform(v1.Platform{OS: "linux", Architecture: "amd64"}))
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
	img, err := mutate.AppendLayers(baseImg, layer)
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

// inferenceInputs are the parts of the repository that go into the
// inference host program (primitives/inference, cmd/magi-inference): its
// module, the modules of lib/ that it uses, and the generated client of a
// different primitive that its command uses. A test keeps the list equal
// to the replace lines of primitives/inference/go.mod.
var inferenceInputs = []string{
	"primitives/inference/", "contracts/inference.csil",
	"lib/authn/", "lib/revconn/", "lib/rpc/", "lib/selfupdate/",
	"primitives/identity/api/", "contracts/identity.csil",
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

// undeployedNames returns the comma-separated names of the services that
// the change touches and that the items of the release did not roll out,
// or an empty string when there are none. "all services" stays when a
// change of lib/ was released with only some of the services.
func undeployedNames(vars map[string]string, released []releaseapi.ReleaseItem) string {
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
	return strings.Join(left, ", ")
}

// shellQuote quotes s as one word of a POSIX shell.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
