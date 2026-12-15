package peak

import (
	"github.com/goproxy/goproxy-core/internal/config"
	"testing"
	"time"
)

func at(day time.Weekday, hh, mm int) time.Time {
	// 2026-12-14 is a Monday.
	base := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	return base.AddDate(0, 0, (int(day)+6)%7).Add(time.Duration(hh)*time.Hour + time.Duration(mm)*time.Minute)
}

func TestDeepSeekActive(t *testing.T) {
	s := DeepSeek()
	cases := []struct {
		t      time.Time
		active bool
		end    time.Time
	}{
		{at(time.Monday, 2, 0), true, at(time.Monday, 4, 0)},
		{at(time.Monday, 1, 0), true, at(time.Monday, 4, 0)}, // start inclusive
		{at(time.Monday, 4, 0), false, time.Time{}},          // end exclusive
		{at(time.Monday, 5, 0), false, time.Time{}},
		{at(time.Wednesday, 9, 59), true, at(time.Wednesday, 10, 0)},
		{at(time.Saturday, 7, 0), false, time.Time{}},
		{at(time.Sunday, 2, 0), false, time.Time{}},
	}
	for _, c := range cases {
		active, end := s.Active(c.t)
		if active != c.active || !end.Equal(c.end) {
			t.Errorf("%v: active=%v end=%v, want %v %v", c.t, active, end, c.active, c.end)
		}
	}
}

func TestNextWindow(t *testing.T) {
	s := DeepSeek()
	start, end := s.Next(at(time.Monday, 5, 0))
	if !start.Equal(at(time.Monday, 6, 0)) || !end.Equal(at(time.Monday, 10, 0)) {
		t.Fatalf("next after Mon 05:00 = %v-%v", start, end)
	}
	start, _ = s.Next(at(time.Friday, 11, 0))
	if !start.Equal(at(time.Monday, 1, 0).AddDate(0, 0, 7)) {
		t.Fatalf("next after Fri 11:00 = %v, want next Monday 01:00", start)
	}
	start, end = s.Next(at(time.Tuesday, 2, 0)) // during a window: the NEXT one
	if !start.Equal(at(time.Tuesday, 6, 0)) || !end.Equal(at(time.Tuesday, 10, 0)) {
		t.Fatalf("next during window = %v-%v", start, end)
	}
}

func TestMidnightCrossingWindow(t *testing.T) {
	s, err := Parse([]WindowSpec{{Days: []string{"sun"}, From: "22:00", To: "02:00"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a, end := s.Active(at(time.Monday, 1, 0)); !a || !end.Equal(at(time.Monday, 2, 0)) {
		t.Fatalf("Mon 01:00 (from Sun 22:00 window) active=%v end=%v", a, end)
	}
	if a, _ := s.Active(at(time.Sunday, 21, 0)); a {
		t.Fatal("Sun 21:00 must be off-peak")
	}
}

func TestParseRejectsBadInput(t *testing.T) {
	for _, w := range []WindowSpec{
		{Days: []string{"mon"}, From: "25:00", To: "02:00"},
		{Days: []string{"funday"}, From: "01:00", To: "02:00"},
		{Days: []string{"mon"}, From: "01:00", To: "01:00"},
		{Days: nil, From: "01:00", To: "02:00"},
	} {
		if _, err := Parse([]WindowSpec{w}, nil); err == nil {
			t.Errorf("%+v accepted", w)
		}
	}
}

func TestAppliesToModels(t *testing.T) {
	s := DeepSeek()
	for model, want := range map[string]bool{
		"deepseek-v4.1-flash": true, "deepseek/deepseek-v4-pro": true, "DeepSeek-V4": true,
		"glm-5.3": false, "kimi-k3": false,
	} {
		if got := s.Applies(model); got != want {
			t.Errorf("Applies(%q) = %v", model, got)
		}
	}
}

func TestFromSettings(t *testing.T) {
	if s := FromSettings(nil); len(s.Specs) != 2 || !s.Applies("deepseek-v4.1-flash") {
		t.Fatalf("nil settings must give the DeepSeek default: %+v", s.Specs)
	}
	s := FromSettings(&config.PeakHoursSettings{Windows: []config.PeakWindow{{Days: []string{"sat"}, From: "10:00", To: "11:00"}}, Models: []string{"kimi"}})
	if len(s.Specs) != 1 || !s.Applies("kimi-k3") || s.Applies("deepseek-v4") {
		t.Fatalf("custom: %+v", s)
	}
	bad := FromSettings(&config.PeakHoursSettings{Windows: []config.PeakWindow{{Days: []string{"x"}, From: "1", To: "2"}}})
	if len(bad.Specs) != 2 {
		t.Fatal("invalid settings must fall back to the default")
	}
}
