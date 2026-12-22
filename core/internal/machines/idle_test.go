package machines

import (
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// workFake says what the PC's programs are doing.
type workFake struct {
	mu sync.Mutex
	by map[string]Work
}

func (w *workFake) set(user string, x Work) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.by[user] = x
}

func newIdleFixture(t *testing.T) (*actFixture, *workFake, string) {
	t.Helper()
	af := newDSHFixture(t)
	setUpDSH(t, af)
	w := &workFake{by: map[string]Work{}}
	d := af.svc.opencodeDeps()
	d.Work = func(user string) Work { w.mu.Lock(); defer w.mu.Unlock(); return w.by[user] }
	af.svc.SetOpencodeDeps(d)
	old := idlePoll
	idlePoll = 20 * time.Millisecond
	t.Cleanup(func() { idlePoll = old })
	return af, w, af.dshUser(t).ID
}

func (af *actFixture) jobNow(t *testing.T, id string) Job {
	t.Helper()
	j, ok := af.svc.Job(af.machineID, id)
	if !ok {
		t.Fatal("job not found")
	}
	return j
}

// "Restart when idle" waits until dsh has no open request and none for some
// minutes, leaves the PC free for other actions meanwhile, and then runs.
func TestActionWaitsUntilIdle(t *testing.T) {
	af, w, uid := newIdleFixture(t)
	w.set(uid, Work{Open: 1, Since: time.Now()})
	af.put(t, ".dsh-test-calls", "")
	id, err := af.svc.Start(af.machineID, ActionDSHRestart, ActionParams{WhenIdle: true})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if j := af.jobNow(t, id); !j.Waiting || j.Done {
		t.Fatalf("job %+v", j)
	}
	v, _ := af.svc.Get(af.machineID)
	if v.Job != nil || v.WaitingJob == nil || v.WaitingJob.ID != id || v.DSHWork == nil || v.DSHWork.Open != 1 {
		t.Fatalf("view: job %+v, waiting %+v, work %+v", v.Job, v.WaitingJob, v.DSHWork)
	}
	if job := af.run(t, ActionDSHLinger, ActionParams{}); !job.OK {
		t.Fatalf("the PC is blocked: %+v", job)
	}
	if _, err := af.svc.Start(af.machineID, ActionDSHUpdate, ActionParams{WhenIdle: true}); !errors.Is(err, ErrWaiting) {
		t.Fatalf("a second waiting action: %v", err)
	}

	// The request ended just now: a tool may run, the turn goes on.
	w.set(uid, Work{Ended: time.Now()})
	time.Sleep(100 * time.Millisecond)
	if j := af.jobNow(t, id); !j.Waiting {
		t.Fatal("ran between two requests of a turn")
	}
	if calls := af.readHome(t, ".dsh-test-calls"); strings.Contains(calls, "restart") {
		t.Fatalf("restarted while working: %s", calls)
	}
	w.set(uid, Work{Ended: time.Now().Add(-workQuiet - time.Second)})
	if j := waitJob(t, af.svc, af.machineID, id); !j.OK || j.Waiting {
		t.Fatalf("job %+v", j)
	}
	if v, _ := af.svc.Get(af.machineID); v.Job != nil || v.WaitingJob != nil || v.DSHWork != nil {
		t.Fatalf("after the end: job %+v, work %+v", v.Job, v.DSHWork)
	}
}

// An idle PC does not wait, and only the program the action stops counts.
func TestActionDoesNotWaitWithoutReason(t *testing.T) {
	af, w, uid := newIdleFixture(t)
	af.setConsoleUser(t, "opencode-user")
	w.set("opencode-user", Work{Open: 3})
	af.mustRun(t, ActionDSHRestart, ActionParams{WhenIdle: true})
	w.set(uid, Work{Open: 1})
	af.mustRun(t, ActionDSHRestart, ActionParams{}) // without WhenIdle nothing waits
}

