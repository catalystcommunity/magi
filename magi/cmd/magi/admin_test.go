package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	magiapi "github.com/catalystcommunity/magi/magi/api"
)

func (f *fakePages) AdminInferenceHosts(context.Context, magiapi.AdminInferenceHostsRequest) (magiapi.AdminInferenceHostsResponse, error) {
	return magiapi.AdminInferenceHostsResponse{Hosts: f.hosts, Release: f.hostRelease, Models: f.placed, Placement: f.placement}, nil
}

// adminHosts are a host with a report and a host that did not answer.
func adminHosts() []magiapi.AdminInferenceHost {
	return []magiapi.AdminInferenceHost{
		{Name: "alpha", Connected: true, SeenMs: 1770000000000, AtMs: 1770000005000, Status: &magiapi.AdminInferenceStatus{
			State: "ready", Model: "qwen", InFlight: 1,
			Version: ptr("abc123"), UpdateError: ptr("update to def456 failed: not healthy after 3m0s; back on abc123"),
			Gpus:   []magiapi.AdminInferenceGpu{{Name: "NVIDIA RTX 4080", TotalMib: ptr(uint64(16000)), UsedMib: ptr(uint64(9000)), Util: ptr(uint64(3))}, {Name: "AMD 7480"}},
			Models: []string{"qwen", "gemma"},
			Engines: []magiapi.AdminInferenceEngine{
				{Model: "qwen", Models: []string{"qwen"}, State: "ready", InFlight: 1, UsedMib: ptr(uint64(7000)), UsedMeasure: ptr("gpu_used"), NeedMib: ptr(uint64(7000))},
				{Model: "gemma", Models: []string{"gemma"}, State: "starting", NeedMib: ptr(uint64(6000)), HoldUntilMs: ptr(uint64(1770000900000))},
				{Model: "small", Models: []string{"small"}, State: "off", Reason: ptr("stopped to make room for gemma")},
			},
			Downloads: []magiapi.AdminInferenceDownload{{Artifact: "sha256:9876543210fedcba", Sha256: "9876543210fedcba", Path: "/models/gemma.gguf",
				Done: 1 << 30, Total: 8 << 30, Models: []string{"gemma"}}},
			ModelFiles: []magiapi.AdminModelFile{
				{Dir: "/models", Path: "qwen.gguf", Size: 20 << 30, Format: "gguf", State: "hashed",
					Sha256: ptr("0123456789abcdef0123"), Engines: []string{"qwen"}},
				{Dir: "/models", Path: "notes-lora.gguf", Size: 40 << 20, Format: "adapter-gguf", State: "hashing", Engines: []string{}},
			},
		}},
		{Name: "beta", Connected: false, SeenMs: 1770000000000, AtMs: 1770000008000, Error: ptr("context deadline exceeded")},
		// A host program from before the updates.
		{Name: "gamma", Connected: true, SeenMs: 1770000000000, AtMs: 1770000005000, Status: &magiapi.AdminInferenceStatus{
			State: "off", Model: "gemma", Engines: []magiapi.AdminInferenceEngine{{Model: "gemma", Models: []string{"gemma"}, State: "off"}}}},
	}
}

// admin hosts prints the release of the hosts and one table: a line for
// each host (with its version, its update error, and its loaded models),
// GPU, engine, download, and model file. A host that did not answer has
// its error.
func TestAdminHostsCommand(t *testing.T) {
	c := jsonCLI(t, &fakePages{hosts: adminHosts(), hostRelease: ptr("def456")})
	out := capture(t, func() error { return c.run("admin", []string{"hosts"}) })
	t1 := time.UnixMilli(1770000005000).Format("15:04:05")
	t2 := time.UnixMilli(1770000008000).Format("15:04:05")
	hold := time.UnixMilli(1770000900000).Format("15:04:05")
	want := "Inference host release: def456\n" +
		"HOST   PART      NAME                FACTS\n" +
		"alpha  host      alpha               connected, report " + t1 + ", ready, 1 in flight, loaded qwen, gemma, version abc123, update error: update to def456 failed: not healthy after 3m0s; back on abc123\n" +
		"alpha  gpu       NVIDIA RTX 4080     9000/16000 MiB used, use 3%\n" +
		"alpha  gpu       AMD 7480            ?/? MiB used\n" +
		"alpha  engine    qwen                loaded, ready, 7000 MiB (gpu_used), 1 in flight\n" +
		"alpha  engine    gemma               loaded, starting, needs 6000 MiB, 0 in flight, hold until " + hold + "\n" +
		"alpha  engine    small               not loaded: stopped to make room for gemma\n" +
		"alpha  download  /models/gemma.gguf  1.0 GiB of 8.0 GiB, sha256 9876543210fe, for gemma\n" +
		"alpha  file      qwen.gguf           gguf, 20.0 GiB, sha256 0123456789ab, in /models, engines qwen\n" +
		"alpha  file      notes-lora.gguf     adapter-gguf, 40.0 MiB, hashing, in /models\n" +
		"beta   host      beta                not connected, report " + t2 + ", error: context deadline exceeded\n" +
		"gamma  host      gamma               connected, report " + t1 + ", off, 0 in flight, loaded none, version unknown\n" +
		"gamma  engine    gemma               not loaded\n"
	if out != want {
		t.Fatalf("admin hosts\n got:\n%s\nwant:\n%s", out, want)
	}
}

