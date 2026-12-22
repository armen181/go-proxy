package store

import (
	"fmt"
	"testing"
	"time"
)

func TestRecentRingServesNewestWithoutLogRead(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i := 1; i <= 5; i++ {
		if err := s.RecordRequest(RequestRecord{ID: fmt.Sprintf("r%d", i), Time: time.Now(), Status: 200}); err != nil {
			t.Fatal(err)
		}
	}
	recs, err := s.Recent(3)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 || recs[0].ID != "r5" || recs[1].ID != "r4" || recs[2].ID != "r3" {
		t.Fatalf("recent = %+v, want r5,r4,r3", recs)
	}
	// The ring is independent of the log handle: closing it does not break
	// /api/state's recent reads.
	_ = s.Log.Close()
	recs, err = s.Recent(2)
	if err != nil || len(recs) != 2 || recs[0].ID != "r5" {
		t.Fatalf("recent after log close = %+v, %v", recs, err)
	}
}

func TestRecentRingIsBounded(t *testing.T) {
	s := &Store{}
	for i := 0; i < recentRingMax+100; i++ {
		s.pushRecent(RequestRecord{ID: fmt.Sprintf("r%d", i)})
	}
	s.recentMu.RLock()
	n := len(s.recent)
	first := s.recent[0].ID
	s.recentMu.RUnlock()
	if n != recentRingMax || first != fmt.Sprintf("r%d", recentRingMax+99) {
		t.Fatalf("ring len = %d first = %s", n, first)
	}
}
