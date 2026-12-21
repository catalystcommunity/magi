package compose

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/catalystcommunity/magi/lib/rpc"
	magiapi "github.com/catalystcommunity/magi/magi/api"
	conversationapi "github.com/catalystcommunity/magi/primitives/conversation/api"
)

// Devices and notices (docs/attention.md). The conversation service keeps
// them; Magi passes the calls of a person through with the token of that
// person, and makes notices for personas and tasks.

// maxNoticeWait caps wait_ms of wait-notices, below the timeouts of
// proxies between a client and Magi.
const maxNoticeWait = 25 * time.Second

// silentPage returns the reason that pages cannot sound on a device, or
// "" when the device can sound. It checks only the new fields.
func silentPage(h *conversationapi.DeviceHealth) string {
	if h == nil {
		return ""
	}
	notify := h.Notify
	dnd := h.Dnd
	if notify != nil && !*notify {
		if dnd != nil && *dnd == "none" {
			return "The app cannot show notifications on this phone. The do-not-disturb mode of this phone stops alarms too."
		}
		return "The app cannot show notifications on this phone."
	}
	if dnd != nil && *dnd == "none" {
		return "The do-not-disturb mode of this phone stops alarms too."
	}
	return ""
}

// soundFields returns true when one or more of the six sound fields is not
// nil. A report of an older app build has none of them.
func soundFields(h *conversationapi.DeviceHealth) bool {
	if h == nil {
		return false
	}
	return h.AlarmVolume != nil || h.AlarmMax != nil || h.Ringer != nil || h.Dnd != nil || h.DndAccess != nil || h.Notify != nil
}

func device(d conversationapi.Device) magiapi.Device {
	out := magiapi.Device{Id: d.Id, Kind: d.Kind, Name: d.Name, Can: d.Can, Active: d.Active, HandsFree: d.HandsFree, SeenMs: d.SeenMs,
		AppVersion: d.AppVersion, AppBuild: d.AppBuild, UpdateError: d.UpdateError}
	if h := d.Health; h != nil {
		out.Health = &magiapi.DeviceHealth{Battery: h.Battery, Charging: h.Charging, WindowS: h.WindowS, ListenS: h.ListenS,
			SoundS: h.SoundS, Wakes: h.Wakes, Turns: h.Turns, Dropped: h.Dropped,
			AlarmVolume: h.AlarmVolume, AlarmMax: h.AlarmMax, Ringer: h.Ringer, Dnd: h.Dnd, DndAccess: h.DndAccess, Notify: h.Notify,
			MicWanted: h.MicWanted, MicOn: h.MicOn, MicProblem: h.MicProblem, Models: h.Models, WakeNames: h.WakeNames}
	}
	return out
}

func notice(n conversationapi.Notice) magiapi.Notice {
	out := magiapi.Notice{Id: n.Id, Persona: n.Persona, Message: n.Utterance, Title: n.Title, Text: n.Text, Urgency: n.Urgency,
		Device: n.Device, CreatedMs: n.CreatedMs, AckedMs: n.AckedMs, Deliveries: []magiapi.NoticeDelivery{}, DeliverAfterMs: n.DeliverAfterMs}
	for _, d := range n.Deliveries {
		out.Deliveries = append(out.Deliveries, magiapi.NoticeDelivery{Device: d.Device, How: d.How, AtMs: d.AtMs})
	}
	return out
}

func notices(ns []conversationapi.Notice) []magiapi.Notice {
	out := make([]magiapi.Notice, len(ns))
	for i, n := range ns {
		out[i] = notice(n)
	}
	return out
}

