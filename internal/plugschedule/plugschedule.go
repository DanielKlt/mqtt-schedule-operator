// Package plugschedule evaluates a PlugSchedule: which state the plugs should be in at a given
// time and when that changes next. Rule times are wall-clock times in spec.timeZone, so a rule
// "06:00" switches at 06:00 local time in summer and winter.
package plugschedule

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	powerv1alpha1 "github.com/danielklt/mqtt-schedule-operator/api/power/v1alpha1"
)

// DefaultTimeZone is used when spec.timeZone is empty.
const DefaultTimeZone = "Europe/Berlin"

var weekdays = map[powerv1alpha1.Weekday]time.Weekday{
	"Sun": time.Sunday, "Mon": time.Monday, "Tue": time.Tuesday, "Wed": time.Wednesday,
	"Thu": time.Thursday, "Fri": time.Friday, "Sat": time.Saturday,
}

type window struct {
	from, to int // minutes since midnight, to exclusive
	state    powerv1alpha1.PlugState
	rule     int
}

// Schedule is a validated PlugSchedule spec.
type Schedule struct {
	loc          *time.Location
	defaultState powerv1alpha1.PlugState
	days         map[time.Weekday][]window // sorted by from
}

// Evaluation is the schedule's view of one moment.
type Evaluation struct {
	// State is what the schedule wants now.
	State powerv1alpha1.PlugState
	// LastTransition is when State began (zero if the schedule never switches).
	LastTransition time.Time
	// NextTransition is when the state changes next to NextState (zero if never).
	NextTransition time.Time
	NextState      powerv1alpha1.PlugState
}

// New validates the spec.
func New(spec powerv1alpha1.PlugScheduleSpec) (*Schedule, error) {
	tz := spec.TimeZone
	if tz == "" {
		tz = DefaultTimeZone
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("timeZone: %w", err)
	}
	s := &Schedule{loc: loc, defaultState: orDefault(spec.DefaultState, powerv1alpha1.StateOff),
		days: map[time.Weekday][]window{}}
	for i, r := range spec.Rules {
		from, err := parseClock(r.From)
		if err != nil {
			return nil, fmt.Errorf("rules[%d].from: %w", i, err)
		}
		to, err := parseClock(r.To)
		if err != nil {
			return nil, fmt.Errorf("rules[%d].to: %w", i, err)
		}
		if to <= from {
			return nil, fmt.Errorf("rules[%d]: to (%s) must be after from (%s); split rules that cross midnight", i, r.To, r.From)
		}
		if len(r.Days) == 0 {
			return nil, fmt.Errorf("rules[%d]: days is empty", i)
		}
		for _, d := range r.Days {
			wd, ok := weekdays[d]
			if !ok {
				return nil, fmt.Errorf("rules[%d]: unknown day %q", i, d)
			}
			s.days[wd] = append(s.days[wd], window{from: from, to: to, state: orDefault(r.State, powerv1alpha1.StateOn), rule: i})
		}
	}
	for wd, ws := range s.days {
		slices.SortFunc(ws, func(a, b window) int { return a.from - b.from })
		for i := 1; i < len(ws); i++ {
			if ws[i].from < ws[i-1].to {
				return nil, fmt.Errorf("rules[%d] and rules[%d] overlap on %s", ws[i-1].rule, ws[i].rule, wd)
			}
		}
	}
	return s, nil
}

// StateAt is the state the schedule wants at t.
func (s *Schedule) StateAt(t time.Time) powerv1alpha1.PlugState {
	l := t.In(s.loc)
	m := l.Hour()*60 + l.Minute()
	for _, w := range s.days[l.Weekday()] {
		if m >= w.from && m < w.to {
			return w.state
		}
	}
	return s.defaultState
}

// Evaluate returns the state at now and the surrounding switching times.
func (s *Schedule) Evaluate(now time.Time) Evaluation {
	ev := Evaluation{State: s.StateAt(now)}
	bounds := s.boundaries(now)
	for _, b := range bounds {
		if b.After(now) && s.StateAt(b) != ev.State {
			ev.NextTransition, ev.NextState = b, s.StateAt(b)
			break
		}
	}
	// The latest boundary at or before now where the state changed into the current one.
	for _, b := range slices.Backward(bounds) {
		if b.After(now) {
			continue
		}
		if s.StateAt(b) == ev.State && s.StateAt(b.Add(-time.Minute)) != ev.State {
			ev.LastTransition = b
			break
		}
	}
	return ev
}

// boundaries lists every rule start and end from a week before to a week after now, sorted.
func (s *Schedule) boundaries(now time.Time) []time.Time {
	l := now.In(s.loc)
	var out []time.Time
	for off := -8; off <= 8; off++ {
		day := time.Date(l.Year(), l.Month(), l.Day()+off, 0, 0, 0, 0, s.loc)
		for _, w := range s.days[day.Weekday()] {
			for _, m := range []int{w.from, w.to} {
				out = append(out, time.Date(day.Year(), day.Month(), day.Day(), m/60, m%60, 0, 0, s.loc))
			}
		}
	}
	slices.SortFunc(out, func(a, b time.Time) int { return a.Compare(b) })
	return slices.CompactFunc(out, func(a, b time.Time) bool { return a.Equal(b) })
}

func orDefault(s, def powerv1alpha1.PlugState) powerv1alpha1.PlugState {
	if s == "" {
		return def
	}
	return s
}

func parseClock(s string) (int, error) {
	h, m, ok := strings.Cut(s, ":")
	if !ok {
		return 0, fmt.Errorf("invalid time %q, want HH:MM", s)
	}
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || hh < 0 || mm < 0 || mm > 59 || hh > 24 || (hh == 24 && mm != 0) {
		return 0, fmt.Errorf("invalid time %q, want HH:MM", s)
	}
	return hh*60 + mm, nil
}
