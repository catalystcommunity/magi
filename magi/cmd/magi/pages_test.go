package main

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn"
	"github.com/catalystcommunity/magi/lib/authn/authntest"
	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
)

// fakePages answers the two page calls of the Magi service, so the CLI
// commands can be tested against the real RPC transport and codec.
type fakePages struct {
	magiapi.MagiService
	pages   []magiapi.Page
	devices []magiapi.Device
	got     []string // the ids that get-page asked for
	runners []magiapi.RunnerInfo
	release *string
	started *uint64
	task    magiapi.Task
	said    magiapi.SayResponse
	msgs    []magiapi.Message // the stream that read gives
	tasks   []magiapi.Task
	studies []magiapi.StartStudyRequest    // the calls of start-study
	learned []magiapi.LearnDocumentRequest // the calls of learn-document
	looks   map[string]int                 // the calls of get-document-import, by id
	know    magiapi.QueryKnowledgeResponse
	hosts   []magiapi.AdminInferenceHost
	// hostRelease is the inference host release of admin-inference-hosts,
	// placed are its models, and placement its placement.
	hostRelease *string
	placed      []magiapi.AdminPlacedModel
	placement   magiapi.AdminPlacement
	// parts are the bodies of put-model-file-part by digest, and
	// modelFile is the last put-model-file.
	parts     map[string][]byte
	modelFile magiapi.PutModelFileRequest
	// resets are the names of admin-reset-need, and wasMib its answer.
	resets []string
	wasMib *uint64
	// history is the answer of knowledge-history, and historyReq its last
	// request.
	history    []magiapi.KnowledgeChange
	historyReq magiapi.KnowledgeHistoryRequest
	// changeReq is the last request of change-knowledge.
	changeReq magiapi.ChangeKnowledgeRequest
}

func (f *fakePages) ChangeKnowledge(_ context.Context, r magiapi.ChangeKnowledgeRequest) (magiapi.ChangeKnowledgeResponse, error) {
	f.changeReq = r
	return magiapi.ChangeKnowledgeResponse{Change: magiapi.KnowledgeChange{Id: "chg_9", Record: r.Id + "_record", Operation: r.Operation, Actor: "user:a@example.local",
		Undoes: ptr(r.Id), AtMs: 1770000000000}}, nil
}

func (f *fakePages) KnowledgeHistory(_ context.Context, r magiapi.KnowledgeHistoryRequest) (magiapi.KnowledgeHistoryResponse, error) {
	f.historyReq = r
	return magiapi.KnowledgeHistoryResponse{Changes: f.history}, nil
}

func (f *fakePages) ListPages(context.Context, magiapi.ListPagesRequest) (magiapi.ListPagesResponse, error) {
	return magiapi.ListPagesResponse{Pages: f.pages}, nil
}

func (f *fakePages) ListDevices(context.Context, magiapi.ListDevicesRequest) (magiapi.ListDevicesResponse, error) {
	return magiapi.ListDevicesResponse{Devices: f.devices}, nil
}

func (f *fakePages) GetPage(_ context.Context, r magiapi.GetPageRequest) (magiapi.Page, error) {
	f.got = append(f.got, r.Id)
	for _, p := range f.pages {
		if p.Id == r.Id {
			return p, nil
		}
	}
	return magiapi.Page{}, rpc.NotFound("no such page")
}

func (f *fakePages) ListRunners(context.Context, magiapi.ListRunnersRequest) (magiapi.ListRunnersResponse, error) {
	return magiapi.ListRunnersResponse{Runners: f.runners, Release: f.release, StartedMs: f.started}, nil
}

func (f *fakePages) GetTask(context.Context, magiapi.GetTaskRequest) (magiapi.Task, error) {
	return f.task, nil
}