// The owner can end the wait: do it now, or not at all.
func TestWaitingActionNowOrNever(t *testing.T) {
	af, w, uid := newIdleFixture(t)
	w.set(uid, Work{Open: 1})
	start := func() string {
		t.Helper()
		id, err := af.svc.Start(af.machineID, ActionDSHRestart, ActionParams{WhenIdle: true})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	id := start()
	if err := af.svc.EndWait("another", id, false); err == nil {
		t.Fatal("another PC's job")
	}
	// Cancelled while another action runs: that one keeps the PC.
	af.writeCtl(t, "slow", "x")
	af.setConsoleUser(t, "opencode-user")
	running, err := af.svc.Start(af.machineID, ActionWebUI, ActionParams{})
	if err != nil {
		t.Fatal(err)
	}
	if err := af.svc.EndWait(af.machineID, id, false); err != nil {
		t.Fatal(err)
	}
	if j := waitJob(t, af.svc, af.machineID, id); j.OK || j.Error != errWaitCancelled.Error() {
		t.Fatalf("cancelled: %+v", j)
	}
	if _, err := af.svc.Start(af.machineID, ActionDSHLinger, ActionParams{}); !errors.Is(err, ErrBusy) || af.jobNow(t, running).Done {
		t.Fatalf("a second action beside a running one: %v", err)
	}
	waitJob(t, af.svc, af.machineID, running)
	id = start()
	if err := af.svc.EndWait(af.machineID, id, true); err != nil {
		t.Fatal(err)
	}
	if j := waitJob(t, af.svc, af.machineID, id); !j.OK {
		t.Fatalf("now: %+v", j)
	}
	if err := af.svc.EndWait(af.machineID, id, false); err == nil {
		t.Fatal("ended the wait of a finished job")
	}
}

// The PC can be removed while an action waits for it.
func TestWaitingActionOfARemovedPC(t *testing.T) {
	af, w, uid := newIdleFixture(t)
	w.set(uid, Work{Open: 1})
	id, err := af.svc.Start(af.machineID, ActionDSHRestart, ActionParams{WhenIdle: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := af.svc.live.Update(func(c *config.Config) error { c.Machines = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	w.set(uid, Work{})
	if j := waitJob(t, af.svc, af.machineID, id); j.OK || j.Error != ErrNotFound.Error() {
		t.Fatalf("removed PC: %+v", j)
	}
}

// Lingering keeps the web UI running after the user logs out of the PC.
func TestDSHLinger(t *testing.T) {
	af := newDSHFixture(t)
	setUpDSH(t, af)
	loginctl := func(body string) {
		t.Helper()
		if err := os.WriteFile(af.srv.Bin+"/loginctl", []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	loginctl("case \"$1\" in enable-linger) : > \"$HOME/.linger\";; *) [ -e \"$HOME/.linger\" ] && echo yes || echo no;; esac\n")
	if st := af.svc.Check(t.Context(), af.machineID); !st.DSHStopsAtLogout {
		t.Fatalf("not seen: %+v", st)
	}
	af.mustRun(t, ActionDSHLinger, ActionParams{})
	if v, _ := af.svc.Get(af.machineID); v.Status.DSHStopsAtLogout {
		t.Fatal("still off after the fix")
	}
	// A PC that asks for its administrator: say what to do.
	loginctl("[ \"$1\" = enable-linger ] && exit 1\necho no\n")
	if job := af.run(t, ActionDSHLinger, ActionParams{}); job.OK || !strings.Contains(job.Error, "sudo loginctl enable-linger") {
		t.Fatalf("%+v", job)
	}
	// No answer is not "off".
	loginctl("exit 1\n")
	if st := af.svc.Check(t.Context(), af.machineID); st.DSHStopsAtLogout {
		t.Fatal("no answer taken for off")
	}
}

// The hook feeds the notifications. What the owner cancelled and what GoProxy
// does by itself is no news; the page still hears that the job moved.
func TestQuietJobs(t *testing.T) {
	af, w, uid := newIdleFixture(t)
	var mu sync.Mutex
	ends, moves := 0, 0
	af.svc.SetJobHook(func(_, _ string, done, _ bool) {
		mu.Lock()
		defer mu.Unlock()
		if done {
			ends++
		} else {
			moves++
		}
	})
	got := func() (int, int) { mu.Lock(); defer mu.Unlock(); return ends, moves }
	w.set(uid, Work{Open: 1})
	id, err := af.svc.Start(af.machineID, ActionDSHRestart, ActionParams{WhenIdle: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := af.svc.EndWait(af.machineID, id, false); err != nil {
		t.Fatal(err)
	}
	waitJob(t, af.svc, af.machineID, id)
	deadline := time.Now().Add(2 * time.Second)
	for _, m := got(); m == 0 && time.Now().Before(deadline); _, m = got() {
		time.Sleep(5 * time.Millisecond)
	}
	if e, m := got(); e != 0 || m == 0 {
		t.Fatalf("cancelled: %d ends, %d other events", e, m)
	}
	af.mustRun(t, ActionDSHRefresh, ActionParams{Quiet: true})
	time.Sleep(20 * time.Millisecond)
	if e, _ := got(); e != 0 {
		t.Fatalf("GoProxy's own refresh was announced")
	}
	af.mustRun(t, ActionDSHLinger, ActionParams{})
	time.Sleep(20 * time.Millisecond)
	if e, _ := got(); e != 1 {
		t.Fatalf("%d ends for one job of the owner", e)
	}
}

// The page shows both: the action that runs and the one that waits.
func TestRunningAndWaitingJob(t *testing.T) {
	af, w, uid := newIdleFixture(t)
	w.set(uid, Work{Open: 1})
	waits, err := af.svc.Start(af.machineID, ActionDSHRestart, ActionParams{WhenIdle: true})
	if err != nil {
		t.Fatal(err)
	}
	af.writeCtl(t, "slow", "x")
	runs, err := af.svc.Start(af.machineID, ActionWebUI, ActionParams{})
	if err != nil {
		t.Fatal(err)
	}
	v, _ := af.svc.Get(af.machineID)
	if v.Job == nil || v.Job.ID != runs || v.WaitingJob == nil || v.WaitingJob.ID != waits {
		t.Fatalf("job %+v, waiting %+v", v.Job, v.WaitingJob)
	}
	waitJob(t, af.svc, af.machineID, runs)
	if v, _ = af.svc.Get(af.machineID); v.Job != nil || v.WaitingJob == nil {
		t.Fatalf("after it: job %+v, waiting %+v", v.Job, v.WaitingJob)
	}
	if err := af.svc.EndWait(af.machineID, waits, false); err != nil {
		t.Fatal(err)
	}
	waitJob(t, af.svc, af.machineID, waits)
}
