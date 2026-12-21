package compose

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/lib/authn/tokens"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
)

// report is one report of a device: the battery, if it charges, and the
// seconds of its window that the microphone was on.
func report(at time.Time, battery uint64, charging bool, window, listen uint64) conversationapi.DeviceReport {
	return conversationapi.DeviceReport{AtMs: uint64(at.UnixMilli()), Health: conversationapi.DeviceHealth{
		Battery: &battery, Charging: &charging, WindowS: &window, ListenS: &listen}}
}

func TestBatteryUse(t *testing.T) {
	t0 := time.Date(2026, 11, 25, 8, 0, 0, 0, time.UTC)
	var rs []conversationapi.DeviceReport
	at, battery := t0, 100.0
	add := func(minutes int, perHour float64, charging bool, listen uint64) {
		for range minutes {
			at = at.Add(time.Minute)
			battery -= perHour / 60
			rs = append(rs, report(at, uint64(math.Round(battery)), charging, 60, listen))
		}
	}
	rs = append(rs, report(at, 100, false, 60, 0))
	add(180, 3, false, 60) // 3 hours with the microphone on: 3 percent for each hour
	add(240, 1, false, 0)  // 4 hours with it off: 1 percent for each hour
	// One hour on the charger: the battery goes up, and the time is not counted.
	for range 60 {
		at = at.Add(time.Minute)
		battery += 0.5
		rs = append(rs, report(at, uint64(math.Round(battery)), true, 60, 60))
	}
	// The phone was off for 2 hours and lost 20 percent: a gap, not counted.
	at, battery = at.Add(2*time.Hour), battery-20
	rs = append(rs, report(at, uint64(math.Round(battery)), false, 60, 0))
	add(30, 2, false, 60)
	u := useOf(rs)
	if got := u.onDrop / u.onTime.Hours(); math.Abs(got-3) > 0.35 || math.Abs(u.onTime.Hours()-3.5) > 0.05 {
		t.Errorf("microphone on: %.2f percent for each hour over %.2f hours, want about 3 over 3.5", got, u.onTime.Hours())
	}
	if got := u.offDrop / u.offTime.Hours(); math.Abs(got-1) > 0.15 || math.Abs(u.offTime.Hours()-4) > 0.05 {
		t.Errorf("microphone off: %.2f percent for each hour over %.2f hours, want about 1 over 4", got, u.offTime.Hours())
	}
	if u.listen != (180+60+30)*time.Minute {
		t.Errorf("listen = %s", u.listen)
	}

	// Reports with no battery, and one report, give no use.
	if u := useOf([]conversationapi.DeviceReport{{AtMs: 1000}, {AtMs: 61000}}); u.onTime+u.offTime != 0 {
		t.Errorf("use with no battery = %+v", u)
	}
	if u := useOf(rs[:1]); u.onTime+u.offTime != 0 {
		t.Errorf("use of one report = %+v", u)
	}
}

// healthConversation has the devices and the reports of one person, and
// it keeps the last put-device.
type healthConversation struct {
	conversationapi.ConversationService
	mu         sync.Mutex
	devices    []conversationapi.Device
	reports    map[string][]conversationapi.DeviceReport
	asked      []conversationapi.ListDeviceReportsRequest
	put        *conversationapi.PutDeviceRequest
	streams    map[string]conversationapi.Stream
	posts      []conversationapi.PostRequest
	notices    []conversationapi.NotifyRequest
	lastNotice *conversationapi.Notice
}

func newHealthConversation() *healthConversation {
	return &healthConversation{
		streams: make(map[string]conversationapi.Stream),
	}
}

func (f *healthConversation) ListDevices(context.Context, conversationapi.ListDevicesRequest) (conversationapi.ListDevicesResponse, error) {
	return conversationapi.ListDevicesResponse{Devices: f.devices}, nil
}

func (f *healthConversation) ListDeviceReports(_ context.Context, r conversationapi.ListDeviceReportsRequest) (conversationapi.ListDeviceReportsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, r)
	out := conversationapi.ListDeviceReportsResponse{Reports: []conversationapi.DeviceReport{}}
	for _, rep := range f.reports[r.Device] {
		if rep.AtMs >= deref(r.SinceMs) {
			out.Reports = append(out.Reports, rep)
		}
	}
	return out, nil
}

