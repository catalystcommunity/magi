package host

import (
	"context"
	"encoding/csv"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Sample is one look at the machine. A GPU value below zero is unknown.
type Sample struct {
	// CPULoad on Linux with cgroup v2: the average over about one minute of
	// the CPU use (0 to 1), less the use of the ignored units; on other
	// Linux: the
	// 1-minute load average divided by the CPU count; on Windows: the CPU
	// use (0 to 1) since the last sample.
	CPULoad     float64
	GPUUtil     int // percent
	GPUUsedMiB  int // all processes, also the engine
	GPUTotalMiB int
	// EngineMiB is the GPU memory of each engine process, by its pid.
	EngineMiB map[int]int
	// Processes are command names (/proc/<pid>/comm, not of the processes
	// of an ignored unit; on Windows the image name without ".exe").
	Processes []string
	// GPUs has all GPUs of the machine, for the report of the host. The
	// busy rules use the values above, which are of the first NVIDIA GPU.
	GPUs []GPU
}

// allUsedMiB gives the sum of the used memory of the GPUs that tell it, or
// -1 when no GPU tells it. An engine can use more than one GPU, and the
// sum holds the memory of the engine on each one.
func (s Sample) allUsedMiB() int {
	n, known := 0, false
	for _, g := range s.GPUs {
		if g.UsedMiB >= 0 {
			n, known = n+g.UsedMiB, true
		}
	}
	if !known {
		return -1
	}
	return n
}

// allTotalMiB gives the sum of the memory of the GPUs that tell it, or 0.
// It is the limit of an engine, which can use more than one GPU.
func (s Sample) allTotalMiB() int {
	n := 0
	for _, g := range s.GPUs {
		n += max(g.TotalMiB, 0)
	}
	return n
}

// GPU is one GPU of the machine. A value below zero is unknown.
type GPU struct {
	Name     string
	TotalMiB int
	UsedMiB  int
	Util     int // percent
}

// Sampler takes samples. enginePIDs are the engine processes; it is empty
// when no engine runs.
type Sampler interface {
	Sample(ctx context.Context, enginePIDs []int) Sample
}

// Busy rules. A zero value disables a rule.
type Rules struct {
	CPULoad   float64  `json:"cpu_load"`  // busy above this CPULoad
	GPUUtil   int      `json:"gpu_util"`  // busy above this, only while the engine is idle
	NeedMiB   int      `json:"need_mib"`  // GPU memory that the engine needs to start
	Processes []string `json:"processes"` // busy while one of these runs
	QuietFor  Duration `json:"quiet_for"` // the machine must be quiet this long
}

// DefaultRules suit a desktop that also compiles code and runs games.
func DefaultRules() Rules {
	return Rules{
		CPULoad: 0.6, GPUUtil: 40, NeedMiB: 7000, QuietFor: Duration(60 * time.Second),
		Processes: defaultProcesses,
	}
}

// busyReason returns why the machine is busy, or "". engineActive is true
// while the engine answers a request, because then the GPU use is its own.
func (r Rules) busyReason(s Sample, engineRunning, engineActive bool) string {
	want := map[string]bool{}
	for _, p := range r.Processes {
		want[p] = true
	}
	for _, p := range s.Processes {
		if want[p] {
			return "process " + p + " is running"
		}
	}
	if r.CPULoad > 0 && s.CPULoad > r.CPULoad {
		return fmt.Sprintf("CPU load is %.2f per CPU", s.CPULoad)
	}
	if r.GPUUtil > 0 && s.GPUUtil >= 0 && !engineActive && s.GPUUtil > r.GPUUtil {
		return fmt.Sprintf("GPU use is %d%%", s.GPUUtil)
	}
	if r.NeedMiB > 0 && s.GPUTotalMiB > 0 && !engineRunning && s.GPUTotalMiB-s.GPUUsedMiB < r.NeedMiB {
		return fmt.Sprintf("only %d MiB of GPU memory is free", s.GPUTotalMiB-s.GPUUsedMiB)
	}
	return ""
}

// System samples the machine (proc_unix.go: Linux /proc;
// proc_windows.go: Windows) and nvidia-smi. It works in a VM with a
// passed-through GPU in the same way. Without nvidia-smi, GPU values are
// unknown. DRM is the directory of the other graphics cards (default: the
// directory of Linux); a test gives a different one.
type System struct {
	NvidiaSMI, DRM string
	// IgnoreUnits are the names or glob patterns of the systemd units of
	// Magi's own work on the machine, such as a runner. On Linux, their
	// processes and their CPU use do not make the machine busy (README,
	// "Busy rules"). Proc and Cgroup are the roots of /proc and
	// /sys/fs/cgroup (default: those of Linux); a test gives others.
	IgnoreUnits  []string
	Proc, Cgroup string

	mu sync.Mutex
	// last is the CPU use at the last sample (Linux with cgroup v2): the
	// CPU rule uses the difference between two samples.
	last cpuMark
	// avgLoad is the average of the CPU use (Linux with cgroup v2), and
	// avgStarted tells that it has a first value.
	avgLoad    float64
	avgStarted bool
}

// cpuMark is the CPU use since the start of the machine: the uptime in
// seconds, and the usage_usec of the root cgroup and of each cgroup of an
// ignored unit.
type cpuMark struct {
	uptime float64
	total  uint64
	units  map[string]uint64
}

func (sys *System) Sample(ctx context.Context, enginePIDs []int) Sample {
	s := Sample{GPUUtil: -1, GPUUsedMiB: -1, GPUTotalMiB: -1}
	s.CPULoad, s.Processes = sys.cpuAndProcesses(ctx)
	smi := sys.NvidiaSMI
	if smi == "" {
		smi = "nvidia-smi"
	}
	for i, r := range csvCmd(ctx, smi, "--query-gpu=name,utilization.gpu,memory.used,memory.total", "--format=csv,noheader,nounits") {
		if len(r) != 4 {
			continue
		}
		g := GPU{Name: strings.TrimSpace(r[0]), Util: atoi(r[1]), UsedMiB: atoi(r[2]), TotalMiB: atoi(r[3])}
		if i == 0 {
			s.GPUUtil, s.GPUUsedMiB, s.GPUTotalMiB = g.Util, g.UsedMiB, g.TotalMiB
		}
		s.GPUs = append(s.GPUs, g)
	}
	// A GPU of another maker has no nvidia-smi. Linux tells its memory.
	drm := sys.DRM
	if drm == "" {
		drm = sysDRM
	}
	s.GPUs = append(s.GPUs, sysGPUs(drm)...)
	if len(enginePIDs) > 0 {
		s.EngineMiB = map[int]int{}
		for _, r := range csvCmd(ctx, smi, "--query-compute-apps=pid,used_memory", "--format=csv,noheader,nounits") {
			if len(r) == 2 && slices.Contains(enginePIDs, atoi(r[0])) {
				// A process can use more than one GPU: one line for each.
				// nvidia-smi on Windows (WDDM) gives "[N/A]": the value is
				// 0, and the host measures by the used memory of the GPUs.
				s.EngineMiB[atoi(r[0])] += max(atoi(r[1]), 0)
			}
		}
	}
	return s
}

func csvCmd(ctx context.Context, name string, args ...string) [][]string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	if err != nil {
		return nil
	}
	r := csv.NewReader(strings.NewReader(string(out)))
	r.TrimLeadingSpace = true
	rows, _ := r.ReadAll()
	return rows
}

func atoi(s string) int {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return -1
	}
	return n
}

// Duration is a time.Duration that reads "90s" or "15m" from JSON.
type Duration time.Duration

func (d *Duration) UnmarshalJSON(b []byte) error {
	v, err := time.ParseDuration(strings.Trim(string(b), `"`))
	*d = Duration(v)
	return err
}
