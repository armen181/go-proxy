// Package peak knows when a provider's peak (expensive) hours are and which
// models they apply to. The default is DeepSeek's schedule from the OpenCode
// Go catalog: the price doubles Mon–Fri 01:00–04:00 and 06:00–10:00 UTC.
package peak

import (
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

const week = 7 * 24 * 60 // minutes

// WindowSpec is one configured window: days (mon…sun, or "*" for every day)
// and a UTC time range "HH:MM"–"HH:MM" (a range ending before it starts
// crosses midnight into the next day).
type WindowSpec struct {
	Days []string `json:"days"`
	From string   `json:"from"`
	To   string   `json:"to"`
}

// Schedule is a set of weekly windows plus the models they price.
type Schedule struct {
	spans  [][2]int // [start,end) minutes since Monday 00:00 UTC; end may pass week
	Specs  []WindowSpec
	Models []string // case-insensitive substrings; a model matching any is peak-priced
}

// DefaultModels are the model-name patterns peak pricing applies to.
var DefaultModels = []string{"deepseek"}

// DefaultWindows is DeepSeek's peak schedule (UTC).
var DefaultWindows = []WindowSpec{
	{Days: []string{"mon", "tue", "wed", "thu", "fri"}, From: "01:00", To: "04:00"},
	{Days: []string{"mon", "tue", "wed", "thu", "fri"}, From: "06:00", To: "10:00"},
}

// DeepSeek returns the default schedule.
func DeepSeek() Schedule {
	s, err := Parse(DefaultWindows, DefaultModels)
	if err != nil {
		panic(err) // the defaults are constants
	}
	return s
}

var dayIndex = map[string]int{"mon": 0, "tue": 1, "wed": 2, "thu": 3, "fri": 4, "sat": 5, "sun": 6}

// Parse validates window specs (nil/empty models → DefaultModels).
func Parse(specs []WindowSpec, models []string) (Schedule, error) {
	s := Schedule{Specs: specs, Models: models}
	if len(s.Models) == 0 {
		s.Models = DefaultModels
	}
	for _, w := range specs {
		from, err := hhmm(w.From)
		if err != nil {
			return Schedule{}, err
		}
		to, err := hhmm(w.To)
		if err != nil {
			return Schedule{}, err
		}
		if from == to {
			return Schedule{}, fmt.Errorf("peak window %s–%s is empty", w.From, w.To)
		}
		length := to - from
		if length < 0 {
			length += 24 * 60 // crosses midnight
		}
		if len(w.Days) == 0 {
			return Schedule{}, fmt.Errorf("peak window %s–%s has no days", w.From, w.To)
		}
		for _, d := range w.Days {
			d = strings.ToLower(strings.TrimSpace(d))
			if d == "*" {
				for i := 0; i < 7; i++ {
					start := i*24*60 + from
					s.spans = append(s.spans, [2]int{start, start + length})
				}
				continue
			}
			i, ok := dayIndex[d]
			if !ok {
				return Schedule{}, fmt.Errorf("peak window: unknown day %q (use mon…sun or *)", d)
			}
			start := i*24*60 + from
			s.spans = append(s.spans, [2]int{start, start + length})
		}
	}
	sort.Slice(s.spans, func(i, j int) bool { return s.spans[i][0] < s.spans[j][0] })
	return s, nil
}

func hhmm(v string) (int, error) {
	var h, m int
	if _, err := fmt.Sscanf(strings.TrimSpace(v), "%d:%d", &h, &m); err != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, fmt.Errorf("peak window: bad time %q (want HH:MM, UTC)", v)
	}
	return h*60 + m, nil
}

// Applies reports whether model is peak-priced under this schedule.
func (s Schedule) Applies(model string) bool {
	m := strings.ToLower(model)
	for _, p := range s.Models {
		if p != "" && strings.Contains(m, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

// minuteOfWeek returns minutes since Monday 00:00 UTC and that Monday.
func minuteOfWeek(t time.Time) (int, time.Time) {
	t = t.UTC()
	day := (int(t.Weekday()) + 6) % 7 // Monday = 0
	monday := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -day)
	return int(t.Sub(monday) / time.Minute), monday
}

// Active reports whether t is inside a window and, if so, when the (merged)
// peak period ends.
func (s Schedule) Active(t time.Time) (bool, time.Time) {
	m, monday := minuteOfWeek(t)
	end := -1
	for _, off := range []int{0, -week} { // -week: a window wrapping from last week
		for _, sp := range s.spans {
			a, b := sp[0]+off, sp[1]+off
			if m >= a && m < b && b > end {
				end = b
			}
		}
	}
	if end < 0 {
		return false, time.Time{}
	}
	// Merge windows that start exactly where this one ends.
	for changed := true; changed; {
		changed = false
		for _, off := range []int{0, week} {
			for _, sp := range s.spans {
				if a, b := sp[0]+off, sp[1]+off; a <= end && b > end {
					end, changed = b, true
				}
			}
		}
	}
	return true, monday.Add(time.Duration(end) * time.Minute)
}

// Next returns the next window to start strictly after t (the zero times
// when the schedule is empty).
func (s Schedule) Next(t time.Time) (time.Time, time.Time) {
	if len(s.spans) == 0 {
		return time.Time{}, time.Time{}
	}
	m, monday := minuteOfWeek(t)
	best := -1
	for _, off := range []int{0, week} {
		for _, sp := range s.spans {
			if a := sp[0] + off; a > m && (best < 0 || a < best) {
				best = a
			}
		}
	}
	start := monday.Add(time.Duration(best) * time.Minute)
	_, end := s.Active(start)
	return start, end
}

// FromSettings builds the schedule from settings.peakHours (nil or invalid →
// the DeepSeek default; an invalid override is logged).
func FromSettings(ph *config.PeakHoursSettings) Schedule {
	if ph == nil || len(ph.Windows) == 0 {
		if ph != nil && len(ph.Models) > 0 {
			s := DeepSeek()
			s.Models = ph.Models
			return s
		}
		return DeepSeek()
	}
	specs := make([]WindowSpec, 0, len(ph.Windows))
	for _, w := range ph.Windows {
		specs = append(specs, WindowSpec{Days: w.Days, From: w.From, To: w.To})
	}
	s, err := Parse(specs, ph.Models)
	if err != nil {
		log.Printf("peak: invalid settings.peakHours (%v); using the DeepSeek default", err)
		return DeepSeek()
	}
	return s
}
