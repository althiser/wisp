package backup

import (
	"testing"
	"time"
	_ "time/tzdata"
)

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestScheduleCheck(t *testing.T) {
	ok := []Schedule{
		{Kind: ScheduleOff},
		{Kind: ScheduleDaily, At: "03:00"},
		{Kind: ScheduleDaily, At: "7:05"},
		{Kind: ScheduleHours, Hours: 1},
		{Kind: ScheduleHours, Hours: 168},
		{Kind: ScheduleWeekly, At: "23:59", Days: []int{0, 6}},
	}
	for _, s := range ok {
		if bad := s.Check(); bad != nil {
			t.Errorf("%+v: %v", s, bad)
		}
	}
	bad := []struct {
		s     Schedule
		field string
	}{
		{Schedule{Kind: "monthly"}, "kind"},
		{Schedule{Kind: ""}, "kind"},
		{Schedule{Kind: ScheduleDaily}, "at"},
		{Schedule{Kind: ScheduleDaily, At: "24:00"}, "at"},
		{Schedule{Kind: ScheduleDaily, At: "03:60"}, "at"},
		{Schedule{Kind: ScheduleDaily, At: "3"}, "at"},
		{Schedule{Kind: ScheduleDaily, At: "03:0"}, "at"},
		{Schedule{Kind: ScheduleHours, Hours: 0}, "hours"},
		{Schedule{Kind: ScheduleHours, Hours: 169}, "hours"},
		{Schedule{Kind: ScheduleWeekly, At: "03:00"}, "days"},
		{Schedule{Kind: ScheduleWeekly, At: "03:00", Days: []int{7}}, "days"},
	}
	for _, b := range bad {
		if got := b.s.Check(); got[b.field] == "" {
			t.Errorf("%+v: want a %s error, got %v", b.s, b.field, got)
		}
	}
	n := Schedule{Kind: ScheduleWeekly, At: "03:00", Hours: 5, Days: []int{5, 1, 5}}.Normalize()
	if n.Hours != 0 || len(n.Days) != 2 || n.Days[0] != 1 || n.Days[1] != 5 {
		t.Errorf("normalize: %+v", n)
	}
}

func TestScheduleNext(t *testing.T) {
	ny := mustZone(t, "America/New_York")
	at := func(s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04", s, ny)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	cases := []struct {
		name  string
		s     Schedule
		after time.Time
		want  time.Time
	}{
		{"daily later today", Schedule{Kind: ScheduleDaily, At: "03:00"}, at("2026-06-10 01:00"), at("2026-06-10 03:00")},
		{"daily exactly at slot moves on", Schedule{Kind: ScheduleDaily, At: "03:00"}, at("2026-06-10 03:00"), at("2026-06-11 03:00")},
		{"daily tomorrow", Schedule{Kind: ScheduleDaily, At: "03:00"}, at("2026-06-10 04:00"), at("2026-06-11 03:00")},
		{"hours", Schedule{Kind: ScheduleHours, Hours: 6}, at("2026-06-10 04:10"), at("2026-06-10 10:10")},
		{"weekly next chosen day", Schedule{Kind: ScheduleWeekly, At: "22:00", Days: []int{1, 4}}, at("2026-06-10 12:00"), at("2026-06-11 22:00")}, // Wed -> Thu
		{"weekly wraps the week", Schedule{Kind: ScheduleWeekly, At: "22:00", Days: []int{1}}, at("2026-06-09 23:00"), at("2026-06-15 22:00")},     // Tue -> Mon
		{"weekly same day before", Schedule{Kind: ScheduleWeekly, At: "22:00", Days: []int{3}}, at("2026-06-10 21:59"), at("2026-06-10 22:00")},
		{"off", Schedule{Kind: ScheduleOff}, at("2026-06-10 01:00"), time.Time{}},
	}
	for _, c := range cases {
		if got := c.s.Next(c.after, ny); !got.Equal(c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestScheduleNextDaylightSaving(t *testing.T) {
	ny := mustZone(t, "America/New_York")
	daily := func(at string) Schedule { return Schedule{Kind: ScheduleDaily, At: at} }

	// Spring forward, 2026-03-08: 02:00 EST becomes 03:00 EDT. 02:30 does
	// not exist that day; it runs at 03:00 EDT, once.
	before := time.Date(2026, 3, 7, 1, 0, 0, 0, ny)
	n1 := daily("02:30").Next(before, ny)
	if n1.Day() != 7 || n1.Hour() != 2 || n1.Minute() != 30 {
		t.Fatalf("day before: %v", n1)
	}
	n2 := daily("02:30").Next(n1, ny)
	if want := time.Date(2026, 3, 8, 7, 0, 0, 0, time.UTC); !n2.Equal(want) {
		t.Fatalf("on the skipped time: got %v (%v), want 03:00 EDT", n2, n2.UTC())
	}
	n3 := daily("02:30").Next(n2, ny)
	if n3.Day() != 9 || n3.Hour() != 2 || n3.Minute() != 30 || n2.Sub(n1) != 23*time.Hour+30*time.Minute {
		t.Fatalf("after the skip: %v (gap %v)", n3, n2.Sub(n1))
	}
	// A time after the jump keeps its wall-clock time (23 real hours).
	m1 := daily("05:00").Next(before, ny)
	m2 := daily("05:00").Next(m1, ny)
	if m2.Hour() != 5 || m2.Sub(m1) != 23*time.Hour {
		t.Fatalf("05:00 across spring forward: %v, %v", m2, m2.Sub(m1))
	}

	// Fall back, 2026-11-01: 02:00 EDT becomes 01:00 EST, so 01:30 happens
	// twice. It runs at the first one only, and the next run is the
	// following day.
	fb := time.Date(2026, 10, 31, 12, 0, 0, 0, ny)
	f1 := daily("01:30").Next(fb, ny)
	if want := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC); !f1.Equal(want) {
		t.Fatalf("repeated time: got %v (%v), want the EDT one", f1, f1.UTC())
	}
	f2 := daily("01:30").Next(f1, ny)
	if f2.Day() != 2 || f2.Hour() != 1 || f2.Minute() != 30 || f2.Sub(f1) != 25*time.Hour {
		t.Fatalf("after the repeated time: %v (gap %v)", f2, f2.Sub(f1))
	}
	// From the second 01:30 the next slot is still the next day.
	second := f1.Add(time.Hour)
	if second.Hour() != 1 || second.Minute() != 30 {
		t.Fatalf("setup: %v", second)
	}
	if f3 := daily("01:30").Next(second, ny); !f3.Equal(f2) {
		t.Fatalf("from the second 01:30: %v, want %v", f3, f2)
	}
	// "Every N hours" counts real hours across the change.
	h := Schedule{Kind: ScheduleHours, Hours: 2}.Next(time.Date(2026, 11, 1, 0, 30, 0, 0, ny), ny)
	if h.Sub(time.Date(2026, 11, 1, 0, 30, 0, 0, ny)) != 2*time.Hour || h.Hour() != 1 {
		t.Fatalf("hours across fall back: %v", h)
	}
}
