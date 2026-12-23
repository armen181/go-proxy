package proxy

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
)

// Waiting for quota is for accounts that come back by themselves. With a
// refused key or an account that is turned off the client gets the reason at
// once: the reply used to say "out of quota" and to hold it for hours.
func TestNoWaitWhenNoAccountComesBack(t *testing.T) {
	h, f := quotaHarness(t, -1, func(int) (int, string) {
		return 401, `{"error":{"message":"invalid api key","type":"invalid_request_error"}}`
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if st, body, _, _ := quotaPost(t, h, ctx, true); st != 401 || !strings.Contains(body, "invalid api key") {
		t.Fatalf("first request: %d %s", st, body)
	}
	for _, stream := range []bool{true, false} {
		st, body, hdr, took := quotaPost(t, h, ctx, stream)
		if st != 503 || hdr.Get("Retry-After") != "" || took > time.Second || !strings.Contains(body, "the provider refuses its key") {
			t.Errorf("stream=%v: %d after %v, Retry-After %q: %s", stream, st, took, hdr.Get("Retry-After"), body)
		}
	}
	if f.count() != 1 {
		t.Errorf("provider asked %d times", f.count())
	}
	off := false
	if _, err := h.reg.Update("od1", accounts.UpdatePatch{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	if st, body, _, _ := quotaPost(t, h, ctx, true); st != 503 || !strings.Contains(body, "turned off") {
		t.Errorf("account off: %d %s", st, body)
	}
}

// The provider's sign-in was down for a moment. A while later the account is
// asked again, and one good answer makes it a normal account.
func TestRefusedKeyIsTriedAgain(t *testing.T) {
	h, f := quotaHarness(t, -1, func(n int) (int, string) {
		if n == 1 {
			return 401, `{"error":{"message":"invalid api key"}}`
		}
		return 200, ""
	})
	old := accounts.RefusedKeyWait
	accounts.RefusedKeyWait = 50 * time.Millisecond
	defer func() { accounts.RefusedKeyWait = old }()
	quotaPost(t, h, context.Background(), true)
	time.Sleep(60 * time.Millisecond)
	if st, body, _, _ := quotaPost(t, h, context.Background(), true); st != 200 || !strings.Contains(body, "[DONE]") || f.count() != 2 {
		t.Fatalf("second request: %d after %d calls: %s", st, f.count(), body)
	}
	if a, _ := h.reg.Get("od1"); a.Invalid {
		t.Error("the account still counts as refused after a good answer")
	}
}
