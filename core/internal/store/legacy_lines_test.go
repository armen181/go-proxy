package store

import (
	"os"
	"path/filepath"
	"testing"
)

// Request-log lines written before the response cache and traffic mirroring
// were removed still carry cacheHit and mirrored. They must load unchanged.
func TestRequestLogLoadsLegacyCacheHitAndMirroredLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "requests.log")
	legacy := `{"time":"2026-12-01T10:00:00Z","id":"r1","model":"m","provider":"opencode","status":200,"cacheHit":true,"mirrored":true}` + "\n" +
		`{"time":"2026-12-01T10:00:01Z","id":"r2","model":"m","provider":"opencode","status":200}` + "\n"
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := NewRequestLog(path, 1<<20)
	if err != nil {
		t.Fatalf("legacy log must open: %v", err)
	}
	defer l.Close()
	recs, err := l.Recent(0)
	if err != nil {
		t.Fatalf("legacy log must read: %v", err)
	}
	if len(recs) != 2 {
		t.Fatalf("records = %d, want 2", len(recs))
	}
	var r1 *RequestRecord
	for i := range recs {
		if recs[i].ID == "r1" {
			r1 = &recs[i]
		}
	}
	if r1 == nil || !r1.CacheHit || !r1.Mirrored || r1.Status != 200 {
		t.Fatalf("legacy record not read back: %+v", r1)
	}
}
