//go:build !windows

package main

import (
	"context"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

func runService(run func(context.Context) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx)
}

// killTree ends the host when it did not stop in time. Its engine has its
// own process group; the service manager ends it with the service.
func killTree(p *os.Process) error { return p.Kill() }

func hideWindow(*exec.Cmd) {}
