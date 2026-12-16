package proxy

import (
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

// waitForRecords polls the request log until it holds at least n records
// (some records are written after the response) or fails after 3 s.
func waitForRecords(t *testing.T, st *store.Store, n int) []store.RequestRecord {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		recs, _ := st.Log.Recent(0)
		if len(recs) >= n || time.Now().After(deadline) {
			return recs
		}
		time.Sleep(20 * time.Millisecond)
	}
}