// admin hosts -json prints the hosts as JSON.
func TestAdminHostsJSON(t *testing.T) {
	c := jsonCLI(t, &fakePages{hosts: adminHosts()})
	out := capture(t, func() error { return c.run("admin", []string{"hosts", "-json"}) })
	var got []magiapi.AdminInferenceHost
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %q: %v", out, err)
	}
	if len(got) != 3 || got[0].Status == nil || *got[0].Status.Version != "abc123" || len(got[0].Status.ModelFiles) != 2 || *got[0].Status.ModelFiles[0].Sha256 != "0123456789abcdef0123" ||
		got[1].Error == nil || *got[1].Error != "context deadline exceeded" {
		t.Fatalf("hosts %+v", got)
	}
}

// adminModels are a model with no host, a pinned agent that is off, and
// a model that no host can run.
func adminModels() []magiapi.AdminPlacedModel {
	return []magiapi.AdminPlacedModel{
		{Name: "gemma-4-12b", Model: "gemma-4-12b", Enabled: true, NeedMib: ptr(uint64(9000)), NeedMeasured: ptr(true), Hosts: []magiapi.AdminModelHost{
			{Name: "alpha", State: "ready", InFlight: 2, FreeMib: ptr(uint64(7000))},
			{Name: "beta", State: "room", FreeMib: ptr(uint64(24000))},
			{Name: "delta", State: "no_room", FreeMib: ptr(uint64(2000))},
			{Name: "gamma", State: "busy"},
		}},
		{Name: "claude-opus-5-5-cli", Model: "claude-opus-5-5", Pin: ptr("alpha"), Hosts: []magiapi.AdminModelHost{{Name: "alpha", State: "ready"}}},
		{Name: "qwen3.8-27b-gsq", Model: "qwen3.8-27b-gsq", Enabled: true, Hosts: []magiapi.AdminModelHost{{Name: "beta", State: "starting"}}},
		{Name: "big", Model: "big", Enabled: true, NeedMib: ptr(uint64(80000)), NeedMeasured: ptr(false), Hosts: []magiapi.AdminModelHost{}},
	}
}

// adminPlacement is a round of the placement controller after a host
// left.
func adminPlacement() magiapi.AdminPlacement {
	return magiapi.AdminPlacement{AtMs: ptr(uint64(1770000060000)),
		Roles: []magiapi.AdminRolePlacement{
			{Role: "decide", Importance: 100, State: "ready", Model: ptr("dec"), Host: ptr("beta")},
			{Role: "persona-turn", Importance: 80, State: "loading", Model: ptr("gemma-4-12b"), Host: ptr("beta"), Reason: ptr("host alpha left: no report for 2 minutes")},
			{Role: "note-taker", Importance: 60, State: "none", Reason: ptr("notes: no host has an engine for it")},
			{Role: "step.code-change.backup", Importance: 0, State: "on_demand"},
		},
		Moves: []magiapi.AdminPlacementMove{
			{AtMs: 1770000060000, Role: "persona-turn", Model: "gemma-4-12b", Host: "beta", Reason: "host alpha left: no report for 2 minutes"},
			{AtMs: 1770000000000, Role: "decide", Model: "dec", Host: "beta", Reason: "host alpha left: no report for 2 minutes", Error: ptr("no_room: dec needs 4000 MiB")},
		},
		Incidents: []magiapi.AdminPlacementIncident{{Subject: "inference/alpha", SinceMs: 1770000000000,
			Message: "Inference host alpha left (no report for 2 minutes). Roles with no loaded model: decide, persona-turn.",
			Repair:  []string{"load dec on beta for decide", "load gemma-4-12b on beta for persona-turn"}, EndedMs: ptr(uint64(1770000060000))}},
	}
}

