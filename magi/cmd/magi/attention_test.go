package main

import (
	"testing"
	"time"

	magiapi "github.com/catalystcommunity/magi/magi/api"
)

func TestQuietUntil(t *testing.T) {
	now := time.Date(2026, 12, 1, 22, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		args []string
		want time.Time
		bad  bool
	}{
		{[]string{"off"}, time.Time{}, false},
		{[]string{"2h"}, now.Add(2 * time.Hour), false},
		{[]string{"45m"}, now.Add(45 * time.Minute), false},
		// A clock time that passed today is tomorrow.
		{[]string{"until", "07:00"}, time.Date(2026, 12, 2, 7, 0, 0, 0, time.UTC), false},
		{[]string{"until", "23:15"}, time.Date(2026, 12, 1, 23, 15, 0, 0, time.UTC), false},
		{[]string{"-1h"}, time.Time{}, true},
		{[]string{"until", "7am"}, time.Time{}, true},
		{[]string{"later"}, time.Time{}, true},
		{[]string{"until"}, time.Time{}, true},
	} {
		got, err := quietUntil(tc.args, now)
		if (err != nil) != tc.bad || !got.Equal(tc.want) {
			t.Errorf("quiet %v = %v, %v; want %v", tc.args, got, err, tc.want)
		}
	}
}

func TestSetHours(t *testing.T) {
	have := []magiapi.AttentionHours{{Urgency: "normal", Start: "07:00", End: "22:00"}, {Urgency: "low", Start: "09:00", End: "18:00"}}
	got, err := setHours(have, "normal", "08:00-21:00")
	if err != nil || len(got) != 2 || got[0].Urgency != "low" || got[1] != (magiapi.AttentionHours{Urgency: "normal", Start: "08:00", End: "21:00"}) {
		t.Fatalf("%+v, %v", got, err)
	}
	if got, err := setHours(have, "low", "off"); err != nil || len(got) != 1 || got[0].Urgency != "normal" {
		t.Fatalf("%+v, %v", got, err)
	}
	if _, err := setHours(have, "high", "all day"); err == nil {
		t.Fatal("hours with no range")
	}
}
