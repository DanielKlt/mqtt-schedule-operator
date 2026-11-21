package plugschedule

import (
	"strings"
	"testing"
	"time"

	powerv1alpha1 "github.com/danielklt/mqtt-schedule-operator/api/power/v1alpha1"
)

var berlin, _ = time.LoadLocation("Europe/Berlin")

func at(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, berlin)
	if err != nil {
		panic(err)
	}
	return t
}

// Mon–Fri 08:00–18:00 on, Sat 10:00–12:00 on, otherwise off.
var workdays = powerv1alpha1.PlugScheduleSpec{
	Devices: []string{"office_room/plug/daniel"},
	Rules: []powerv1alpha1.PlugRule{
		{Days: []powerv1alpha1.Weekday{"Mon", "Tue", "Wed", "Thu", "Fri"}, From: "08:00", To: "18:00"},
		{Days: []powerv1alpha1.Weekday{"Sat"}, From: "10:00", To: "12:00"},
	},
}

func TestEvaluate(t *testing.T) {
	s, err := New(workdays)
	if err != nil {
		t.Fatal(err)
	}
	// 2026-11-16 is a Monday.
	for _, tc := range []struct {
		now, last, next  string
		state, nextState powerv1alpha1.PlugState
	}{
		{"2026-11-16 07:59", "2026-11-14 12:00", "2026-11-16 08:00", "OFF", "ON"},
		{"2026-11-16 08:00", "2026-11-16 08:00", "2026-11-16 18:00", "ON", "OFF"},
		{"2026-11-16 12:30", "2026-11-16 08:00", "2026-11-16 18:00", "ON", "OFF"},
		{"2026-11-20 18:00", "2026-11-20 18:00", "2026-11-21 10:00", "OFF", "ON"}, // Friday evening → Saturday
		{"2026-11-21 13:00", "2026-11-21 12:00", "2026-11-23 08:00", "OFF", "ON"}, // Saturday → Monday
	} {
		ev := s.Evaluate(at(tc.now))
		if ev.State != tc.state || !ev.LastTransition.Equal(at(tc.last)) || !ev.NextTransition.Equal(at(tc.next)) || ev.NextState != tc.nextState {
			t.Errorf("%s: got %s since %s, next %s at %s; want %s since %s, next %s at %s", tc.now,
				ev.State, ev.LastTransition.In(berlin), ev.NextState, ev.NextTransition.In(berlin),
				tc.state, tc.last, tc.nextState, tc.next)
		}
	}
}

func TestAdjacentRulesMerge(t *testing.T) {
	s, err := New(powerv1alpha1.PlugScheduleSpec{Rules: []powerv1alpha1.PlugRule{
		{Days: []powerv1alpha1.Weekday{"Mon"}, From: "08:00", To: "12:00"},
		{Days: []powerv1alpha1.Weekday{"Mon"}, From: "12:00", To: "24:00"},
		{Days: []powerv1alpha1.Weekday{"Tue"}, From: "00:00", To: "06:00"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	ev := s.Evaluate(at("2026-11-16 11:00"))
	if !ev.NextTransition.Equal(at("2026-11-17 06:00")) || ev.NextState != "OFF" {
		t.Errorf("next = %s %s, want OFF at Tue 06:00 (12:00 and midnight are no switches)", ev.NextState, ev.NextTransition.In(berlin))
	}
}

func TestDefaultOnWithOffRule(t *testing.T) {
	s, err := New(powerv1alpha1.PlugScheduleSpec{DefaultState: "ON", Rules: []powerv1alpha1.PlugRule{
		{Days: []powerv1alpha1.Weekday{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}, From: "01:00", To: "06:00", State: "OFF"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.StateAt(at("2026-11-16 03:00")); got != "OFF" {
		t.Errorf("night = %s", got)
	}
	if got := s.StateAt(at("2026-11-16 07:00")); got != "ON" {
		t.Errorf("day = %s", got)
	}
}

func TestNoRulesNeverSwitches(t *testing.T) {
	s, _ := New(powerv1alpha1.PlugScheduleSpec{})
	ev := s.Evaluate(at("2026-11-16 12:00"))
	if ev.State != "OFF" || !ev.NextTransition.IsZero() || !ev.LastTransition.IsZero() {
		t.Errorf("got %+v", ev)
	}
}

func TestSummerTime(t *testing.T) {
	// 2027-03-28: clocks go from 02:00 to 03:00 in Berlin. 08:00 is still 08:00 local time.
	s, _ := New(workdays)
	ev := s.Evaluate(at("2027-03-28 12:00")) // Sunday
	if want := at("2027-03-29 08:00"); !ev.NextTransition.Equal(want) {
		t.Errorf("next = %s, want %s", ev.NextTransition.In(berlin), want)
	}
	if _, off := ev.NextTransition.In(berlin).Zone(); off != 2*3600 {
		t.Errorf("next transition should be in CEST, offset %d", off)
	}
}

func TestInvalid(t *testing.T) {
	for want, spec := range map[string]powerv1alpha1.PlugScheduleSpec{
		"must be after": {Rules: []powerv1alpha1.PlugRule{{Days: []powerv1alpha1.Weekday{"Mon"}, From: "18:00", To: "08:00"}}},
		"overlap": {Rules: []powerv1alpha1.PlugRule{
			{Days: []powerv1alpha1.Weekday{"Mon"}, From: "08:00", To: "12:00"},
			{Days: []powerv1alpha1.Weekday{"Mon", "Tue"}, From: "11:00", To: "13:00"}}},
		"timeZone": {TimeZone: "Mars/Olympus"},
	} {
		if _, err := New(spec); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want error containing %q, got %v", want, err)
		}
	}
}
