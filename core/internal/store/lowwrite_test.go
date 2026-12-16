package store

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSetModeSwitchingLosesNoRecord: writers append while the mode flips back
// and forth. Every record must survive, and the race detector must stay quiet.
func TestSetModeSwitchingLosesNoRecord(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()

	const writers, perWriter, toggles = 4, 300, 40
	errs := make(chan error, writers+1)
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				rec := RequestRecord{Time: time.Now(), ID: fmt.Sprintf("w%d-%d", w, i), Model: "m", Status: 200}
				if err := s.Log.Append(rec); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < toggles; i++ {
			m := StorageMode{LowWrite: i%2 == 0, RequestsBytes: 1 << 20, BodiesBytes: 1 << 20}
			if err := s.SetMode(m); err != nil {
				errs <- err
				return
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent operation failed: %v", err)
	}

	recs, err := s.Log.Recent(0)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	seen := map[string]bool{}
	for _, r := range recs {
		seen[r.ID] = true
	}
	if len(seen) != writers*perWriter {
		t.Fatalf("records kept = %d, want %d", len(seen), writers*perWriter)
	}
}

// TestLowWriteAppendsDoNotTouchDisk: 1,000 request appends, 100 bodies and 100
// ledger adds in low-write mode change no file in the data dir.
func TestLowWriteAppendsDoNotTouchDisk(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()
	if err := s.SetMode(StorageMode{LowWrite: true, RequestsBytes: 8 << 20, BodiesBytes: 8 << 20}); err != nil {
		t.Fatalf("SetMode: %v", err)
	}
	before := dirSnapshot(t, dir)
	now := time.Now()
	for i := 0; i < 1000; i++ {
		if err := s.Log.Append(RequestRecord{Time: now, Model: "m", Status: 200, UserID: "u", EstimatedCost: 0.01}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		s.Ledger.Add(RequestRecord{Time: now, UserID: "u", EstimatedCost: 0.01})
		if i%10 == 0 {
			if err := s.AppendBody(BodyRecord{ID: fmt.Sprintf("b%d", i), Time: now, Method: "POST", Path: "/v1/messages", RequestJSON: []byte(`{"model":"m"}`)}); err != nil {
				t.Fatalf("AppendBody %d: %v", i, err)
			}
		}
	}
	after := dirSnapshot(t, dir)
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Fatalf("low-write appends changed the data dir:\nbefore %v\nafter  %v", before, after)
	}
}

func dirSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	out := map[string]string{}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			t.Fatalf("Info: %v", err)
		}
		out[e.Name()] = fmt.Sprintf("%d/%d", fi.Size(), fi.ModTime().UnixNano())
	}
	return out
}

// TestMemoryCapDropsOldestRecords: over the memory cap the oldest records go,
// the newest stay in order, and the buffer never exceeds the cap.
func TestMemoryCapDropsOldestRecords(t *testing.T) {
	l, err := NewRequestLog(filepath.Join(t.TempDir(), "requests.log"), 1<<20)
	if err != nil {
		t.Fatalf("NewRequestLog: %v", err)
	}
	defer l.Close()
	if err := l.setMode(true, 8192); err != nil {
		t.Fatalf("setMode on: %v", err)
	}
	for i := 0; i < 2000; i++ {
		if err := l.Append(RequestRecord{Time: time.Now(), ID: fmt.Sprintf("%06d", i), Model: "m", Status: 200}); err != nil {
			t.Fatalf("Append %d: %v", i, err)
		}
		if l.size > 8192 {
			t.Fatalf("memory grew beyond cap: %d", l.size)
		}
	}
	recs, err := l.Recent(0)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	if len(recs) < 20 {
		t.Fatalf("only %d records kept, want the newest half of the cap", len(recs))
	}
	if recs[0].ID != "001999" {
		t.Fatalf("newest id = %q, want 001999", recs[0].ID)
	}
	for i := 1; i < len(recs); i++ {
		var prev, cur int
		_, _ = fmt.Sscanf(recs[i-1].ID, "%d", &prev)
		_, _ = fmt.Sscanf(recs[i].ID, "%d", &cur)
		if prev-cur != 1 {
			t.Fatalf("records not contiguous at %d: %s then %s", i, recs[i-1].ID, recs[i].ID)
		}
	}
}

