package compose

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/catalystcommunity/magi/magi/model"
)

func TestQuietSpec(t *testing.T) {
	now := time.Date(2026, 12, 1, 22, 30, 0, 0, time.UTC)
	day := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, time.UTC) }
	for spec, want := range map[string]time.Time{
		"off":         {},
		"Off":         {},
		"2 hours":     now.Add(2 * time.Hour),
		"for 2 hours": now.Add(2 * time.Hour),
		"45 minutes":  now.Add(45 * time.Minute),
		"1.5h":        now.Add(90 * time.Minute),
		"1 day":       now.Add(24 * time.Hour),
		"07:00":       day(2, 7, 0),
		"until 7:30":  day(2, 7, 30),
		"7 am":        day(2, 7, 0),
		"7:30 pm":     day(2, 19, 30),
		"11pm":        day(1, 23, 0),
		"12 am":       day(2, 0, 0),
		"12:15 p.m.":  day(2, 12, 15),
		"23:45":       day(1, 23, 45),
	} {
		got, err := quietSpec(spec, now)
		if err != nil || !got.Equal(want) {
			t.Errorf("quietSpec(%q) = %v, %v; want %v", spec, got, err, want)
		}
	}
	for _, bad := range []string{"", "7", "tomorrow morning", "25:00", "13 pm", "0 hours", "until I say so"} {
		if got, err := quietSpec(bad, now); err == nil {
			t.Errorf("quietSpec(%q) = %v, want an error", bad, got)
		}
	}
}

// The quiet mode tool sets the quiet mode of the person of the turn, and
// the model learns the end. "off" ends it.
func TestQuietModeTool(t *testing.T) {
	m := &scriptModel{}
	m.reply = func(n int, _ []model.Message) (model.Message, error) {
		switch n {
		case 1:
			return toolCall("quiet_mode", `{"until":"2 hours"}`), nil
		case 2:
			return model.Message{Role: "assistant", Content: "Quiet mode is on for two hours."}, nil
		case 3:
			return toolCall("quiet_mode", `{"until":"off"}`), nil
		}
		return model.Message{Role: "assistant", Content: "Quiet mode is off."}, nil
	}
	sys, w, a := turnEnv(t, "No interruptions for the next two hours, please.", m)
	before := time.Now()
	if res, err := run(sys, context.Background(), a); err != nil || res.Outcome != "done" {
		t.Fatalf("%+v, %v", res, err)
	}
	if w.attention == nil || deref(w.attention.Person) != turnOwner {
		t.Fatalf("attention = %+v", w.attention)
	}
	if d := time.UnixMilli(int64(deref(w.attention.QuietUntilMs))).Sub(before); d < 119*time.Minute || d > 121*time.Minute {
		t.Fatalf("quiet for %v, want 2 hours", d)
	}
	told := false
	for _, msg := range m.seen[1] {
		if msg.Role == "tool" && strings.Contains(msg.Content, "Quiet mode is on until") && strings.Contains(msg.Content, "a page included") {
			told = true
		}
	}
	if !told {
		t.Fatal("the model did not learn the end of quiet mode")
	}
	if got := w.replies(); len(got) != 1 || strings.Contains(got[0], "Magi check") {
		t.Fatalf("replies = %q", got)
	}
}

// "Quiet mode is on" with no call: Magi says that it did not change.
func TestFalseClaimOfQuietMode(t *testing.T) {
	as := profiles[Assistant].tools
	done := []map[string]any{{"tool": "quiet_mode", "result": "Quiet mode is on until Tuesday 07:00."}}
	for _, tc := range []struct {
		reply string
		calls []map[string]any
		want  string
	}{
		{"Quiet mode is on until 7 tomorrow morning.", nil, "quiet_mode"},
		{"I've turned on quiet mode for two hours.", nil, "quiet_mode"},
		{"Quiet mode is on until 7 tomorrow morning.", done, ""},
		{"Do you want quiet mode until the morning?", nil, ""},
	} {
		if got := falseClaim(tc.reply, tc.calls, as); got != tc.want {
			t.Errorf("falseClaim(%q) = %q, want %q", tc.reply, got, tc.want)
		}
	}
}