// admin models prints the placement of each role with the last moves and
// the incidents, then each model of the inference hosts with its need and
// the hosts that have it loaded or can load it; admin hosts prints the
// same model table after the hosts.
func TestAdminModelsCommand(t *testing.T) {
	c := jsonCLI(t, &fakePages{placed: adminModels(), placement: adminPlacement()})
	out := capture(t, func() error { return c.run("admin", []string{"models"}) })
	t0 := time.UnixMilli(1770000000000).Format("15:04:05")
	t1 := time.UnixMilli(1770000060000).Format("15:04:05")
	placement := "Placement of " + t1 + ":\n" +
		"ROLE                     IMPORTANCE  STATE      MODEL        HOST  REASON\n" +
		"decide                   100         ready      dec          beta  -\n" +
		"persona-turn             80          loading    gemma-4-12b  beta  host alpha left: no report for 2 minutes\n" +
		"note-taker               60          none       -            -     notes: no host has an engine for it\n" +
		"step.code-change.backup  0           on_demand  -            -     -\n" +
		"\nLast moves:\n" +
		"TIME      ROLE          MODEL        HOST  REASON\n" +
		t1 + "  persona-turn  gemma-4-12b  beta  host alpha left: no report for 2 minutes\n" +
		t0 + "  decide        dec          beta  host alpha left: no report for 2 minutes; failed: no_room: dec needs 4000 MiB\n" +
		"\nIncidents:\n" +
		t0 + " inference/alpha (ended " + t1 + "): Inference host alpha left (no report for 2 minutes). Roles with no loaded model: decide, persona-turn. " +
		"Repair: load dec on beta for decide; load gemma-4-12b on beta for persona-turn.\n"
	models := "MODEL                ENGINE           ON   PIN    NEEDS                HOSTS\n" +
		"gemma-4-12b          gemma-4-12b      on   -      9000 MiB (measured)  alpha: loaded, 2 in flight; beta: can load, 24000 MiB free; delta: no room, 2000 MiB free; gamma: busy with the work of its owner\n" +
		"claude-opus-5-5-cli  claude-opus-5-5  off  alpha  ?                    alpha: loaded, 0 in flight\n" +
		"qwen3.8-27b-gsq      qwen3.8-27b-gsq  on   -      ?                    beta: loading\n" +
		"big                  big              on   -      80000 MiB (set)      none\n"
	if want := placement + "\n" + models; out != want {
		t.Fatalf("admin models\n got:\n%s\nwant:\n%s", out, want)
	}
	hosts := capture(t, func() error { return c.run("admin", []string{"hosts"}) })
	if hosts != "No inference host connected to this Magi since it started.\n\n"+models {
		t.Fatalf("admin hosts with models:\n%s", hosts)
	}
	js := capture(t, func() error { return c.run("admin", []string{"models", "-json"}) })
	var got struct {
		Placement magiapi.AdminPlacement     `json:"placement"`
		Models    []magiapi.AdminPlacedModel `json:"models"`
	}
	if err := json.Unmarshal([]byte(js), &got); err != nil || len(got.Models) != 4 || got.Models[0].Hosts[1].State != "room" || *got.Models[1].Pin != "alpha" ||
		len(got.Placement.Roles) != 4 || got.Placement.Roles[1].State != "loading" || len(got.Placement.Moves) != 2 {
		t.Fatalf("admin models -json: %q %v", js, err)
	}
	none := jsonCLI(t, &fakePages{})
	if out := capture(t, func() error { return none.run("admin", []string{"models"}) }); out != "The placement controller did not run yet.\n\nThe model catalog has no model of the inference hosts.\n" {
		t.Fatalf("no models: %q", out)
	}
}

// With no host, the command says so.
func TestAdminHostsNone(t *testing.T) {
	c := jsonCLI(t, &fakePages{})
	if out := capture(t, func() error { return c.run("admin", []string{"hosts"}) }); out != "No inference host connected to this Magi since it started.\n" {
		t.Fatalf("got %q", out)
	}
}