// TestSwitchingModesKeepsOrderAndContent: file -> memory -> file keeps every
// record in order, and the file holds exactly what memory held.
func TestSwitchingModesKeepsOrderAndContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.log")
	l, err := NewRequestLog(path, 1<<20)
	if err != nil {
		t.Fatalf("NewRequestLog: %v", err)
	}
	defer l.Close()
	for i := 0; i < 10; i++ {
		if err := l.Append(RequestRecord{Time: time.Now(), ID: fmt.Sprintf("f%d", i), Status: 200}); err != nil {
			t.Fatalf("append f: %v", err)
		}
	}
	if err := l.setMode(true, 1<<20); err != nil {
		t.Fatalf("setMode on: %v", err)
	}
	for i := 0; i < 5; i++ {
		if err := l.Append(RequestRecord{Time: time.Now(), ID: fmt.Sprintf("m%d", i), Status: 200}); err != nil {
			t.Fatalf("append m: %v", err)
		}
	}
	if err := l.setMode(false, 0); err != nil {
		t.Fatalf("setMode off: %v", err)
	}
	if err := l.Append(RequestRecord{Time: time.Now(), ID: "after", Status: 200}); err != nil {
		t.Fatalf("append after: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 16 {
		t.Fatalf("file lines = %d, want 16", len(lines))
	}
	recs, err := l.Recent(0)
	if err != nil {
		t.Fatalf("Recent: %v", err)
	}
	want := []string{"after", "m4", "m3", "m2", "m1", "m0", "f9", "f8", "f7", "f6", "f5", "f4", "f3", "f2", "f1", "f0"}
	if len(recs) != len(want) {
		t.Fatalf("records = %d, want %d", len(recs), len(want))
	}
	for i := range want {
		if recs[i].ID != want[i] {
			t.Fatalf("record %d = %q, want %q", i, recs[i].ID, want[i])
		}
	}
}

// TestMemoryModeRetentionAndPurge: retention and purge work on the memory
// backend, the same as on the file.
func TestMemoryModeRetentionAndPurge(t *testing.T) {
	for _, mem := range []bool{false, true} {
		l, err := NewRequestLogWithRetention(filepath.Join(t.TempDir(), "requests.log"), 4<<20, time.Hour)
		if err != nil {
			t.Fatalf("NewRequestLogWithRetention: %v", err)
		}
		if mem {
			if err := l.setMode(true, 4<<20); err != nil {
				t.Fatalf("setMode on: %v", err)
			}
		}
		if err := l.Append(RequestRecord{Time: time.Now().Add(-48 * time.Hour), ID: "old", Status: 200}); err != nil {
			t.Fatalf("append old: %v", err)
		}
		if err := l.Append(RequestRecord{Time: time.Now(), ID: "fresh", Status: 200}); err != nil {
			t.Fatalf("append fresh: %v", err)
		}
		if err := l.Prune(); err != nil {
			t.Fatalf("Prune (mem=%v): %v", mem, err)
		}
		recs, _ := l.Recent(0)
		if len(recs) != 1 || recs[0].ID != "fresh" {
			t.Fatalf("after prune (mem=%v) = %+v", mem, recs)
		}
		if err := l.Purge(); err != nil {
			t.Fatalf("Purge (mem=%v): %v", mem, err)
		}
		if recs, _ := l.Recent(0); len(recs) != 0 {
			t.Fatalf("after purge (mem=%v) = %d records", mem, len(recs))
		}
		_ = l.Close()
	}
}

// TestUnknownClockRecordsDoNotPruneOthers: records stamped with a zero time or
// 1970 (a Pi without a clock at boot) are kept by retention; they never cause
// the current records to be pruned. Only the genuinely old record goes.
func TestUnknownClockRecordsDoNotPruneOthers(t *testing.T) {
	for _, mem := range []bool{false, true} {
		l, err := NewRequestLogWithRetention(filepath.Join(t.TempDir(), "requests.log"), 4<<20, time.Hour)
		if err != nil {
			t.Fatalf("NewRequestLogWithRetention: %v", err)
		}
		if mem {
			if err := l.setMode(true, 4<<20); err != nil {
				t.Fatalf("setMode on: %v", err)
			}
		}
		fresh := 0
		for i := 0; i < 400; i++ {
			ts := time.Now()
			switch i % 50 {
			case 0:
				ts = time.Time{}
			case 1:
				ts = time.Unix(0, 0).UTC()
			case 2:
				ts = time.Now().Add(-48 * time.Hour)
			default:
				fresh++
			}
			if err := l.Append(RequestRecord{Time: ts, ID: fmt.Sprintf("r%d", i), Status: 200}); err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
		}
		if err := l.Prune(); err != nil {
			t.Fatalf("Prune (mem=%v): %v", mem, err)
		}
		recs, _ := l.Recent(0)
		got := 0
		for _, r := range recs {
			if !r.Time.IsZero() && r.Time.Year() >= 2000 && time.Since(r.Time) < time.Hour {
				got++
			}
		}
		if got != fresh {
			t.Fatalf("fresh records after prune (mem=%v) = %d, want %d", mem, got, fresh)
		}
		for _, r := range recs {
			if r.ID == "r2" {
				t.Fatalf("48h-old record survived prune (mem=%v)", mem)
			}
		}
		_ = l.Close()
	}
}

