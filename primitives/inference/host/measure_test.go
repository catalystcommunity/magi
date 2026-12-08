package host

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	api "github.com/catalystcommunity/magi/primitives/inference/api"
)

// gpuReport is a fake GPU report for System: the test binary is
// nvidia-smi (TestMain), and a directory of the test is /sys/class/drm.
type gpuReport struct {
	t   *testing.T
	dir string
	sys System
}

// fakeGPUs makes a GPU report. Without nvidia, the machine has no
// nvidia-smi, as a machine with a GPU of AMD.
func fakeGPUs(t *testing.T, nvidia bool) *gpuReport {
	dir := t.TempDir()
	g := &gpuReport{t: t, dir: dir, sys: System{NvidiaSMI: filepath.Join(dir, "no-nvidia-smi"), DRM: filepath.Join(dir, "drm")}}
	if nvidia {
		g.sys.NvidiaSMI = os.Args[0]
		t.Setenv("FAKE_NVIDIA_SMI", dir)
	}
	return g
}

// nvidia sets the output of nvidia-smi: the GPUs and the compute processes.
func (g *gpuReport) nvidia(gpus, apps string) {
	g.t.Helper()
	for name, text := range map[string]string{"gpus.csv": gpus, "apps.csv": apps} {
		if err := os.WriteFile(filepath.Join(g.dir, name), []byte(text), 0o644); err != nil {
			g.t.Fatal(err)
		}
	}
}

// amd sets the used memory of a card of AMD with 16 GiB. Linux tells no
// memory of each process for it.
func (g *gpuReport) amd(card string, usedMiB int) {
	g.t.Helper()
	dir := filepath.Join(g.dir, "drm", card, "device")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		g.t.Fatal(err)
	}
	files := map[string]string{"vendor": "0x1002", "device": "0x7480", "mem_info_vram_total": fmt.Sprint(16384 << 20), "mem_info_vram_used": fmt.Sprint(usedMiB << 20)}
	for f, v := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(v+"\n"), 0o644); err != nil {
			g.t.Fatal(err)
		}
	}
}

// check gives the host a sample of the report, as Run does with System.
func (g *gpuReport) check(e *env) {
	e.h.mu.Lock()
	var pids []int
	for _, sl := range e.h.slots {
		if sl.cmd != nil {
			pids = append(pids, sl.pid)
		}
	}
	e.h.mu.Unlock()
	ctx := context.Background()
	e.s.set(g.sys.Sample(ctx, pids))
	e.h.check(ctx)
}

// pid gives the process of the engine of model.
func (e *env) pid(model string) int {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	i, _ := e.h.engineOf(model)
	return e.h.slots[i].pid
}

// quiet turns the busy rules off: System reads the processes and the CPU
// load of the machine that runs the test.
func quiet(c *Config) { c.Rules = Rules{} }

// usedText gives the measured memory of an engine for a test message.
func usedText(es api.EngineStatus) string {
	if es.UsedMib == nil {
		return "none"
	}
	return fmt.Sprint(*es.UsedMib)
}

// measured checks the measured memory of the engine of model, and how the
// host measured it.
func measured(t *testing.T, e *env, model string, mib uint64, how string) {
	t.Helper()
	es := e.engine(model)
	if es.UsedMib == nil || *es.UsedMib != mib || deref(es.UsedMeasure) != how || es.NeedMib == nil || *es.NeedMib != mib {
		t.Fatalf("engine %s = %+v (used %s by %q), want %d MiB by %q", model, es, usedText(es), deref(es.UsedMeasure), mib, how)
	}
}

// nvidia-smi on Linux gives the memory of each process:
// the host keeps that value, not the difference of the used memory.
func TestMeasureByTheMemoryOfTheProcess(t *testing.T) {
	g := fakeGPUs(t, true)
	e := setup(t, 20*time.Second, quiet)
	g.nvidia("NVIDIA GeForce RTX 4080, 0, 1200, 16376\n", "")
	g.check(e)
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first request: %d %s", code, model)
	}
	g.nvidia("NVIDIA GeForce RTX 4080, 35, 12400, 16376\n", fmt.Sprintf("%d, 10896\n", e.pid("local")))
	g.check(e)
	measured(t, e, "local", 10896, "process")
}

