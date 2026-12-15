package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestMonthlySpendSurvivesRingTrim: the ledger keeps the full sum even when
// the request-log ring would have dropped the records.
func TestMonthlySpendSurvivesRingTrim(t *testing.T) {
	l := NewUsageLedger()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var want float64
	for i := 0; i < 20000; i++ {
		cost := 0.001 * float64(i%7+1)
		want += cost
		l.Add(RequestRecord{
			Time:          now.Add(-time.Duration(i) * time.Second),
			UserID:        "u1",
			AccountID:     "a1",
			Model:         "m",
			EstimatedCost: cost,
			Tokens:        Tokens{Input: 10, Output: 5},
		})
	}
	got := l.MonthSpend("u1", now)
	if diff := got - want; diff > 1e-6 || diff < -1e-6 {
		t.Fatalf("MonthSpend = %v, want %v", got, want)
	}
	if other := l.MonthSpend("u2", now); other != 0 {
		t.Fatalf("other user spend = %v, want 0", other)
	}
}

// TestMonthlySpendNonUTCBoundary: months are UTC. A host in UTC+4 records a
// 01:00 Dec 1 local request, which is 21:00 Nov 30 UTC, so it belongs to
// November. Review Focus #5.
func TestMonthlySpendNonUTCBoundary(t *testing.T) {
	prev := time.Local
	time.Local = time.FixedZone("Asia/Yerevan", 4*3600)
	t.Cleanup(func() { time.Local = prev })

	l := NewUsageLedger()
	rec := time.Date(2026, 12, 1, 1, 0, 0, 0, time.Local) // Nov 30 21:00Z
	l.Add(RequestRecord{Time: rec, UserID: "u1", EstimatedCost: 7})

	// 02:00 Dec 1 local is still Nov 30 UTC: the November spend includes it.
	novNow := time.Date(2026, 12, 1, 2, 0, 0, 0, time.Local)
	if got := l.MonthSpend("u1", novNow); got != 7 {
		t.Fatalf("UTC Nov 30 MonthSpend = %v, want 7", got)
	}
	// 05:00 Dec 1 local is Dec 1 UTC: the December spend excludes it.
	decNow := time.Date(2026, 12, 1, 5, 0, 0, 0, time.Local)
	if got := l.MonthSpend("u1", decNow); got != 0 {
		t.Fatalf("UTC Dec 1 MonthSpend = %v, want 0", got)
	}
}

// TestLedgerPersistsAcrossReopen: Flush writes the file atomically; a reopened
// ledger reports the same totals.
func TestLedgerPersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage-ledger.json")
	now := time.Now().UTC()
	l, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	l.Add(RequestRecord{Time: now, UserID: "u1", AccountID: "a1", Model: "m", EstimatedCost: 2.5, Tokens: Tokens{Input: 3, Output: 4, Cached: 9, CacheWrite: 1}})
	if err := l.Flush(); err != nil {
		t.Fatal(err)
	}
	re, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := re.MonthSpend("u1", now); got != 2.5 {
		t.Fatalf("reopened MonthSpend = %v, want 2.5", got)
	}
	tot := re.Range(now, now, nil)
	if tot.Requests != 1 || tot.Input != 3 || tot.Output != 4 || tot.CacheRead != 9 || tot.CacheWrite != 1 {
		t.Fatalf("reopened totals = %+v", tot)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		t.Fatalf("ledger perm = %v, want owner-only", perm)
	}
}

// TestLedgerDropsOldDaysOnLoad: days older than 400 are not kept.
func TestLedgerDropsOldDaysOnLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage-ledger.json")
	l, _ := OpenLedger(path)
	old := time.Now().UTC().AddDate(0, 0, -500)
	l.Add(RequestRecord{Time: old, UserID: "u1", EstimatedCost: 1})
	l.Add(RequestRecord{Time: time.Now().UTC(), UserID: "u1", EstimatedCost: 1})
	if err := l.Flush(); err != nil {
		t.Fatal(err)
	}
	re, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := re.Range(old.AddDate(0, 0, -1), old.AddDate(0, 0, 1), nil); got.Requests != 0 {
		t.Fatalf("old day kept: %+v", got)
	}
}

// TestLedgerCorruptFileIsAnError: a torn file is reported, not silently reset.
func TestLedgerCorruptFileIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage-ledger.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenLedger(path); err == nil {
		t.Fatal("expected error for corrupt ledger")
	}
}

// TestStoreSeedsLedgerFromLogOnce: the first store.New seeds the ledger from
// requests.log (so budgets do not reset on upgrade); a later open does not
// count the same records again.
func TestStoreSeedsLedgerFromLogOnce(t *testing.T) {
	dir := t.TempDir()
	st, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for i := 0; i < 3; i++ {
		if err := st.Log.Append(RequestRecord{Time: now, UserID: "u1", EstimatedCost: 2}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	// Remove the ledger so the next open must seed from the log.
	if err := os.Remove(filepath.Join(dir, ledgerFileName)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	st2, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := st2.Ledger.MonthSpend("u1", now); got != 6 {
		t.Fatalf("seeded MonthSpend = %v, want 6", got)
	}
	if err := st2.Close(); err != nil {
		t.Fatal(err)
	}
	st3, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st3.Close()
	if got := st3.Ledger.MonthSpend("u1", now); got != 6 {
		t.Fatalf("reopen after seed MonthSpend = %v, want 6 (no double count)", got)
	}
}

// TestLocalUsageUsesLedgerBeyondRing: the 7d window counts requests the
// request-log ring no longer holds.
func TestLocalUsageUsesLedgerBeyondRing(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	l := NewUsageLedger()
	var ring []RequestRecord
	for i := 0; i < 50; i++ {
		rec := RequestRecord{Time: now.Add(-time.Duration(i) * 24 * time.Hour), AccountID: "od1", Tokens: Tokens{Input: 10, Output: 1}}
		l.Add(rec)
		if i < 2 { // the ring only kept the newest two
			ring = append(ring, rec)
		}
	}
	u := BuildLocalUsage(ring, "od1", now)
	u.WithLedger(l, "od1", now)
	if u.Window7d.Requests < 6 || u.Window7d.Requests > 8 {
		t.Fatalf("7d requests = %d, want about 7 (day-aligned)", u.Window7d.Requests)
	}
	if u.Window30d.Requests < 30 {
		t.Fatalf("30d requests = %d, want >= 30", u.Window30d.Requests)
	}
}
