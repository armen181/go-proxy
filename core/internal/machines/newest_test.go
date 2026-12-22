package machines

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

func TestOlderVersion(t *testing.T) {
	up := []string{"0.0.0-beta-9999", "0.0.0-beta-17236", "0.3.0-alpha.1", "0.3.0-rc.4", "0.3.0-rc.10", "0.3.0", "0.3.1", "0.10.0", "2.5.10", "2.6.7", "10.0.0"}
	for i, a := range up {
		for j, b := range up {
			if got := olderVersion(a, b); got != (i < j) {
				t.Errorf("olderVersion(%s, %s) = %v", a, b, got)
			}
		}
		// Without both numbers nothing is known.
		if olderVersion("", a) || olderVersion(a, "") {
			t.Errorf("an unknown version counts as older or newer than %s", a)
		}
	}
}

// fakeNewest serves the two "newest version" addresses and counts the calls.
func fakeNewest(t *testing.T, svc *Service, opencode, dsh string) *int {
	t.Helper()
	calls := new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		switch r.URL.Path {
		case "/opencode":
			_, _ = w.Write([]byte(`{"channel":"latest","version":"` + opencode + `"}`))
		case "/dsh":
			_, _ = w.Write([]byte(`{"next":"9.9.9","latest":"` + dsh + `"}`))
		}
	}))
	t.Cleanup(srv.Close)
	svc.newestFrom = NewestURLs{Opencode: srv.URL + "/opencode", DSH: srv.URL + "/dsh"}
	return calls
}