func (f *healthConversation) PutDevice(_ context.Context, r conversationapi.PutDeviceRequest) (conversationapi.Device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.put = &r
	// Update the device in the list.
	for i, d := range f.devices {
		if d.Id == r.Id {
			f.devices[i] = conversationapi.Device{Id: r.Id, Kind: r.Kind, Name: r.Name, Can: r.Can, Health: r.Health}
			return f.devices[i], nil
		}
	}
	d := conversationapi.Device{Id: r.Id, Kind: r.Kind, Name: r.Name, Can: r.Can, Health: r.Health}
	f.devices = append(f.devices, d)
	return d, nil
}

func (f *healthConversation) OpenStream(_ context.Context, r conversationapi.OpenStreamRequest) (conversationapi.Stream, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := fmt.Sprintf("stream-%d", len(f.streams))
	f.streams[id] = conversationapi.Stream{Id: id, Persona: r.Persona, Person: deref(r.Person)}
	return f.streams[id], nil
}

func (f *healthConversation) Post(_ context.Context, r conversationapi.PostRequest) (conversationapi.Utterance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts = append(f.posts, r)
	id := fmt.Sprintf("utter-%d", len(f.posts))
	// When a key is provided, use it as the utterance ID for deduplication.
	if r.Key != nil {
		id = *r.Key
	}
	return conversationapi.Utterance{Id: id, Stream: r.Stream, CreatedMs: uint64(time.Now().UnixMilli())}, nil
}

func (f *healthConversation) Notify(_ context.Context, r conversationapi.NotifyRequest) (conversationapi.Notice, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notices = append(f.notices, r)
	id := fmt.Sprintf("notice-%d", len(f.notices))
	// Look up the text from the posts by utterance ID.
	text := r.Utterance
	for _, p := range f.posts {
		postID := p.Key
		if postID == nil {
			// Find the post by its generated ID.
			for i, pp := range f.posts {
				if pp.Key == nil {
					generatedID := fmt.Sprintf("utter-%d", i+1)
					if generatedID == r.Utterance {
						text = pp.Text
						break
					}
				}
			}
			break
		}
		if *postID == r.Utterance {
			text = p.Text
			break
		}
	}
	n := conversationapi.Notice{Id: id, Person: "user:kim@example.local", Persona: "magi", Stream: id,
		Utterance: r.Utterance, Title: r.Title, Text: text, Urgency: deref(r.Urgency), Device: r.Device,
		CreatedMs: uint64(time.Now().UnixMilli())}
	f.lastNotice = &n
	return n, nil
}

