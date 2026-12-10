package sablier

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// RunningHours represents the daily windows in local time where an instance
// should be kept running.
type RunningHours struct {
	windows []runningHoursWindow
}

// runningHoursWindow is a single daily window, stored as minutes since
// midnight. A start later than the end spans midnight.
type runningHoursWindow struct {
	startMinute int
	endMinute   int
}

// ParseRunningHours parses one or more comma-separated windows in the form
// "HH:MM-HH:MM".
//
// The windows are evaluated in local time (respecting TZ when configured).
// Overnight windows are supported, for example "22:00-06:00". Supplying
// several windows keeps the instance warm during each of them, for example
// "02:00-03:00,14:00-15:00".
func ParseRunningHours(v string) (RunningHours, error) {
	windows := make([]runningHoursWindow, 0, 1)
	for part := range strings.SplitSeq(v, ",") {
		w, err := parseRunningHoursWindow(part)
		if err != nil {
			return RunningHours{}, fmt.Errorf("invalid running-hours %q: %w", v, err)
		}
		windows = append(windows, w)
	}

	return RunningHours{windows: windows}, nil
}

func parseRunningHoursWindow(v string) (runningHoursWindow, error) {
	parts := strings.Split(v, "-")
	if len(parts) != 2 {
		return runningHoursWindow{}, fmt.Errorf("expected HH:MM-HH:MM")
	}

	start, err := parseClock(parts[0])
	if err != nil {
		return runningHoursWindow{}, err
	}
	end, err := parseClock(parts[1])
	if err != nil {
		return runningHoursWindow{}, err
	}
	if start == end {
		return runningHoursWindow{}, fmt.Errorf("start and end cannot be equal")
	}

	return runningHoursWindow{startMinute: start, endMinute: end}, nil
}

func parseClock(s string) (int, error) {
	chunks := strings.Split(strings.TrimSpace(s), ":")
	if len(chunks) != 2 {
		return 0, fmt.Errorf("time %q must use HH:MM", s)
	}
	h, err := strconv.Atoi(chunks[0])
	if err != nil {
		return 0, fmt.Errorf("invalid hour in %q", s)
	}
	m, err := strconv.Atoi(chunks[1])
	if err != nil {
		return 0, fmt.Errorf("invalid minute in %q", s)
	}
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, fmt.Errorf("time %q is out of range", s)
	}
	return h*60 + m, nil
}

// WindowAt returns whether now is inside a running-hours window and, if so, the
// start and end time of the active window.
//
// When several windows cover now, the one ending last is returned so a session
// is extended to the furthest window end.
func (r RunningHours) WindowAt(now time.Time) (start time.Time, end time.Time, in bool) {
	for _, w := range r.windows {
		windowStart, windowEnd, active := w.windowAt(now)
		if !active {
			continue
		}
		if !in || windowEnd.After(end) {
			start, end, in = windowStart, windowEnd, true
		}
	}

	return start, end, in
}

// windowAt returns whether now is inside this window and, if so, its start and
// end time.
func (w runningHoursWindow) windowAt(now time.Time) (start time.Time, end time.Time, in bool) {
	loc := now.Location()
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	nowMinute := now.Hour()*60 + now.Minute()

	if w.startMinute < w.endMinute {
		start = midnight.Add(time.Duration(w.startMinute) * time.Minute)
		end = midnight.Add(time.Duration(w.endMinute) * time.Minute)
		return start, end, !now.Before(start) && now.Before(end)
	}

	// Overnight window, e.g. 22:00-06:00.
	if nowMinute >= w.startMinute {
		start = midnight.Add(time.Duration(w.startMinute) * time.Minute)
		end = midnight.Add(24*time.Hour + time.Duration(w.endMinute)*time.Minute)
		return start, end, !now.Before(start) && now.Before(end)
	}

	start = midnight.Add(-24*time.Hour + time.Duration(w.startMinute)*time.Minute)
	end = midnight.Add(time.Duration(w.endMinute) * time.Minute)
	return start, end, !now.Before(start) && now.Before(end)
}

func runningHoursRemaining(hours, days string, now time.Time) (time.Duration, bool, error) {
	rh, err := ParseRunningHours(hours)
	if err != nil {
		return 0, false, err
	}
	start, end, in := rh.WindowAt(now)
	if !in {
		return 0, false, nil
	}
	if days != "" {
		rd, err := ParseRunningDays(days)
		if err != nil {
			return 0, false, err
		}
		// Evaluate the day against the window's start day so overnight windows
		// (e.g. Fri 22:00-06:00) are attributed to the day they began.
		if !rd.Contains(start.Weekday()) {
			return 0, false, nil
		}
	}
	remaining := max(end.Sub(now), 0)
	return remaining, true, nil
}

// RunningDays is the set of weekdays on which a running-hours window applies.
type RunningDays map[time.Weekday]bool

var weekdayNames = map[string]time.Weekday{
	"sun": time.Sunday, "sunday": time.Sunday,
	"mon": time.Monday, "monday": time.Monday,
	"tue": time.Tuesday, "tuesday": time.Tuesday,
	"wed": time.Wednesday, "wednesday": time.Wednesday,
	"thu": time.Thursday, "thursday": time.Thursday,
	"fri": time.Friday, "friday": time.Friday,
	"sat": time.Saturday, "saturday": time.Saturday,
}

// ParseRunningDays parses a comma-separated list of days into a set.
//
// It accepts full names ("Monday") and common abbreviations ("Mon"). Matching
// is case-insensitive and whitespace around entries is ignored.
func ParseRunningDays(v string) (RunningDays, error) {
	days := make(RunningDays)
	for p := range strings.SplitSeq(v, ",") {
		token := strings.ToLower(strings.TrimSpace(p))
		if token == "" {
			continue
		}
		wd, ok := weekdayNames[token]
		if !ok {
			return nil, fmt.Errorf("invalid running-days %q: unknown day %q", v, strings.TrimSpace(p))
		}
		days[wd] = true
	}
	if len(days) == 0 {
		return nil, fmt.Errorf("invalid running-days %q: no days specified", v)
	}
	return days, nil
}

// Contains reports whether the given weekday is part of the set.
func (d RunningDays) Contains(day time.Weekday) bool {
	return d[day]
}
