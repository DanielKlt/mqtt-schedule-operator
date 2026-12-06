// Package schedule converts HeatingSchedule rules into the weekly schedule format
// of the SONOFF TRVZB as exposed by zigbee2mqtt: one string per weekday made of
// "HH:MM/temperature" transitions, e.g. "00:00/17 06:30/21 08:00/17".
package schedule

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	heatingv1alpha1 "github.com/danielklt/mqtt-schedule-operator/api/heating/v1alpha1"
)

// MaxTransitions is the number of transitions per day a TRVZB accepts.
const MaxTransitions = 6

const minutesPerDay = 24 * 60

// Week maps a zigbee2mqtt weekday name ("monday") to that day's schedule string.
type Week map[string]string

// Days lists the zigbee2mqtt weekday names in order, keyed by the CRD weekday.
var Days = []struct {
	Short heatingv1alpha1.Weekday
	Long  string
}{
	{"Mon", "monday"},
	{"Tue", "tuesday"},
	{"Wed", "wednesday"},
	{"Thu", "thursday"},
	{"Fri", "friday"},
	{"Sat", "saturday"},
	{"Sun", "sunday"},
}

// Transition is the temperature that applies from Minute (since midnight) onwards.
type Transition struct {
	Minute      int
	Temperature float64
}

type window struct {
	from, to int
	temp     float64
	index    int
}

// Build computes the TRV schedule for every weekday from the spec.
func Build(spec heatingv1alpha1.HeatingScheduleSpec) (Week, error) {
	if err := validTemperature(spec.DefaultTemperature); err != nil {
		return nil, fmt.Errorf("defaultTemperature: %w", err)
	}

	perDay := map[heatingv1alpha1.Weekday][]window{}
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
		if err := validTemperature(r.Temperature); err != nil {
			return nil, fmt.Errorf("rules[%d].temperature: %w", i, err)
		}
		for _, d := range r.Days {
			perDay[d] = append(perDay[d], window{from: from, to: to, temp: r.Temperature, index: i})
		}
	}

	week := Week{}
	for _, d := range Days {
		ts, err := day(spec.DefaultTemperature, perDay[d.Short])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", d.Short, err)
		}
		week[d.Long] = Format(ts)
	}
	return week, nil
}

func day(def float64, windows []window) ([]Transition, error) {
	slices.SortFunc(windows, func(a, b window) int { return a.from - b.from })
	for i := 1; i < len(windows); i++ {
		if windows[i].from < windows[i-1].to {
			return nil, fmt.Errorf("rules[%d] and rules[%d] overlap", windows[i-1].index, windows[i].index)
		}
	}

	ts := []Transition{{Minute: 0, Temperature: def}}
	add := func(t Transition) {
		last := &ts[len(ts)-1]
		switch {
		case last.Minute == t.Minute:
			last.Temperature = t.Temperature
		case last.Temperature != t.Temperature:
			ts = append(ts, t)
		}
	}
	for _, w := range windows {
		add(Transition{Minute: w.from, Temperature: w.temp})
		if w.to < minutesPerDay {
			add(Transition{Minute: w.to, Temperature: def})
		}
	}
	// A transition at the same minute may have made two neighbours equal; collapse them.
	merged := ts[:1]
	for _, t := range ts[1:] {
		if t.Temperature != merged[len(merged)-1].Temperature {
			merged = append(merged, t)
		}
	}

	if len(merged) > MaxTransitions {
		return nil, fmt.Errorf("needs %d temperature changes, the TRV supports at most %d per day", len(merged), MaxTransitions)
	}
	return merged, nil
}

// Format renders transitions in zigbee2mqtt's "HH:MM/temp HH:MM/temp" format.
func Format(ts []Transition) string {
	parts := make([]string, len(ts))
	for i, t := range ts {
		parts[i] = fmt.Sprintf("%02d:%02d/%s", t.Minute/60, t.Minute%60, strconv.FormatFloat(t.Temperature, 'f', -1, 64))
	}
	return strings.Join(parts, " ")
}

// Parse reads a schedule string as reported by zigbee2mqtt.
func Parse(s string) ([]Transition, error) {
	fields := strings.Fields(s)
	ts := make([]Transition, 0, len(fields))
	for _, f := range fields {
		clock, temp, ok := strings.Cut(f, "/")
		if !ok {
			return nil, fmt.Errorf("invalid transition %q", f)
		}
		m, err := parseClock(clock)
		if err != nil {
			return nil, err
		}
		t, err := strconv.ParseFloat(temp, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid temperature in %q: %w", f, err)
		}
		ts = append(ts, Transition{Minute: m, Temperature: t})
	}
	return ts, nil
}

// Equal reports whether two schedule strings describe the same transitions,
// ignoring formatting differences such as "21" vs "21.0" and repeated transitions: the TRVZB
// always reports 6 transitions and pads shorter schedules by repeating the last one
// ("… 21:00/12 21:00/12").
func Equal(a, b string) bool {
	ta, errA := Parse(a)
	tb, errB := Parse(b)
	if errA != nil || errB != nil {
		return false
	}
	ta, tb = dedup(ta), dedup(tb)
	if len(ta) != len(tb) {
		return false
	}
	for i := range ta {
		if ta[i].Minute != tb[i].Minute || math.Abs(ta[i].Temperature-tb[i].Temperature) > 0.01 {
			return false
		}
	}
	return true
}

// dedup drops transitions that repeat the previous one exactly.
func dedup(ts []Transition) []Transition {
	return slices.CompactFunc(ts, func(x, y Transition) bool {
		return x.Minute == y.Minute && math.Abs(x.Temperature-y.Temperature) <= 0.01
	})
}

// WeekEqual reports whether the observed schedule contains every desired day with equal transitions.
func WeekEqual(desired, observed Week) bool {
	for day, want := range desired {
		got, ok := observed[day]
		if !ok || !Equal(want, got) {
			return false
		}
	}
	return true
}

// NextChange returns the first time after t at which the weekly schedule switches to a
// different temperature, with the schedule's clock times read in loc. A schedule that never
// changes yields the next midnight.
func NextChange(w Week, t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	y, m, d := t.Date()
	cur := math.NaN() // temperature in effect at t, known once a transition at or before t is seen
	// Start a day early so the temperature in effect at t is known before t's day begins.
	for offset := -1; offset <= 7; offset++ {
		date := time.Date(y, m, d+offset, 0, 0, 0, 0, loc)
		ts, err := Parse(w[Days[(int(date.Weekday())+6)%7].Long])
		if err != nil {
			continue
		}
		for _, tr := range ts {
			at := time.Date(y, m, d+offset, tr.Minute/60, tr.Minute%60, 0, 0, loc)
			if at.After(t) && !math.IsNaN(cur) && math.Abs(tr.Temperature-cur) > 0.01 {
				return at
			}
			cur = tr.Temperature
		}
	}
	return time.Date(y, m, d+1, 0, 0, 0, 0, loc)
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

func validTemperature(t float64) error {
	if t < 4 || t > 35 {
		return fmt.Errorf("%v °C is outside 4–35 °C", t)
	}
	if math.Mod(t*2, 1) != 0 {
		return fmt.Errorf("%v °C is not a multiple of 0.5", t)
	}
	return nil
}
