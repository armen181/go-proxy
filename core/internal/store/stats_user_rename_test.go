package store

import (
	"testing"
	"time"
)

// Item 8: after a user is renamed, the Users list keeps the NEWEST name by
// record time — regardless of the order the records are passed in.
func TestBuildStatsUserNameIsNewestByTime(t *testing.T) {
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	newer := RequestRecord{Time: base.Add(2 * time.Hour), UserID: "u1", UserName: "NewName"}
	older := RequestRecord{Time: base, UserID: "u1", UserName: "OldName"}

	// Newest record first in the slice: the old code kept the last one seen
	// in slice order ("OldName"), i.e. the oldest name.
	for _, recs := range [][]RequestRecord{{newer, older}, {older, newer}} {
		s := BuildStats(recs, base.Add(-time.Hour))
		if len(s.Users) != 1 {
			t.Fatalf("users = %+v, want one entry", s.Users)
		}
		if s.Users[0].UserName != "NewName" {
			t.Fatalf("user name = %q, want NewName (newest by record time)", s.Users[0].UserName)
		}
	}
}
