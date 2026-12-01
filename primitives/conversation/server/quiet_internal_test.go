package server

import (
	"testing"
	"time"

	api "github.com/catalystcommunity/magi/primitives/conversation/api"
)

func TestHoldUntil(t *testing.T) {
	denver, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Fatal(err)
	}
	at := func(day, hour, min int) time.Time { return time.Date(2026, 12, day, hour, min, 0, 0, denver) }
	ms := func(t time.Time) *uint64 { v := uint64(t.UnixMilli()); return &v }
	night := []api.AttentionHours{{Urgency: "normal", Start: "07:00", End: "22:00"}, {Urgency: "high", Start: "06:00", End: "23:30"}}
	late := []api.AttentionHours{{Urgency: "low", Start: "22:00", End: "02:00"}}
	for _, tc := range []struct {
		name    string
		a       api.Attention
		urgency string
		now     time.Time
		want    time.Time
	}{
		{"no settings", api.Attention{Zone: "UTC"}, "normal", at(1, 3, 0), time.Time{}},
		{"in the hours", api.Attention{Zone: "America/Denver", Hours: night}, "normal", at(1, 12, 0), time.Time{}},
		{"3 AM waits for the morning", api.Attention{Zone: "America/Denver", Hours: night}, "normal", at(1, 3, 0), at(1, 7, 0)},
		{"after the end waits for the next day", api.Attention{Zone: "America/Denver", Hours: night}, "normal", at(1, 22, 0), at(2, 7, 0)},
		{"each urgency has its hours", api.Attention{Zone: "America/Denver", Hours: night}, "high", at(1, 22, 30), time.Time{}},
		{"a page has no hours: it goes at 3 AM", api.Attention{Zone: "America/Denver", Hours: night}, "page", at(1, 3, 0), time.Time{}},
		{"hours over midnight, in", api.Attention{Zone: "America/Denver", Hours: late}, "low", at(1, 1, 0), time.Time{}},
		{"hours over midnight, out", api.Attention{Zone: "America/Denver", Hours: late}, "low", at(1, 12, 0), at(1, 22, 0)},
		{"quiet mode holds a page", api.Attention{Zone: "UTC", QuietUntilMs: ms(at(1, 8, 0))}, "page", at(1, 3, 0), at(1, 8, 0)},
		{"quiet mode that ended", api.Attention{Zone: "UTC", QuietUntilMs: ms(at(1, 2, 0))}, "page", at(1, 3, 0), time.Time{}},
		{"quiet mode ends in the night: then the hours", api.Attention{Zone: "America/Denver", Hours: night, QuietUntilMs: ms(at(1, 5, 0))}, "normal", at(1, 3, 0), at(1, 7, 0)},
		{"quiet mode ends in the hours", api.Attention{Zone: "America/Denver", Hours: night, QuietUntilMs: ms(at(1, 9, 0))}, "normal", at(1, 3, 0), at(1, 9, 0)},
		{"a zone that is not known is UTC", api.Attention{Zone: "Nowhere/None", Hours: night}, "normal", time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC), time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)},
	} {
		if got := holdUntil(tc.a, tc.urgency, tc.now); !got.Equal(tc.want) {
			t.Errorf("%s: hold until %v, want %v", tc.name, got, tc.want)
		}
	}
}