// pageServer serves the fake page store; it returns the server URL and the
// token that the CLI must send.
func pageServer(t *testing.T, f *fakePages) (string, string) {
	t.Helper()
	iss := authntest.New(t)
	ver := iss.Verifier(t)
	tok, err := iss.Issue(authn.Principal{Subject: "user:a@example.local", Kind: authn.KindUser}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	srv := &rpc.Server{Verifier: ver, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv.Register("MagiService", magiapi.MagiServiceOps(f))
	h := httptest.NewServer(rpc.Mux(srv, nil))
	t.Cleanup(h.Close)
	return h.URL, tok
}

// pageCLI returns a CLI that talks to a server with the given pages.
func pageCLI(t *testing.T, pages []magiapi.Page) *cli {
	t.Helper()
	f := &fakePages{pages: pages}
	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))
	return c
}

// capture collects what a command prints.
func capture(t *testing.T, run func() error) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	saved := os.Stdout
	os.Stdout = w
	runErr := run()
	w.Close()
	os.Stdout = saved
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatal(runErr)
	}
	return string(b)
}

// pages lists the pages that personas made: the title, the persona, the
// date, and the link that opens the page.
func TestPagesCommand(t *testing.T) {
	pages := []magiapi.Page{
		{Id: "sha256:1", Title: "Trip plan", Text: "# Trip plan", Persona: "magi", CreatedMs: 1770000000000},
		{Id: "sha256:2", Title: "Heating comparison", Text: "table", Persona: "beatrice", CreatedMs: 1770100000000},
	}
	c := pageCLI(t, pages)
	out := capture(t, func() error { return c.run("pages", nil) })
	want := []string{"Trip plan", "magi", "beatrice", c.p.Server + "/#/page/sha256:1", c.p.Server + "/#/page/sha256:2"}
	for _, p := range pages {
		want = append(want, time.UnixMilli(int64(p.CreatedMs)).Format("2006-01-02"))
	}
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Fatalf("pages output %q misses %q", out, w)
		}
	}
	// With no pages the command says so instead of printing nothing.
	empty := pageCLI(t, nil)
	if got := capture(t, func() error { return empty.run("pages", nil) }); got != "no pages\n" {
		t.Fatalf("empty pages output %q", got)
	}
}

// pages show prints the text of one page, and an unknown id is an error.
func TestPagesShowCommand(t *testing.T) {
	c := pageCLI(t, []magiapi.Page{
		{Id: "sha256:1", Title: "Trip plan", Persona: "magi", CreatedMs: 1770000000000,
			Text: "# Trip plan\n\n```mermaid\nflowchart LR\n  a --> b\n```"},
	})
	out := capture(t, func() error { return c.run("pages", []string{"show", "sha256:1"}) })
	for _, want := range []string{"Trip plan", "magi", "# Trip plan", "flowchart LR"} {
		if !strings.Contains(out, want) {
			t.Fatalf("pages show output %q misses %q", out, want)
		}
	}
	// An unknown page is an error, and the subcommand needs an id.
	if err := c.run("pages", []string{"show", "sha256:9"}); err == nil || !strings.Contains(err.Error(), "no such page") {
		t.Fatalf("unknown page error %v", err)
	}
	if err := c.run("pages", []string{"show"}); err == nil || !strings.Contains(err.Error(), "pages show ID") {
		t.Fatalf("missing id error %v", err)
	}
}

