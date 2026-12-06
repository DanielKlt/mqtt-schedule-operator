package schedule

import (
	"strings"
	"testing"
	"time"

	heatingv1alpha1 "github.com/danielklt/mqtt-schedule-operator/api/heating/v1alpha1"
)

var weekdays = []heatingv1alpha1.Weekday{"Mon", "Tue", "Wed", "Thu", "Fri"}

func TestBuild(t *testing.T) {
	tests := []struct {
		name    string
		spec    heatingv1alpha1.HeatingScheduleSpec
		want    map[string]string // only the days checked
		wantErr string
	}{
		{
			name: "default only",
			spec: heatingv1alpha1.HeatingScheduleSpec{DefaultTemperature: 17},
			want: map[string]string{"monday": "00:00/17", "sunday": "00:00/17"},
		},
		{
			name: "weekday morning and evening, weekend day",
			spec: heatingv1alpha1.HeatingScheduleSpec{
				DefaultTemperature: 17,
				Rules: []heatingv1alpha1.HeatingRule{
					{Days: weekdays, From: "17:00", To: "22:00", Temperature: 21.5},
					{Days: weekdays, From: "06:30", To: "08:00", Temperature: 21},
					{Days: []heatingv1alpha1.Weekday{"Sat", "Sun"}, From: "08:00", To: "23:00", Temperature: 21},
				},
			},
			want: map[string]string{
				"monday":   "00:00/17 06:30/21 08:00/17 17:00/21.5 22:00/17",
				"friday":   "00:00/17 06:30/21 08:00/17 17:00/21.5 22:00/17",
				"saturday": "00:00/17 08:00/21 23:00/17",
			},
		},
		{
			name: "rule from midnight and until end of day",
			spec: heatingv1alpha1.HeatingScheduleSpec{
				DefaultTemperature: 17,
				Rules: []heatingv1alpha1.HeatingRule{
					{Days: []heatingv1alpha1.Weekday{"Mon"}, From: "00:00", To: "06:00", Temperature: 19},
					{Days: []heatingv1alpha1.Weekday{"Mon"}, From: "20:00", To: "24:00", Temperature: 20},
				},
			},
			want: map[string]string{"monday": "00:00/19 06:00/17 20:00/20"},
		},
		{
			name: "adjacent rules and rules equal to default collapse",
			spec: heatingv1alpha1.HeatingScheduleSpec{
				DefaultTemperature: 17,
				Rules: []heatingv1alpha1.HeatingRule{
					{Days: []heatingv1alpha1.Weekday{"Mon"}, From: "06:00", To: "08:00", Temperature: 21},
					{Days: []heatingv1alpha1.Weekday{"Mon"}, From: "08:00", To: "10:00", Temperature: 21},
					{Days: []heatingv1alpha1.Weekday{"Mon"}, From: "12:00", To: "13:00", Temperature: 17},
				},
			},
			want: map[string]string{"monday": "00:00/17 06:00/21 10:00/17"},
		},
		{
			name: "overlapping rules",
			spec: heatingv1alpha1.HeatingScheduleSpec{
				DefaultTemperature: 17,
				Rules: []heatingv1alpha1.HeatingRule{
					{Days: []heatingv1alpha1.Weekday{"Mon"}, From: "06:00", To: "09:00", Temperature: 21},
					{Days: []heatingv1alpha1.Weekday{"Mon"}, From: "08:00", To: "10:00", Temperature: 20},
				},
			},
			wantErr: "overlap",
		},
		{
			name: "too many transitions",
			spec: heatingv1alpha1.HeatingScheduleSpec{
				DefaultTemperature: 17,
				Rules: []heatingv1alpha1.HeatingRule{
					{Days: []heatingv1alpha1.Weekday{"Tue"}, From: "01:00", To: "02:00", Temperature: 20},
					{Days: []heatingv1alpha1.Weekday{"Tue"}, From: "03:00", To: "04:00", Temperature: 20},
					{Days: []heatingv1alpha1.Weekday{"Tue"}, From: "05:00", To: "06:00", Temperature: 20},
				},
			},
			wantErr: "at most 6",
		},
		{
			name: "to before from",
			spec: heatingv1alpha1.HeatingScheduleSpec{
				DefaultTemperature: 17,
				Rules: []heatingv1alpha1.HeatingRule{
					{Days: []heatingv1alpha1.Weekday{"Mon"}, From: "22:00", To: "06:00", Temperature: 20},
				},
			},
			wantErr: "must be after",
		},
		{
			name:    "temperature step",
			spec:    heatingv1alpha1.HeatingScheduleSpec{DefaultTemperature: 17.3},
			wantErr: "multiple of 0.5",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Build(tt.spec)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(got) != 7 {
				t.Fatalf("want 7 days, got %d", len(got))
			}
			for day, want := range tt.want {
				if got[day] != want {
					t.Errorf("%s: want %q, got %q", day, want, got[day])
				}
			}
		})
	}
}

