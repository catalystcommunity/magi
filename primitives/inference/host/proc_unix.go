//go:build !windows

package host

import (
	"cmp"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"context"
)

// setGroup starts the engine in its own process group.
func setGroup(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

// stopGroup sends SIGTERM (or SIGKILL when kill) to the process group.
func stopGroup(pid int, kill bool) {
	sig := syscall.SIGTERM
	if kill {
		sig = syscall.SIGKILL
	}
	syscall.Kill(-pid, sig)
}

// freeDisk gives the bytes that the account of the host can write in the
// file system of dir.
func freeDisk(dir string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// cpuAndProcesses gives the CPU load and the processes of the machine,
// without the work of the ignored units. On macOS, /proc and
// /sys/fs/cgroup are not there: the result is 0 and no processes.
func (sys *System) cpuAndProcesses(context.Context) (float64, []string) {
	proc := cmp.Or(sys.Proc, "/proc")
	names, units := sys.processes(proc)
	return sys.cpuLoad(proc, cmp.Or(sys.Cgroup, "/sys/fs/cgroup"), units), names
}

// processes gives the command names of the processes that are not in an
// ignored unit, and the cgroups (cgroup v2, below the root) of the
// ignored units that have a process.
func (sys *System) processes(proc string) (names, units []string) {
	dirs, _ := filepath.Glob(filepath.Join(proc, "[0-9]*"))
	for _, d := range dirs {
		b, err := os.ReadFile(filepath.Join(d, "comm"))
		if err != nil {
			continue
		}
		if ignored, unit := sys.ignoredUnit(d); ignored {
			if unit != "" && !slices.Contains(units, unit) {
				units = append(units, unit)
			}
			continue
		}
		names = append(names, strings.TrimSpace(string(b)))
	}
	return names, units
}

// ignoredUnit tells if the process of the directory pid is in the cgroup
// of an ignored unit. A line of /proc/<pid>/cgroup is
// "<id>:<controllers>:<path>", and a unit is a part of the path. The line
// "0::<path>" is the cgroup v2 path; unit is the cgroup of the unit in it,
// or "".
func (sys *System) ignoredUnit(pid string) (ignored bool, unit string) {
	if len(sys.IgnoreUnits) == 0 {
		return false, ""
	}
	b, err := os.ReadFile(filepath.Join(pid, "cgroup"))
	if err != nil {
		return false, ""
	}
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.SplitN(line, ":", 3)
		if len(f) != 3 {
			continue
		}
		parts := strings.Split(f[2], "/")
		for i, p := range parts {
			if !slices.ContainsFunc(sys.IgnoreUnits, func(pat string) bool { ok, _ := path.Match(pat, p); return ok }) {
				continue
			}
			ignored = true
			if f[0] == "0" && f[1] == "" {
				unit = strings.Join(parts[:i+1], "/")
			}
			break
		}
	}
	return ignored, unit
}

// loadTau is the time constant in seconds of the average of the CPU use. It
// is that of the 1-minute load average of the kernel, so that a short peak
// of the owner does not make the machine busy, as with the load average.
const loadTau = 60.0

// cpuLoad gives the CPU load of the machine. With cgroup v2, it is an
// exponential moving average (time constant loadTau) of the CPU use (0 to
// 1) between two samples, less the CPU use of the ignored units: the load
// average has the work of all cgroups together. The CPU use of a cgroup is
// usage_usec of its cpu.stat. The first sample gives 0, and the average
// starts at the first difference. Without cgroup v2 (no usage_usec in the
// root cgroup), it is the 1-minute load average per CPU.
func (sys *System) cpuLoad(proc, cgroup string, units []string) float64 {
	total, ok := usageUsec(cgroup)
	up, okUp := uptime(proc)
	if !ok || !okUp {
		return loadAverage(proc)
	}
	m := cpuMark{uptime: up, total: total, units: map[string]uint64{}}
	for _, u := range units {
		if n, ok := usageUsec(filepath.Join(cgroup, u)); ok {
			m.units[u] = n
		}
	}
	sys.mu.Lock()
	defer sys.mu.Unlock()
	last := sys.last
	sys.last = m
	if last.units == nil || up <= last.uptime || total < last.total {
		return sys.avgLoad
	}
	// A unit with no mark in the last sample started since then, or had no
	// process: its use stays in the use of the machine.
	var ignored uint64
	for u, n := range m.units {
		if p, ok := last.units[u]; ok && n >= p {
			ignored += n - p
		}
	}
	dt := up - last.uptime
	use := 0.0
	if used := total - last.total; ignored < used {
		use = float64(used-ignored) / (dt * 1e6 * float64(runtime.NumCPU()))
	}
	if !sys.avgStarted {
		sys.avgLoad, sys.avgStarted = use, true
	} else {
		sys.avgLoad += (use - sys.avgLoad) * (1 - math.Exp(-dt/loadTau))
	}
	return sys.avgLoad
}

// usageUsec reads usage_usec of the cpu.stat of a cgroup v2 directory.
func usageUsec(dir string) (uint64, bool) {
	b, err := os.ReadFile(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, found := strings.CutPrefix(line, "usage_usec "); found {
			n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// uptime reads the seconds since the start of the machine.
func uptime(proc string) (float64, bool) {
	b, err := os.ReadFile(filepath.Join(proc, "uptime"))
	if err != nil {
		return 0, false
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0, false
	}
	s, err := strconv.ParseFloat(f[0], 64)
	return s, err == nil
}

func loadAverage(proc string) float64 {
	b, err := os.ReadFile(filepath.Join(proc, "loadavg"))
	if err != nil {
		return 0
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0
	}
	l, _ := strconv.ParseFloat(f[0], 64)
	return l / float64(runtime.NumCPU())
}

// defaultProcesses: compilers and linkers, and game processes.
var defaultProcesses = []string{"cc1", "cc1plus", "rustc", "compile", "ld", "ld.lld", "mold", "javac",
	"gamescope", "reaper", "wineserver"}

// sysDRM is the directory of the graphics cards on Linux.
const sysDRM = "/sys/class/drm"

// gpuMakers has the PCI vendor ids of the GPUs that sysGPUs reports.
// NVIDIA is not in it: nvidia-smi reports those.
var gpuMakers = map[string]string{"0x1002": "AMD", "0x8086": "Intel"}

// sysGPUs reads the GPUs that Linux tells in root (/sys/class/drm): the
// cards of AMD and Intel with the files of their driver. A card with no
// memory file (most Intel cards) has unknown memory. On a system that is
// not Linux the directory is not there, and the result is empty.
func sysGPUs(root string) []GPU {
	cards, _ := filepath.Glob(filepath.Join(root, "card[0-9]*"))
	var out []GPU
	for _, c := range cards {
		// card0-DP-1 is an output of card0, not a card.
		if strings.Contains(filepath.Base(c), "-") {
			continue
		}
		read := func(name string) string {
			b, err := os.ReadFile(filepath.Join(c, "device", name))
			if err != nil {
				return ""
			}
			return strings.TrimSpace(string(b))
		}
		maker, ok := gpuMakers[read("vendor")]
		if !ok {
			continue
		}
		mib := func(name string) int {
			n, err := strconv.ParseInt(read(name), 10, 64)
			if err != nil {
				return -1
			}
			return int(n >> 20)
		}
		g := GPU{Name: maker + " " + strings.TrimPrefix(read("device"), "0x"), TotalMiB: mib("mem_info_vram_total"), UsedMiB: mib("mem_info_vram_used"), Util: -1}
		if u, err := strconv.Atoi(read("gpu_busy_percent")); err == nil {
			g.Util = u
		}
		out = append(out, g)
	}
	return out
}