// TestBodiesStoredGzipAndOldRecordsStillRead: new bodies are gzip on disk in
// both modes; a record in the old plain format still reads back.
func TestBodiesStoredGzipAndOldRecordsStillRead(t *testing.T) {
	for _, mem := range []bool{false, true} {
		dir := t.TempDir()
		s, err := New(dir)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if mem {
			if err := s.SetMode(StorageMode{LowWrite: true, RequestsBytes: 1 << 20, BodiesBytes: 8 << 20}); err != nil {
				t.Fatalf("SetMode: %v", err)
			}
		}
		body := []byte(`{"model":"m","messages":[` + strings.Repeat(`{"role":"user","content":"hello world hello world"},`, 200) + `{}]}`)
		if err := s.AppendBody(BodyRecord{ID: "new-1", Time: time.Now(), Method: "POST", Path: "/v1/chat/completions", RequestJSON: body}); err != nil {
			t.Fatalf("AppendBody: %v", err)
		}
		if err := s.Bodies.AppendRaw(BodyRecord{ID: "old-1", Time: time.Now(), Method: "POST", Path: "/v1/messages", RequestJSON: []byte(`{"model":"old"}`)}); err != nil {
			t.Fatalf("AppendRaw old: %v", err)
		}
		if !mem {
			raw, _ := os.ReadFile(filepath.Join(dir, "request_bodies.log"))
			if containsStr(string(raw), "hello world") || !containsStr(string(raw), `"requestGz"`) {
				t.Fatalf("body not stored gzip-compressed: %.200s", raw)
			}
		}
		got, ok := s.GetBody("new-1")
		if !ok || string(got.RequestJSON) != string(body) || len(got.RequestGz) != 0 {
			t.Fatalf("GetBody(new-1) mem=%v ok=%v len=%d", mem, ok, len(got.RequestJSON))
		}
		old, ok := s.GetBody("old-1")
		if !ok || string(old.RequestJSON) != `{"model":"old"}` {
			t.Fatalf("GetBody(old-1) mem=%v ok=%v json=%q", mem, ok, old.RequestJSON)
		}
		if err := s.SetBodiesMax(16); err != nil {
			t.Fatalf("SetBodiesMax: %v", err)
		}
		if _, ok := s.GetBody("new-1"); !ok {
			t.Fatalf("body lost after SetBodiesMax (mem=%v)", mem)
		}
		_ = s.Close()
	}
}

// TestRecentRawExpandsGzipBodies: the export path sees requestJson (base64,
// as before), never requestGz.
func TestRecentRawExpandsGzipBodies(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()
	body := []byte(`{"model":"exp"}`)
	if err := s.AppendBody(BodyRecord{ID: "e1", Time: time.Now(), RequestJSON: body}); err != nil {
		t.Fatalf("AppendBody: %v", err)
	}
	rows, err := s.Bodies.RecentRaw(0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("RecentRaw = %d rows, err %v", len(rows), err)
	}
	if _, ok := rows[0]["requestGz"]; ok {
		t.Fatalf("export row still has requestGz")
	}
	enc, _ := rows[0]["requestJson"].(string)
	if enc != "eyJtb2RlbCI6ImV4cCJ9" { // base64 of body, same encoding as before
		t.Fatalf("requestJson = %q", enc)
	}
}

