package host

import (
	"context"
	"encoding/csv"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Sample is one look at the machine. A GPU value below zero is unknown.
type Sample struct {
	CPULoad     float64 // Linux: 1-minute load average divided by the CPU count; Windows: CPU use, 0 to 1
	GPUUtil     int     // percent
	GPUUsedMiB  int     // all processes, also the engine
	GPUTotalMiB int
	// EngineMiB is the GPU memory of each engine process, by its pid.
	EngineMiB map[int]int
	Processes []string // command names (/proc/<pid>/comm; on Windows the image name without ".exe")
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

// System samples the machine (sample_unix.go: Linux /proc;
// sample_windows.go: Windows) and nvidia-smi. It works in a VM with a
// passed-through GPU in the same way. Without nvidia-smi, GPU values are
// unknown. DRM is the directory of the other graphics cards (default: the
// directory of Linux); a test gives a different one.
type System struct{ NvidiaSMI, DRM string }

func (sys System) Sample(ctx context.Context, enginePIDs []int) Sample {
	s := Sample{GPUUtil: -1, GPUUsedMiB: -1, GPUTotalMiB: -1}
	s.CPULoad = cpuLoad()
	s.Processes = processes(ctx)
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
