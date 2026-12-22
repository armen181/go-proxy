package machines

import (
	"testing"
	"time"
)

func TestMonitorAlertsOfflineDiskAndDSH(t *testing.T) {
	var got []string
	m := NewMonitor(nil, nil, func() time.Duration { return time.Minute }, func() int { return 90 }, nil,
		func(id, kind, msg string) { got = append(got, kind) })
	// Offline shorter than the delay: no alert yet, second offline check alerts once.
	m.evaluate("pc1", Status{Online: false})
	if len(got) != 0 {
		t.Fatalf("early offline alert = %v", got)
	}
	m.mu.Lock()
	m.offlineSince["pc1"] = time.Now().Add(-2 * time.Minute)
	m.mu.Unlock()
	m.evaluate("pc1", Status{Online: false})
	m.evaluate("pc1", Status{Online: false})
	if len(got) != 1 || got[0] != "offline" {
		t.Fatalf("offline alerts = %v", got)
	}
	// Online clears it; disk and failed DSH each alert once.
	m.evaluate("pc1", Status{Online: true, DiskUsedPercent: 95, DSHVersion: "1.2.3", DSHService: "failed"})
	m.evaluate("pc1", Status{Online: true, DiskUsedPercent: 96, DSHVersion: "1.2.3", DSHService: "failed"})
	if len(got) != 3 || got[1] != "disk" || got[2] != "dsh" {
		t.Fatalf("alerts = %v", got)
	}
	// Recovery clears disk; a second fill alerts again.
	m.evaluate("pc1", Status{Online: true, DiskUsedPercent: 20, DSHVersion: "1.2.3", DSHService: "active"})
	m.evaluate("pc1", Status{Online: true, DiskUsedPercent: 95})
	if len(got) != 4 || got[3] != "disk" {
		t.Fatalf("re-alert = %v", got)
	}
}