// TestSaveStateThrottledWritesOnlyWhenDue: identical snapshots are never
// written, a changed one waits for the interval, and Close writes what is pending.
func TestSaveStateThrottledWritesOnlyWhenDue(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	statePath := filepath.Join(dir, "state.json")
	if err := s.SaveStateThrottled(StateSnapshot{Preferred: "a"}); err != nil {
		t.Fatalf("first save: %v", err)
	}
	first, _ := os.ReadFile(statePath)
	if !containsStr(string(first), `"preferred": "a"`) {
		t.Fatalf("first snapshot not written: %s", first)
	}
	if err := s.SaveStateThrottled(StateSnapshot{Preferred: "a"}); err != nil {
		t.Fatalf("same save: %v", err)
	}
	if err := s.flushStateDue(time.Now().Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(statePath); string(again) != string(first) {
		t.Fatalf("identical snapshot rewrote state.json")
	}
	if err := s.SaveStateThrottled(StateSnapshot{Preferred: "b"}); err != nil {
		t.Fatalf("changed save: %v", err)
	}
	if cur, _ := os.ReadFile(statePath); string(cur) != string(first) {
		t.Fatalf("changed snapshot written before its interval")
	}
	if err := s.flushStateDue(time.Now().Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if cur, _ := os.ReadFile(statePath); !containsStr(string(cur), `"preferred": "b"`) {
		t.Fatalf("due snapshot not written by the flusher: %s", cur)
	}
	if err := s.SaveStateThrottled(StateSnapshot{Preferred: "c"}); err != nil {
		t.Fatalf("pending save: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if cur, _ := os.ReadFile(statePath); !containsStr(string(cur), `"preferred": "c"`) {
		t.Fatalf("Close did not write the pending snapshot: %s", cur)
	}
}

// TestLedgerWritesOnlyWhenDue: Add never writes; a flush waits for the interval.
func TestLedgerWritesOnlyWhenDue(t *testing.T) {
	path := filepath.Join(t.TempDir(), ledgerFileName)
	l, err := OpenLedger(path)
	if err != nil {
		t.Fatalf("OpenLedger: %v", err)
	}
	l.SetFlushInterval(time.Hour)
	l.Add(RequestRecord{Time: time.Now(), UserID: "u", EstimatedCost: 1})
	if err := l.flushIfDue(time.Now()); err != nil {
		t.Fatalf("flushIfDue: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("ledger written before its interval (stat err %v)", err)
	}
	if err := l.flushIfDue(time.Now().Add(2 * time.Hour)); err != nil {
		t.Fatalf("flushIfDue due: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("ledger not written when due: %v", err)
	}
}

// TestStartFlusherStopsWithContext: the flusher returns when its context ends
// and leaves Close to flush the rest.
func TestStartFlusherStopsWithContext(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()
	ctx, cancel := context.WithCancel(context.Background())
	s.StartFlusher(ctx)
	cancel()
}

// Captured prompts must not outlive low-write mode on disk: they move to
// memory when it starts, and deleting them deletes every copy.
func TestLowWriteLeavesNoBodiesOnDisk(t *testing.T) {
	dir := t.TempDir()
	st, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	add := func(id string) {
		t.Helper()
		if err := st.AppendBody(BodyRecord{ID: id, Time: time.Now(), RequestJSON: []byte(`{"prompt":"secret"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	size := func() int64 {
		fi, err := os.Stat(filepath.Join(dir, "request_bodies.log"))
		if err != nil {
			t.Fatal(err)
		}
		return fi.Size()
	}
	add("on-disk")
	mode := StorageMode{LowWrite: true, RequestsBytes: 1 << 20, BodiesBytes: 1 << 20}
	if err := st.SetMode(mode); err != nil {
		t.Fatal(err)
	}
	if n := size(); n != 0 {
		t.Errorf("%d bytes of bodies stay on disk in low-write mode", n)
	}
	if _, ok := st.GetBody("on-disk"); !ok {
		t.Error("the body did not move to memory")
	}
	add("in-memory")
	if err := st.SetMode(StorageMode{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"on-disk", "in-memory"} {
		if b, ok := st.GetBody(id); !ok || string(b.RequestJSON) != `{"prompt":"secret"}` {
			t.Errorf("%s lost when leaving low-write mode", id)
		}
	}
	if size() == 0 {
		t.Error("bodies were not written back")
	}
}

// The memory buffer never holds more than its cap, and reading one body does
// not copy all of them.
func TestMemoryStaysWithinTheCap(t *testing.T) {
	st, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	const limit = 8 << 20
	if err := st.SetMode(StorageMode{LowWrite: true, RequestsBytes: 1 << 20, BodiesBytes: limit}); err != nil {
		t.Fatal(err)
	}
	noise := make([]byte, 64<<10)
	for i := range 400 {
		_, _ = rand.Read(noise) // does not compress
		if err := st.AppendBody(BodyRecord{ID: fmt.Sprintf("b%d", i), Time: time.Now(), RequestJSON: noise}); err != nil {
			t.Fatal(err)
		}
		if c := cap(st.Bodies.buf); c > limit {
			t.Fatalf("after %d bodies the buffer holds %d bytes, cap %d", i+1, c, limit)
		}
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, ok := st.GetBody("b399"); !ok {
		t.Fatal("newest body not found")
	}
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 2<<20 {
		t.Errorf("reading one 64 KB body allocated %d bytes", got)
	}
}