// devices shows the sound state of a device that reported it.
func TestDevicesCommand(t *testing.T) {
	av, am := uint64(3), uint64(7)
	devices := []magiapi.Device{
		{Id: "phone-0001", Kind: "phone", Name: "Pixel", SeenMs: uint64(time.Now().UnixMilli()),
			Health: &magiapi.DeviceHealth{Battery: ptr(uint64(80)), AlarmVolume: &av, AlarmMax: &am,
				Ringer: ptr("vibrate"), Dnd: ptr("none"), DndAccess: ptr(false), Notify: ptr(true)}},
		{Id: "tablet-0001", Kind: "tablet", Name: "Tablet", SeenMs: uint64(time.Now().UnixMilli()),
			Health: &magiapi.DeviceHealth{Battery: ptr(uint64(50))}},
		{Id: "phone-0002", Kind: "phone", Name: "Phone2", SeenMs: uint64(time.Now().UnixMilli()),
			Health: &magiapi.DeviceHealth{AlarmVolume: ptr(uint64(5))}},
		{Id: "phone-0003", Kind: "phone", Name: "Phone3", SeenMs: uint64(time.Now().UnixMilli()),
			Health: &magiapi.DeviceHealth{AlarmMax: ptr(uint64(7))}},
		{Id: "phone-0004", Kind: "phone", Name: "Phone4", SeenMs: uint64(time.Now().UnixMilli()),
			Health: &magiapi.DeviceHealth{AlarmVolume: ptr(uint64(5)), Ringer: ptr("normal")}},
	}
	f := &fakePages{devices: devices}
	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))
	out := capture(t, func() error { return c.run("devices", nil) })
	for _, want := range []string{
		"phone-0001  phone    Pixel",
		"    sound: alarm 3/7, ringer vibrate, dnd none, dnd access no, notifications on",
		"tablet-0001  tablet   Tablet",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("devices output %q misses %q", out, want)
		}
	}
	// A device whose Health has only Battery prints no sound: line.
	if strings.Contains(out, "tablet-0001") && strings.Contains(out, "sound:") {
		// The sound: line for tablet should not appear.
		lines := strings.Split(out, "\n")
		for i, line := range lines {
			if strings.Contains(line, "tablet-0001") && i+1 < len(lines) && strings.Contains(lines[i+1], "sound:") {
				t.Fatalf("tablet should not have a sound: line")
			}
		}
	}
	// Lone alarm fields and alarm+ringer combinations.
	lines := strings.Split(out, "\n")
	type pair struct {
		id   string
		want string
	}
	for _, p := range []pair{
		{"phone-0002", "    sound: alarm 5"},
		{"phone-0003", "    sound: alarm max 7"},
		{"phone-0004", "    sound: alarm 5, ringer normal"},
	} {
		found := false
		for i, line := range lines {
			if strings.HasPrefix(line, p.id) && i+1 < len(lines) && lines[i+1] == p.want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("device %s: expected next line %q", p.id, p.want)
		}
	}
}

// undo sends change-knowledge with the operation undo, the change, and the
// reason, and prints the change of the undo.
// devices shows the state of hands-free talk of a device that reported it.
func TestDevicesCommandMicrophone(t *testing.T) {
	devices := []magiapi.Device{
		{Id: "phone-0001", Kind: "phone", Name: "Pixel", SeenMs: uint64(time.Now().UnixMilli()),
			Health: &magiapi.DeviceHealth{MicWanted: ptr(true), MicOn: ptr(false), MicProblem: ptr("Magi has no permission for the microphone."),
				Models: ptr("ok"), WakeNames: ptr(uint64(0))}},
		{Id: "phone-0002", Kind: "phone", Name: "Phone2", SeenMs: uint64(time.Now().UnixMilli()),
			Health: &magiapi.DeviceHealth{MicWanted: ptr(false), MicOn: ptr(false), MicProblem: ptr(""), Models: ptr("absent")}},
		{Id: "tablet-0001", Kind: "tablet", Name: "Tablet", SeenMs: uint64(time.Now().UnixMilli()),
			Health: &magiapi.DeviceHealth{Battery: ptr(uint64(50))}},
	}
	f := &fakePages{devices: devices}
	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))
	out := capture(t, func() error { return c.run("devices", nil) })
	lines := strings.Split(out, "\n")
	next := func(id string) string {
		for i, line := range lines {
			if strings.HasPrefix(line, id+" ") && i+1 < len(lines) {
				return lines[i+1]
			}
		}
		t.Fatalf("devices output %q has no device %s", out, id)
		return ""
	}
	if got, want := next("phone-0001"), `    microphone: wanted on, off, why: "Magi has no permission for the microphone.", models ok, 0 wake names`; got != want {
		t.Errorf("phone-0001: %q, want %q", got, want)
	}
	if got, want := next("phone-0002"), "    microphone: turned off, off, models absent"; got != want {
		t.Errorf("phone-0002: %q, want %q", got, want)
	}
	// A report with no microphone fields prints no microphone line.
	if strings.Count(out, "microphone:") != 2 {
		t.Errorf("devices output %q: want 2 microphone lines", out)
	}
}

