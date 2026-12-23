package proxy

import (
	"bytes"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// A failure of an ordinary account (not a fallback to another provider) is
// the reply, never "all accounts are out of quota". Found live: one account failed
// after 25 s, the other was benched for quota, and the client got 429 "next
// available in 31h", so opencode stopped instead of retrying. The real error
// is also logged, so its cause is not lost.
func TestFailoverPeerErrorAfterLimitIsTheRealError(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	for _, preBenched := range []bool{false, true} {
		od, _, _ := keyedFake(t, map[string]fakeReply{
			"sk-test-od1": {Status: 402, Body: odInsufficientAt(time.Now().Add(96 * time.Hour))},
			"sk-test-od2": {Status: 500, Body: `{"error":{"message":"PEER-UPSTREAM-FAILURE"}}`},
		})
		h := newFailoverHarness(t, []config.Account{odAccount("od1"), odAccount("od2")}, odWire(od.URL))
		if preBenched {
			h.reg.MarkBenched("od1", time.Now().Add(31*time.Hour), "", "quota full")
		}
		for _, path := range []string{"/open-design/v1/chat/completions", "/v1/chat/completions"} {
			logs.Reset()
			status, body, _ := h.post(t, path, chatReq)
			if status == 429 || strings.Contains(body, "All accounts for") {
				t.Fatalf("pre-benched=%v %s: status=%d body=%s; want od2's own error", preBenched, path, status, body)
			}
			if status != 500 || !strings.Contains(body, "PEER-UPSTREAM-FAILURE") {
				t.Fatalf("pre-benched=%v %s: status=%d body=%s; want 500 with the upstream message", preBenched, path, status, body)
			}
			if !strings.Contains(logs.String(), "account od2 failed (HTTP 500)") || !strings.Contains(logs.String(), "PEER-UPSTREAM-FAILURE") {
				t.Fatalf("pre-benched=%v %s: the failure was not logged:\n%s", preBenched, path, logs.String())
			}
		}
	}
}
