package reminders

import (
	"testing"
	"time"
)

var vienna, _ = time.LoadLocation("Europe/Vienna")

func at(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04", s, vienna)
	if err != nil {
		panic(err)
	}
	return t
}

func rule(t *testing.T, r Repeat) Repeat {
	t.Helper()
	if err := r.normalize(); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestNext(t *testing.T) {
	for _, tc := range []struct {
		name          string
		r             Repeat
		anchor, after string
		want          string
	}{
		{"anchor still ahead", Repeat{Unit: "day"}, "2026-12-07 09:00", "2026-12-06 20:00", "2026-12-07 09:00"},
		{"daily", Repeat{Unit: "day"}, "2026-12-07 09:00", "2026-12-07 09:00", "2026-12-08 09:00"},
		{"daily keeps wall clock over DST", Repeat{Unit: "day"}, "2026-03-27 09:00", "2026-03-28 10:00", "2026-03-29 09:00"},
		{"daily after a long outage", Repeat{Unit: "day"}, "2020-01-01 09:00", "2026-12-06 12:00", "2026-12-07 09:00"},
		{"every 3 days", Repeat{Unit: "day", Interval: 3}, "2026-12-01 08:00", "2026-12-04 08:00", "2026-12-07 08:00"},
		{"every 90 minutes", Repeat{Unit: "minute", Interval: 90}, "2026-12-06 10:00", "2026-12-06 12:59", "2026-12-06 13:00"},
		{"every 2 hours", Repeat{Unit: "hour", Interval: 2}, "2026-12-06 10:00", "2026-12-06 10:00", "2026-12-06 12:00"},
		{"weekly", Repeat{Unit: "week"}, "2026-12-07 09:00", "2026-12-07 09:00", "2026-12-14 09:00"},
		{"weekdays: friday to monday", Repeat{Unit: "week", Weekdays: []string{"mon", "tue", "wed", "thu", "fri"}}, "2026-12-07 07:30", "2026-12-11 07:30", "2026-12-14 07:30"},
		{"weekdays: same week", Repeat{Unit: "week", Weekdays: []string{"thu", "mon"}}, "2026-12-07 18:00", "2026-12-07 18:00", "2026-12-10 18:00"},
		{"anchor on an excluded day", Repeat{Unit: "week", Weekdays: []string{"wed"}}, "2026-12-07 18:00", "2026-12-07 17:00", "2026-12-09 18:00"},
		{"every other week on tue", Repeat{Unit: "week", Interval: 2, Weekdays: []string{"tue"}}, "2026-12-08 10:00", "2026-12-08 10:00", "2026-12-22 10:00"},
		{"every other week, long outage", Repeat{Unit: "week", Interval: 2, Weekdays: []string{"tue"}}, "2026-12-08 10:00", "2027-06-01 12:00", "2027-06-08 10:00"},
		{"monthly on the 31st clamps", Repeat{Unit: "month"}, "2027-01-31 09:00", "2027-01-31 09:00", "2027-02-28 09:00"},
		{"monthly returns to the 31st", Repeat{Unit: "month"}, "2027-01-31 09:00", "2027-02-28 09:00", "2027-03-31 09:00"},
		{"monthly years later", Repeat{Unit: "month"}, "2026-01-15 09:00", "2029-07-20 09:00", "2029-08-15 09:00"},
		{"yearly on feb 29", Repeat{Unit: "year"}, "2028-02-29 09:00", "2028-02-29 09:00", "2029-02-28 09:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := rule(t, tc.r)
			got := r.Next(at(tc.anchor), at(tc.after), vienna)
			if !got.Equal(at(tc.want)) {
				t.Fatalf("Next = %s, want %s", got.In(vienna).Format("Mon 2006-01-02 15:04"), tc.want)
			}
		})
	}
}

// Next must agree with walking occurrences one by one, whatever guess
// skips ahead to.
func TestNextMatchesBruteForce(t *testing.T) {
	rules := []Repeat{
		{Unit: "day"}, {Unit: "day", Interval: 5}, {Unit: "week"}, {Unit: "week", Interval: 3},
		{Unit: "week", Weekdays: []string{"sat", "sun"}}, {Unit: "week", Interval: 2, Weekdays: []string{"mon", "fri"}},
		{Unit: "month"}, {Unit: "month", Interval: 7}, {Unit: "year"}, {Unit: "hour", Interval: 5},
	}
	anchor := at("2026-01-31 09:30")
	for _, r := range rules {
		r := rule(t, r)
		t.Run(r.String(), func(t *testing.T) {
			// Brute force: the sequence of Next(prev) from the anchor.
			var seq []time.Time
			cur := anchor.Add(-time.Second)
			for range 400 {
				cur = r.Next(anchor, cur, vienna)
				seq = append(seq, cur)
			}
			for i := 1; i < len(seq); i++ {
				if !seq[i].After(seq[i-1]) {
					t.Fatalf("not increasing at %d: %s, %s", i, seq[i-1], seq[i])
				}
				// Any time between two occurrences maps to the later one.
				mid := seq[i-1].Add(seq[i].Sub(seq[i-1]) / 2)
				if got := r.Next(anchor, mid, vienna); !got.Equal(seq[i]) {
					t.Fatalf("Next(%s) = %s, want %s", mid, got, seq[i])
				}
			}
		})
	}
}

func TestNormalize(t *testing.T) {
	r := Repeat{Unit: "Weeks", Weekdays: []string{"Friday", "mon", "fri"}}
	if err := r.normalize(); err != nil {
		t.Fatal(err)
	}
	if r.Unit != "week" || r.Interval != 1 || len(r.Weekdays) != 2 || r.Weekdays[0] != "mon" {
		t.Fatalf("got %+v", r)
	}
	if got := r.String(); got != "every week on Mon, Fri" {
		t.Fatalf("String = %q", got)
	}
	for _, bad := range []Repeat{{Unit: "fortnight"}, {Unit: "minute", Interval: 1}, {Unit: "day", Weekdays: []string{"mon"}}, {Unit: "week", Weekdays: []string{"funday"}}} {
		if err := bad.normalize(); err == nil {
			t.Errorf("%+v: no error", bad)
		}
	}
}

func TestParseDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{
		"20m": 20 * time.Minute, "1h30m": 90 * time.Minute, "2d": 48 * time.Hour, "1w": 7 * 24 * time.Hour,
		"90 minutes": 90 * time.Minute, "2 days 3 hours": 51 * time.Hour, "1.5h": 90 * time.Minute, "45 min": 45 * time.Minute,
	} {
		got, err := parseDuration(in)
		if err != nil || got != want {
			t.Errorf("parseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "soon", "m20", "5 fortnights"} {
		if _, err := parseDuration(bad); err == nil {
			t.Errorf("parseDuration(%q): no error", bad)
		}
	}
}