func TestDescribeDeviceHealth(t *testing.T) {
	now := time.Now()
	var day, short, old []conversationapi.DeviceReport
	// 6 hours of reports each minute: 3 hours with the microphone on (2
	// percent for each hour), then 3 hours with it off (1 percent).
	for i := 0; i <= 360; i++ {
		at := now.Add(time.Duration(i-360) * time.Minute)
		b, listen := 100-float64(i)*2/60, uint64(60)
		if i > 180 {
			b, listen = 94-float64(i-180)/60, 0
		}
		r := report(at, uint64(math.Round(b)), false, 60, listen)
		if i > 0 && i <= 180 {
			r.Health.SoundS, r.Health.Wakes, r.Health.Turns, r.Health.Dropped = ptr(uint64(6)), ptr(uint64(i%60/59)), ptr(uint64(i%30/29)), ptr(uint64(i%90/89))
		}
		day = append(day, r)
	}
	for i := 0; i <= 30; i++ {
		short = append(short, report(now.Add(time.Duration(i-30)*time.Minute), uint64(80-i/10), false, 60, 0))
	}
	// Reports from 3 days before are not in the window.
	for i := 0; i <= 300; i++ {
		old = append(old, report(now.Add(-72*time.Hour+time.Duration(i)*time.Minute), uint64(90-i/10), false, 60, 60))
	}
	fc := &healthConversation{reports: map[string][]conversationapi.DeviceReport{"phone-1": day, "tablet-1": short, "old-1": old}}
	fc.devices = []conversationapi.Device{
		{Id: "phone-1", Kind: "phone", Name: "Pixel", HandsFree: true, SeenMs: uint64(now.UnixMilli()), Health: &day[len(day)-1].Health},
		{Id: "tablet-1", Kind: "phone", Name: "Tablet", SeenMs: uint64(now.UnixMilli()), Health: &conversationapi.DeviceHealth{Battery: ptr(uint64(77)), Charging: ptr(true),
			MicWanted: ptr(true), MicOn: ptr(false), MicProblem: ptr("Open Magi."), Models: ptr("ok"), WakeNames: ptr(uint64(3))}},
		{Id: "old-1", Kind: "phone", Name: "Old phone", SeenMs: uint64(now.Add(-70 * time.Hour).UnixMilli()), Health: &old[len(old)-1].Health},
		{Id: "web-1", Kind: "browser", Name: "Firefox", SeenMs: uint64(now.UnixMilli())},
	}
	sys := &System{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	sys.Conversation = conversationClient(t, fc)
	sys.Cfg.ServiceToken = tokens.Static(testToken)
	out := sys.describeDevices(context.Background(), "user:kim@example.local")
	for _, want := range []string{
		"- phone-1: Pixel (phone), not in use, hands-free",
		"  battery 91 percent, not charging\n",
		"computed from 361 reports): with the microphone on: 2.0 percent for each hour (from 3.0 hours of reports); with the microphone off: 1.0 percent for each hour (from 3.0 hours of reports)",
		"the microphone was on for 181 minutes, and the device heard sound for 18 minutes of that; 3 wake names, 6 turns sent, 2 turns dropped",
		"  battery 77 percent, charging\n",
		"  battery 77 percent, charging\n  hands-free talk now: the person wants it on, the microphone is off, why: \"Open Magi.\", the voice models work, 3 wake names\n",
		"with the microphone on: not enough data (0 minutes of reports; 120 minutes are necessary); with the microphone off: not enough data (30 minutes of reports; 120 minutes are necessary)",
		"- web-1: Firefox (browser)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the devices text has no %q:\n%s", want, out)
		}
	}
	// A device with no report in the window has its last battery and no use.
	if i := strings.Index(out, "- old-1"); i < 0 || !strings.HasPrefix(out[i:], "- old-1: Old phone (phone), not in use, seen 70h0m0s ago\n  battery 60 percent, not charging\n- web-1") {
		t.Errorf("the old device:\n%s", out)
	}
	// Magi reads the reports for the person, and only of the last 24 hours.
	for _, r := range fc.asked {
		if deref(r.Person) != "user:kim@example.local" || now.Sub(time.UnixMilli(int64(deref(r.SinceMs)))) > 25*time.Hour {
			t.Errorf("reports request = %+v", r)
		}
	}
	if len(fc.asked) != 3 {
		t.Errorf("Magi asked for the reports of %d devices, want 3 (the browser has no health)", len(fc.asked))
	}
}

// put-device of Magi gives the report of the device to the conversation
// service, and the device that comes back has it.
func TestPutDeviceHealth(t *testing.T) {
	fc := newHealthConversation()
	_, client, as := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ConversationService": conversationapi.ConversationServiceOps(fc),
	})
	av, am := uint64(3), uint64(7)
	d, err := client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(64)), Charging: ptr(false), WindowS: ptr(uint64(60)), ListenS: ptr(uint64(58)),
			SoundS: ptr(uint64(4)), Wakes: ptr(uint64(1)), Turns: ptr(uint64(2)), Dropped: ptr(uint64(3)),
			AlarmVolume: &av, AlarmMax: &am, Ringer: ptr("vibrate"), Dnd: ptr("priority"), DndAccess: ptr(false), Notify: ptr(true)}})
	if err != nil {
		t.Fatal(err)
	}
	h := fc.put.Health
	if h == nil || *h.Battery != 64 || *h.Charging || *h.WindowS != 60 || *h.ListenS != 58 || *h.SoundS != 4 || *h.Wakes != 1 || *h.Turns != 2 || *h.Dropped != 3 {
		t.Fatalf("the conversation service got %+v", h)
	}
	if h.AlarmVolume == nil || *h.AlarmVolume != 3 || h.AlarmMax == nil || *h.AlarmMax != 7 ||
		h.Ringer == nil || *h.Ringer != "vibrate" || h.Dnd == nil || *h.Dnd != "priority" ||
		h.DndAccess == nil || *h.DndAccess || h.Notify == nil || !*h.Notify {
		t.Fatalf("the conversation service got %+v", h)
	}
	if d.Health == nil || deref(d.Health.Battery) != 64 || deref(d.Health.Dropped) != 3 {
		t.Fatalf("device = %+v", d)
	}
	if d.Health.AlarmVolume == nil || deref(d.Health.AlarmVolume) != 3 || d.Health.AlarmMax == nil || deref(d.Health.AlarmMax) != 7 ||
		d.Health.Ringer == nil || deref(d.Health.Ringer) != "vibrate" || d.Health.Dnd == nil || deref(d.Health.Dnd) != "priority" ||
		d.Health.DndAccess == nil || deref(d.Health.DndAccess) || d.Health.Notify == nil || !*d.Health.Notify {
		t.Fatalf("device health = %+v", d.Health)
	}
	// A hello with no report sends none.
	if _, err := client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{Id: "phone-0001", Kind: "phone", Name: "Pixel"}); err != nil || fc.put.Health != nil {
		t.Fatalf("put with no health sent %+v, %v", fc.put.Health, err)
	}
}

