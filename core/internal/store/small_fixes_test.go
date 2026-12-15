package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestTimeseriesSubSecondBucketClamped: BuildUserTimeSeries never divides by a
// zero-second bucket, even when handed a sub-second size directly.
func TestTimeseriesSubSecondBucketClamped(t *testing.T) {
	recs := []RequestRecord{{Time: time.Now(), UserID: "u1", Model: "m", Tokens: Tokens{Input: 1}}}
	ts := BuildUserTimeSeries(recs, time.Time{}, "u1", "", 500*time.Millisecond)
	if ts.BucketSize < time.Second {
		t.Fatalf("bucket size = %v, want at least 1s", ts.BucketSize)
	}
}

// TestSetBodiesMaxKeepsOldOnFailure: when the replacement body log cannot be
// opened, the current log stays in service and keeps accepting bodies.
func TestSetBodiesMaxKeepsOldOnFailure(t *testing.T) {
	dir := t.TempDir()
	st, err := New(dir)
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	// Make the next open of request_bodies.log fail: the current file stays
	// open (its descriptor survives the unlink), but the path is now a dir.
	path := filepath.Join(dir, "request_bodies.log")
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	old := st.Bodies
	if err := st.SetBodiesMax(8); err == nil {
		t.Fatalf("SetBodiesMax on an unopenable path returned nil")
	}
	if st.Bodies != old {
		t.Fatalf("failed resize replaced the live body log")
	}
	// The live log still accepts writes (a closed log would fail here).
	if err := st.AppendBody(BodyRecord{ID: "keep-1", Time: time.Now(), Method: "POST", Path: "/v1/x", RequestJSON: []byte(`{}`)}); err != nil {
		t.Fatalf("append after failed resize: %v", err)
	}
}