func TestUndoCommand(t *testing.T) {
	f := &fakePages{}
	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))
	out := capture(t, func() error { return c.run("undo", []string{"chg_1", "-m", "it was right"}) })
	if r := f.changeReq; r.Id != "chg_1" || r.Operation != "undo" || r.Reason == nil || *r.Reason != "it was right" || r.Value != nil || r.Field != nil {
		t.Fatalf("change-knowledge request %+v", r)
	}
	if out != "chg_9 undo chg_1_record undoes chg_1\n" {
		t.Fatalf("undo output %q", out)
	}
	if err := c.run("undo", nil); err == nil || err.Error() != "undo CHANGE [-m REASON]" {
		t.Fatalf("undo with no change: %v", err)
	}
}

// history with no id prints the audit log: the record of each change, and
// via, origin, and undoes. -days and -n cut the list.
func TestHistoryCommand(t *testing.T) {
	f := &fakePages{history: []magiapi.KnowledgeChange{
		{Id: "chg_2", Record: "ent_dana", Operation: "unmerge", Actor: "user:a@example.local", Via: ptr("service:magi"),
			Origin: ptr(`{"by": "user:a@example.local", "tool": "unmerge-knowledge"}`), Undoes: ptr("chg_1"), AtMs: 1770000060000},
		{Id: "chg_1", Record: "ent_dana", Operation: "merge", Actor: "user:a@example.local", Reason: ptr("the same person"), AtMs: 1770000000000},
	}}
	url, tok := pageServer(t, f)
	c := &cli{p: profile{Server: url, Token: tok}, ctx: context.Background()}
	c.magi = magiapi.NewMagiClient(rpc.NewClient(url, rpc.StaticToken(tok)))

	// The command reads the clock between start and end: since is in that
	// window, 7 days back (milliseconds, so start is truncated too).
	start := time.Now().Truncate(time.Millisecond)
	out := capture(t, func() error { return c.run("history", []string{"-days", "7", "-n", "20"}) })
	end := time.Now()
	r := f.historyReq
	if r.Id != "" || r.Limit == nil || *r.Limit != 20 || r.SinceMs == nil {
		t.Fatalf("history request %+v", r)
	}
	if since := time.UnixMilli(int64(*r.SinceMs)); since.Before(start.Add(-7*24*time.Hour)) || since.After(end.Add(-7*24*time.Hour)) {
		t.Fatalf("-days 7 gave since %v", since)
	}
	for _, want := range []string{"chg_2  unmerge", "record ent_dana", "via    service:magi", `origin {"by": "user:a@example.local", "tool": "unmerge-knowledge"}`,
		"undoes chg_1", "chg_1  merge", "the same person"} {
		if !strings.Contains(out, want) {
			t.Fatalf("history output %q misses %q", out, want)
		}
	}
	if strings.Index(out, "chg_2") > strings.Index(out, "chg_1") {
		t.Fatalf("history output changed the order: %q", out)
	}

	// With an id: the changes of that record, with no time or count cut.
	out = capture(t, func() error { return c.run("history", []string{"ent_dana"}) })
	if r := f.historyReq; r.Id != "ent_dana" || r.Limit != nil || r.SinceMs != nil {
		t.Fatalf("history ID request %+v", r)
	}
	if strings.Contains(out, "record ent_dana") {
		t.Fatalf("the history of one record names the record: %q", out)
	}
	f.history = nil
	if out := capture(t, func() error { return c.run("history", nil) }); out != "no changes\n" {
		t.Fatalf("empty history output %q", out)
	}
}