// put-device of Magi gives the state of hands-free talk to the
// conversation service, and list-devices gives it back.
func TestPutDeviceMicState(t *testing.T) {
	fc := newHealthConversation()
	_, client, as := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ConversationService": conversationapi.ConversationServiceOps(fc),
	})
	kim := as("user:kim@example.local")
	problem := "Magi has no permission for the microphone."
	d, err := client.PutDevice(kim, magiapi.PutDeviceRequest{Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(64)), MicWanted: ptr(true), MicOn: ptr(false), MicProblem: ptr(problem),
			Models: ptr("ok"), WakeNames: ptr(uint64(4))}})
	if err != nil {
		t.Fatal(err)
	}
	h := fc.put.Health
	if h == nil || h.MicWanted == nil || !*h.MicWanted || h.MicOn == nil || *h.MicOn || deref(h.MicProblem) != problem ||
		deref(h.Models) != "ok" || deref(h.WakeNames) != 4 {
		t.Fatalf("the conversation service got %+v", h)
	}
	if h := d.Health; h == nil || h.MicWanted == nil || !*h.MicWanted || h.MicOn == nil || *h.MicOn || deref(h.MicProblem) != problem ||
		deref(h.Models) != "ok" || deref(h.WakeNames) != 4 {
		t.Fatalf("put-device returned %+v", d.Health)
	}
	l, err := client.ListDevices(kim, magiapi.ListDevicesRequest{})
	if err != nil || len(l.Devices) != 1 {
		t.Fatalf("list-devices = %+v, %v", l, err)
	}
	if h := l.Devices[0].Health; h == nil || h.MicWanted == nil || !*h.MicWanted || h.MicOn == nil || *h.MicOn ||
		deref(h.MicProblem) != problem || deref(h.Models) != "ok" || deref(h.WakeNames) != 4 {
		t.Fatalf("list-devices returned %+v", h)
	}
	// Zero values are values: off, no problem, and no wake name.
	if _, err := client.PutDevice(kim, magiapi.PutDeviceRequest{Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{MicWanted: ptr(false), MicOn: ptr(false), MicProblem: ptr(""), Models: ptr("absent"), WakeNames: ptr(uint64(0))}}); err != nil {
		t.Fatal(err)
	}
	if h := fc.put.Health; h == nil || h.MicWanted == nil || *h.MicWanted || h.MicOn == nil || *h.MicOn || h.MicProblem == nil || *h.MicProblem != "" ||
		deref(h.Models) != "absent" || h.WakeNames == nil || *h.WakeNames != 0 {
		t.Fatalf("the conversation service got %+v", h)
	}
	// A report of an older build has none of the fields.
	if _, err := client.PutDevice(kim, magiapi.PutDeviceRequest{Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(63))}}); err != nil {
		t.Fatal(err)
	}
	if h := fc.put.Health; h == nil || h.MicWanted != nil || h.MicOn != nil || h.MicProblem != nil || h.Models != nil || h.WakeNames != nil {
		t.Fatalf("a report with no microphone fields became %+v", h)
	}
}

