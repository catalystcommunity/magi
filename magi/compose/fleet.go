package compose

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	artifactsapi "github.com/catalystcommunity/magi/primitives/artifacts/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
	workflowapi "github.com/catalystcommunity/magi/primitives/workflow/api"
)

// ScopeOperate lets a caller make operator calls: runner and app releases.
const ScopeOperate = "magi:operate"

// A runner that has not said hello for this long is not connected.
const runnerGone = 3 * time.Minute

// runnerHello is the interval that runners say hello (magi/runner/update.go).
// Package compose cannot import magi/runner, so it uses the same value.
const runnerHello = 15 * time.Second

// runnerWait is how long Magi waits for runners to say hello after start.
const runnerWait = 30 * time.Second

// fleet is what Magi knows about its runners. Runners say hello every 15
// seconds (magi/runner/update.go), so the registry fills again soon after
// Magi restarts.
type fleet struct {
	mu      sync.Mutex
	runners map[string]magiapi.RunnerInfo
}

func (f *fleet) seen(info magiapi.RunnerInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.runners == nil {
		f.runners = map[string]magiapi.RunnerInfo{}
	}
	f.runners[info.Name] = info
}

// connected returns the runners that said hello recently, by name.
func (f *fleet) connected() []magiapi.RunnerInfo {
	f.mu.Lock()
	defer f.mu.Unlock()
	cut := uint64(time.Now().Add(-runnerGone).UnixMilli())
	var out []magiapi.RunnerInfo
	for _, r := range f.runners {
		if r.SeenMs >= cut {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (f *fleet) get(name string) (magiapi.RunnerInfo, bool) {
	for _, r := range f.connected() {
		if r.Name == name {
			return r, true
		}
	}
	return magiapi.RunnerInfo{}, false
}

// repoFactsMax limits the text of one fact of a repository: the facts go
// into the context of a persona turn.
const repoFactsMax = 400

// keepRepoFacts keeps the facts of the repositories that the runner has,
// with a limit on each text, and with a title pattern only when it is a
// regular expression.
func keepRepoFacts(facts []magiapi.RepoFacts, repos []string) []magiapi.RepoFacts {
	cut := func(v *string) *string {
		if v == nil || strings.TrimSpace(*v) == "" {
			return nil
		}
		return ptr(clip(strings.TrimSpace(*v), repoFactsMax))
	}
	var out []magiapi.RepoFacts
	for _, f := range facts {
		if !slices.Contains(repos, f.Name) {
			continue
		}
		f.Description, f.TitleRule = cut(f.Description), cut(f.TitleRule)
		if f.Gate != nil && !slices.Contains(gateNames, *f.Gate) {
			f.Gate = nil
		}
		f.Gates = slices.DeleteFunc(slices.Clone(f.Gates), func(g string) bool { return !slices.Contains(gateNames, g) })
		if f.TitlePattern != nil {
			if _, err := regexp.Compile(*f.TitlePattern); err != nil || len(*f.TitlePattern) > repoFactsMax {
				f.TitlePattern = nil
			}
		}
		out = append(out, f)
	}
	return out
}

// readOnlyRefusal refuses work of the kind what (a code change, a
// release) in repo when a connected runner tells that repo is read-only.
// Such a repository is for investigations and studies only.
func (s *System) readOnlyRefusal(repo, what string) error {
	for _, r := range s.fleet.connected() {
		for _, f := range r.RepoFacts {
			if f.Name == repo && deref(f.ReadOnly) {
				return rpc.Invalid("the repository %s is read-only on runner %s: it is for investigations and studies only, so Magi does not start %s for it", repo, r.Name, what)
			}
		}
	}
	return nil
}

// repos gives the repositories of the connected runners, by name, each
// with the facts of the first runner that tells some. A runner that
// publishes the repository is first.
func (f *fleet) repos() []magiapi.RepoFacts {
	byName := map[string]magiapi.RepoFacts{}
	connected := f.connected()
	// The runner that publishes a repository knows its pull requests and
	// its checks, and thus its gate: its facts come first.
	for _, publishes := range []bool{true, false} {
		for _, r := range connected {
			for _, name := range r.Repos {
				if _, ok := byName[name]; !ok && !publishes {
					byName[name] = magiapi.RepoFacts{Name: name}
				}
			}
			for _, facts := range r.RepoFacts {
				if slices.Contains(r.Publishes, facts.Name) != publishes {
					continue
				}
				if have, ok := byName[facts.Name]; !ok || (have.Description == nil && have.TitlePattern == nil && have.TitleRule == nil && have.Gate == nil) {
					byName[facts.Name] = facts
				}
			}
		}
	}
	out := make([]magiapi.RepoFacts, 0, len(byName))
	for _, v := range byName {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// repoNames gives the names of the repositories for a message.
func (s *System) repoNames() string {
	var n []string
	for _, r := range s.fleet.repos() {
		n = append(n, r.Name)
	}
	if len(n) == 0 {
		return "none"
	}
	return strings.Join(n, ", ")
}

// titleRule checks the title of a task against the rule of its
// repository (RepoFacts.title_pattern). The title is the subject of the
// commits of the task, and the CI of a repository can refuse a commit
// with another subject. The error tells the rule, so that the one who
// starts the task can give a title that agrees.
func (s *System) titleRule(repo, title string) error {
	for _, f := range s.fleet.repos() {
		if f.Name != repo || f.TitlePattern == nil {
			continue
		}
		re, err := regexp.Compile(*f.TitlePattern)
		if err != nil || re.MatchString(strings.TrimSpace(title)) {
			return nil
		}
		rule := deref(f.TitleRule)
		if rule == "" {
			rule = "the title must match " + *f.TitlePattern
		}
		return rpc.Invalid("the task did not start: the title %q does not agree with the rule for titles of the repository %s. The rule: %s Start the task again with a title that agrees",
			title, repo, rule)
	}
	return nil
}

// gateNames are the gates of a change (runner/gate.go).
var gateNames = []string{"task", "ci", "review"}

// gateWords tells a gate in words, for a persona and a person.
func gateWords(gate string) string {
	switch gate {
	case "ci":
		return "the checks of its pull request approve a change, and no person reviews it"
	case "review":
		return "a person reviews the pull request of a change on the forge of the repository (GitHub or VCSStar)"
	case "task":
		return "a person approves a change in Magi, at the review step of the task"
	}
	return ""
}

// checksApprove matches the words of a person that make the checks the
// only gate of a change: the checks or the CI by name, a merge with a
// condition, or no review.
var checksApprove = regexp.MustCompile(`(?i)\b(ci|checks?|pipeline|auto-?merge)\b|\bmerge\b[^.!?\n]{0,30}\b(yourself|when|once|after|as soon as|if)\b|(\b(no|without|skip|not need)|n't need)\b[^.!?\n]{0,40}\b(review\w*|approv\w*)\b`)

// queueWords matches a message that asks to work through the tasks of a
// project: "work through", "burn down", "do the open tasks", "one at a
// time".
var queueWords = regexp.MustCompile(`(?i)\b(work|go|get)(ing)? through\b|\bburn(ing)?[- ]?down\b|\b(do|finish|complete|tackle|clear|work on)\b[^.!?\n]{0,40}\btasks\b|\bqueue\b|\bone (at a|by one|after the other)\b`)

// asksForQueue is true when the message of the person can ask for a queue
// of tasks.
func asksForQueue(text string) bool { return queueWords.MatchString(text) }

// saysChecksApprove is true when the message of the person can ask for a
// change that no person reviews.
func saysChecksApprove(text string) bool { return checksApprove.MatchString(text) }

// taskGateWords tells the gate of one task in words.
func taskGateWords(gate string) string {
	switch gate {
	case "ci":
		return "the checks of its pull request approve it, and no person reviews it"
	case "review":
		return "a person reviews its pull request on the forge of the repository (GitHub or VCSStar)"
	case "task":
		return "a person approves it in Magi, at the review step of the task"
	}
	return ""
}

// taskGate gives the gate of a task in repo that the runner publisher
// publishes: the gate that the task asks for, when the repository permits
// it, or the gate of the repository for "". The pull requests and the
// checks of a repository are in the configuration of the runner that
// publishes it, so its facts decide. "" means that no runner tells a gate:
// the task then ends at its review step.
func (s *System) taskGate(publisher, repo, asked string) (string, error) {
	if asked != "" && !slices.Contains(gateNames, asked) {
		return "", rpc.Invalid("the task did not start: the approval %q is not known. Use one of %s, or none for the rule of the repository", asked, strings.Join(gateNames, ", "))
	}
	facts := magiapi.RepoFacts{}
	if info, ok := s.fleet.get(publisher); ok {
		for _, f := range info.RepoFacts {
			if f.Name == repo {
				facts = f
			}
		}
	}
	switch {
	case asked == "":
		return deref(facts.Gate), nil
	case asked == "task" || slices.Contains(facts.Gates, asked):
		return asked, nil
	}
	return "", rpc.Invalid("the task did not start: the repository %s does not permit the approval %q (it permits %s). Start the task again with no approval, or with one that the repository permits",
		repo, asked, strings.Join(append([]string{"task"}, slices.DeleteFunc(slices.Clone(facts.Gates), func(g string) bool { return g == "task" })...), ", "))
}

// repoGate gives the gate of a repository, "" when no runner tells it.
func (s *System) repoGate(repo string) string {
	for _, f := range s.fleet.repos() {
		if f.Name == repo {
			return deref(f.Gate)
		}
	}
	return ""
}

// repoContext gives the repositories for a persona turn, when the
// installation has more than one: with one repository there is nothing to
// choose. Each line has the name and what the runner tells about it.
func (s *System) repoContext() string {
	if len(s.fleet.repos()) < 2 {
		return ""
	}
	return s.repoLines()
}

// repoLines gives one line for each repository of the connected runners:
// the name and what the runner tells about it.
func (s *System) repoLines() string {
	var b strings.Builder
	for _, r := range s.fleet.repos() {
		fmt.Fprintf(&b, "- %s", r.Name)
		if d := deref(r.Description); d != "" {
			fmt.Fprintf(&b, ": %s", d)
		}
		if t := deref(r.TitleRule); t != "" {
			fmt.Fprintf(&b, " Rule for the title of a task: %s", t)
		}
		if g := gateWords(deref(r.Gate)); g != "" {
			fmt.Fprintf(&b, " Approval: %s.", g)
		}
		b.WriteString("\n")
	}
	return b.String()
}

// chooseRunner picks the runner that does the work of a task in repo. An
// explicit runner must be connected and have the repository. "" means
// that Magi itself does the work (no runners).
func (s *System) chooseRunner(runner, repo string) (string, error) {
	if runner == "" {
		// The default runner does the work when it has the repository, or
		// when it is not connected now (it can be back when the step
		// starts). When it is connected without the repository, a runner
		// that has it does the work.
		info, ok := s.fleet.get(s.Cfg.Runner)
		if s.Cfg.Runner == "" || !ok || slices.Contains(info.Repos, repo) {
			return s.Cfg.Runner, nil
		}
		for _, r := range s.fleet.connected() {
			if slices.Contains(r.Repos, repo) {
				return r.Name, nil
			}
		}
		return "", rpc.Invalid("no runner has the repository %s. The repositories are: %s", repo, s.repoNames())
	}
	info, ok := s.fleet.get(runner)
	if !ok {
		return "", rpc.Invalid("runner %s is not connected (connected: %s)", runner, s.runnerNames())
	}
	if !slices.Contains(info.Repos, repo) {
		return "", rpc.Invalid("runner %s has no repository %s", runner, repo)
	}
	return runner, nil
}

// runnerNames gives the names of the connected runners for a message.
func (s *System) runnerNames() string {
	var n []string
	for _, r := range s.fleet.connected() {
		n = append(n, r.Name)
	}
	if len(n) == 0 {
		return "none"
	}
	return strings.Join(n, ", ")
}

// chooseRunners picks the runner that works on a change and the runner
// that publishes it. An explicit runner must be connected and have the
// repository. The publisher must be approved: its token has the scope
// ScopePublish. The Publishes list of a runner tells only that its
// configuration can push the repository; a runner reports it, so it does
// not approve the runner.
func (s *System) chooseRunners(runner, repo string) (string, string, error) {
	runner, err := s.chooseRunner(runner, repo)
	if err != nil {
		return "", "", err
	}
	if runner == "" {
		return "", "", nil
	}
	can := func(r magiapi.RunnerInfo) bool { return r.CanPublish && slices.Contains(r.Publishes, repo) }
	publisher := s.Cfg.Publisher
	if publisher != "" {
		if info, ok := s.fleet.get(publisher); ok && !info.CanPublish {
			return "", "", rpc.Invalid("the publisher %s (PUBLISHER) cannot publish %s: its token has no scope %s", publisher, repo, ScopePublish)
		}
	} else if info, ok := s.fleet.get(runner); !ok || can(info) {
		// A runner that is not connected now can be back when the step
		// starts. Magi does not know its token yet: Claim refuses the
		// publish step to a runner without ScopePublish.
		publisher = runner
	} else {
		for _, r := range s.fleet.connected() {
			if can(r) {
				publisher = r.Name
				break
			}
		}
	}
	if publisher == "" {
		return "", "", rpc.Invalid("no connected runner can publish %s: a publisher has \"publish\": true for the repository and a token with the scope %s (connected: %s)",
			repo, ScopePublish, s.runnerNames())
	}
	return runner, publisher, nil
}

// isOperator reports whether the caller can make operator calls.
func (s *System) isOperator(ctx context.Context) error {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return err
	}
	if p.Has(ScopeOperate) || slices.Contains(s.Cfg.Admins, p.Subject) {
		return nil
	}
	return rpc.Denied("an operator call needs scope %s", ScopeOperate)
}

// fleetProgram is a program that Magi releases to the machines of its
// fleet (lib/selfupdate): the runners and the inference hosts. Each one
// has its own packages and releases.
type fleetProgram struct {
	name                     string // in messages
	packageKind, releaseKind string // artifact labels
	// vars is the prefix of the task variables of the packages that the
	// merge step built (runner.Program.Name).
	vars string
	// versionOut and keptOut are the outputs of the rollout step: the new
	// release, or the newer release that stays.
	versionOut, keptOut string
	// rolledOut tells the person about the new release (%s: the version).
	rolledOut string
}

var (
	runnerProgram = fleetProgram{name: "runner", packageKind: kindRunnerPackage, releaseKind: kindRunnerRelease,
		vars: "runner", versionOut: "rollout.version", keptOut: "rollout.kept",
		rolledOut: "The runner code changed, so runners update to %s when they are idle. A runner that fails its test goes back to its old release."}
	inferenceProgram = fleetProgram{name: "inference host", packageKind: kindInferencePackage, releaseKind: kindInferenceRelease,
		vars: "inference", versionOut: "rollout.inference", keptOut: "rollout.inference.kept",
		rolledOut: "The inference host code changed, so the inference hosts update to %s when no request is in flight. A host that fails to start the new version goes back to its old one."}
)

// fleetRelease is the manifest of a release of a fleet program. Packages
// maps "<os>/<arch>" to the package digest.
type fleetRelease struct {
	Version  string            `json:"version"`
	Packages map[string]string `json:"packages"`
	// setMs is when the release was set. It is not in the stored record.
	setMs uint64
}

// Artifact labels of fleet records. Magi owns these artifacts.
const (
	kindRunnerPackage    = "runner-package"
	kindRunnerRelease    = "runner-release"
	kindInferencePackage = "inference-package"
	kindInferenceRelease = "inference-release"
	kindAppRelease       = "app-release"
)

func (s *System) putFleetPackage(ctx context.Context, p fleetProgram, version, goos, arch string, body []byte) (string, error) {
	if version == "" || goos == "" || arch == "" || len(body) == 0 {
		return "", rpc.Invalid("version, os, arch, and body are required")
	}
	a, err := s.Artifacts.Put(s.AsService(ctx), artifactsapi.PutRequest{MediaType: "application/gzip", Body: body,
		Labels: map[string]string{"kind": p.packageKind, "version": version, "os": goos, "arch": arch}})
	if err != nil {
		return "", err
	}
	return a.Digest, nil
}

// fleetPackages returns the package digests of version of p by "<os>/<arch>".
func (s *System) fleetPackages(ctx context.Context, p fleetProgram, version string) (map[string]string, error) {
	res, err := s.Artifacts.List(s.AsService(ctx), artifactsapi.ListRequest{LabelKey: ptr("version"), LabelValue: ptr(version), Limit: ptr(uint64(100))})
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, a := range res.Artifacts {
		if a.Labels["kind"] == p.packageKind {
			key := a.Labels["os"] + "/" + a.Labels["arch"]
			if _, ok := out[key]; !ok { // newest first
				out[key] = a.Digest
			}
		}
	}
	return out, nil
}

// setFleetRelease makes version the release of p that the machines run.
func (s *System) setFleetRelease(ctx context.Context, p fleetProgram, version string) (fleetRelease, error) {
	pk, err := s.fleetPackages(ctx, p, version)
	if err != nil {
		return fleetRelease{}, err
	}
	if len(pk) == 0 {
		return fleetRelease{}, rpc.Invalid("%s release %s has no packages", p.name, version)
	}
	rel := fleetRelease{Version: version, Packages: pk}
	b, _ := json.Marshal(rel)
	if _, err := s.Artifacts.Put(s.AsService(ctx), artifactsapi.PutRequest{MediaType: "application/json", Body: b,
		Labels: map[string]string{"kind": p.releaseKind, "version": version}}); err != nil {
		return fleetRelease{}, err
	}
	s.Log.Info("fleet release set", "program", p.name, "version", version, "packages", len(pk))
	return rel, nil
}

// fleetRelease returns the newest release of p, if one is set.
func (s *System) fleetRelease(ctx context.Context, p fleetProgram) (fleetRelease, bool, error) {
	sctx := s.AsService(ctx)
	res, err := s.Artifacts.List(sctx, artifactsapi.ListRequest{LabelKey: ptr("kind"), LabelValue: ptr(p.releaseKind), Limit: ptr(uint64(1))})
	if err != nil || len(res.Artifacts) == 0 {
		return fleetRelease{}, false, err
	}
	g, err := s.Artifacts.Get(sctx, artifactsapi.GetRequest{Digest: res.Artifacts[0].Digest})
	if err != nil {
		return fleetRelease{}, false, err
	}
	var rel fleetRelease
	if err := json.Unmarshal(g.Body, &rel); err != nil {
		return fleetRelease{}, false, fmt.Errorf("%s release manifest: %w", p.name, err)
	}
	rel.setMs = res.Artifacts[0].CreatedMs
	return rel, true, nil
}

// fleetUpdate gives the update for a machine of p that runs version on
// goos/arch and that reported updateError, or nil when it runs the
// release, or when the release has no package for it. A machine that went
// back from the release does not get it again.
func (s *System) fleetUpdate(ctx context.Context, p fleetProgram, version, goos, arch, updateError string) (*fleetOffer, error) {
	rel, ok, err := s.fleetRelease(ctx, p)
	if err != nil || !ok || rel.Version == version || strings.Contains(updateError, rel.Version) {
		return nil, err
	}
	d, ok := rel.Packages[goos+"/"+arch]
	if !ok {
		return nil, nil
	}
	a, err := s.Artifacts.Stat(s.AsService(ctx), artifactsapi.StatRequest{Digest: d})
	if err != nil {
		return nil, err
	}
	return &fleetOffer{version: rel.Version, digest: d, size: a.Size}, nil
}

type fleetOffer struct {
	version, digest string
	size            uint64
}

// fleetPackage gives the package of version of p for goos/arch.
func (s *System) fleetPackage(ctx context.Context, p fleetProgram, version, goos, arch string) (string, []byte, error) {
	pk, err := s.fleetPackages(ctx, p, version)
	if err != nil {
		return "", nil, err
	}
	d, ok := pk[goos+"/"+arch]
	if !ok {
		return "", nil, rpc.NotFound("%s release %s has no package for %s/%s", p.name, version, goos, arch)
	}
	b, err := s.fleetArtifact(ctx, d, p.packageKind)
	return d, b, err
}

func (s *System) putAppRelease(ctx context.Context, req magiapi.PutAppReleaseRequest) (magiapi.AppRelease, error) {
	if req.VersionCode == 0 || len(req.Body) == 0 {
		return magiapi.AppRelease{}, rpc.Invalid("version_code and body are required")
	}
	if cur, ok, err := s.appRelease(ctx); err != nil {
		return magiapi.AppRelease{}, err
	} else if ok && cur.VersionCode >= req.VersionCode {
		return magiapi.AppRelease{}, rpc.Conflict("version_code %d is not newer than %d", req.VersionCode, cur.VersionCode)
	}
	labels := map[string]string{"kind": kindAppRelease, "version_code": strconv.FormatUint(req.VersionCode, 10), "version_name": req.VersionName}
	if t := deref(req.Task); t != "" {
		labels["task"] = t
	}
	a, err := s.Artifacts.Put(s.AsService(ctx), artifactsapi.PutRequest{MediaType: "application/vnd.android.package-archive", Body: req.Body, Labels: labels})
	if err != nil {
		return magiapi.AppRelease{}, err
	}
	s.Log.Info("app release", "version_code", req.VersionCode, "version_name", req.VersionName, "size", a.Size, "task", deref(req.Task))
	rel := magiapi.AppRelease{VersionCode: req.VersionCode, VersionName: req.VersionName, Digest: a.Digest, Size: a.Size}
	s.announceAppRelease(ctx, rel)
	return rel, nil
}

// announceAppRelease sends a notice to each phone that reported an older
// build, in the system feed of its person: an app update needs no action.
// The notice wakes the phone, and the answer of wait-notices has the
// new build, so the app downloads it at once. A phone that never reported a
// build gets no notice: it can be a client that is not this app. The app
// installs the build only when the person says so.
func (s *System) announceAppRelease(ctx context.Context, rel magiapi.AppRelease) {
	res, err := s.Conversation.ListDevices(s.AsService(ctx), conversationapi.ListDevicesRequest{All: ptr(true)})
	if err != nil {
		s.Log.Warn("app release: list devices", "err", err)
		return
	}
	for _, d := range res.Devices {
		if d.Kind != "phone" || deref(d.AppBuild) == 0 || deref(d.AppBuild) >= rel.VersionCode {
			continue
		}
		_, err := s.sendNotice(ctx, noticeReq{owner: d.Person, persona: SystemFeed, urgency: happened, device: d.Id,
			title: "App update",
			text:  fmt.Sprintf("A new build of the Magi app is ready (%s). Your phone %q downloads it and then asks you to install it.", rel.VersionName, d.Name),
			key:   fmt.Sprintf("app-release:%d/%s/%s", rel.VersionCode, d.Person, d.Id)})
		if err != nil {
			s.Log.Warn("app release: notice", "device", d.Id, "err", err)
		}
	}
}

// appUpdateEvent tells what changed on a device for the newest app
// release: the device runs the build now ("App installed"), or it gives a
// new reason that the update did not install ("App not installed"). what
// is the end of the sentence "Task ... ...". The reason is text of a
// client, so it is cut and has no marks of the prompt.
func appUpdateEvent(before, after conversationapi.Device, rel magiapi.AppRelease) (report, what string) {
	switch {
	case deref(before.AppBuild) < rel.VersionCode && deref(after.AppBuild) >= rel.VersionCode:
		return "App installed", fmt.Sprintf("has its app build on the %s %q: it runs build %d (%s) now",
			after.Kind, neutralize(after.Name), deref(after.AppBuild), neutralize(deref(after.AppVersion)))
	case deref(after.UpdateError) != "" && deref(after.UpdateError) != deref(before.UpdateError) && deref(after.AppBuild) < rel.VersionCode:
		return "App not installed", fmt.Sprintf("has an app build that did not install on the %s %q. The phone gives this reason: %s",
			after.Kind, neutralize(after.Name), clip(neutralize(deref(after.UpdateError)), 300))
	}
	return "", ""
}

// appUpdated starts a turn of the persona of the task that made the newest
// app release, when a device of the owner of that task runs the build or
// fails to install it.
func (s *System) appUpdated(ctx context.Context, before, after conversationapi.Device) {
	rel, task, ok, err := s.appReleaseTask(ctx)
	if err != nil || !ok || task == "" {
		return
	}
	report, what := appUpdateEvent(before, after, rel)
	if report == "" {
		return
	}
	run, err := s.Workflow.GetRun(s.AsService(ctx), workflowapi.GetRunRequest{Id: task})
	if err != nil {
		s.Log.Warn("app update: the task of the release", "task", task, "err", err)
		return
	}
	if run.Owner != after.Person {
		// The phone of a different person: the notice of the release was enough.
		return
	}
	s.Log.Info("app update", "task", task, "device", after.Id, "event", report)
	s.wakeFor(ctx, workflowapi.Assignment{Run: run.Id, Owner: run.Owner, Vars: run.Vars}, fmt.Sprintf("%s %d %s", report, rel.VersionCode, after.Id), what)
}

// appRelease returns the app release with the highest version code.
func (s *System) appRelease(ctx context.Context) (magiapi.AppRelease, bool, error) {
	rel, _, ok, err := s.appReleaseTask(ctx)
	return rel, ok, err
}

// appReleaseTask is appRelease with the task that made the release ("" for
// a release of an operator).
func (s *System) appReleaseTask(ctx context.Context) (magiapi.AppRelease, string, bool, error) {
	res, err := s.Artifacts.List(s.AsService(ctx), artifactsapi.ListRequest{LabelKey: ptr("kind"), LabelValue: ptr(kindAppRelease), Limit: ptr(uint64(20))})
	if err != nil {
		return magiapi.AppRelease{}, "", false, err
	}
	var best magiapi.AppRelease
	task := ""
	for _, a := range res.Artifacts {
		vc, _ := strconv.ParseUint(a.Labels["version_code"], 10, 64)
		if vc > best.VersionCode {
			best = magiapi.AppRelease{VersionCode: vc, VersionName: a.Labels["version_name"], Digest: a.Digest, Size: a.Size}
			task = a.Labels["task"]
		}
	}
	return best, task, best.VersionCode > 0, nil
}

// fleetArtifact returns the body of a fleet artifact of the given kind.
func (s *System) fleetArtifact(ctx context.Context, digest, kind string) ([]byte, error) {
	g, err := s.Artifacts.Get(s.AsService(ctx), artifactsapi.GetRequest{Digest: digest})
	if err != nil {
		return nil, err
	}
	if g.Artifact.Labels["kind"] != kind {
		return nil, rpc.NotFound("no %s %s", kind, digest)
	}
	return g.Body, nil
}

// MagiService operations.

// GetAccess tells a client what the caller can do. The answer is only for
// the interface: a client shows or hides links with it, and the server
// checks each call again.
func (m *Service) GetAccess(ctx context.Context, _ magiapi.GetAccessRequest) (magiapi.Access, error) {
	p, err := rpc.Caller(ctx)
	if err != nil {
		return magiapi.Access{}, err
	}
	return magiapi.Access{Subject: p.Subject, Operator: m.S.isOperator(ctx) == nil}, nil
}

func (m *Service) ListRunners(ctx context.Context, _ magiapi.ListRunnersRequest) (magiapi.ListRunnersResponse, error) {
	if _, err := rpc.Caller(ctx); err != nil {
		return magiapi.ListRunnersResponse{}, err
	}
	out := magiapi.ListRunnersResponse{Runners: m.S.fleet.connected()}
	if out.Runners == nil {
		out.Runners = []magiapi.RunnerInfo{}
	}
	if rel, ok, err := m.S.fleetRelease(ctx, runnerProgram); err == nil && ok {
		out.Release = ptr(rel.Version)
	}
	if !m.S.started.IsZero() {
		out.StartedMs = ptr(uint64(m.S.started.UnixMilli()))
	}
	return out, nil
}

func (m *Service) PutRunnerPackage(ctx context.Context, req magiapi.PutRunnerPackageRequest) (magiapi.PutRunnerPackageResponse, error) {
	if err := m.S.isOperator(ctx); err != nil {
		return magiapi.PutRunnerPackageResponse{}, err
	}
	d, err := m.S.putFleetPackage(ctx, runnerProgram, req.Version, req.Os, req.Arch, req.Body)
	return magiapi.PutRunnerPackageResponse{Digest: d}, err
}

func (m *Service) SetRunnerRelease(ctx context.Context, req magiapi.SetRunnerReleaseRequest) (magiapi.SetRunnerReleaseResponse, error) {
	if err := m.S.isOperator(ctx); err != nil {
		return magiapi.SetRunnerReleaseResponse{}, err
	}
	rel, err := m.S.setFleetRelease(ctx, runnerProgram, req.Version)
	if err != nil {
		return magiapi.SetRunnerReleaseResponse{}, err
	}
	out := magiapi.SetRunnerReleaseResponse{Version: rel.Version, Packages: []string{}}
	for k := range rel.Packages {
		out.Packages = append(out.Packages, k)
	}
	sort.Strings(out.Packages)
	return out, nil
}

func (m *Service) PutAppRelease(ctx context.Context, req magiapi.PutAppReleaseRequest) (magiapi.AppRelease, error) {
	if err := m.S.isOperator(ctx); err != nil {
		return magiapi.AppRelease{}, err
	}
	return m.S.putAppRelease(ctx, req)
}

func (m *Service) GetAppRelease(ctx context.Context, _ magiapi.GetAppReleaseRequest) (magiapi.GetAppReleaseResponse, error) {
	if _, err := rpc.Caller(ctx); err != nil {
		return magiapi.GetAppReleaseResponse{}, err
	}
	rel, ok, err := m.S.appRelease(ctx)
	if err != nil || !ok {
		return magiapi.GetAppReleaseResponse{}, err
	}
	return magiapi.GetAppReleaseResponse{Release: &rel}, nil
}

func (m *Service) GetAppPackage(ctx context.Context, req magiapi.GetAppPackageRequest) (magiapi.GetAppPackageResponse, error) {
	if _, err := rpc.Caller(ctx); err != nil {
		return magiapi.GetAppPackageResponse{}, err
	}
	b, err := m.S.fleetArtifact(ctx, req.Digest, kindAppRelease)
	return magiapi.GetAppPackageResponse{Body: b}, err
}
