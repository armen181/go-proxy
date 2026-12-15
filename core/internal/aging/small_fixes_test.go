package aging

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestExpireRemovesOrphanStageFiles: a stage file left behind by a crashed
// write is removed once it is over an hour old; a fresh one is kept.
func TestExpireRemovesOrphanStageFiles(t *testing.T) {
	dir := t.TempDir()
	st := NewState(dir, 7)
	oldStage := filepath.Join(dir, "."+strings.Repeat("a", 64)+".stage.111")
	newStage := filepath.Join(dir, "."+strings.Repeat("b", 64)+".stage.222")
	for _, p := range []string{oldStage, newStage} {
		if err := os.WriteFile(p, []byte("partial"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	past := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(oldStage, past, past); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	// A retained write runs the expiry pass.
	st.MaybeRetain("some tool result text to retain")

	if _, err := os.Stat(oldStage); !os.IsNotExist(err) {
		t.Fatalf("orphan stage file older than 1h was not removed (err=%v)", err)
	}
	if _, err := os.Stat(newStage); err != nil {
		t.Fatalf("fresh stage file was removed: %v", err)
	}
}

// TestSeenEvictsByAge: the dedup set evicts its oldest entries by timestamp,
// not by hash order.
func TestSeenEvictsByAge(t *testing.T) {
	st := NewState("", 0)
	base := time.Now()
	// "00..." sorts first by hash but is the newest; the oldest is "ff...".
	st.seen["ff"+strings.Repeat("0", 62)] = base.Add(-time.Hour)
	st.seen["00"+strings.Repeat("0", 62)] = base.Add(24 * time.Hour)
	for i := 0; i < seenMax; i++ {
		st.seen[strings.Repeat("1", 4)+string(rune('a'+i%26))+strings.Repeat("x", i)] = base.Add(time.Duration(i) * time.Second)
	}
	st.evictOldest()
	if _, ok := st.seen["00"+strings.Repeat("0", 62)]; !ok {
		t.Fatalf("newest entry evicted; eviction must follow age, not hash order")
	}
	if _, ok := st.seen["ff"+strings.Repeat("0", 62)]; ok {
		t.Fatalf("oldest entry kept; eviction must drop the oldest by age")
	}
}
