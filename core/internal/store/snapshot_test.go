package store

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func snapshotText(t *testing.T, s *Store) map[string]string {
	t.Helper()
	files, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	return readAll(t, files)
}

func readAll(t *testing.T, files []SnapshotFile) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, f := range files {
		b, err := io.ReadAll(f.R)
		if err != nil {
			t.Fatal(err)
		}
		if int64(len(b)) != f.Size {
			t.Errorf("%s: %d bytes, announced %d", f.Name, len(b), f.Size)
		}
		if err := f.R.Close(); err != nil {
			t.Error(err)
		}
		out[f.Name] = string(b)
	}
	return out
}

// A backup gets the statistics as they are at that moment: what waits in
// memory for its next write is in it, and what comes while the copy is read
// is not.
func TestSnapshotIsTheMoment(t *testing.T) {
	for _, low := range []bool{false, true} {
		dir := t.TempDir()
		s, err := New(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SetMode(StorageMode{LowWrite: low, RequestsBytes: 1 << 20, BodiesBytes: 1 << 20}); err != nil {
			t.Fatal(err)
		}
		add := func(id string, at time.Time) {
			if err := s.RecordRequest(RequestRecord{ID: id, Time: at, Model: "glm-5.2", AccountID: "a1", Status: 200}); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.SaveState(StateSnapshot{Preferred: "a1"}); err != nil {
			t.Fatal(err)
		}
		for range 5 { // the buffer in memory then has room for one more
			add("first", time.Now().Add(-2*time.Hour))
		}
		if err := s.SaveStateThrottled(StateSnapshot{Preferred: "a2"}); err != nil {
			t.Fatal(err)
		}
		if err := s.AppendBody(BodyRecord{ID: "first", Time: time.Now(), RequestJSON: []byte(`{"secret":1}`)}); err != nil {
			t.Fatal(err)
		}

		files, err := s.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		add("second", time.Now())
		// The first ones expire: in memory the second moves to their place.
		s.Log.mu.Lock()
		s.Log.retention = time.Hour
		err = s.Log.pruneLocked()
		s.Log.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Log.Purge(); err != nil {
			t.Fatal(err)
		}
		got := readAll(t, files)
		if len(got) != 4 {
			t.Errorf("low=%v: files %v, want the four of the statistics and the state", low, got)
		}
		if log := got["requests.log"]; !strings.Contains(log, `"first"`) || strings.Contains(log, `"second"`) {
			t.Errorf("low=%v: requests.log = %q", low, log)
		}
		if !strings.Contains(got["state.json"], `"a2"`) {
			t.Errorf("low=%v: the waiting state is not in it: %s", low, got["state.json"])
		}
		if !strings.Contains(got["usage-ledger.json"], `"requests":5`) || !strings.Contains(got["usage-hours.jsonl"], `"requests":5`) {
			t.Errorf("low=%v: totals = %s, %s", low, got["usage-ledger.json"], got["usage-hours.jsonl"])
		}
		if n := s.TotalRequests(); n != 6 {
			t.Errorf("low=%v: %d requests in total, want 6", low, n)
		}
		// Low-write mode keeps the request list off the disk; a backup does too.
		if b, _ := os.ReadFile(filepath.Join(dir, "requests.log")); low && len(b) != 0 {
			t.Errorf("the backup wrote the request list to the disk: %q", b)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A new store has no state yet: the file is left out, not an error.
func TestSnapshotOfAnEmptyStore(t *testing.T) {
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := snapshotText(t, s)
	if _, ok := got["state.json"]; ok || got["requests.log"] != "" {
		t.Errorf("snapshot = %v", got)
	}
}