func TestEqual(t *testing.T) {
	if !Equal("00:00/17 06:30/21.5", "00:00/17.0 06:30/21.50") {
		t.Error("formatting differences should compare equal")
	}
	if Equal("00:00/17 06:30/21", "00:00/17 06:30/21.5") {
		t.Error("different temperatures should not compare equal")
	}
	// Real TRVZB report: padded to 6 transitions by repeating the last one.
	if !Equal("00:00/12 05:30/24 09:00/21 18:30/23 21:00/12", "00:00/12 05:30/24 09:00/21 18:30/23 21:00/12 21:00/12") {
		t.Error("TRV padding (repeated last transition) should compare equal")
	}
	if !Equal("00:00/12 09:00/24 20:00/12", "00:00/12 09:00/24 20:00/12 20:00/12 20:00/12 20:00/12") {
		t.Error("padding with several repeats should compare equal")
	}
	if Equal("00:00/12 09:00/24 20:00/12", "00:00/12 09:00/24 20:00/12 20:00/14") {
		t.Error("a different temperature at the same time is no padding")
	}
	if Equal("00:00/17", "garbage") {
		t.Error("unparsable schedules should not compare equal")
	}
	desired := Week{"monday": "00:00/17"}
	if WeekEqual(desired, Week{}) {
		t.Error("missing day should not compare equal")
	}
	if !WeekEqual(desired, Week{"monday": "00:00/17.0", "tuesday": "x"}) {
		t.Error("extra observed days should be ignored")
	}
}

func TestNextChange(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	week := Week{}
	for _, d := range Days {
		week[d.Long] = "00:00/17"
	}
	week["monday"] = "00:00/17 06:30/21 08:00/17"
	week["tuesday"] = "00:00/17 06:30/21 08:00/17"

	at := func(day, hh, mm int) time.Time { return time.Date(2026, 12, day, hh, mm, 0, 0, berlin) } // Dec 7 = Monday
	tests := []struct {
		name string
		week Week
		t    time.Time
		want time.Time
	}{
		{"before the morning window", week, at(7, 5, 0), at(7, 6, 30)},
		{"inside the morning window", week, at(7, 7, 0), at(7, 8, 0)},
		{"exactly at a transition", week, at(7, 6, 30), at(7, 8, 0)},
		{"skips midnight without a change", week, at(7, 9, 0), at(8, 6, 30)},
		{"over the weekend", week, at(9, 9, 0), at(14, 6, 30)},
		{"from another zone", week, at(7, 5, 0).UTC(), at(7, 6, 30)},
		{"constant schedule falls back to midnight", Week{"monday": "00:00/18"}, at(7, 9, 0), at(8, 0, 0)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NextChange(tt.week, tt.t, berlin); !got.Equal(tt.want) {
				t.Errorf("NextChange() = %v, want %v", got, tt.want)
			}
		})
	}
}