// nvidia-smi on Windows gives "[N/A]" for the memory of each process: the
// engine uses the difference of the used memory of the GPUs from the
// sample before its start. The host takes that measure one time: other
// work that takes GPU memory later does not change it.
func TestMeasureWithNoMemoryOfEachProcess(t *testing.T) {
	g := fakeGPUs(t, true)
	e := setup(t, 20*time.Second, quiet)
	g.nvidia("NVIDIA GeForce RTX 3080, 0, 1200, 10240\n", "")
	g.check(e)
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first request: %d %s", code, model)
	}
	pid := e.pid("local")
	g.nvidia("NVIDIA GeForce RTX 3080, 35, 8200, 10240\n", fmt.Sprintf("%d, [N/A]\n", pid))
	g.check(e)
	measured(t, e, "local", 7000, "gpu_used")
	g.nvidia("NVIDIA GeForce RTX 3080, 2, 8700, 10240\n", fmt.Sprintf("%d, [N/A]\n", pid))
	g.check(e)
	measured(t, e, "local", 7000, "gpu_used")
}

// A GPU of AMD has no nvidia-smi, and Linux tells the used
// memory of each card only. The engine uses two cards: the measure is the
// sum of the differences.
func TestMeasureOnGPUsOfAMD(t *testing.T) {
	g := fakeGPUs(t, false)
	e := setup(t, 20*time.Second, quiet)
	g.amd("card0", 500)
	g.amd("card1", 300)
	g.check(e)
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first request: %d %s", code, model)
	}
	g.amd("card0", 4500)
	g.amd("card1", 3300)
	g.check(e)
	measured(t, e, "local", 7000, "gpu_used")
	e.h.mu.Lock()
	gpus, perProcess := len(e.h.sample.GPUs), len(e.h.sample.EngineMiB)
	e.h.mu.Unlock()
	if gpus != 2 || perProcess != 0 {
		t.Fatalf("sample: %d GPUs, %d processes with memory; want 2 and 0", gpus, perProcess)
	}
}

// Two engines that start at the same time on a GPU with no memory of each
// process: the host cannot tell the part of each engine, and it measures
// neither. Each one keeps the need of its configuration.
func TestNoMeasureForTwoEnginesThatStartTogether(t *testing.T) {
	g := fakeGPUs(t, true)
	e, c := twoEngines(t, fits, quiet)
	ctx := context.Background()
	g.nvidia("NVIDIA GeForce RTX 4080, 0, 1000, 16000\n", "")
	g.check(e)
	st, err := c.Load(ctx, api.LoadRequest{Model: "careful"})
	if err != nil || engineList(st) != "local:off,careful:starting" {
		t.Fatalf("load = %+v, %v", st, err)
	}
	// The first engine starts while careful loads.
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first engine: %d %s", code, model)
	}
	waitEngine(t, e, "careful", "ready")
	apps := fmt.Sprintf("%d, [N/A]\n%d, [N/A]\n", e.pid("local"), e.pid("careful"))
	g.nvidia("NVIDIA GeForce RTX 4080, 0, 13000, 16000\n", apps)
	g.check(e)
	for _, m := range []string{"local", "careful"} {
		es := e.engine(m)
		if es.State != "ready" || es.UsedMib != nil || es.UsedMeasure != nil || es.NeedMib == nil || *es.NeedMib != 6000 {
			t.Fatalf("engine %s = %+v (used %s by %q), want no measure and the need 6000", m, es, usedText(es), deref(es.UsedMeasure))
		}
	}
}

// A load that stops an engine for its own start (a GPU of AMD, where each
// engine runs alone): the last sample of check began before the stop. The
// host takes a new sample after the stopped engine ended, and the new
// engine uses it as its base.
func TestMeasureAfterTheStopOfAnOtherEngine(t *testing.T) {
	g := fakeGPUs(t, false)
	e, c := twoEngines(t, quiet)
	ctx := context.Background()
	g.amd("card0", 500)
	g.check(e)
	if code, _, model := e.ask(t, "local", ""); code != 200 || model != "local" {
		t.Fatalf("first request: %d %s", code, model)
	}
	g.amd("card0", 4500)
	g.check(e)
	measured(t, e, "local", 4000, "gpu_used")
	// The card has the memory of local while its process runs, and gives
	// it back when the process ended.
	free := fakeGPUs(t, false)
	free.amd("card0", 500)
	local := e.pid("local")
	e.s.setBy(func(pids []int) Sample {
		if slices.Contains(pids, local) {
			return g.sys.Sample(ctx, pids)
		}
		return free.sys.Sample(ctx, pids)
	})
	st, err := c.Load(ctx, api.LoadRequest{Model: "careful"})
	if err != nil || engineList(st) != "local:stopping,careful:starting" {
		t.Fatalf("load = %+v, %v", st, err)
	}
	waitEngine(t, e, "careful", "ready")
	e.s.setBy(nil)
	g.amd("card0", 6500)
	g.check(e)
	measured(t, e, "careful", 6000, "gpu_used")
}
