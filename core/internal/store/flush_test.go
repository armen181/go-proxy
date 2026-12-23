package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Flush writes everything that waits for its interval, so a kill afterwards
// loses nothing.
func TestFlushWritesWhatIsPending(t *testing.T) {
	dir := t.TempDir()
	st, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now()
	if err := st.RecordRequest(RequestRecord{Time: now, UserID: "u1", Model: "m", Status: 200, EstimatedCost: 2, Tokens: Tokens{Input: 10}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveState(StateSnapshot{Version: 1}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveStateThrottled(StateSnapshot{Version: 1, Preferred: "od1"}); err != nil {
		t.Fatal(err)
	}
	st.Flush()

	// New would rebuild missing hours from the request list: look at the file.
	if b, err := os.ReadFile(filepath.Join(dir, hoursFileName)); err != nil || !strings.Contains(string(b), `"requests":1`) {
		t.Errorf("hourly totals on disk: %q, %v", b, err)
	}
	again, err := New(dir) // as after a kill: st was not closed
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if got := again.Ledger.MonthSpend("u1", now); got != 2 {
		t.Errorf("the ledger has %v, want 2", got)
	}
	if snap, err := again.LoadState(); err != nil || snap.Preferred != "od1" {
		t.Errorf("state %+v, %v; want preferred od1", snap, err)
	}
}
