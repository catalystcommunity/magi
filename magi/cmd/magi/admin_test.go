package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	magiapi "github.com/catalystcommunity/magi/magi/api"
)

func (f *fakePages) AdminInferenceHosts(context.Context, magiapi.AdminInferenceHostsRequest) (magiapi.AdminInferenceHostsResponse, error) {
	return magiapi.AdminInferenceHostsResponse{Hosts: f.hosts}, nil
}

// adminHosts are a host with a report and a host that did not answer.
func adminHosts() []magiapi.AdminInferenceHost {
	return []magiapi.AdminInferenceHost{
		{Name: "alpha", Connected: true, SeenMs: 1770000000000, AtMs: 1770000005000, Status: &magiapi.AdminInferenceStatus{
			State: "ready", Model: "qwen", InFlight: 1, EngineMib: ptr(uint64(7000)),
			Gpus:    []magiapi.AdminInferenceGpu{{Name: "NVIDIA RTX 4080", TotalMib: ptr(uint64(16000)), UsedMib: ptr(uint64(9000)), Util: ptr(uint64(3))}, {Name: "AMD 7480"}},
			Models:  []string{"qwen"},
			Engines: []string{"qwen", "gemma"},
			ModelFiles: []magiapi.AdminModelFile{
				{Dir: "/models", Path: "qwen.gguf", Size: 20 << 30, Format: "gguf", State: "hashed",
					Sha256: ptr("0123456789abcdef0123"), Engines: []string{"qwen"}},
				{Dir: "/models", Path: "notes-lora.gguf", Size: 40 << 20, Format: "adapter-gguf", State: "hashing", Engines: []string{}},
			},
		}},
		{Name: "beta", Connected: false, SeenMs: 1770000000000, AtMs: 1770000008000, Error: ptr("context deadline exceeded")},
	}
}

// admin hosts prints one table: a line for each host, GPU, engine, and
// model file. A host that did not answer has its error.
func TestAdminHostsCommand(t *testing.T) {
	c := jsonCLI(t, &fakePages{hosts: adminHosts()})
	out := capture(t, func() error { return c.run("admin", []string{"hosts"}) })
	t1 := time.UnixMilli(1770000005000).Format("15:04:05")
	t2 := time.UnixMilli(1770000008000).Format("15:04:05")
	want := "HOST   PART    NAME             FACTS\n" +
		"alpha  host    alpha            connected, report " + t1 + ", ready, 1 in flight\n" +
		"alpha  gpu     NVIDIA RTX 4080  9000/16000 MiB used, use 3%\n" +
		"alpha  gpu     AMD 7480         ?/? MiB used\n" +
		"alpha  engine  qwen             loaded, ready, 7000 MiB\n" +
		"alpha  engine  gemma            not loaded\n" +
		"alpha  file    qwen.gguf        gguf, 20.0 GiB, sha256 0123456789ab, in /models, engines qwen\n" +
		"alpha  file    notes-lora.gguf  adapter-gguf, 40.0 MiB, hashing, in /models\n" +
		"beta   host    beta             not connected, report " + t2 + ", error: context deadline exceeded\n"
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
	if len(got) != 2 || got[0].Status == nil || len(got[0].Status.ModelFiles) != 2 || *got[0].Status.ModelFiles[0].Sha256 != "0123456789abcdef0123" ||
		got[1].Error == nil || *got[1].Error != "context deadline exceeded" {
		t.Fatalf("hosts %+v", got)
	}
}

// With no host, the command says so.
func TestAdminHostsNone(t *testing.T) {
	c := jsonCLI(t, &fakePages{})
	if out := capture(t, func() error { return c.run("admin", []string{"hosts"}) }); out != "No inference host connected to this Magi since it started.\n" {
		t.Fatalf("got %q", out)
	}
}
