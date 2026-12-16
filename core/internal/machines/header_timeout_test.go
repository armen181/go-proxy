//go:build !windows

package machines

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// pcTimeoutFixture is a connected PC whose opencode loads the sign-in config
// GoProxy serves (served_timeout in the control dir, written at each check).
func pcTimeoutFixture(t *testing.T) *actFixture {
	t.Helper()
	af := connected(t)
	f := af
	f.svc.SetOpencodeDeps(OpencodeDeps{
		Users:     af.users,
		Devices:   af.devices,
		Server:    func(net.IP) string { return af.server },
		Workspace: func() string { return "GoProxy" },
		SeedModels: func(ids []string) {
			af.seeded = append(af.seeded, ids)
		},
		Offered: func(_ context.Context, uid string) []string {
			ids, _ := f.svc.ModelsForUser(uid)
			return ids
		},
		HeaderTimeout: func(uid string) int {
			c := f.svc.live.Get()
			sec := config.UserHeaderTimeoutSec(c.Settings.Opencode, c.Machines, uid)
			af.writeCtl(t, "served_timeout", strconv.Itoa(sec*1000))
			return sec
		},
	})
	return af
}

func TestSetHeaderTimeoutStoresPerPC(t *testing.T) {
	af := newActFixture(t)
	if err := af.svc.SetHeaderTimeout(af.machineID, 1200); err != nil {
		t.Fatal(err)
	}
	if got := af.pc(t).HeaderTimeoutSec; got != 1200 {
		t.Fatalf("stored = %d, want 1200", got)
	}
	for _, bad := range []int{1, 59, 3601, -5} {
		if err := af.svc.SetHeaderTimeout(af.machineID, bad); err == nil {
			t.Errorf("SetHeaderTimeout(%d) accepted", bad)
		}
	}
	if got := af.pc(t).HeaderTimeoutSec; got != 1200 {
		t.Fatalf("a rejected value changed the stored one: %d", got)
	}
	if err := af.svc.SetHeaderTimeout(af.machineID, 0); err != nil {
		t.Fatal(err)
	}
	if got := af.pc(t).HeaderTimeoutSec; got != 0 {
		t.Fatalf("0 should follow the general value, stored %d", got)
	}
}

func TestHeaderTimeoutActionRestartsAndChecks(t *testing.T) {
	af := pcTimeoutFixture(t)
	if err := af.svc.SetHeaderTimeout(af.machineID, 1200); err != nil {
		t.Fatal(err)
	}
	job := af.run(t, ActionHeaderTimeout, ActionParams{})
	if !job.OK {
		t.Fatalf("job: %s\n%s", job.Error, strings.Join(job.Lines, "\n"))
	}
	if n := strings.Count(af.calls(t), "service restart"); n != 1 {
		t.Errorf("restarts = %d, want 1", n)
	}
	want := "opencode on " + af.pc(t).Name + " now waits up to 20 minutes for the first answer."
	if last := job.Lines[len(job.Lines)-1]; last != want {
		t.Errorf("last line = %q, want %q", last, want)
	}
}

func TestHeaderTimeoutActionFailsWhenNotLive(t *testing.T) {
	af := pcTimeoutFixture(t)
	af.svc.liveWait = 300 * time.Millisecond
	af.writeCtl(t, "stale", "")
	if err := af.svc.SetHeaderTimeout(af.machineID, 900); err != nil {
		t.Fatal(err)
	}
	job := af.run(t, ActionHeaderTimeout, ActionParams{})
	if job.OK || !strings.Contains(job.Error, "does not answer") {
		t.Fatalf("ok %v, error %q; want a not-live failure", job.OK, job.Error)
	}
}

// A PC that is offline keeps the stored value; the answer says when it applies.
func TestHeaderTimeoutActionOfflinePC(t *testing.T) {
	af := pcTimeoutFixture(t)
	if err := af.svc.SetHeaderTimeout(af.machineID, 900); err != nil {
		t.Fatal(err)
	}
	if err := af.svc.updateMachine(af.machineID, func(m *config.Machine) { m.Port = 1 }); err != nil {
		t.Fatal(err)
	}
	job := af.run(t, ActionHeaderTimeout, ActionParams{})
	if !job.OK || !strings.Contains(strings.Join(job.Lines, "\n"), "next start of opencode") {
		t.Fatalf("ok %v, error %q, lines %v", job.OK, job.Error, job.Lines)
	}
	if got := af.pc(t).HeaderTimeoutSec; got != 900 {
		t.Fatalf("stored = %d, want 900", got)
	}
}

// opencode missing on the PC: stored, and applies at its next start. The fake
// is replaced by a stub that reports "not installed"; removing it would let the
// PC's PATH (which also has /usr/bin) reach a real opencode.
func TestHeaderTimeoutActionNotInstalled(t *testing.T) {
	af := pcTimeoutFixture(t)
	stub := "#!/bin/sh\nexit 3\n"
	if err := os.WriteFile(filepath.Join(af.srv.Bin, "opencode"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := af.svc.SetHeaderTimeout(af.machineID, 900); err != nil {
		t.Fatal(err)
	}
	job := af.run(t, ActionHeaderTimeout, ActionParams{})
	if !job.OK || !strings.Contains(strings.Join(job.Lines, "\n"), "next start of opencode") {
		t.Fatalf("ok %v, error %q, lines %v", job.OK, job.Error, job.Lines)
	}
	if strings.Contains(af.calls(t), "service restart") {
		t.Error("restarted a missing opencode")
	}
}
