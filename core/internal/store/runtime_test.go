package store

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func noSeed() []RequestRecord { return nil }

func smallCompact(t *testing.T, n int64) {
	old := hoursCompactBytes
	hoursCompactBytes = n
	t.Cleanup(func() { hoursCompactBytes = old })
}

func hoursTotal(h *HourLog) (n int64) {
	for _, v := range h.rows {
		n += v.Requests
	}
	return n
}

// Every flush adds a line per model. The file stays small while GoProxy runs,
// and nothing is lost or counted twice.
func TestHourFileStaysSmallWhileRunning(t *testing.T) {
	smallCompact(t, 2000)
	path := filepath.Join(t.TempDir(), hoursFileName)
	now := time.Now()
	h, err := openHourLog(path, noSeed, now)
	if err != nil {
		t.Fatal(err)
	}
	h.addLocked(HourKey{Hour: now.AddDate(0, 0, -ledgerRetainDays-2).Unix(), Model: "old"}, HourValue{Requests: 1})
	largest := int64(0)
	for i := range 120 {
		h.add(RequestRecord{Time: now, UserID: "u", Model: "m" + strconv.Itoa(i%3), Status: 200})
		if err := h.Flush(); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		largest = max(largest, fi.Size())
	}
	if largest > 5000 {
		t.Errorf("the file grew to %d bytes for 3 rows", largest)
	}
	again, err := openHourLog(path, noSeed, now)
	if err != nil {
		t.Fatal(err)
	}
	if n := hoursTotal(again); n != 120 || len(again.rows) != 3 {
		t.Errorf("%d requests in %d rows on disk, want 120 in 3", n, len(again.rows))
	}
}

// A full disk (here: a folder that takes no new files) keeps the file from
// being written anew. GoProxy starts and counts on in the old file.
func TestHourFileThatCannotBeCompacted(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may write anywhere")
	}
	smallCompact(t, 300)
	dir := t.TempDir()
	path := filepath.Join(dir, hoursFileName)
	h, err := openHourLog(path, noSeed, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	add := func(h *HourLog, n int) {
		t.Helper()
		for range n {
			h.add(RequestRecord{Time: time.Now(), UserID: "u", Model: "m", Status: 200})
			if err := h.Flush(); err != nil {
				t.Fatal(err)
			}
		}
	}
	h.compacted = 1 << 40 // not yet
	add(h, 5)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	h, err = openHourLog(path, noSeed, time.Now())
	if err != nil {
		t.Fatalf("no start: %v", err)
	}
	add(h, 20)
	h, err = openHourLog(path, noSeed, time.Now())
	if err != nil || hoursTotal(h) != 25 {
		t.Errorf("%d requests, %v; want 25", hoursTotal(h), err)
	}
}

// Writing the ledger to a slow disk holds up nobody, and what is added
// meanwhile is written next time. So is a write that failed.
func TestLedgerWriteDoesNotHoldRequests(t *testing.T) {
	path := filepath.Join(t.TempDir(), ledgerFileName)
	l, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	rec := RequestRecord{Time: time.Now(), UserID: "u", Model: "m", Status: 200, EstimatedCost: 1}
	l.Add(rec)
	writing, release := make(chan struct{}), make(chan struct{})
	ledgerWrite = func(path string, data []byte) error {
		close(writing)
		<-release
		return os.ErrInvalid // the disk is full
	}
	t.Cleanup(func() { ledgerWrite = writeFileAtomic })
	flushed := make(chan error, 1)
	go func() { flushed <- l.Flush() }()
	<-writing
	added := make(chan float64, 1)
	go func() { l.Add(rec); added <- l.MonthSpend("u", time.Now()) }()
	select {
	case got := <-added:
		if got != 2 {
			t.Errorf("spend = %v, want 2", got)
		}
	case <-time.After(5 * time.Second):
		t.Error("a request waits for the disk")
	}
	close(release)
	if err := <-flushed; err == nil {
		t.Error("the failed write was not reported")
	}
	// Nothing is added between this failed write and the next one.
	ledgerWrite = func(string, []byte) error { return os.ErrInvalid }
	if l.Flush() == nil {
		t.Error("the second failed write was not reported")
	}
	ledgerWrite = writeFileAtomic
	if err := l.Flush(); err != nil {
		t.Fatal(err)
	}
	again, err := OpenLedger(path)
	if err != nil || again.MonthSpend("u", time.Now()) != 2 {
		t.Errorf("on disk: %v, %v; want 2", again.MonthSpend("u", time.Now()), err)
	}
}
