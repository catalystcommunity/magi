package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// Supervisor runs the current release of a program and keeps it running.
// It rolls a trial release back when the release fails.
type Supervisor struct {
	Dir Dir
	// Args are the arguments of the program.
	Args []string
	// Env are more environment variables of the program, for example the
	// variable that tells it that it is supervised.
	Env []string
	Log *slog.Logger
	// Stdout and Stderr of the program; default those of this process.
	Stdout, Stderr io.Writer
	// TrialTimeout is how long a new release has to become healthy.
	// Default 3 minutes.
	TrialTimeout time.Duration
	// StopWait is how long Run waits for the program to stop at the end
	// before it kills it. Default 60 seconds.
	StopWait time.Duration
	// RestartDelay is the wait before a start after the program failed.
	// Default 5 seconds.
	RestartDelay time.Duration
	// Kill ends the program when it did not stop in StopWait. Default
	// os.Process.Kill.
	Kill func(*os.Process) error
	// Hint tells how to install a first release, for the error when there
	// is none.
	Hint string
}

// Run runs the program until ctx ends. Then it stops the program: it
// closes the standard input of the program (StopOnEOF), and also sends
// SIGTERM where the system has it. Windows has no polite stop signal for
// a program with no console.
func (s *Supervisor) Run(ctx context.Context) error {
	trialTimeout, stopWait, restartDelay := s.TrialTimeout, s.StopWait, s.RestartDelay
	if trialTimeout <= 0 {
		trialTimeout = 3 * time.Minute
	}
	if stopWait <= 0 {
		stopWait = 60 * time.Second
	}
	if restartDelay <= 0 {
		restartDelay = 5 * time.Second
	}
	stdout, stderr := s.Stdout, s.Stderr
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	kill := s.Kill
	if kill == nil {
		kill = (*os.Process).Kill
	}
	d, log := s.Dir, s.Log
	// clearTrial removes the trial record only when it is still about
	// version v: a healthy release can write a new trial for its own update.
	clearTrial := func(v string) {
		if cur, ok := d.Trial(); ok && cur.Version == v {
			os.Remove(d.path("trial"))
		}
	}
	rollback := func(t Trial, reason string) {
		log.Error("rolling back the update", "version", t.Version, "previous", t.Previous, "reason", reason)
		if t.Previous != "" {
			if err := d.Switch(t.Previous); err != nil {
				log.Error("rollback failed", "err", err)
			}
		}
		d.SetUpdateError(t.Version, reason+"; back on "+t.Previous)
		clearTrial(t.Version)
	}
	for {
		version := d.Current()
		exe := d.Exe(version)
		if _, err := os.Stat(exe); version == "" || err != nil {
			return fmt.Errorf("no current release in %s (%s)", d.State, s.Hint)
		}
		t, inTrial := d.Trial()
		cmd := exec.Command(exe, s.Args...)
		cmd.Stdout, cmd.Stderr = stdout, stderr
		cmd.Env = append(os.Environ(), s.Env...)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return err
		}
		log.Info("starting the program", "program", d.Program, "version", version, "trial", inTrial)
		started := time.Now()
		if err := cmd.Start(); err != nil {
			stdin.Close()
			if inTrial {
				rollback(t, "start: "+err.Error())
				continue
			}
			return err
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		var timeout <-chan time.Time
		if inTrial {
			timeout = time.After(trialTimeout)
		}
		tick := time.NewTicker(time.Second)
		exited, rolledBack := false, false
		for !exited && !rolledBack {
			select {
			case <-tick.C:
				// The trial ends when the release is healthy.
				if inTrial && d.healthy(t.Version) {
					clearTrial(t.Version)
					inTrial, timeout = false, nil
					log.Info("the new release is healthy", "version", t.Version)
				}
			case <-ctx.Done():
				tick.Stop()
				stdin.Close()
				cmd.Process.Signal(syscall.SIGTERM)
				select {
				case <-done:
				case <-time.After(stopWait):
					kill(cmd.Process)
					<-done
				}
				return nil
			case <-timeout:
				timeout = nil
				if inTrial && !d.healthy(t.Version) {
					kill(cmd.Process)
					<-done
					rollback(t, fmt.Sprintf("not healthy after %s", trialTimeout))
					rolledBack = true
				}
			case err = <-done:
				exited = true
			}
		}
		tick.Stop()
		stdin.Close()
		if rolledBack {
			continue
		}
		code := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		if inTrial {
			if d.healthy(t.Version) {
				clearTrial(t.Version)
			} else if code != ExitRestart {
				t.Failures++
				if t.Failures >= 2 {
					rollback(t, fmt.Sprintf("exited with code %d before its first hello", code))
					continue
				}
				writeJSON(d.path("trial"), t)
			}
		}
		if code == ExitRestart {
			continue
		}
		log.Warn("the program exited", "program", d.Program, "code", code, "after", time.Since(started).Round(time.Second))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(restartDelay):
		}
	}
}

// StopOnEOF calls stop when r (the standard input of a supervised
// program) ends: the supervisor stops, or it closed the input to stop the
// program.
func StopOnEOF(r io.Reader, stop func()) {
	go func() {
		io.Copy(io.Discard, r)
		stop()
	}()
}