func TestMicState(t *testing.T) {
	for _, c := range []struct {
		h    *conversationapi.DeviceHealth
		want string
	}{
		{nil, ""},
		{&conversationapi.DeviceHealth{Battery: ptr(uint64(50))}, ""},
		{&conversationapi.DeviceHealth{MicWanted: ptr(true), MicOn: ptr(false), MicProblem: ptr("Magi has no permission for the microphone."), Models: ptr("failed"), WakeNames: ptr(uint64(0))},
			`the person wants it on, the microphone is off, why: "Magi has no permission for the microphone.", the voice models did not load, 0 wake names`},
		{&conversationapi.DeviceHealth{MicWanted: ptr(true), MicOn: ptr(true), MicProblem: ptr(""), Models: ptr("ok"), WakeNames: ptr(uint64(3))},
			"the person wants it on, the microphone listens, the voice models work, 3 wake names"},
		{&conversationapi.DeviceHealth{MicWanted: ptr(false), MicOn: ptr(false), Models: ptr("absent")},
			"the person turned it off, the microphone is off, the build has no voice models"},
	} {
		if got := micState(c.h); got != c.want {
			t.Errorf("micState(%+v) = %q, want %q", c.h, got, c.want)
		}
	}
}

// TestSilentPageNotice checks that the notice comes once for a bad state,
// not again for the same state, and again after a good state.
func TestSilentPageNotice(t *testing.T) {
	fc := newHealthConversation()
	sys, client, as := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ConversationService": conversationapi.ConversationServiceOps(fc),
	})
	// Set Speech to nil so that no speech starts.
	sys.Speech = nil

	// Helper to count notices.
	countNotices := func() int {
		fc.mu.Lock()
		defer fc.mu.Unlock()
		return len(fc.notices)
	}

	// 1. Notify false: 1 notice.
	av, am := uint64(3), uint64(7)
	_, err := client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(80)), AlarmVolume: &av, AlarmMax: &am,
			Ringer: ptr("normal"), Dnd: ptr("off"), DndAccess: ptr(true), Notify: ptr(false)}})
	if err != nil {
		t.Fatal(err)
	}
	if got := countNotices(); got != 1 {
		t.Fatalf("after notify false: %d notices, want 1", got)
	}
	n := fc.lastNotice
	if n.Title != "Pages cannot sound on Pixel" || n.Urgency != "high" {
		t.Fatalf("notice = %+v", n)
	}
	if n.Device != nil {
		t.Fatalf("notice device should be nil, got %s", *n.Device)
	}
	if !strings.Contains(n.Text, "The app cannot show notifications on this phone.") {
		t.Fatalf("notice text = %q", n.Text)
	}

	// 2. Notify false again: still 1 notice (no repeat for same state).
	_, err = client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(80)), AlarmVolume: &av, AlarmMax: &am,
			Ringer: ptr("normal"), Dnd: ptr("off"), DndAccess: ptr(true), Notify: ptr(false)}})
	if err != nil {
		t.Fatal(err)
	}
	if got := countNotices(); got != 1 {
		t.Fatalf("after notify false again: %d notices, want 1", got)
	}

	// 3. Hello with no Health: still 1 notice.
	_, err = client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "phone-0001", Kind: "phone", Name: "Pixel"})
	if err != nil {
		t.Fatal(err)
	}
	if got := countNotices(); got != 1 {
		t.Fatalf("after hello with no health: %d notices, want 1", got)
	}

	// 4. Notify true, Dnd "off": still 1 notice (good state, no repeat).
	_, err = client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(80)), AlarmVolume: &av, AlarmMax: &am,
			Ringer: ptr("normal"), Dnd: ptr("off"), DndAccess: ptr(true), Notify: ptr(true)}})
	if err != nil {
		t.Fatal(err)
	}
	if got := countNotices(); got != 1 {
		t.Fatalf("after notify true, dnd off: %d notices, want 1", got)
	}

	// 5. Notify false again: 2 notices (new bad state after good state).
	_, err = client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(80)), AlarmVolume: &av, AlarmMax: &am,
			Ringer: ptr("normal"), Dnd: ptr("off"), DndAccess: ptr(true), Notify: ptr(false)}})
	if err != nil {
		t.Fatal(err)
	}
	if got := countNotices(); got != 2 {
		t.Fatalf("after notify false again: %d notices, want 2", got)
	}

	// 6. Notify true, Dnd "none": 3 notices (new bad state).
	_, err = client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(80)), AlarmVolume: &av, AlarmMax: &am,
			Ringer: ptr("normal"), Dnd: ptr("none"), DndAccess: ptr(true), Notify: ptr(true)}})
	if err != nil {
		t.Fatal(err)
	}
	if got := countNotices(); got != 3 {
		t.Fatalf("after notify true, dnd none: %d notices, want 3", got)
	}
	n = fc.lastNotice
	if !strings.Contains(n.Text, "The do-not-disturb mode of this phone stops alarms too.") {
		t.Fatalf("notice text = %q", n.Text)
	}
}