func (m *Service) PutDevice(ctx context.Context, req magiapi.PutDeviceRequest) (magiapi.Device, error) {
	// The record before this call shows a new build or a new failure.
	var before *conversationapi.Device
	if req.AppBuild != nil || req.UpdateError != nil {
		if res, err := m.S.Conversation.ListDevices(AsCaller(ctx), conversationapi.ListDevicesRequest{}); err == nil {
			for _, d := range res.Devices {
				if d.Id == req.Id {
					before = &d
				}
			}
		}
	}
	// Also read before when the health changed, for the silent-page notice.
	var listOk bool
	if req.Health != nil {
		if res, err := m.S.Conversation.ListDevices(AsCaller(ctx), conversationapi.ListDevicesRequest{}); err == nil {
			listOk = true
			for _, d := range res.Devices {
				if d.Id == req.Id {
					before = &d
				}
			}
		}
	}
	in := conversationapi.PutDeviceRequest{Id: req.Id, Kind: req.Kind, Name: req.Name,
		Can: req.Can, Active: req.Active, HandsFree: req.HandsFree, AppVersion: req.AppVersion, AppBuild: req.AppBuild, UpdateError: req.UpdateError}
	if h := req.Health; h != nil {
		// The device reports about itself: the conversation service keeps
		// the reports, and code reads them (devicehealth.go).
		in.Health = &conversationapi.DeviceHealth{Battery: h.Battery, Charging: h.Charging, WindowS: h.WindowS, ListenS: h.ListenS,
			SoundS: h.SoundS, Wakes: h.Wakes, Turns: h.Turns, Dropped: h.Dropped,
			AlarmVolume: h.AlarmVolume, AlarmMax: h.AlarmMax, Ringer: h.Ringer, Dnd: h.Dnd, DndAccess: h.DndAccess, Notify: h.Notify,
			MicWanted: h.MicWanted, MicOn: h.MicOn, MicProblem: h.MicProblem, Models: h.Models, WakeNames: h.WakeNames}
	}
	// A report with no sound fields does not change the state. Copy the
	// sound fields of the report before into such a report. The
	// conversation service replaces the full health on each put.
	var noSound bool
	if in.Health != nil && !soundFields(in.Health) && before != nil && soundFields(before.Health) {
		in.Health.Notify = before.Health.Notify
		in.Health.Dnd = before.Health.Dnd
		in.Health.DndAccess = before.Health.DndAccess
		in.Health.AlarmVolume = before.Health.AlarmVolume
		in.Health.AlarmMax = before.Health.AlarmMax
		in.Health.Ringer = before.Health.Ringer
		noSound = true
	}
	d, err := m.S.Conversation.PutDevice(AsCaller(ctx), in)
	if err == nil && before != nil && (req.AppBuild != nil || req.UpdateError != nil) {
		// The client does not wait for the turn of the persona.
		go m.S.appUpdated(context.WithoutCancel(ctx), *before, d)
	}
	// Send a silent-page notice when the device is a phone and the new
	// health makes pages silent.
	if err == nil && in.Health != nil && listOk && d.Kind == "phone" && !noSound {
		reason := silentPage(in.Health)
		if reason != "" {
			beforeReason := ""
			if before != nil && before.Health != nil {
				beforeReason = silentPage(before.Health)
			}
			if reason != beforeReason {
				// The conversation service holds the notice when the person
				// is in quiet mode (holdUntil in primitives/conversation/server/attention.go).
				m.S.sendNotice(ctx, noticeReq{owner: d.Person, system: true, urgency: "high",
					title: "Pages cannot sound on " + d.Name, text: reason})
			}
		}
	}
	return device(d), err
}

func (m *Service) ListDevices(ctx context.Context, req magiapi.ListDevicesRequest) (magiapi.ListDevicesResponse, error) {
	res, err := m.S.Conversation.ListDevices(AsCaller(ctx), conversationapi.ListDevicesRequest{})
	out := magiapi.ListDevicesResponse{Devices: []magiapi.Device{}}
	for _, d := range res.Devices {
		out.Devices = append(out.Devices, device(d))
	}
	return out, err
}

func (m *Service) RemoveDevice(ctx context.Context, req magiapi.RemoveDeviceRequest) (magiapi.Device, error) {
	d, err := m.S.Conversation.RemoveDevice(AsCaller(ctx), conversationapi.RemoveDeviceRequest{Id: req.Id})
	return device(d), err
}

func (m *Service) WaitNotices(ctx context.Context, req magiapi.WaitNoticesRequest) (magiapi.WaitNoticesResponse, error) {
	if req.WaitMs != nil {
		req.WaitMs = ptr(min(*req.WaitMs, uint64(maxNoticeWait.Milliseconds())))
	}
	res, err := m.S.Conversation.WaitNotices(AsCaller(ctx), conversationapi.WaitNoticesRequest{Device: req.Device, WaitMs: req.WaitMs, ClosedAfter: req.ClosedAfter})
	if res.Closed == nil {
		res.Closed = []string{}
	}
	out := magiapi.WaitNoticesResponse{Notices: notices(res.Notices), Closed: res.Closed, NowMs: res.NowMs}
	if rel, _, ok, rerr := m.S.appReleaseTask(ctx); rerr == nil && ok {
		out.AppBuild = &rel.VersionCode
	}
	return out, err
}

func (m *Service) DeliverNotice(ctx context.Context, req magiapi.DeliverNoticeRequest) (magiapi.Notice, error) {
	n, err := m.S.Conversation.DeliverNotice(AsCaller(ctx), conversationapi.DeliverNoticeRequest{Id: req.Id, Device: req.Device, How: req.How})
	return notice(n), err
}

