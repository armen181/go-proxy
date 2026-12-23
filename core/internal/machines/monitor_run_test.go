//go:build !windows

package machines

import (
	"context"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// monitorOf runs rounds over the fixture's PCs and counts the updates.
func monitorOf(svc *Service, updates *[]string) *Monitor {
	return NewMonitor(svc, nil, func() time.Duration { return time.Nanosecond }, nil,
		func(id string, _, _ Status) { *updates = append(*updates, id) },
		func(id, kind, _, _ string) { *updates = append(*updates, "alert "+kind) })
}

// A PC set up for opencode has a sign-in, which only the stored view knows.
// The monitor compared it with a bare check, so every round of every such PC
// was a "change" and redrew the open PC page.
func TestMonitorSaysNothingWhenNothingChanged(t *testing.T) {
	af := connected(t)
	var updates []string
	m := monitorOf(af.svc, &updates)
	m.runOnce(context.Background())
	updates = nil // the first check fills the status
	if v := af.svc.List()[0]; !v.Status.Connected || !v.Status.Online {
		t.Fatalf("fixture PC = %+v, want online and signed in", v.Status)
	}
	m.runOnce(context.Background())
	m.runOnce(context.Background())
	if len(updates) != 0 {
		t.Fatalf("updates = %v, want none", updates)
	}
	if _, err := af.live.Update(func(c *config.Config) error { c.Machines[0].Port = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	m.runOnce(context.Background())
	if len(updates) != 1 || updates[0] != af.svc.List()[0].ID {
		t.Fatalf("updates = %v, want the PC that went away", updates)
	}
}

func TestMonitorSkipsAnUnconfirmedPC(t *testing.T) {
	live := config.NewLiveConfig(&config.Config{Machines: []config.Machine{{ID: "new", Name: "New", Host: "127.0.0.1", Port: 1}}})
	svc := New(Options{Live: live})
	var updates []string
	m := monitorOf(svc, &updates)
	for range 3 {
		m.runOnce(context.Background())
		time.Sleep(time.Millisecond)
	}
	if v := svc.List()[0]; !v.Status.Checked.IsZero() {
		t.Fatalf("an unconfirmed PC was checked: %+v", v.Status)
	}
	if len(updates) != 0 {
		t.Fatalf("updates = %v, want none", updates)
	}
}
