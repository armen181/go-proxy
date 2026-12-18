package admin

import (
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

var healthNow = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

// hrec is a request that finished healthNow minus ago.
func hrec(ago time.Duration, acct string, status int, out int, firstMS, latMS int64) store.RequestRecord {
	return store.RequestRecord{
		Time:         healthNow.Add(-ago),
		AccountID:    acct,
		Status:       status,
		Tokens:       store.Tokens{Output: out},
		FirstTokenMS: firstMS,
		LatencyMS:    latMS,
	}
}

func TestComputeHealthEmpty(t *testing.T) {
	h := ComputeHealth(nil, "", healthNow)
	want := HealthView{Level: healthNone}
	if h != want {
		t.Fatalf("empty: got %+v want %+v", h, want)
	}
}

func TestComputeHealthAllOK(t *testing.T) {
	recs := []store.RequestRecord{
		hrec(time.Minute, "a", 200, 100, 1000, 3000),   // 100 tok over 2 s = 50 tok/s
		hrec(2*time.Minute, "a", 200, 300, 3000, 6000), // 300 tok over 3 s = 100 tok/s
	}
	h := ComputeHealth(recs, "a", healthNow)
	if h.Requests != 2 || h.Failed != 0 || h.Level != healthGreen {
		t.Fatalf("all ok: %+v", h)
	}
	if h.SpeedSamples != 2 || h.SpeedTPS != 75 {
		t.Fatalf("speed: samples=%d tps=%d want 2, 75", h.SpeedSamples, h.SpeedTPS)
	}
	if h.FirstTokenSamples != 2 || h.FirstTokenMS != 2000 {
		t.Fatalf("first token: samples=%d ms=%d want 2, 2000", h.FirstTokenSamples, h.FirstTokenMS)
	}
}

func TestComputeHealthMixed(t *testing.T) {
	recs := []store.RequestRecord{
		hrec(time.Minute, "a", 200, 100, 1000, 3000),
		hrec(time.Minute, "a", 200, 100, 1000, 3000),
		hrec(time.Minute, "a", 200, 100, 1000, 3000),
		hrec(time.Minute, "a", 200, 100, 1000, 3000),
		hrec(time.Minute, "a", 500, 0, 0, 900), // failed, no speed
	}
	h := ComputeHealth(recs, "a", healthNow)
	if h.Requests != 5 || h.Failed != 1 {
		t.Fatalf("mixed counts: %+v", h)
	}
	// 1 failure of 5 is exactly 20 %: amber.
	if h.Level != healthAmber {
		t.Fatalf("mixed level: got %s want amber", h.Level)
	}
	if h.SpeedSamples != 4 || h.SpeedTPS != 50 {
		t.Fatalf("mixed speed: %+v", h)
	}
}

func TestComputeHealthAllFailed(t *testing.T) {
	recs := []store.RequestRecord{
		hrec(time.Minute, "a", 502, 0, 0, 100),
		hrec(time.Minute, "a", 0, 0, 0, 50),
	}
	h := ComputeHealth(recs, "a", healthNow)
	if h.Failed != 2 || h.Level != healthRed || h.SpeedSamples != 0 || h.SpeedTPS != 0 {
		t.Fatalf("all failed: %+v", h)
	}
}

func TestComputeHealthLevelThresholds(t *testing.T) {
	// 2 of 4 failed is exactly 50 %: amber, not red.
	half := []store.RequestRecord{
		hrec(time.Minute, "a", 200, 0, 500, 600),
		hrec(time.Minute, "a", 200, 0, 500, 600),
		hrec(time.Minute, "a", 429, 0, 0, 100),
		hrec(time.Minute, "a", 429, 0, 0, 100),
	}
	if h := ComputeHealth(half, "a", healthNow); h.Level != healthAmber {
		t.Fatalf("50%% failed: got %s want amber", h.Level)
	}
	// Slow first token alone makes it amber.
	slow := []store.RequestRecord{hrec(time.Minute, "a", 200, 0, 30000, 31000)}
	if h := ComputeHealth(slow, "a", healthNow); h.Level != healthAmber || h.FirstTokenMS != 30000 {
		t.Fatalf("slow first token: %+v", h)
	}
	// Just under 30 s stays green.
	fast := []store.RequestRecord{hrec(time.Minute, "a", 200, 0, 29999, 30000)}
	if h := ComputeHealth(fast, "a", healthNow); h.Level != healthGreen {
		t.Fatalf("29.999 s first token: got %s want green", h.Level)
	}
	// Cancelled requests only: nothing went through, so amber.
	cancelled := []store.RequestRecord{hrec(time.Minute, "a", 499, 0, 0, 100)}
	if h := ComputeHealth(cancelled, "a", healthNow); h.Failed != 0 || h.Level != healthAmber {
		t.Fatalf("cancelled only: %+v", h)
	}
}

func TestComputeHealthWindowAndAccount(t *testing.T) {
	recs := []store.RequestRecord{
		hrec(4*time.Minute+59*time.Second, "a", 200, 0, 500, 600), // inside
		hrec(5*time.Minute+time.Second, "a", 500, 0, 0, 100),      // outside
		hrec(time.Minute, "b", 500, 0, 0, 100),                    // other account
		hrec(time.Minute, "", 200, 0, 500, 600),                   // no account
	}
	h := ComputeHealth(recs, "a", healthNow)
	if h.Requests != 1 || h.Failed != 0 {
		t.Fatalf("account a: %+v", h)
	}
	all := ComputeHealth(recs, "", healthNow)
	if all.Requests != 3 || all.Failed != 1 {
		t.Fatalf("total: %+v", all)
	}
}

func TestComputeHealthRounding(t *testing.T) {
	// 3 tok over 0.7 s (4.2857 tok/s) and 2 tok over 0.9 s (2.2222 tok/s)
	// average to 3.254 → 3.
	recs := []store.RequestRecord{
		hrec(time.Minute, "a", 200, 3, 100, 800),
		hrec(time.Minute, "a", 200, 2, 100, 1000),
	}
	h := ComputeHealth(recs, "a", healthNow)
	if h.SpeedTPS != 3 {
		t.Fatalf("speed rounding: got %d want 3", h.SpeedTPS)
	}
	// First tokens 1001 and 1002 average to 1001.5 → 1002 (half rounds up).
	recs = []store.RequestRecord{
		hrec(time.Minute, "a", 200, 0, 1001, 1500),
		hrec(time.Minute, "a", 200, 0, 1002, 1500),
	}
	if h = ComputeHealth(recs, "a", healthNow); h.FirstTokenMS != 1002 {
		t.Fatalf("first token rounding: got %d want 1002", h.FirstTokenMS)
	}
}

func TestRequestSpeedRules(t *testing.T) {
	cases := []struct {
		name string
		rec  store.RequestRecord
		ok   bool
	}{
		{"fast enough", hrec(0, "a", 200, 50, 100, 1100), true},
		{"gen 199 ms", hrec(0, "a", 200, 50, 100, 299), false},
		{"gen 200 ms", hrec(0, "a", 200, 50, 100, 300), true},
		{"no output", hrec(0, "a", 200, 0, 100, 1100), false},
		{"failed", hrec(0, "a", 500, 50, 100, 1100), false},
		{"no first token", hrec(0, "a", 200, 50, 0, 1100), false},
	}
	for _, c := range cases {
		if _, ok := requestSpeed(c.rec); ok != c.ok {
			t.Errorf("%s: ok=%v want %v", c.name, ok, c.ok)
		}
	}
}

// Time held for a peak pause or a wait for quota is not counted as the
// provider's first-token time.
func TestComputeHealthLeavesOutWaiting(t *testing.T) {
	now := time.Now()
	recs := []store.RequestRecord{{Time: now.Add(-time.Minute), Status: 200, LatencyMS: 3_602_000, FirstTokenMS: 3_601_000, PausedMS: 3_600_000,
		Tokens: store.Tokens{Output: 100}}}
	h := ComputeHealth(recs, "", now)
	if h.FirstTokenMS != 1000 || h.Level != healthGreen {
		t.Fatalf("first token %d ms, level %s; want 1000 ms and green", h.FirstTokenMS, h.Level)
	}
}