func (m *Service) AckNotice(ctx context.Context, req magiapi.AckNoticeRequest) (magiapi.Notice, error) {
	n, err := m.S.Conversation.AckNotice(AsCaller(ctx), conversationapi.AckNoticeRequest{Id: req.Id, Device: req.Device})
	return notice(n), err
}

func attention(a conversationapi.Attention) magiapi.Attention {
	out := magiapi.Attention{QuietUntilMs: a.QuietUntilMs, Zone: a.Zone, Hours: []magiapi.AttentionHours{}, UpdatedMs: a.UpdatedMs}
	for _, h := range a.Hours {
		out.Hours = append(out.Hours, magiapi.AttentionHours{Urgency: h.Urgency, Start: h.Start, End: h.End})
	}
	return out
}

// GetAttention and PutAttention pass the attention settings of the caller
// through: the conversation service keeps them and applies them to each
// notice (quiet mode, and the hours of an urgency).
func (m *Service) GetAttention(ctx context.Context, _ magiapi.GetAttentionRequest) (magiapi.Attention, error) {
	a, err := m.S.Conversation.GetAttention(AsCaller(ctx), conversationapi.GetAttentionRequest{})
	return attention(a), err
}

func (m *Service) PutAttention(ctx context.Context, req magiapi.PutAttentionRequest) (magiapi.Attention, error) {
	in := conversationapi.PutAttentionRequest{QuietUntilMs: req.QuietUntilMs, Zone: req.Zone}
	if req.Hours != nil {
		in.Hours = []conversationapi.AttentionHours{}
		for _, h := range req.Hours {
			in.Hours = append(in.Hours, conversationapi.AttentionHours{Urgency: h.Urgency, Start: h.Start, End: h.End})
		}
	}
	a, err := m.S.Conversation.PutAttention(AsCaller(ctx), in)
	return attention(a), err
}

func (m *Service) ListNotices(ctx context.Context, req magiapi.ListNoticesRequest) (magiapi.ListNoticesResponse, error) {
	res, err := m.S.Conversation.ListNotices(AsCaller(ctx), conversationapi.ListNoticesRequest{Open: req.Open, Limit: req.Limit, Persona: req.Persona})
	return magiapi.ListNoticesResponse{Notices: notices(res.Notices)}, err
}

// noticeReq is a notice that Magi sends for a persona or a task.
type noticeReq struct {
	owner, persona string
	stream         string // optional: the stream of owner and persona
	title, text    string
	urgency        string // low, normal, high, page
	device         string // optional: a device id
	refs           []conversationapi.Ref
	voice          string
	// system: the author is the Magi system, not the persona. The notice
	// is in the conversation of the persona, where the person looks for it.
	// A notice in the system feed (persona SystemFeed) always has the
	// system as its author.
	system bool
	// key, when set, makes the notice safe to send again: a second send
	// with the key posts nothing new.
	key string
}

// repeatMargin is more than the difference of the clocks of two services.
// It is a variable for the tests.
var repeatMargin = 30 * time.Second

// sendNotice posts the text as a notice utterance of the persona and
// sends the notice. A notice that is said (normal or high) gets its audio
// in parts, as a spoken reply, so that a client can say it at once.
func (s *System) sendNotice(ctx context.Context, r noticeReq) (conversationapi.Notice, error) {
	sctx := s.AsService(ctx)
	if r.persona == "" {
		r.persona = Persona
	}
	if r.stream == "" {
		st, err := s.Conversation.OpenStream(sctx, conversationapi.OpenStreamRequest{Persona: r.persona, Person: ptr(r.owner)})
		if err != nil {
			return conversationapi.Notice{}, fmt.Errorf("stream: %w", err)
		}
		r.stream = st.Id
	}
	post := conversationapi.PostRequest{Stream: r.stream, Text: r.text, Author: ptr(r.persona), AuthorKind: ptr("persona"),
		Modality: ptr("notice"), Attachments: r.refs, Key: optional(r.key)}
	if r.system || r.persona == SystemFeed {
		post.Author, post.AuthorKind = ptr("magi"), ptr("system")
	}
	for _, ref := range r.refs {
		kind := "refers-to"
		if ref.Kind == "workflow-run" {
			kind = "reports-on"
		}
		post.Links = append(post.Links, conversationapi.NewLink{Target: ref, Kind: kind})
	}
	u, err := s.Conversation.Post(sctx, post)
	if err != nil {
		return conversationapi.Notice{}, fmt.Errorf("post: %w", err)
	}
	// A post with a key that was sent before gives the first utterance
	// back. When its notice was sent then, a second notice is a repeat: the
	// answer has no id. When Magi stopped between the post and the notice,
	// the notice is sent now.
	if r.key != "" {
		if _, ok, err := s.noticeOf(sctx, r.owner, r.persona, u.Id); err != nil {
			return conversationapi.Notice{}, fmt.Errorf("look for the notice: %w", err)
		} else if ok {
			return conversationapi.Notice{Utterance: u.Id, Stream: u.Stream}, nil
		}
	}
	n, err := s.Conversation.Notify(sctx, conversationapi.NotifyRequest{Utterance: u.Id, Title: r.title, Urgency: optional(r.urgency), Device: optional(r.device)})
	if err != nil {
		return n, fmt.Errorf("notify: %w", err)
	}
	// An installation with no speech service sends the notice as text.
	if r.urgency != "low" && s.Speech != nil {
		go func() {
			bg, cancel := context.WithTimeout(context.WithoutCancel(sctx), 2*time.Minute)
			defer cancel()
			if err := s.speakParts(bg, r.owner, u, r.voice); err != nil {
				s.Log.Warn("notice speech", "utterance", u.Id, "err", err)
			}
		}()
	}
	return n, nil
}

