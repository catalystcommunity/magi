// Package update keeps an inference host on the inference host release of
// Magi (InferenceReleaseService, lib/selfupdate; README.md, "Updates").
package update

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sync"
	"time"

	"github.com/catalystcommunity/magi/lib/selfupdate"
	api "github.com/catalystcommunity/magi/primitives/inference/api"
)

// Program is the name of the program file in a package.
const Program = "magi-inference"

// EnvSupervised tells the host that a supervisor runs it
// (magi-inference supervise). Only a supervised host updates itself.
const EnvSupervised = "MAGI_INFERENCE_SUPERVISED"

// Timing of the hellos and of the switch.
var (
	// HelloEvery is the time between two hellos. A host also says hello
	// each time it connects to Magi (revconn), so it learns of a new
	// release soon after a release of Magi.
	HelloEvery = 5 * time.Minute
	// helloRetry is the time to the next hello after a failed one.
	helloRetry = 30 * time.Second
	// DrainWait is how long the switch waits for a moment with no request
	// in flight. Then the host takes no new request and waits for the
	// requests in flight to end.
	DrainWait = 10 * time.Minute
)

// Updater says hello to Magi and installs the release that Magi gives.
type Updater struct {
	Dir     selfupdate.Dir
	Version string // the release that runs
	Magi    *api.InferenceReleaseClient
	// Supervised: a supervisor runs the host. Without one, the host tells
	// of a new release but does not install it.
	Supervised bool
	// SelfTest runs the self-test of the program file of a new release.
	SelfTest func(ctx context.Context, exe string) error
	// Drain returns when the host is closed for new requests and has no
	// request in flight (host.Host.Drain). Reopen opens it again.
	Drain  func(ctx context.Context, wait time.Duration, why string) error
	Reopen func()
	// Restart ends the host with selfupdate.ExitRestart, so that the
	// supervisor starts the new release.
	Restart func()
	Log     *slog.Logger

	kick     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	updating bool
}

func (u *Updater) init() { u.once.Do(func() { u.kick = make(chan struct{}, 1) }) }

// Kick asks for a hello now: the host connected to Magi.
func (u *Updater) Kick() {
	u.init()
	select {
	case u.kick <- struct{}{}:
	default:
	}
}

// Run says hello at the start, at each Kick, and each HelloEvery, until
// ctx ends.
func (u *Updater) Run(ctx context.Context) {
	u.init()
	for {
		wait := HelloEvery
		if err := u.Hello(ctx); err != nil {
			u.Log.Warn("hello to Magi", "err", err)
			wait = helloRetry
		}
		select {
		case <-ctx.Done():
			return
		case <-u.kick:
		case <-time.After(wait):
		}
	}
}

// Hello tells Magi the release of the host. When Magi gives a different
// release, Hello starts the update in the background.
func (u *Updater) Hello(ctx context.Context) error {
	req := api.HostHelloRequest{Version: u.Version, Os: runtime.GOOS, Arch: runtime.GOARCH}
	if e := u.Dir.UpdateError(); e != "" {
		req.UpdateError = &e
	}
	res, err := u.Magi.Hello(ctx, req)
	if err != nil {
		return err
	}
	// The first hello of a new release ends its trial: it reaches Magi.
	u.Dir.MarkHealthy(u.Version)
	if res.Update == nil {
		return nil
	}
	if !u.Supervised {
		u.Log.Warn("a new release is there, but no supervisor runs the host (magi-inference supervise)", "version", res.Update.Version)
		return nil
	}
	u.mu.Lock()
	if u.updating {
		u.mu.Unlock()
		return nil
	}
	u.updating = true
	u.mu.Unlock()
	go func(up api.HostUpdate) {
		err := u.update(ctx, up)
		if err == nil {
			u.Restart()
			return
		}
		u.Log.Error("update failed", "version", up.Version, "err", err)
		var later *transient
		if !errors.As(err, &later) {
			// Magi does not offer this release again.
			u.Dir.SetUpdateError(up.Version, err.Error())
		}
		u.mu.Lock()
		u.updating = false
		u.mu.Unlock()
	}(*res.Update)
	return nil
}

// transient is an error of the download: the next hello tries again.
type transient struct{ err error }

func (t *transient) Error() string { return t.err.Error() }

// update installs release up as a trial. On success the caller restarts.
func (u *Updater) update(ctx context.Context, up api.HostUpdate) error {
	u.Log.Info("update: downloading", "version", up.Version, "size", up.Size)
	pkg, err := u.Magi.GetPackage(ctx, api.HostPackageRequest{Version: up.Version, Os: runtime.GOOS, Arch: runtime.GOARCH})
	if err != nil {
		return &transient{fmt.Errorf("download: %w", err)}
	}
	if err := selfupdate.CheckDigest(pkg.Body, up.Digest); err != nil {
		return err
	}
	if err := u.Dir.Unpack(up.Version, pkg.Body); err != nil {
		return fmt.Errorf("unpack: %w", err)
	}
	if err := u.SelfTest(ctx, u.Dir.Exe(up.Version)); err != nil {
		return fmt.Errorf("self-test: %w", err)
	}
	// The new release starts its own engine: a request in flight would
	// lose its answer.
	u.Log.Info("update: waiting until no request is in flight", "version", up.Version)
	if err := u.Drain(ctx, DrainWait, "update to "+up.Version); err != nil {
		return &transient{err}
	}
	prev, err := u.Dir.Begin(up.Version)
	if err != nil {
		u.Reopen()
		return err
	}
	u.Log.Info("update: switching to the new release", "version", up.Version, "previous", prev)
	return nil
}
