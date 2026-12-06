package reminders

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Repeat is a recurrence rule. Occurrences are counted from an anchor
// (the first due time) in the household timezone, so "every day at 09:00"
// stays at 09:00 across DST changes and "monthly on the 31st" falls on
// the last day of shorter months.
type Repeat struct {
	Unit     string   `json:"unit"`               // minute | hour | day | week | month | year
	Interval int      `json:"interval,omitempty"` // every N units; 0 means 1
	Weekdays []string `json:"weekdays,omitempty"` // unit week only: mon … sun
}

var units = []string{"minute", "hour", "day", "week", "month", "year"}

var weekdayNames = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// minRepeat is the shortest interval allowed, so a confused model can't
// make the bot spam a chat.
const minRepeat = 5 * time.Minute

// normalize validates r and puts it in canonical form.
func (r *Repeat) normalize() error {
	r.Unit = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(r.Unit)), "s")
	if !slices.Contains(units, r.Unit) {
		return fmt.Errorf("repeat.unit must be one of %s", strings.Join(units, ", "))
	}
	if r.Interval == 0 {
		r.Interval = 1
	}
	if r.Interval < 1 || r.Interval > 1000 {
		return fmt.Errorf("repeat.interval must be 1..1000")
	}
	if r.Unit == "minute" && r.Interval < int(minRepeat/time.Minute) {
		return fmt.Errorf("repeating more often than every %d minutes isn't allowed", int(minRepeat/time.Minute))
	}
	if len(r.Weekdays) > 0 && r.Unit != "week" {
		return fmt.Errorf("repeat.weekdays needs unit \"week\"")
	}
	var days []string
	for _, d := range r.Weekdays {
		d = strings.ToLower(strings.TrimSpace(d))
		if len(d) > 3 {
			d = d[:3]
		}
		if !slices.Contains(weekdayNames, d) {
			return fmt.Errorf("repeat.weekdays: unknown day %q (use mon … sun)", d)
		}
		if !slices.Contains(days, d) {
			days = append(days, d)
		}
	}
	// Monday-first order, for display and iteration.
	slices.SortFunc(days, func(a, b string) int { return mondayIndex(a) - mondayIndex(b) })
	r.Weekdays = days
	return nil
}

func mondayIndex(day string) int { return (slices.Index(weekdayNames, day) + 6) % 7 }

// String describes the rule for people: "every 2 weeks on Mon, Thu".
func (r Repeat) String() string {
	var s string
	switch {
	case r.Interval == 1 && r.Unit == "day":
		s = "every day"
	case r.Interval == 1:
		s = "every " + r.Unit
	default:
		s = fmt.Sprintf("every %d %ss", r.Interval, r.Unit)
	}
	if len(r.Weekdays) > 0 {
		names := make([]string, len(r.Weekdays))
		for i, d := range r.Weekdays {
			names[i] = strings.ToUpper(d[:1]) + d[1:]
		}
		s += " on " + strings.Join(names, ", ")
	}
	return s
}

func (r *Repeat) marshal() string {
	if r == nil {
		return ""
	}
	b, _ := json.Marshal(r)
	return string(b)
}

func parseRepeat(s string) (*Repeat, error) {
	if s == "" {
		return nil, nil
	}
	var r Repeat
	if err := json.Unmarshal([]byte(s), &r); err != nil {
		return nil, err
	}
	return &r, r.normalize()
}

// Next returns the first occurrence strictly after `after`. The anchor is
// itself an occurrence (unless weekdays exclude its day).
func (r Repeat) Next(anchor, after time.Time, loc *time.Location) time.Time {
	a := anchor.In(loc)
	if a.After(after) && (len(r.Weekdays) == 0 || slices.Contains(r.Weekdays, weekdayNames[a.Weekday()])) {
		return a
	}
	n := r.Interval
	switch r.Unit {
	case "minute", "hour":
		d := time.Duration(n) * time.Minute
		if r.Unit == "hour" {
			d = time.Duration(n) * time.Hour
		}
		k := int64(after.Sub(a)/d) + 1
		if k < 1 {
			k = 1
		}
		return a.Add(time.Duration(k) * d)
	case "day":
		return step(after, guess(a, after, time.Duration(n)*24*time.Hour+time.Hour), func(k int) time.Time {
			return time.Date(a.Year(), a.Month(), a.Day()+k*n, a.Hour(), a.Minute(), a.Second(), 0, loc)
		})
	case "week":
		if len(r.Weekdays) == 0 {
			return step(after, guess(a, after, time.Duration(n)*7*24*time.Hour+time.Hour), func(k int) time.Time {
				return time.Date(a.Year(), a.Month(), a.Day()+7*k*n, a.Hour(), a.Minute(), a.Second(), 0, loc)
			})
		}
		// Weeks start on Monday; every n-th week from the anchor's week.
		monday := a.Day() - mondayIndex(weekdayNames[a.Weekday()])
		for k := guess(a, after, time.Duration(n)*7*24*time.Hour+time.Hour); ; k++ {
			for _, d := range r.Weekdays {
				t := time.Date(a.Year(), a.Month(), monday+7*k*n+mondayIndex(d), a.Hour(), a.Minute(), a.Second(), 0, loc)
				if !t.Before(a) && t.After(after) {
					return t
				}
			}
		}
	case "month", "year":
		months := n
		if r.Unit == "year" {
			months = 12 * n
		}
		return step(after, guess(a, after, time.Duration(months)*31*24*time.Hour+time.Hour), func(k int) time.Time {
			return addMonthsClamped(a, k*months, loc)
		})
	}
	panic("reminders: unknown unit " + r.Unit)
}

// guess is an occurrence index whose occurrence is not after `after`, so
// Next can start there instead of walking years of daily occurrences one
// by one. maxPeriod must be at least the longest real gap between
// occurrence k and k+1 (DST adds an hour, months have up to 31 days).
func guess(a, after time.Time, maxPeriod time.Duration) int {
	if !after.After(a) {
		return 0
	}
	return max(int(after.Sub(a)/maxPeriod)-1, 0)
}

// step returns the first occ(k), k ≥ from, that is after `after`.
func step(after time.Time, from int, occ func(int) time.Time) time.Time {
	for k := from; ; k++ {
		if t := occ(k); t.After(after) {
			return t
		}
	}
}

// addMonthsClamped adds months, keeping the anchor's day of month where
// it exists and using the month's last day where it doesn't.
func addMonthsClamped(a time.Time, months int, loc *time.Location) time.Time {
	first := time.Date(a.Year(), a.Month()+time.Month(months), 1, 0, 0, 0, 0, loc)
	last := first.AddDate(0, 1, -1).Day()
	return time.Date(first.Year(), first.Month(), min(a.Day(), last), a.Hour(), a.Minute(), a.Second(), 0, loc)
}