// noticeLook is the number of the newest notices of a persona in which
// noticeOf looks.
const noticeLook = 200

// noticeOf finds the notice of the utterance utt among the newest notices
// of owner in the conversation of persona.
func (s *System) noticeOf(ctx context.Context, owner, persona, utt string) (conversationapi.Notice, bool, error) {
	res, err := s.Conversation.ListNotices(ctx, conversationapi.ListNoticesRequest{Person: ptr(owner), Persona: ptr(persona), Limit: ptr(uint64(noticeLook))})
	if err != nil {
		return conversationapi.Notice{}, false, err
	}
	for _, n := range res.Notices {
		if n.Utterance == utt {
			return n, true, nil
		}
	}
	return conversationapi.Notice{}, false, nil
}

// findDevice finds the device of owner that a persona names: an id, a
// kind ("phone"), or words of its name. "" and "all" mean all devices.
// With more than one match it takes the device that was seen last.
func (s *System) findDevice(ctx context.Context, owner, name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	name = strings.TrimPrefix(strings.TrimPrefix(name, "my "), "the ")
	if name == "" || name == "all" || name == "everywhere" || name == "any" {
		return "", nil
	}
	res, err := s.Conversation.ListDevices(s.AsService(ctx), conversationapi.ListDevicesRequest{Person: ptr(owner)})
	if err != nil {
		return "", err
	}
	if len(res.Devices) == 0 {
		return "", rpc.NotFound("the person has no devices that use Magi")
	}
	kind := map[string]string{"phone": "phone", "mobile": "phone", "cell": "phone", "browser": "browser", "web": "browser",
		"computer": "desktop", "desktop": "desktop", "laptop": "desktop", "speaker": "speaker"}
	// The list is newest first.
	for _, d := range res.Devices {
		if strings.ToLower(d.Id) == name || strings.ToLower(d.Name) == name {
			return d.Id, nil
		}
	}
	for _, d := range res.Devices {
		if k, ok := kind[name]; ok && d.Kind == k {
			return d.Id, nil
		}
	}
	for _, d := range res.Devices {
		if strings.Contains(strings.ToLower(d.Name), name) {
			return d.Id, nil
		}
	}
	var have []string
	for _, d := range res.Devices {
		have = append(have, fmt.Sprintf("%s (%s)", d.Name, d.Kind))
	}
	return "", rpc.NotFound("no device %q; the devices are: %s", name, strings.Join(have, ", "))
}

// describeDevices is the list of devices of owner for a persona.
func (s *System) describeDevices(ctx context.Context, owner string) string {
	res, err := s.Conversation.ListDevices(s.AsService(ctx), conversationapi.ListDevicesRequest{Person: ptr(owner)})
	if err != nil {
		return "error: " + err.Error()
	}
	if len(res.Devices) == 0 {
		return "No devices."
	}
	var b strings.Builder
	now := time.Now()
	for _, d := range res.Devices {
		state := "not in use"
		if d.Active {
			state = "in use now"
		}
		if d.HandsFree {
			state += ", hands-free"
		}
		fmt.Fprintf(&b, "- %s: %s (%s), %s, seen %s ago\n", d.Id, d.Name, d.Kind, state, now.Sub(time.UnixMilli(int64(d.SeenMs))).Round(time.Second))
		if d.Health != nil {
			b.WriteString(s.describeHealthOf(ctx, owner, d, now))
		}
	}
	return b.String()
}
