package backup

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Schedule kinds.
const (
	ScheduleOff    = "off"
	ScheduleDaily  = "daily"  // every day at At
	ScheduleHours  = "hours"  // every Hours hours
	ScheduleWeekly = "weekly" // on Days at At
)

// DefaultAt is the time of day of a new daily or weekly schedule.
const DefaultAt = "03:00"

// Schedule says when a database is backed up. At is a local time of day
// "HH:MM" (daily, weekly); Hours is 1 to 168 (hours); Days are weekdays,
// 0 Sunday to 6 Saturday (weekly). Fields another kind does not use are
// ignored and dropped by Normalize.
type Schedule struct {
	Kind  string `json:"kind"`
	At    string `json:"at,omitempty"`
	Hours int    `json:"hours,omitempty"`
	Days  []int  `json:"days,omitempty"`
}

// DefaultSchedule is daily at DefaultAt (SPEC section 9: default daily).
func DefaultSchedule() Schedule { return Schedule{Kind: ScheduleDaily, At: DefaultAt} }

// Check returns field errors (keys "kind", "at", "hours", "days") or nil.
func (s Schedule) Check() map[string]string {
	bad := map[string]string{}
	switch s.Kind {
	case ScheduleOff:
	case ScheduleDaily, ScheduleWeekly:
		if _, _, ok := parseAt(s.At); !ok {
			bad["at"] = "Use a time like 03:00."
		}
		if s.Kind == ScheduleWeekly {
			if len(s.Days) == 0 {
				bad["days"] = "Choose at least one day."
			}
			for _, d := range s.Days {
				if d < 0 || d > 6 {
					bad["days"] = "Days are 0 (Sunday) to 6 (Saturday)."
				}
			}
		}
	case ScheduleHours:
		if s.Hours < 1 || s.Hours > 168 {
			bad["hours"] = "Use a number of hours from 1 to 168."
		}
	default:
		bad["kind"] = "Choose off, daily, every few hours or weekly."
	}
	if len(bad) == 0 {
		return nil
	}
	return bad
}

// Normalize drops the fields the kind does not use and sorts the days.
func (s Schedule) Normalize() Schedule {
	out := Schedule{Kind: s.Kind}
	switch s.Kind {
	case ScheduleDaily:
		out.At = s.At
	case ScheduleWeekly:
		out.At = s.At
		for _, d := range s.Days {
			if !slices.Contains(out.Days, d) {
				out.Days = append(out.Days, d)
			}
		}
		slices.Sort(out.Days)
	case ScheduleHours:
		out.Hours = s.Hours
	}
	return out
}

func parseAt(at string) (h, m int, ok bool) {
	hs, ms, found := strings.Cut(at, ":")
	if !found || len(hs) == 0 || len(hs) > 2 || len(ms) != 2 {
		return 0, 0, false
	}
	h, err1 := strconv.Atoi(hs)
	m, err2 := strconv.Atoi(ms)
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, false
	}
	return h, m, true
}

// Next returns the first scheduled time strictly after after, or the zero
// time when the schedule is off or invalid.
//
// "Every N hours" counts real elapsed time from after. Daily and weekly
// slots are wall-clock times in loc: on the day the clocks go forward, a
// time that does not exist (02:30 when 02:00 jumps to 03:00) runs at the
// first moment after the jump; on the day they go back, a time that occurs
// twice runs at its first occurrence only. Either way it is one run per day.
func (s Schedule) Next(after time.Time, loc *time.Location) time.Time {
	if loc == nil {
		loc = time.Local
	}
	switch s.Kind {
	case ScheduleHours:
		if s.Hours < 1 {
			return time.Time{}
		}
		return after.Add(time.Duration(s.Hours) * time.Hour)
	case ScheduleDaily, ScheduleWeekly:
	default:
		return time.Time{}
	}
	h, m, ok := parseAt(s.At)
	if !ok || (s.Kind == ScheduleWeekly && len(s.Days) == 0) {
		return time.Time{}
	}
	local := after.In(loc)
	y, mo, d := local.Date()
	// A weekly schedule needs at most 8 days; one more covers any odd zone.
	for i := 0; i <= 8; i++ {
		day := time.Date(y, mo, d+i, 12, 0, 0, 0, loc)
		if s.Kind == ScheduleWeekly && !slices.Contains(s.Days, int(day.Weekday())) {
			continue
		}
		t := wallTime(day.Year(), day.Month(), day.Day(), h, m, loc)
		if t.After(after) {
			return t
		}
	}
	return time.Time{}
}

// wallTime is the instant the clocks in loc first show h:m on that date, or
// the first instant after it on a day when that time is skipped.
func wallTime(y int, mo time.Month, d, h, m int, loc *time.Location) time.Time {
	t := time.Date(y, mo, d, h, m, 0, 0, loc)
	if t.Hour() == h && t.Minute() == m {
		// The time exists. If the clocks went back across it, the same wall
		// time also occurs one offset change earlier: take that one.
		_, before := t.Add(-12 * time.Hour).Zone()
		_, now := t.Zone()
		if diff := time.Duration(before-now) * time.Second; diff > 0 {
			if e := t.Add(-diff); e.Hour() == h && e.Minute() == m && e.Day() == d {
				return e
			}
		}
		return t
	}
	// Skipped: find the first minute of that date whose wall clock is at or
	// past h:m (the end of the jump).
	start := time.Date(y, mo, d, 0, 0, 0, 0, loc)
	target := h*60 + m
	for i := 0; i < 26*60; i++ {
		c := start.Add(time.Duration(i) * time.Minute)
		if c.Day() == d && c.Hour()*60+c.Minute() >= target {
			return c
		}
	}
	return t
}

// Describe is the schedule in a few plain words, for logs.
func (s Schedule) Describe() string {
	switch s.Kind {
	case ScheduleDaily:
		return "daily at " + s.At
	case ScheduleHours:
		return fmt.Sprintf("every %d hours", s.Hours)
	case ScheduleWeekly:
		names := make([]string, 0, len(s.Days))
		for _, d := range s.Days {
			names = append(names, time.Weekday(d).String()[:3])
		}
		return "weekly on " + strings.Join(names, ", ") + " at " + s.At
	}
	return "off"
}
