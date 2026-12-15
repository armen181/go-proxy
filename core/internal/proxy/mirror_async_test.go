package proxy

import (
	"io"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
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

// TestMirrorDoesNotDelayPrimary: a slow mirror must not hold the primary
// response; its record lands later, flagged Mirrored.
func TestMirrorDoesNotDelayPrimary(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.usageBy["sk-m"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
	z.chatBy["sk-m"] = zenResult{status: 200, body: successBody, delay: 2 * time.Second}

	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		{ID: "acct-mirror", Name: "Mirror", Key: "sk-m", Enabled: true},
	}
	srv, _, st, _ := buildProxy(t, z, accts, nil, m2Settings())
	ts := setupServer(t, srv)

	start := time.Now()
	resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"mirror me"}],"stream":false}`)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if d := time.Since(start); resp.StatusCode != 200 || d > 500*time.Millisecond {
		t.Fatalf("primary status=%d after %v; the mirror must not delay it", resp.StatusCode, d)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		recs, _ := st.Log.Recent(0)
		found := false
		for _, r := range recs {
			if r.AccountID == "acct-mirror" && r.Mirrored {
				found = true
			}
		}
		if found {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no mirror record within 3s: %+v", recs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
