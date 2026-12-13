//go:build !windows

package host

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"
)

// The cgroups of a desktop with a Magi runner as a systemd user service.
const (
	userApps   = "/user.slice/user-1000.slice/user@1000.service/app.slice"
	runnerUnit = userApps + "/magi-runner@magi.example.local.service"
	ownerShell = userApps + "/app-terminal-1234.scope"
)

// fakeMachine is a fake /proc and /sys/fs/cgroup for System.
type fakeMachine struct {
	t   *testing.T
	sys *System
}

func newFakeMachine(t *testing.T) *fakeMachine {
	dir := t.TempDir()
	return &fakeMachine{t: t, sys: &System{
		NvidiaSMI: filepath.Join(dir, "no-nvidia-smi"), DRM: filepath.Join(dir, "drm"),
		IgnoreUnits: []string{"magi-runner@*.service", "magi-check.service"},
		Proc:        filepath.Join(dir, "proc"), Cgroup: filepath.Join(dir, "cgroup"),
	}}
}

func (m *fakeMachine) write(name, text string) {
	m.t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
		m.t.Fatal(err)
	}
}

// process adds a process with its /proc/<pid>/cgroup text.
func (m *fakeMachine) process(pid int, comm, cgroup string) {
	dir := filepath.Join(m.sys.Proc, fmt.Sprint(pid))
	m.write(filepath.Join(dir, "comm"), comm+"\n")
	m.write(filepath.Join(dir, "cgroup"), cgroup)
}

// cpu sets the uptime of the machine and usage_usec of the root cgroup and
// of the runner unit.
func (m *fakeMachine) cpu(uptime string, total, runner uint64) {
	m.write(filepath.Join(m.sys.Proc, "uptime"), uptime+" 1000.00\n")
	m.write(filepath.Join(m.sys.Cgroup, "cpu.stat"), fmt.Sprintf("usage_usec %d\nuser_usec %d\nsystem_usec 0\n", total, total))
	m.write(filepath.Join(m.sys.Cgroup, runnerUnit, "cpu.stat"), fmt.Sprintf("usage_usec %d\nuser_usec %d\nsystem_usec 0\n", runner, runner))
}

// check gives the host a sample of the fake machine, and returns the
// sample and the busy reason of the host.
func (m *fakeMachine) check(e *env) (Sample, string) {
	ctx := context.Background()
	s := m.sys.Sample(ctx, nil)
	e.s.set(s)
	e.h.check(ctx)
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	return s, e.h.busy
}

// The process "compile" of a check step of the runner does not make the
// machine busy: it is in the cgroup of the runner unit (cgroup v2, a
// cgroup below the unit, cgroup v1, a unit with an exact name). The same
// process of the owner makes the machine busy.
func TestProcessOfAnIgnoredUnitDoesNotMakeTheMachineBusy(t *testing.T) {
	m := newFakeMachine(t)
	e := setup(t, 20*time.Second)
	m.write(filepath.Join(m.sys.Proc, "loadavg"), "0.00 0.00 0.00 1/300 4000\n")
	m.process(1, "systemd", "0::/init.scope\n")
	m.process(2100, "bash", "0::"+ownerShell+"\n")
	m.process(3100, "magi-runner", "0::"+runnerUnit+"\n")
	m.process(3200, "compile", "0::"+runnerUnit+"\n")
	m.process(3300, "compile", "0::"+runnerUnit+"/worker\n")
	m.process(3400, "compile", "12:cpu,cpuacct:/user.slice\n1:name=systemd:"+runnerUnit+"\n")
	m.process(3500, "rustc", "0::/system.slice/magi-check.service\n")
	s, why := m.check(e)
	if want := []string{"systemd", "bash"}; !slices.Equal(s.Processes, want) {
		t.Fatalf("processes = %q, want %q", s.Processes, want)
	}
	if why != "" || e.state() == "busy" {
		t.Fatalf("busy with the processes of the runner: %q", why)
	}
	m.process(2200, "compile", "0::"+ownerShell+"\n")
	s, why = m.check(e)
	if want := []string{"systemd", "bash", "compile"}; !slices.Equal(s.Processes, want) {
		t.Fatalf("processes = %q, want %q", s.Processes, want)
	}
	if why != "process compile is running" || e.state() != "busy" {
		t.Fatalf("busy reason with compile of the owner = %q (state %s)", why, e.state())
	}
}

// With cgroup v2, the CPU rule uses the CPU use between two samples less
// the use of the runner unit.
func TestCPURuleLeavesOutTheUseOfAnIgnoredUnit(t *testing.T) {
	m := newFakeMachine(t)
	e := setup(t, 20*time.Second)
	m.process(2100, "bash", "0::"+ownerShell+"\n")
	m.process(3100, "magi-runner", "0::"+runnerUnit+"\n")
	// 5 s of all CPUs is 5000000 µs on each CPU.
	n := uint64(runtime.NumCPU())
	total, runner := 9000000000*n, 2000000000*n
	m.cpu("1000.00", total, runner)
	if s, why := m.check(e); s.CPULoad != 0 || why != "" {
		t.Fatalf("first sample: CPU load %v, busy %q; want 0 and not busy", s.CPULoad, why)
	}
	// The machine uses 97% of its CPUs, and the runner uses 90%.
	total, runner = total+4850000*n, runner+4500000*n
	m.cpu("1005.00", total, runner)
	s, why := m.check(e)
	if math.Abs(s.CPULoad-0.07) > 1e-9 || why != "" || e.state() == "busy" {
		t.Fatalf("CPU load with the runner = %v, busy %q; want 0.07 and not busy", s.CPULoad, why)
	}
	// The same use of the machine, with no use of the runner: the work of
	// the owner.
	total += 4850000 * n
	m.cpu("1010.00", total, runner)
	s, why = m.check(e)
	if math.Abs(s.CPULoad-0.97) > 1e-9 || why != "CPU load is 0.97 per CPU" || e.state() != "busy" {
		t.Fatalf("CPU load of the owner = %v, busy %q (state %s); want 0.97 and busy", s.CPULoad, why, e.state())
	}
}

// Without cgroup v2, the CPU rule uses the load average as before, also
// with a process of the runner.
func TestCPURuleWithoutCgroupV2UsesTheLoadAverage(t *testing.T) {
	m := newFakeMachine(t)
	e := setup(t, 20*time.Second)
	m.process(3100, "magi-runner", "1:name=systemd:"+runnerUnit+"\n")
	m.write(filepath.Join(m.sys.Proc, "uptime"), "1000.00 1000.00\n")
	m.write(filepath.Join(m.sys.Proc, "loadavg"), fmt.Sprintf("%.2f 0.50 0.40 3/300 4000\n", 0.97*float64(runtime.NumCPU())))
	s, why := m.check(e)
	if math.Abs(s.CPULoad-0.97) > 0.005/float64(runtime.NumCPU()) || why != "CPU load is 0.97 per CPU" {
		t.Fatalf("CPU load without cgroup v2 = %v, busy %q; want 0.97 and busy", s.CPULoad, why)
	}
}
