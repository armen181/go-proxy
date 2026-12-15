package proxy_test

import (
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

// waitForRecords polls the request log until it holds at least n records
// (mirror copies are written in the background) or fails after 3 s.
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

// recordByAccount returns the newest record served by the given account.
func recordByAccount(recs []store.RequestRecord, accountID string) store.RequestRecord {
	for _, r := range recs {
		if r.AccountID == accountID {
			return r
		}
	}
	return store.RequestRecord{}
}
