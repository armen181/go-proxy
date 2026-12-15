package proxy

import (
	"io"
	"sync"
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
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release() // runs before the server cleanups; releases the held mirror
	z.chatBy["sk-m"] = zenResult{status: 200, body: successBody, gate: gate}

	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		{ID: "acct-mirror", Name: "Mirror", Key: "sk-m", Enabled: true},
	}
	srv, _, st, _ := buildProxy(t, z, accts, nil, m2Settings())
	ts := setupServer(t, srv)

	// The mirror's upstream is held on gate. The primary must still answer
	// while the mirror is held; a mirror that runs first would block it, and
	// the timeout below turns that into a failure instead of a hang.
	type primary struct{ status int }
	answered := make(chan primary, 1)
	go func() {
		resp := doChat(t, ts.URL, `{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"mirror me"}],"stream":false}`)
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		answered <- primary{resp.StatusCode}
	}()
	select {
	case p := <-answered:
		if p.status != 200 {
			t.Fatalf("primary status = %d; the mirror must not delay it", p.status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("primary response blocked behind the held mirror")
	}
	if recs, _ := st.Log.Recent(0); len(recs) != 1 {
		// Only the primary record may exist while the mirror is still held.
		t.Fatalf("records while mirror held = %d, want 1 (primary only)", len(recs))
	}
	release()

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
