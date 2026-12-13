package hotkey

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestLiveBind registers a real global shortcut through the desktop portal.
// On first run KDE shows its shortcut-assignment dialog. Opt-in:
//
//	GOPROXY_PORTAL_TEST=1 go test ./internal/stt/hotkey -run TestLiveBind -v -timeout 3m
func TestLiveBind(t *testing.T) {
	if os.Getenv("GOPROXY_PORTAL_TEST") != "1" {
		t.Skip("set GOPROXY_PORTAL_TEST=1 to exercise the GlobalShortcuts portal")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	p, err := Open(ctx, Binding{
		ID:          "push-to-talk-test",
		Description: "GoProxy push-to-talk (test)",
		Preferred:   "CTRL+ALT+space",
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer p.Close()
	t.Logf("bound=%v trigger=%q", p.Bound(), p.Trigger())

	wait := time.NewTimer(10 * time.Second)
	defer wait.Stop()
	for {
		select {
		case ev := <-p.Events():
			t.Logf("event: id=%s down=%v", ev.ID, ev.Down)
		case <-wait.C:
			t.Log("no key events in the observation window (fine for CI)")
			return
		}
	}
}