func (f *fakePages) PutModelFilePart(_ context.Context, r magiapi.PutModelFilePartRequest) (magiapi.PutModelFilePartResponse, error) {
	sum := sha256.Sum256(r.Body)
	d := "sha256:" + hex.EncodeToString(sum[:])
	f.parts[d] = r.Body
	return magiapi.PutModelFilePartResponse{Digest: d, Size: uint64(len(r.Body))}, nil
}

func (f *fakePages) PutModelFile(_ context.Context, r magiapi.PutModelFileRequest) (magiapi.ModelFileRef, error) {
	f.modelFile = r
	var n uint64
	for _, d := range r.Parts {
		n += uint64(len(f.parts[d]))
	}
	return magiapi.ModelFileRef{Artifact: "sha256:list", Sha256: r.Sha256, Size: n}, nil
}

// admin model-file puts a file in parts of 8 MiB in the order of the
// file, and prints the file of a load.
func TestAdminModelFileCommand(t *testing.T) {
	f := &fakePages{parts: map[string][]byte{}}
	c := jsonCLI(t, f)
	body := make([]byte, 2*modelFilePart+3)
	rand.Read(body)
	path := filepath.Join(t.TempDir(), "weights.gguf")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	out := capture(t, func() error { return c.run("admin", []string{"model-file", path, "-name", "qwen.gguf"}) })
	sum := sha256.Sum256(body)
	var ref magiapi.ModelFileRef
	if err := json.Unmarshal([]byte(out), &ref); err != nil {
		t.Fatalf("output %q: %v", out, err)
	}
	if ref.Artifact != "sha256:list" || ref.Sha256 != hex.EncodeToString(sum[:]) || ref.Size != uint64(len(body)) {
		t.Fatalf("printed %+v", ref)
	}
	if f.modelFile.Name != "qwen.gguf" || f.modelFile.Sha256 != ref.Sha256 || len(f.modelFile.Parts) != 3 {
		t.Fatalf("put-model-file %+v", f.modelFile)
	}
	var got []byte
	for k, d := range f.modelFile.Parts {
		if want := min(modelFilePart, len(body)-k*modelFilePart); len(f.parts[d]) != want {
			t.Fatalf("part %d has %d bytes, want %d", k, len(f.parts[d]), want)
		}
		got = append(got, f.parts[d]...)
	}
	if !bytes.Equal(got, body) {
		t.Fatal("the parts are not the file")
	}
	// The name defaults to the base name of the file.
	capture(t, func() error { return c.run("admin", []string{"model-file", path}) })
	if f.modelFile.Name != "weights.gguf" {
		t.Fatalf("default name %q", f.modelFile.Name)
	}
}

func (f *fakePages) AdminResetNeed(_ context.Context, r magiapi.AdminResetNeedRequest) (magiapi.AdminResetNeedResponse, error) {
	f.resets = append(f.resets, r.Name)
	return magiapi.AdminResetNeedResponse{Name: r.Name, WasMib: f.wasMib}, nil
}

// admin reset-need resets the learned need of one model, and tells the
// measure that the reset removed.
func TestAdminResetNeedCommand(t *testing.T) {
	f := &fakePages{wasMib: ptr(uint64(15000))}
	c := jsonCLI(t, f)
	out := capture(t, func() error { return c.run("admin", []string{"reset-need", "gemma-4-12b"}) })
	if want := "Reset the learned need of gemma-4-12b (the measure was 15000 MiB). A gpu_used measure sets it again only from an engine that starts after the reset; a per-process measure sets it at once.\n"; out != want {
		t.Fatalf("output %q, want %q", out, want)
	}
	f.wasMib = nil
	out = capture(t, func() error { return c.run("admin", []string{"reset-need", "qwen"}) })
	if out != "qwen had no learned need.\n" {
		t.Fatalf("output with no learned need %q", out)
	}
	if strings.Join(f.resets, ",") != "gemma-4-12b,qwen" {
		t.Fatalf("resets %v", f.resets)
	}
	for _, args := range [][]string{{"reset-need"}, {"reset-need", "a", "b"}} {
		if err := c.run("admin", args); err == nil || err.Error() != "admin reset-need MODEL" {
			t.Fatalf("admin %v: %v, want the usage", args, err)
		}
	}
	if len(f.resets) != 2 {
		t.Fatalf("a call with a usage error: %v", f.resets)
	}
}