// TestSilentPageNoticeLowAlarm checks that a low alarm volume is not a bad state.
func TestSilentPageNoticeLowAlarm(t *testing.T) {
	fc := newHealthConversation()
	sys, client, as := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ConversationService": conversationapi.ConversationServiceOps(fc),
	})
	sys.Speech = nil

	av := uint64(0)
	am := uint64(7)
	_, err := client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(80)), AlarmVolume: &av, AlarmMax: &am,
			Ringer: ptr("silent"), Dnd: ptr("alarms"), DndAccess: ptr(true), Notify: ptr(true)}})
	if err != nil {
		t.Fatal(err)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.notices) != 0 {
		t.Fatalf("low alarm volume should not trigger a notice, got %d", len(fc.notices))
	}
}

// TestSilentPageNoticeNonPhone checks that a device of a kind other than phone gets no notice.
func TestSilentPageNoticeNonPhone(t *testing.T) {
	fc := newHealthConversation()
	sys, client, as := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ConversationService": conversationapi.ConversationServiceOps(fc),
	})
	sys.Speech = nil

	av, am := uint64(3), uint64(7)
	_, err := client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "tablet-0001", Kind: "tablet", Name: "Tablet",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(80)), AlarmVolume: &av, AlarmMax: &am,
			Ringer: ptr("normal"), Dnd: ptr("none"), DndAccess: ptr(true), Notify: ptr(false)}})
	if err != nil {
		t.Fatal(err)
	}
	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.notices) != 0 {
		t.Fatalf("non-phone device should not trigger a notice, got %d", len(fc.notices))
	}
}

// TestSilentPageNoticeNoSoundFields checks that a report with no sound fields
// does not change the state, and that the same bad state after such a report
// sends only one notice.
func TestSilentPageNoticeNoSoundFields(t *testing.T) {
	fc := newHealthConversation()
	sys, client, as := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ConversationService": conversationapi.ConversationServiceOps(fc),
	})
	sys.Speech = nil

	countNotices := func() int {
		fc.mu.Lock()
		defer fc.mu.Unlock()
		return len(fc.notices)
	}

	// 1. Bad state: Notify false, Dnd "off".
	_, err := client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(80)),
			Ringer: ptr("normal"), Dnd: ptr("off"), DndAccess: ptr(true), Notify: ptr(false)}})
	if err != nil {
		t.Fatal(err)
	}
	if got := countNotices(); got != 1 {
		t.Fatalf("after bad state: %d notices, want 1", got)
	}
	if fc.lastNotice.Title != "Pages cannot sound on Pixel" {
		t.Fatalf("notice title = %q", fc.lastNotice.Title)
	}
	if fc.lastNotice.Text != "The app cannot show notifications on this phone." {
		t.Fatalf("notice text = %q", fc.lastNotice.Text)
	}
	// Check the stored health.
	if fc.put.Health.Notify == nil || *fc.put.Health.Notify != false {
		t.Fatalf("stored Notify = %v, want false", fc.put.Health.Notify)
	}
	if fc.put.Health.Dnd == nil || *fc.put.Health.Dnd != "off" {
		t.Fatalf("stored Dnd = %v, want off", fc.put.Health.Dnd)
	}
	if fc.put.Health.Battery == nil || *fc.put.Health.Battery != 80 {
		t.Fatalf("stored Battery = %v, want 80", fc.put.Health.Battery)
	}

	// 2. Report with no sound fields (battery only).
	_, err = client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(55))}})
	if err != nil {
		t.Fatal(err)
	}
	if got := countNotices(); got != 1 {
		t.Fatalf("after no-sound report: %d notices, want 1", got)
	}
	// The stored health still has the sound fields from the first put.
	if fc.put.Health.Notify == nil || *fc.put.Health.Notify != false {
		t.Fatalf("stored Notify after no-sound = %v, want false", fc.put.Health.Notify)
	}
	if fc.put.Health.Dnd == nil || *fc.put.Health.Dnd != "off" {
		t.Fatalf("stored Dnd after no-sound = %v, want off", fc.put.Health.Dnd)
	}
	if fc.put.Health.Battery == nil || *fc.put.Health.Battery != 55 {
		t.Fatalf("stored Battery after no-sound = %v, want 55", fc.put.Health.Battery)
	}

	// 3. Same bad state again: still 1 notice.
	_, err = client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(80)),
			Ringer: ptr("normal"), Dnd: ptr("off"), DndAccess: ptr(true), Notify: ptr(false)}})
	if err != nil {
		t.Fatal(err)
	}
	if got := countNotices(); got != 1 {
		t.Fatalf("after same bad state: %d notices, want 1", got)
	}

	// 4. Different bad state after no-sound: 2 notices.
	_, err = client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(70)),
			Ringer: ptr("normal"), Dnd: ptr("none"), DndAccess: ptr(true), Notify: ptr(true)}})
	if err != nil {
		t.Fatal(err)
	}
	if got := countNotices(); got != 2 {
		t.Fatalf("after different bad state: %d notices, want 2", got)
	}
	if fc.lastNotice.Text != "The do-not-disturb mode of this phone stops alarms too." {
		t.Fatalf("notice text = %q", fc.lastNotice.Text)
	}
}

