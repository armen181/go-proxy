package store

import (
	"testing"
	"time"
)

// A request the user stopped is no failure, in the list and in the hourly
// totals alike.
func TestStoppedRequestsAreNotFailures(t *testing.T) {
	now := time.Now()
	for status, want := range map[int]bool{0: true, 200: false, 302: false, 400: true, StatusClientLeft: false, 502: true} {
		rec := RequestRecord{Time: now, Status: status}
		if got := rec.Failed(); got != want {
			t.Errorf("status %d: failed = %v, want %v", status, got, want)
		}
		if _, val, ok := hourDelta(rec); !ok || (val.Failed == 1) != want {
			t.Errorf("status %d: hourly failed = %d, want %v", status, val.Failed, want)
		}
	}
}