// The newest versions are asked once a day and only for the owner of a Remote
// PC; a PC with an older one says so, and an odd answer is not shown.
func TestNewestVersions(t *testing.T) {
	af := newDSHVersionsFixture(t)
	calls := fakeNewest(t, af.svc, "2.6.7", "0.3.1")
	now := time.Now()
	af.svc.now = func() time.Time { return now }
	af.svc.Check(t.Context(), af.machineID)
	ctx := context.Background()
	af.svc.refreshNewest(ctx)
	af.svc.refreshNewest(ctx)
	if *calls != 2 {
		t.Fatalf("%d calls, want one for each program", *calls)
	}
	if v, _ := af.svc.Get(af.machineID); v.DSHUpdate != "0.3.1" || v.OpencodeUpdate != "2.6.7" {
		t.Fatalf("updates %q %q (has %q %q)", v.OpencodeUpdate, v.DSHUpdate, v.Status.OpencodeVersion, v.Status.DSHVersion)
	}
	now = now.Add(25 * time.Hour)
	*calls = 0
	af.svc.refreshNewest(ctx)
	if *calls != 2 {
		t.Fatalf("%d calls a day later", *calls)
	}

	fakeNewest(t, af.svc, `<b>1</b>`, "")
	now = now.Add(25 * time.Hour)
	af.svc.refreshNewest(ctx)
	if n := af.svc.Newest(); n.Opencode != "2.6.7" || n.DSH != "0.3.1" {
		t.Fatalf("an unusable answer replaced the last good one: %+v", n)
	}

	calls = fakeNewest(t, af.svc, "3.0.0", "3.0.0")
	if _, err := af.live.Update(func(c *config.Config) error { c.Machines = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	now = now.Add(25 * time.Hour)
	af.svc.refreshNewest(ctx)
	if *calls != 0 {
		t.Fatal("asked without a Remote PC")
	}
}

// Update everything brings opencode and dsh up to date in one job, and says
// what was already new.
func TestUpdateAll(t *testing.T) {
	af := newDSHVersionsFixture(t)
	fakeNewest(t, af.svc, testOpencodeVersion(t, af), "0.3.1")
	af.svc.refreshNewest(context.Background())
	job := af.mustRun(t, ActionUpdateAll, ActionParams{})
	out := strings.Join(job.Lines, "\n")
	if _, use := af.versions(t); use != "0.3.1" || !strings.Contains(out, "is the newest version") {
		t.Fatalf("in use %q\n%s", use, out)
	}
	// The end says what the PC has now: the page shows the last line.
	if last := job.Lines[len(job.Lines)-1]; last != "Now opencode 2.5.1, DSH 0.3.1" {
		t.Fatalf("last line %q", last)
	}
	if strings.Contains(af.calls(t), "upgrade") {
		t.Fatal("upgraded an opencode that is the newest")
	}

	// Nothing to do: the web UI is not restarted for it.
	af.put(t, ".dsh-test-calls", "")
	af.mustRun(t, ActionUpdateAll, ActionParams{})
	if calls := af.readHome(t, ".dsh-test-calls"); strings.Contains(calls, "restart") {
		t.Fatalf("restarted without a reason: %s", calls)
	}

	// A version this PC went back from is left alone, a newer one is not.
	af.mustRun(t, ActionDSHRollback, ActionParams{})
	job = af.mustRun(t, ActionUpdateAll, ActionParams{})
	if _, use := af.versions(t); use != "0.3.0" || !strings.Contains(strings.Join(job.Lines, "\n"), "went back from 0.3.1") {
		t.Fatalf("in use %q\n%s", use, strings.Join(job.Lines, "\n"))
	}
	af.latest(t, "0.3.2")
	fakeNewest(t, af.svc, testOpencodeVersion(t, af), "0.3.2")
	af.svc.newestNext = time.Time{}
	af.svc.refreshNewest(context.Background())
	af.mustRun(t, ActionUpdateAll, ActionParams{})
	if _, use := af.versions(t); use != "0.3.2" {
		t.Fatalf("in use %q", use)
	}
}

func testOpencodeVersion(t *testing.T, af *actFixture) string {
	t.Helper()
	st := af.svc.Check(t.Context(), af.machineID)
	if st.OpencodeVersion == "" {
		t.Fatal("no opencode on the fake PC")
	}
	return st.OpencodeVersion
}

// One program's failure does not keep the other from its update.
func TestUpdateAllGoesOnAfterAFailure(t *testing.T) {
	af := newDSHVersionsFixture(t)
	fakeNewest(t, af.svc, "99.0.0", "0.3.1")
	af.svc.refreshNewest(context.Background())
	af.writeCtl(t, "upgrade-fails", "x")
	job := af.run(t, ActionUpdateAll, ActionParams{})
	if job.OK || !strings.Contains(job.Error, "opencode update failed") {
		t.Fatalf("ok=%v %q\n%s", job.OK, job.Error, strings.Join(job.Lines, "\n"))
	}
	if _, use := af.versions(t); use != "0.3.1" {
		t.Fatalf("dsh in use %q", use)
	}
}

// GoProxy's own part on a PC (models, limits, plugin) follows GoProxy without
// a button: the monitor writes it when it is not what this GoProxy would
// write, and only then.
func TestMonitorKeepsGoProxysPartUpToDate(t *testing.T) {
	af := newDSHVersionsFixture(t)
	m := monitorOf(af.svc, new([]string))
	client := af.home(dshPluginDir + "/client.js")
	round := func() {
		t.Helper()
		m.runOnce(context.Background())
		deadline := time.Now().Add(10 * time.Second)
		for r, _ := af.svc.openJobs(af.machineID); r != nil; r, _ = af.svc.openJobs(af.machineID) {
			if time.Now().After(deadline) {
				t.Fatal("the job does not end")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	round()
	if err := os.WriteFile(client, []byte("// mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	round()
	if got := af.readHome(t, dshPluginDir+"/client.js"); got != "// mine\n" {
		t.Fatal("written again though GoProxy's part did not change")
	}

	// An older GoProxy wrote it (no mark), or this one has news.
	if err := os.Remove(af.home(dshRevFile)); err != nil {
		t.Fatal(err)
	}
	af.put(t, ".dsh-test-calls", "")
	round()
	want, _ := dshPluginFS.ReadFile("dshplugin/client.js")
	if got := af.readHome(t, dshPluginDir+"/client.js"); got != string(want) {
		t.Fatal("GoProxy's part stayed old")
	}
	if calls := af.readHome(t, ".dsh-test-calls"); strings.Contains(calls, "restart") {
		t.Fatalf("a restart nobody asked for: %s", calls)
	}

	// A PC where it cannot be written is not tried on every round.
	if err := os.Remove(af.home(dshRevFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(af.home(".dsh/cordis.patch.yml"), []byte("a: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	af.svc.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	before := len(af.svc.Activity(af.machineID))
	round()
	round()
	round()
	if n := len(af.svc.Activity(af.machineID)) - before; n != 1 {
		t.Fatalf("%d tries in 3 rounds", n)
	}
}

// The mark on the PC changes with everything GoProxy writes there.
func TestDSHPartMark(t *testing.T) {
	af := newDSHVersionsFixture(t)
	mark := func(def string) string {
		t.Helper()
		p, err := af.svc.dshPartFor(t.Context(), af.stored(t), net.IPv4(192, 168, 1, 20), af.dshUser(t).ID, def)
		if err != nil {
			t.Fatal(err)
		}
		rev, err := p.rev()
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	first := mark("glm-5.1")
	if mark("glm-5.1") != first {
		t.Fatal("the mark is not stable")
	}
	if mark("deepseek-v4.1-flash") == first {
		t.Fatal("another default model has the same mark")
	}
	old := dshPluginFiles
	t.Cleanup(func() { dshPluginFiles = old })
	dshPluginFiles = old[:2]
	if mark("glm-5.1") == first {
		t.Fatal("another plugin has the same mark")
	}
}
