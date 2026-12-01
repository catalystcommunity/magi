package server

import (
	"context"
	"regexp"
	"slices"
	"time"
	_ "time/tzdata" // the zones of the attention settings, also in an image with no zone files

	"github.com/catalystcommunity/magi/lib/rpc"
	api "github.com/catalystcommunity/magi/primitives/conversation/api"
)

// The attention settings of a person (docs/attention.md): quiet mode, and
// for an urgency the hours of the day in which its notices go to devices.
// The settings hold a notice: it goes to devices at a later time. Code
// decides the time; no model does.

// maxQuiet is the longest quiet mode. A person who forgets quiet mode
// gets the notices again after this time.
const maxQuiet = 31 * 24 * time.Hour

var clockRE = regexp.MustCompile(`^([01][0-9]|2[0-3]):[0-5][0-9]$`)

// minutes gives the minutes of the day of "HH:MM".
func minutes(clock string) int {
	return (int(clock[0]-'0')*10+int(clock[1]-'0'))*60 + int(clock[3]-'0')*10 + int(clock[4]-'0')
}

// holdUntil gives the time before which a notice of the urgency goes to
// no device, or the zero time when it can go now.
//
// Quiet mode holds each notice, a page included, until quiet mode ends.
// Then the hours of the urgency apply to the time that results: a notice
// outside them waits for their next start.
func holdUntil(a api.Attention, urgency string, now time.Time) time.Time {
	t := now
	if q := time.UnixMilli(int64(deref(a.QuietUntilMs))); q.After(t) {
		t = q
	}
	for _, h := range a.Hours {
		if h.Urgency != urgency || !clockRE.MatchString(h.Start) || !clockRE.MatchString(h.End) || h.Start == h.End {
			continue
		}
		loc, err := time.LoadLocation(a.Zone)
		if err != nil {
			loc = time.UTC
		}
		local := t.In(loc)
		start, end, at := minutes(h.Start), minutes(h.End), local.Hour()*60+local.Minute()
		in := at >= start && at < end
		if end < start { // over midnight
			in = at >= start || at < end
		}
		if !in {
			next := time.Date(local.Year(), local.Month(), local.Day(), start/60, start%60, 0, 0, loc)
			if !next.After(local) {
				next = next.AddDate(0, 0, 1)
			}
			t = next
		}
		break
	}
	if t.After(now) {
		return t
	}
	return time.Time{}
}

func (s *Service) GetAttention(ctx context.Context, req api.GetAttentionRequest) (api.Attention, error) {
	who, err := s.person(ctx, req.Person)
	if err != nil {
		return api.Attention{}, err
	}
	return s.DB.GetAttention(ctx, who)
}

func (s *Service) PutAttention(ctx context.Context, req api.PutAttentionRequest) (api.Attention, error) {
	who, err := s.person(ctx, req.Person)
	if err != nil {
		return api.Attention{}, err
	}
	a, err := s.DB.GetAttention(ctx, who)
	if err != nil {
		return api.Attention{}, err
	}
	now := s.now()
	if req.QuietUntilMs != nil {
		q := time.UnixMilli(int64(*req.QuietUntilMs))
		switch {
		case *req.QuietUntilMs == 0 || !q.After(now):
			a.QuietUntilMs = nil
		case q.After(now.Add(maxQuiet)):
			return api.Attention{}, rpc.Invalid("quiet mode can be at most %d days", int(maxQuiet.Hours()/24))
		default:
			a.QuietUntilMs = req.QuietUntilMs
		}
	}
	if req.Zone != nil {
		if _, err := time.LoadLocation(*req.Zone); err != nil || *req.Zone == "" || *req.Zone == "Local" {
			return api.Attention{}, rpc.Invalid("zone must be the name of a time zone, for example America/Denver")
		}
		a.Zone = *req.Zone
	}
	if req.Hours != nil {
		seen := map[string]bool{}
		for _, h := range req.Hours {
			switch {
			case !slices.Contains(urgencies, h.Urgency) || seen[h.Urgency]:
				return api.Attention{}, rpc.Invalid("hours need one entry for an urgency of %v", urgencies)
			case !clockRE.MatchString(h.Start) || !clockRE.MatchString(h.End) || h.Start == h.End:
				return api.Attention{}, rpc.Invalid("the hours of %s need a start and an end as HH:MM that are different", h.Urgency)
			}
			seen[h.Urgency] = true
		}
		a.Hours = req.Hours
	}
	a.UpdatedMs = uint64(now.UnixMilli())
	if err := s.DB.PutAttention(ctx, a); err != nil {
		return api.Attention{}, err
	}
	// The new settings hold or release the notices that no device got.
	waiting, err := s.DB.WaitingNotices(ctx, who, uint64(now.Add(-noticeWindow).UnixMilli()))
	if err != nil {
		return api.Attention{}, err
	}
	for _, n := range waiting {
		after := uint64(0)
		if t := holdUntil(a, n.Urgency, now); !t.IsZero() {
			after = uint64(t.UnixMilli())
		}
		if after != deref(n.DeliverAfterMs) {
			if err := s.DB.HoldNotice(ctx, n, after); err != nil {
				return api.Attention{}, err
			}
		}
	}
	return a, nil
}
