package server_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	api "github.com/catalystcommunity/magi/primitives/conversation/api"
	"github.com/catalystcommunity/magi/primitives/conversation/server"
	"github.com/catalystcommunity/magi/primitives/conversation/store"
)

func TestDevicesAndNotices(t *testing.T) {
	// A long poll interval shows that a notice wakes a waiting device
	// through a notification, also from the other replica.
	e := setup(t, 2, 20*time.Second)
	ctx := context.Background()
	must[api.Persona](t)(e.client(0, "user:root@example.local", server.ScopeAdmin).PutPersona(ctx, api.PutPersonaRequest{Id: magi, Name: "Magi", Sharing: "private"}))
	a, b, svc := e.client(0, alice), e.client(0, bob), e.client(1, "service:magi", server.ScopeActAs)
	st := must[api.Stream](t)(a.OpenStream(ctx, api.OpenStreamRequest{Persona: magi}))
	msg := must[api.Utterance](t)(svc.Post(ctx, api.PostRequest{Stream: st.Id, Text: "The report is ready.", Author: ptr(magi), AuthorKind: ptr("persona")}))

	phone := must[api.Device](t)(a.PutDevice(ctx, api.PutDeviceRequest{Id: "phone-0001", Kind: "phone", Name: "Pixel", Can: []string{"speak", "notify"}}))
	if phone.Person != alice || phone.Active || len(phone.Can) != 2 {
		t.Fatalf("device = %+v", phone)
	}
	must[api.Device](t)(a.PutDevice(ctx, api.PutDeviceRequest{Id: "web-00001", Kind: "browser", Name: "Firefox", Active: ptr(true), HandsFree: ptr(true)}))
	// The same id for another person is another device.
	must[api.Device](t)(b.PutDevice(ctx, api.PutDeviceRequest{Id: "phone-0001", Kind: "phone", Name: "Bob's phone"}))
	_, err := a.PutDevice(ctx, api.PutDeviceRequest{Id: "x", Kind: "phone", Name: "P"})
	wantCode(t, err, http.StatusBadRequest)
	_, err = a.PutDevice(ctx, api.PutDeviceRequest{Id: "phone-0002", Kind: "toaster", Name: "P"})
	wantCode(t, err, http.StatusBadRequest)
	if l := must[api.ListDevicesResponse](t)(a.ListDevices(ctx, api.ListDevicesRequest{})); len(l.Devices) != 2 {
		t.Fatalf("devices = %+v", l)
	}
	_, err = a.ListDevices(ctx, api.ListDevicesRequest{Person: ptr(bob)})
	wantCode(t, err, http.StatusForbidden)

	t.Run("the health of a device", func(t *testing.T) {
		start := uint64(time.Now().UnixMilli())
		put := api.PutDeviceRequest{Id: "phone-0001", Kind: "phone", Name: "Pixel", Can: []string{"speak", "notify"}}
		put.Health = &api.DeviceHealth{Battery: ptr(uint64(81)), Charging: ptr(false), WindowS: ptr(uint64(60)), ListenS: ptr(uint64(60)), SoundS: ptr(uint64(7)), Wakes: ptr(uint64(1))}
		d := must[api.Device](t)(a.PutDevice(ctx, put))
		if d.Health == nil || deref(d.Health.Battery) != 81 || d.Health.Charging == nil || *d.Health.Charging || deref(d.Health.SoundS) != 7 {
			t.Fatalf("health = %+v", d.Health)
		}
		time.Sleep(5 * time.Millisecond)
		put.Health = &api.DeviceHealth{Battery: ptr(uint64(80)), Charging: ptr(false), WindowS: ptr(uint64(60))}
		must[api.Device](t)(a.PutDevice(ctx, put))
		time.Sleep(5 * time.Millisecond)
		// A hello with no report keeps the last report and adds none.
		put.Health = nil
		d = must[api.Device](t)(a.PutDevice(ctx, put))
		if d.Health == nil || deref(d.Health.Battery) != 80 {
			t.Fatalf("health after a hello with no report = %+v", d.Health)
		}
		reports := must[api.ListDeviceReportsResponse](t)(a.ListDeviceReports(ctx, api.ListDeviceReportsRequest{Device: "phone-0001"})).Reports
		if len(reports) != 2 || deref(reports[0].Health.Battery) != 81 || deref(reports[1].Health.Battery) != 80 ||
			reports[0].AtMs < start || reports[1].AtMs <= reports[0].AtMs || deref(reports[0].Health.Wakes) != 1 || reports[1].Health.Wakes != nil {
			t.Fatalf("reports = %+v", reports)
		}
		// since_ms and limit: the newest reports.
		if l := must[api.ListDeviceReportsResponse](t)(a.ListDeviceReports(ctx, api.ListDeviceReportsRequest{Device: "phone-0001", SinceMs: ptr(reports[1].AtMs)})); len(l.Reports) != 1 {
			t.Fatalf("reports since the second = %+v", l)
		}
		if l := must[api.ListDeviceReportsResponse](t)(a.ListDeviceReports(ctx, api.ListDeviceReportsRequest{Device: "phone-0001", Limit: ptr(uint64(1))})); len(l.Reports) != 1 || deref(l.Reports[0].Health.Battery) != 80 {
			t.Fatalf("the newest report = %+v", l)
		}
		// The device with the same id of a different person has no reports,
		// and a person does not read the reports of a different person.
		if l := must[api.ListDeviceReportsResponse](t)(b.ListDeviceReports(ctx, api.ListDeviceReportsRequest{Device: "phone-0001"})); len(l.Reports) != 0 {
			t.Fatalf("reports of the device of a different person = %+v", l)
		}
		_, err := b.ListDeviceReports(ctx, api.ListDeviceReportsRequest{Device: "phone-0001", Person: ptr(alice)})
		wantCode(t, err, http.StatusForbidden)
		if l := must[api.ListDeviceReportsResponse](t)(svc.ListDeviceReports(ctx, api.ListDeviceReportsRequest{Device: "phone-0001", Person: ptr(alice)})); len(l.Reports) != 2 {
			t.Fatalf("reports for a service that acts for the person = %+v", l)
		}
		put.Health = &api.DeviceHealth{Battery: ptr(uint64(101))}
		_, err = a.PutDevice(ctx, put)
		wantCode(t, err, http.StatusBadRequest)
		put.Health = &api.DeviceHealth{WindowS: ptr(uint64(90000))}
		_, err = a.PutDevice(ctx, put)
		wantCode(t, err, http.StatusBadRequest)
		// A removed device has no reports.
		scratch := api.PutDeviceRequest{Id: "tablet-001", Kind: "phone", Name: "Tablet", Health: &api.DeviceHealth{Battery: ptr(uint64(50))}}
		must[api.Device](t)(a.PutDevice(ctx, scratch))
		must[api.Device](t)(a.RemoveDevice(ctx, api.RemoveDeviceRequest{Id: "tablet-001"}))
		if l := must[api.ListDeviceReportsResponse](t)(a.ListDeviceReports(ctx, api.ListDeviceReportsRequest{Device: "tablet-001"})); len(l.Reports) != 0 {
			t.Fatalf("reports of a removed device = %+v", l)
		}
	})

	t.Run("the sound fields of a device", func(t *testing.T) {
		av, am := uint64(3), uint64(7)
		put := api.PutDeviceRequest{Id: "tablet-002", Kind: "phone", Name: "Tablet",
			Health: &api.DeviceHealth{Battery: ptr(uint64(80)), AlarmVolume: &av, AlarmMax: &am,
				Ringer: ptr("vibrate"), Dnd: ptr("priority"), DndAccess: ptr(false), Notify: ptr(true)}}
		d := must[api.Device](t)(a.PutDevice(ctx, put))
		h := d.Health
		if h == nil || deref(h.Battery) != 80 || deref(h.AlarmVolume) != 3 || deref(h.AlarmMax) != 7 ||
			h.Ringer == nil || *h.Ringer != "vibrate" || h.Dnd == nil || *h.Dnd != "priority" ||
			h.DndAccess == nil || *h.DndAccess || h.Notify == nil || !*h.Notify {
			t.Fatalf("put returned %+v", h)
		}
		// ListDevices returns the same values.
		l := must[api.ListDevicesResponse](t)(a.ListDevices(ctx, api.ListDevicesRequest{}))
		var found bool
		for _, dev := range l.Devices {
			if dev.Id == "tablet-002" {
				found = true
				h2 := dev.Health
				if h2 == nil || deref(h2.AlarmVolume) != 3 || deref(h2.AlarmMax) != 7 ||
					h2.Ringer == nil || *h2.Ringer != "vibrate" || h2.Dnd == nil || *h2.Dnd != "priority" ||
					h2.DndAccess == nil || *h2.DndAccess || h2.Notify == nil || !*h2.Notify {
					t.Fatalf("list devices returned %+v", h2)
				}
			}
		}
		if !found {
			t.Fatal("tablet-002 not in list devices")
		}
		// ListDeviceReports returns the same values.
		reports := must[api.ListDeviceReportsResponse](t)(a.ListDeviceReports(ctx, api.ListDeviceReportsRequest{Device: "tablet-002"})).Reports
		if len(reports) != 1 {
			t.Fatalf("reports count = %d", len(reports))
		}
		h3 := reports[0].Health
		if h3.AlarmVolume == nil || deref(h3.AlarmVolume) != 3 || h3.AlarmMax == nil || deref(h3.AlarmMax) != 7 ||
			h3.Ringer == nil || *h3.Ringer != "vibrate" || h3.Dnd == nil || *h3.Dnd != "priority" ||
			h3.DndAccess == nil || *h3.DndAccess || h3.Notify == nil || !*h3.Notify {
			t.Fatalf("reports returned %+v", h3)
		}
		// Remove the device: later subtests count devices.
		must[api.Device](t)(a.RemoveDevice(ctx, api.RemoveDeviceRequest{Id: "tablet-002"}))
	})

	t.Run("the microphone state of a device", func(t *testing.T) {
		problem := "Android gives the microphone only to an open app."
		put := api.PutDeviceRequest{Id: "tablet-003", Kind: "phone", Name: "Tablet",
			Health: &api.DeviceHealth{Battery: ptr(uint64(70)), MicWanted: ptr(true), MicOn: ptr(false),
				MicProblem: ptr(problem), Models: ptr("failed"), WakeNames: ptr(uint64(3))}}
		check := func(where string, h *api.DeviceHealth) {
			t.Helper()
			if h == nil || h.MicWanted == nil || !*h.MicWanted || h.MicOn == nil || *h.MicOn || deref(h.MicProblem) != problem ||
				deref(h.Models) != "failed" || deref(h.WakeNames) != 3 {
				t.Fatalf("%s returned %+v", where, h)
			}
		}
		check("put", must[api.Device](t)(a.PutDevice(ctx, put)).Health)
		var found bool
		for _, dev := range must[api.ListDevicesResponse](t)(a.ListDevices(ctx, api.ListDevicesRequest{})).Devices {
			if dev.Id == "tablet-003" {
				found = true
				check("list devices", dev.Health)
			}
		}
		if !found {
			t.Fatal("tablet-003 not in list devices")
		}
		reports := must[api.ListDeviceReportsResponse](t)(a.ListDeviceReports(ctx, api.ListDeviceReportsRequest{Device: "tablet-003"})).Reports
		if len(reports) != 1 {
			t.Fatalf("reports = %+v", reports)
		}
		check("reports", &reports[0].Health)

		// A report of an older build has none of the fields. On is false,
		// the problem is "", and no name is 0: they are values, not absent.
		time.Sleep(5 * time.Millisecond)
		must[api.Device](t)(a.PutDevice(ctx, api.PutDeviceRequest{Id: "tablet-003", Kind: "phone", Name: "Tablet", Health: &api.DeviceHealth{Battery: ptr(uint64(69))}}))
		time.Sleep(5 * time.Millisecond)
		must[api.Device](t)(a.PutDevice(ctx, api.PutDeviceRequest{Id: "tablet-003", Kind: "phone", Name: "Tablet",
			Health: &api.DeviceHealth{MicWanted: ptr(false), MicOn: ptr(false), MicProblem: ptr(""), Models: ptr("ok"), WakeNames: ptr(uint64(0))}}))
		reports = must[api.ListDeviceReportsResponse](t)(a.ListDeviceReports(ctx, api.ListDeviceReportsRequest{Device: "tablet-003"})).Reports
		if len(reports) != 3 {
			t.Fatalf("reports = %+v", reports)
		}
		if h := reports[1].Health; h.MicWanted != nil || h.MicOn != nil || h.MicProblem != nil || h.Models != nil || h.WakeNames != nil {
			t.Fatalf("a report with no microphone fields = %+v", h)
		}
		if h := reports[2].Health; h.MicWanted == nil || *h.MicWanted || h.MicOn == nil || *h.MicOn || h.MicProblem == nil || *h.MicProblem != "" ||
			deref(h.Models) != "ok" || h.WakeNames == nil || *h.WakeNames != 0 {
			t.Fatalf("a report with zero values = %+v", h)
		}

		// The problem is cut to 200 characters (not bytes).
		long := strings.Repeat("é", 300)
		put.Health = &api.DeviceHealth{MicProblem: ptr(long)}
		d := must[api.Device](t)(a.PutDevice(ctx, put))
		if d.Health == nil || deref(d.Health.MicProblem) != strings.Repeat("é", 200) {
			t.Fatalf("a long problem = %q", deref(d.Health.MicProblem))
		}
		if deref(put.Health.MicProblem) != long {
			t.Fatal("put-device changed the request of the caller")
		}
		put.Health = &api.DeviceHealth{Models: ptr("loaded")}
		_, err := a.PutDevice(ctx, put)
		wantCode(t, err, http.StatusBadRequest)
		if err == nil || !strings.Contains(err.Error(), "health.models must be one of") {
			t.Fatalf("an unknown models state: %v", err)
		}
		// Remove the device: later subtests count devices.
		must[api.Device](t)(a.RemoveDevice(ctx, api.RemoveDeviceRequest{Id: "tablet-003"}))
	})

	t.Run("the version of the client app", func(t *testing.T) {
		put := api.PutDeviceRequest{Id: "phone-0001", Kind: "phone", Name: "Pixel", AppVersion: ptr("0.1.0-abc"), AppBuild: ptr(uint64(41)), UpdateError: ptr("no space")}
		d := must[api.Device](t)(a.PutDevice(ctx, put))
		if deref(d.AppVersion) != "0.1.0-abc" || deref(d.AppBuild) != 41 || deref(d.UpdateError) != "no space" {
			t.Fatalf("device = %+v", d)
		}
		// A client that does not send its version keeps the record. An
		// empty update_error removes the failure.
		d = must[api.Device](t)(a.PutDevice(ctx, api.PutDeviceRequest{Id: "phone-0001", Kind: "phone", Name: "Pixel", UpdateError: ptr("")}))
		if deref(d.AppVersion) != "0.1.0-abc" || deref(d.AppBuild) != 41 || d.UpdateError != nil {
			t.Fatalf("device = %+v", d)
		}
		// The devices of all people are for the admin scope.
		_, err := a.ListDevices(ctx, api.ListDevicesRequest{All: ptr(true)})
		wantCode(t, err, http.StatusForbidden)
		all := must[api.ListDevicesResponse](t)(e.client(0, "service:magi", server.ScopeAdmin).ListDevices(ctx, api.ListDevicesRequest{All: ptr(true)}))
		if len(all.Devices) != 3 {
			t.Fatalf("all devices = %+v", all)
		}
	})

	t.Run("notify needs act-as", func(t *testing.T) {
		_, err := a.Notify(ctx, api.NotifyRequest{Utterance: msg.Id, Title: "Report"})
		wantCode(t, err, http.StatusForbidden)
		_, err = svc.Notify(ctx, api.NotifyRequest{Utterance: msg.Id, Title: "Report", Device: ptr("phone-9999")})
		wantCode(t, err, http.StatusNotFound)
		_, err = svc.Notify(ctx, api.NotifyRequest{Utterance: msg.Id, Title: "Report", Urgency: ptr("panic")})
		wantCode(t, err, http.StatusBadRequest)
	})

	var toPhone api.Notice
	t.Run("a notice wakes the device it is for", func(t *testing.T) {
		got := make(chan api.WaitNoticesResponse, 1)
		go func() {
			r, err := a.WaitNotices(ctx, api.WaitNoticesRequest{Device: "phone-0001", WaitMs: ptr(uint64(15000))})
			if err != nil {
				t.Error(err)
			}
			got <- r
		}()
		time.Sleep(300 * time.Millisecond)
		toPhone = must[api.Notice](t)(svc.Notify(ctx, api.NotifyRequest{Utterance: msg.Id, Title: "Read the report", Device: ptr("phone-0001")}))
		select {
		case r := <-got:
			if len(r.Notices) != 1 || r.Notices[0].Id != toPhone.Id || r.Notices[0].Text != "The report is ready." || r.Notices[0].Urgency != "normal" {
				t.Fatalf("woken = %+v", r)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("wait-notices did not wake")
		}
		// Not for the browser, and not for the other person.
		if r := must[api.WaitNoticesResponse](t)(a.WaitNotices(ctx, api.WaitNoticesRequest{Device: "web-00001"})); len(r.Notices) != 0 {
			t.Fatalf("browser got %+v", r)
		}
		if r := must[api.WaitNoticesResponse](t)(b.WaitNotices(ctx, api.WaitNoticesRequest{Device: "phone-0001"})); len(r.Notices) != 0 {
			t.Fatalf("bob got %+v", r)
		}
		_, err := b.AckNotice(ctx, api.AckNoticeRequest{Id: toPhone.Id})
		wantCode(t, err, http.StatusNotFound)
	})

	t.Run("a delivered notice does not come again", func(t *testing.T) {
		n := must[api.Notice](t)(a.DeliverNotice(ctx, api.DeliverNoticeRequest{Id: toPhone.Id, Device: "phone-0001", How: "notified"}))
		if len(n.Deliveries) != 1 || n.Deliveries[0].How != "notified" {
			t.Fatalf("delivered = %+v", n)
		}
		if r := must[api.WaitNoticesResponse](t)(a.WaitNotices(ctx, api.WaitNoticesRequest{Device: "phone-0001"})); len(r.Notices) != 0 {
			t.Fatalf("again = %+v", r)
		}
	})

	t.Run("a notice for all devices closes on all", func(t *testing.T) {
		all := must[api.Notice](t)(svc.Notify(ctx, api.NotifyRequest{Utterance: msg.Id, Title: "Task done", Urgency: ptr("high")}))
		for _, d := range []string{"phone-0001", "web-00001"} {
			r := must[api.WaitNoticesResponse](t)(a.WaitNotices(ctx, api.WaitNoticesRequest{Device: d}))
			if len(r.Notices) != 1 || r.Notices[0].Id != all.Id {
				t.Fatalf("%s got %+v", d, r)
			}
			must[api.Notice](t)(a.DeliverNotice(ctx, api.DeliverNoticeRequest{Id: all.Id, Device: d, How: "spoken"}))
		}
		r0 := must[api.WaitNoticesResponse](t)(a.WaitNotices(ctx, api.WaitNoticesRequest{Device: "phone-0001", ClosedAfter: ptr(uint64(0))}))
		// The phone waits; the person acknowledges on the browser.
		got := make(chan api.WaitNoticesResponse, 1)
		go func() {
			r, _ := a.WaitNotices(ctx, api.WaitNoticesRequest{Device: "phone-0001", WaitMs: ptr(uint64(15000)), ClosedAfter: ptr(r0.NowMs)})
			got <- r
		}()
		time.Sleep(300 * time.Millisecond)
		acked := must[api.Notice](t)(e.client(1, alice).AckNotice(ctx, api.AckNoticeRequest{Id: all.Id, Device: ptr("web-00001")}))
		if acked.AckedMs == nil || deref(acked.AckedBy) != "device:web-00001" || len(acked.Deliveries) != 2 {
			t.Fatalf("acked = %+v", acked)
		}
		select {
		case r := <-got:
			if len(r.Closed) != 1 || r.Closed[0] != all.Id {
				t.Fatalf("closed = %+v", r)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ack did not wake the phone")
		}
		open := must[api.ListNoticesResponse](t)(a.ListNotices(ctx, api.ListNoticesRequest{Open: ptr(true)}))
		if len(open.Notices) != 1 || open.Notices[0].Id != toPhone.Id {
			t.Fatalf("open = %+v", open)
		}
	})

	t.Run("remove a device", func(t *testing.T) {
		must[api.Device](t)(a.RemoveDevice(ctx, api.RemoveDeviceRequest{Id: "web-00001"}))
		_, err := a.WaitNotices(ctx, api.WaitNoticesRequest{Device: "web-00001"})
		wantCode(t, err, http.StatusNotFound)
	})
}

func deref[T any](p *T) T {
	var z T
	if p != nil {
		return *p
	}
	return z
}

// The attention settings hold a notice: quiet mode holds each urgency, a
// page included, and the hours of an urgency hold a notice outside them.
// A change of the settings releases what it holds no more.
func TestAttentionSettingsHoldNotices(t *testing.T) {
	e := setup(t, 1, 50*time.Millisecond)
	ctx := context.Background()
	must[api.Persona](t)(e.client(0, "user:root@example.local", server.ScopeAdmin).PutPersona(ctx, api.PutPersonaRequest{Id: magi, Name: "Magi", Sharing: "private"}))
	a, b, svc := e.client(0, alice), e.client(0, bob), e.client(0, "service:magi", server.ScopeActAs)
	st := must[api.Stream](t)(a.OpenStream(ctx, api.OpenStreamRequest{Persona: magi}))
	must[api.Device](t)(a.PutDevice(ctx, api.PutDeviceRequest{Id: "phone-0001", Kind: "phone", Name: "Pixel", Can: []string{"notify"}}))
	notify := func(text, urgency string) api.Notice {
		t.Helper()
		msg := must[api.Utterance](t)(svc.Post(ctx, api.PostRequest{Stream: st.Id, Text: text, Author: ptr(magi), AuthorKind: ptr("persona")}))
		return must[api.Notice](t)(svc.Notify(ctx, api.NotifyRequest{Utterance: msg.Id, Title: text, Urgency: ptr(urgency)}))
	}
	pending := func() []string {
		t.Helper()
		var titles []string
		for _, n := range must[api.WaitNoticesResponse](t)(a.WaitNotices(ctx, api.WaitNoticesRequest{Device: "phone-0001"})).Notices {
			titles = append(titles, n.Title)
		}
		return titles
	}
	// No settings: defaults, and a page goes at once.
	def := must[api.Attention](t)(a.GetAttention(ctx, api.GetAttentionRequest{}))
	if def.Person != alice || def.QuietUntilMs != nil || def.Zone != "UTC" || len(def.Hours) != 0 {
		t.Fatalf("default settings = %+v", def)
	}
	if n := notify("The site is down", "page"); n.Urgency != "page" || n.DeliverAfterMs != nil {
		t.Fatalf("page = %+v", n)
	}
	if got := pending(); len(got) != 1 || got[0] != "The site is down" {
		t.Fatalf("pending = %v", got)
	}
	must[api.Notice](t)(a.DeliverNotice(ctx, api.DeliverNoticeRequest{Id: must[api.ListNoticesResponse](t)(a.ListNotices(ctx, api.ListNoticesRequest{})).Notices[0].Id, Device: "phone-0001", How: "notified"}))

	// Quiet mode: a page waits too. The list shows the held notice.
	until := uint64(time.Now().Add(time.Hour).UnixMilli())
	q := must[api.Attention](t)(a.PutAttention(ctx, api.PutAttentionRequest{QuietUntilMs: &until}))
	if deref(q.QuietUntilMs) != until {
		t.Fatalf("quiet = %+v", q)
	}
	held := notify("The site is down again", "page")
	if deref(held.DeliverAfterMs) != until {
		t.Fatalf("a page in quiet mode: %+v", held)
	}
	notify("The report is ready", "low")
	if got := pending(); len(got) != 0 {
		t.Fatalf("quiet mode gave %v to a device", got)
	}
	if l := must[api.ListNoticesResponse](t)(a.ListNotices(ctx, api.ListNoticesRequest{Open: ptr(true)})); len(l.Notices) != 3 || deref(l.Notices[0].DeliverAfterMs) != until {
		t.Fatalf("list = %+v", l.Notices)
	}
	// The end of quiet mode releases the two notices.
	off := must[api.Attention](t)(a.PutAttention(ctx, api.PutAttentionRequest{QuietUntilMs: ptr(uint64(0))}))
	if off.QuietUntilMs != nil {
		t.Fatalf("quiet off = %+v", off)
	}
	if got := pending(); len(got) != 2 || got[0] != "The site is down again" || got[1] != "The report is ready" {
		t.Fatalf("after quiet mode: %v", got)
	}
	for _, n := range must[api.ListNoticesResponse](t)(a.ListNotices(ctx, api.ListNoticesRequest{Open: ptr(true)})).Notices {
		must[api.Notice](t)(a.AckNotice(ctx, api.AckNoticeRequest{Id: n.Id}))
	}

	// Hours for "normal" that do not have this time: a normal notice
	// waits for the start, and a page does not wait.
	now := time.Now().UTC()
	start, end := now.Add(2*time.Hour).Format("15:04"), now.Add(3*time.Hour).Format("15:04")
	h := must[api.Attention](t)(a.PutAttention(ctx, api.PutAttentionRequest{Zone: ptr("UTC"), Hours: []api.AttentionHours{{Urgency: "normal", Start: start, End: end}}}))
	if len(h.Hours) != 1 || h.Hours[0].Start != start {
		t.Fatalf("hours = %+v", h)
	}
	wait := notify("The task is ready for review", "normal")
	if d := time.UnixMilli(int64(deref(wait.DeliverAfterMs))).Sub(now); d < 119*time.Minute || d > 121*time.Minute {
		t.Fatalf("a normal notice outside its hours waits %v, want 2 hours", d)
	}
	notify("Customers get errors", "page")
	if got := pending(); len(got) != 1 || got[0] != "Customers get errors" {
		t.Fatalf("with hours for normal: %v", got)
	}
	// No hours: the normal notice goes now.
	must[api.Attention](t)(a.PutAttention(ctx, api.PutAttentionRequest{Hours: []api.AttentionHours{}}))
	if got := pending(); len(got) != 2 {
		t.Fatalf("after the hours were removed: %v", got)
	}

	// Checks of the request, and the settings of a different person.
	for _, bad := range []api.PutAttentionRequest{
		{Zone: ptr("Mars/Olympus")},
		{Hours: []api.AttentionHours{{Urgency: "loud", Start: "07:00", End: "22:00"}}},
		{Hours: []api.AttentionHours{{Urgency: "normal", Start: "7am", End: "22:00"}}},
		{Hours: []api.AttentionHours{{Urgency: "normal", Start: "07:00", End: "07:00"}}},
		{Hours: []api.AttentionHours{{Urgency: "normal", Start: "07:00", End: "22:00"}, {Urgency: "normal", Start: "08:00", End: "21:00"}}},
		{QuietUntilMs: ptr(uint64(time.Now().Add(40 * 24 * time.Hour).UnixMilli()))},
	} {
		_, err := a.PutAttention(ctx, bad)
		wantCode(t, err, http.StatusBadRequest)
	}
	_, err := b.GetAttention(ctx, api.GetAttentionRequest{Person: ptr(alice)})
	wantCode(t, err, http.StatusForbidden)
	_, err = b.PutAttention(ctx, api.PutAttentionRequest{Person: ptr(alice), QuietUntilMs: &until})
	wantCode(t, err, http.StatusForbidden)
	// A service with act-as sets quiet mode for the person (the persona tool).
	if s := must[api.Attention](t)(svc.PutAttention(ctx, api.PutAttentionRequest{Person: ptr(alice), QuietUntilMs: &until})); deref(s.QuietUntilMs) != until || s.Person != alice {
		t.Fatalf("by a service = %+v", s)
	}
}

// The system feed is a stream of each person with the reserved subject
// system:magi. Only the system posts in it, and its notices go to devices
// with their urgency. list-notices with persona gives the feed alone.
func TestSystemFeed(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	for _, p := range must[api.ListPersonasResponse](t)(w.alice.ListPersonas(ctx, api.ListPersonasRequest{})).Personas {
		if strings.HasPrefix(p.Id, "system:") {
			t.Fatalf("list-personas lists the system feed: %+v", p)
		}
	}
	_, err := w.admin.PutPersona(ctx, api.PutPersonaRequest{Id: "system:other", Name: "X", Sharing: "private"})
	wantCode(t, err, http.StatusBadRequest)

	feed := w.stream(w.alice, store.SystemFeed)
	if feed.Person != alice || feed.Persona != store.SystemFeed {
		t.Fatalf("feed = %+v", feed)
	}
	// No person and no persona writes in the feed.
	_, err = w.alice.Post(ctx, api.PostRequest{Stream: feed.Id, Text: "hello"})
	wantCode(t, err, http.StatusBadRequest)
	_, err = w.librarian.Post(ctx, api.PostRequest{Stream: feed.Id, Text: "I can answer", Author: ptr(magi), AuthorKind: ptr("persona")})
	wantCode(t, err, http.StatusBadRequest)

	u := must[api.Utterance](t)(w.librarian.Post(ctx, api.PostRequest{Stream: feed.Id, Text: "The security watch stopped.",
		Author: ptr("magi"), AuthorKind: ptr("system"), Modality: ptr("notice")}))
	page := must[api.Notice](t)(w.librarian.Notify(ctx, api.NotifyRequest{Utterance: u.Id, Title: "A part of Magi is lost", Urgency: ptr("page")}))
	if page.Persona != store.SystemFeed || page.Stream != feed.Id || page.Urgency != "page" {
		t.Fatalf("notice of the feed = %+v", page)
	}
	chat := w.stream(w.alice, magi)
	cu := must[api.Utterance](t)(w.librarian.Post(ctx, api.PostRequest{Stream: chat.Id, Text: "The report is ready.", Author: ptr(magi), AuthorKind: ptr("persona")}))
	must[api.Notice](t)(w.librarian.Notify(ctx, api.NotifyRequest{Utterance: cu.Id, Title: "Report"}))

	// The device of the person gets the page of the feed.
	must[api.Device](t)(w.alice.PutDevice(ctx, api.PutDeviceRequest{Id: "phone-0001", Kind: "phone", Name: "Pixel", Can: []string{"notify"}}))
	got := must[api.WaitNoticesResponse](t)(w.alice.WaitNotices(ctx, api.WaitNoticesRequest{Device: "phone-0001"}))
	if !slices.ContainsFunc(got.Notices, func(n api.Notice) bool { return n.Id == page.Id && n.Urgency == "page" }) {
		t.Fatalf("the device did not get the page of the feed: %+v", got.Notices)
	}

	only := must[api.ListNoticesResponse](t)(w.alice.ListNotices(ctx, api.ListNoticesRequest{Persona: ptr(store.SystemFeed)})).Notices
	if len(only) != 1 || only[0].Id != page.Id {
		t.Fatalf("notices of the feed = %+v", only)
	}
	if all := must[api.ListNoticesResponse](t)(w.alice.ListNotices(ctx, api.ListNoticesRequest{})).Notices; len(all) != 2 {
		t.Fatalf("all notices = %+v", all)
	}
	if l := must[api.ListNoticesResponse](t)(w.alice.ListNotices(ctx, api.ListNoticesRequest{Persona: ptr(magi)})).Notices; len(l) != 1 || l[0].Persona != magi {
		t.Fatalf("notices of persona magi = %+v", l)
	}
	// The person reads the feed; a different person does not.
	if l := must[api.ListUtterancesResponse](t)(w.alice.ListUtterances(ctx, api.ListUtterancesRequest{Stream: feed.Id})); len(l.Utterances) != 1 || l.Utterances[0].AuthorKind != "system" {
		t.Fatalf("feed = %+v", l)
	}
	if l, err := w.bob.ListUtterances(ctx, api.ListUtterancesRequest{Stream: feed.Id}); err == nil && len(l.Utterances) != 0 {
		t.Fatalf("bob reads the feed of alice: %+v", l)
	}
}