// TestSilentPageNoticeNoSoundFieldsGoodState checks that a good state stays
// good across a report with no sound fields.
func TestSilentPageNoticeNoSoundFieldsGoodState(t *testing.T) {
	fc := newHealthConversation()
	sys, client, as := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ConversationService": conversationapi.ConversationServiceOps(fc),
	})
	sys.Speech = nil

	countNotices := func() int {
		fc.mu.Lock()
		defer fc.mu.Unlock()
		return len(fc.notices)
	}

	// 1. Good state: Notify true, Dnd "off".
	_, err := client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(80)),
			Ringer: ptr("normal"), Dnd: ptr("off"), DndAccess: ptr(true), Notify: ptr(true)}})
	if err != nil {
		t.Fatal(err)
	}
	if got := countNotices(); got != 0 {
		t.Fatalf("after good state: %d notices, want 0", got)
	}

	// 2. Report with no sound fields: still 0 notices, and the stored
	// health still has the sound fields from the first put.
	_, err = client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(55))}})
	if err != nil {
		t.Fatal(err)
	}
	if got := countNotices(); got != 0 {
		t.Fatalf("after no-sound report: %d notices, want 0", got)
	}
	if fc.put.Health.Notify == nil || *fc.put.Health.Notify != true {
		t.Fatalf("stored Notify after no-sound = %v, want true", fc.put.Health.Notify)
	}
	if fc.put.Health.Dnd == nil || *fc.put.Health.Dnd != "off" {
		t.Fatalf("stored Dnd after no-sound = %v, want off", fc.put.Health.Dnd)
	}

	// 3. Bad state after no-sound: 1 notice.
	_, err = client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(80)),
			Ringer: ptr("normal"), Dnd: ptr("off"), DndAccess: ptr(true), Notify: ptr(false)}})
	if err != nil {
		t.Fatal(err)
	}
	if got := countNotices(); got != 1 {
		t.Fatalf("after bad state: %d notices, want 1", got)
	}
}

// TestSilentPageNoticeNoSoundFieldsFirst checks that the first report of a
// device can have no sound fields.
func TestSilentPageNoticeNoSoundFieldsFirst(t *testing.T) {
	fc := newHealthConversation()
	sys, client, as := adminEnv(t, Config{}, map[string]map[string]func(context.Context, []byte) ([]byte, error){
		"ConversationService": conversationapi.ConversationServiceOps(fc),
	})
	sys.Speech = nil

	countNotices := func() int {
		fc.mu.Lock()
		defer fc.mu.Unlock()
		return len(fc.notices)
	}

	// First put with no sound fields.
	d, err := client.PutDevice(as("user:kim@example.local"), magiapi.PutDeviceRequest{
		Id: "phone-0001", Kind: "phone", Name: "Pixel",
		Health: &magiapi.DeviceHealth{Battery: ptr(uint64(55))}})
	if err != nil {
		t.Fatal(err)
	}
	if got := countNotices(); got != 0 {
		t.Fatalf("after first no-sound report: %d notices, want 0", got)
	}
	if d.Health.Notify != nil {
		t.Fatalf("returned Notify = %v, want nil", d.Health.Notify)
	}
}
