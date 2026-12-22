package notify

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/store"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// phone is a pusher whose ntfy pushes land in got, with names for the ids the
// tests use.
type phone struct {
	*Pusher
	hist *History
	got  chan string
}

func newPhone(ps config.PushSettings) *phone {
	ps.NtfyURL = "https://ntfy.example/topic"
	ph := &phone{hist: NewHistory(50), got: make(chan string, 100)}
	ph.Pusher = NewPusher(func() config.Settings { return config.Settings{Push: &ps} }, ph.hist, Names{
		Account: func(id string) string { return map[string]string{"acc_1": "Work", "acc_2": "Home"}[id] },
		Machine: func(id string) string { return map[string]string{"00ff00ff00ff00ff": "HP"}[id] },
		Session: func(id string) string { return map[string]string{"ses_1": "Fix login"}[id] },
		Job:     func(_, id string) string { return map[string]string{"job_1": "Setup OpenCode"}[id] },
	})
	ph.client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(r.Body)
		ph.got <- string(b)
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})}
	return ph
}

// pushes returns what the phone received so far (call it inside a synctest
// bubble).
func (p *phone) pushes() []string {
	synctest.Wait()
	out := []string{}
	for len(p.got) > 0 {
		out = append(out, <-p.got)
	}
	return out
}

func (p *phone) want(t *testing.T, texts ...string) {
	t.Helper()
	got := p.pushes()
	if len(got) != len(texts) {
		t.Fatalf("%d pushes %q, want %d", len(got), got, len(texts))
	}
	for i, w := range texts {
		if !strings.Contains(got[i], w) {
			t.Fatalf("push %q, want it to say %q", got[i], w)
		}
		for _, id := range []string{"acc_", "00ff00", "job_", "ses_"} {
			if strings.Contains(got[i], id) {
				t.Fatalf("push %q shows an id", got[i])
			}
		}
	}
}

func accountEvent(state string) proxy.Event {
	return proxy.Event{Type: proxy.EventAccountState, AccountID: "acc_1", State: state, PrevState: "ok"}
}

func done(model string, status, tries int) proxy.Event {
	rec := &store.RequestRecord{Model: model, Status: status, AccountID: "acc_2", SessionID: "ses_1"}
	for range tries {
		rec.Tries = append(rec.Tries, store.RequestTry{AccountID: fmt.Sprintf("acc_%d", len(rec.Tries)+1), Status: 502})
	}
	return proxy.Event{Type: proxy.EventRequestDone, Request: rec}
}

func allLimited(model string) proxy.Event {
	return proxy.Event{Type: proxy.EventAllLimited, Message: "all accounts limited: next available: Work", Request: &store.RequestRecord{Model: model}}
}

func active(id, session, phase string, until time.Time) proxy.Event {
	return proxy.Event{Type: proxy.EventActive, Active: &proxy.ActiveRequest{ID: id, SessionID: session, Model: "m1", Phase: phase, Until: until}}
}

// One account on the bench is GoProxy doing its job: another one serves.
func TestABenchedAccountIsNotAnAlert(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPhone(config.PushSettings{})
		for range 5 {
			p.Handle(accountEvent("rate-limited"))
			p.Handle(accountEvent("cooldown"))
		}
		p.want(t)
		if list := p.hist.List(0); len(list) != 0 {
			t.Fatalf("history = %+v, want none", list)
		}
	})
}

// A rejected key needs the owner. Requests that were open at the same time
// are all rejected; that is one alert.
func TestARejectedKeyIsPushedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPhone(config.PushSettings{})
		p.Handle(accountEvent("invalid"))
		p.Handle(accountEvent("invalid"))
		p.want(t, "Work")
		time.Sleep(time.Hour) // the owner entered a new key, and it is wrong too
		p.Handle(accountEvent("invalid"))
		p.want(t, "Work")
	})
}

func TestAllLimitedIsPushedOnceUntilAnAccountServes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPhone(config.PushSettings{})
		for range 11 {
			p.Handle(allLimited("m1"))
			p.Handle(done("m1", 429, 0))
			time.Sleep(time.Minute)
		}
		p.Handle(allLimited("m2")) // the same outage, seen by another model
		p.want(t, "next available: Work")

		p.Handle(done("m1", 200, 1))
		p.Handle(allLimited("m1"))
		p.want(t, "All accounts limited")
	})
}

// A model that only a limited provider has stays out while other models are
// served: its retries are still the same outage.
func TestAllLimitedOtherModelsServedMeanwhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPhone(config.PushSettings{})
		p.Handle(allLimited("open-design/m1"))
		for range 5 {
			p.Handle(done("m2", 200, 1))
			p.Handle(allLimited("m1"))
		}
		p.want(t, "All accounts limited")
		p.Handle(allLimited("m2")) // now the other one is out too: news
		p.want(t, "All accounts limited")
		time.Sleep(48 * time.Hour) // nobody asked for m1 for days: a new outage
		p.Handle(done("m2", 200, 1))
		p.Handle(allLimited("m1"))
		p.want(t, "All accounts limited")
	})
}

func TestAllLimitedSaysWhenItGoesOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPhone(config.PushSettings{})
		ev := allLimited("m1")
		ev.Until = time.Now().Add(3*time.Hour + 10*time.Minute)
		p.Handle(ev)
		p.want(t, "It goes on at "+ev.Until.Local().Format("15:04")+" (in 3 h 10 min).")
	})
}

// The monitor is the one place that decides a PC is offline: a status change
// alone says nothing.
func TestAMachineUpdateIsNotAnAlert(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPhone(config.PushSettings{})
		p.Handle(proxy.Event{Type: proxy.EventMachineUpdated, MachineID: "00ff00ff00ff00ff"})
		p.want(t)
		p.Handle(proxy.Event{Type: proxy.EventMachineAlert, MachineID: "00ff00ff00ff00ff", Title: "Remote PC offline", Message: "HP does not answer"})
		p.want(t, "Remote PC offline\nHP does not answer")
	})
}

func TestAFailedBackupIsPushed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPhone(config.PushSettings{})
		p.Handle(proxy.Event{Type: proxy.EventBackupFailed, Message: "The folder /mnt/usb does not exist."})
		p.want(t, "Nightly backup failed\nThe folder /mnt/usb does not exist.")
	})
}

func TestJobPushesUseNamesAndCanBeTurnedOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		job := proxy.Event{Type: proxy.EventMachineJob, MachineID: "00ff00ff00ff00ff", JobID: "job_1", Done: true}
		p := newPhone(config.PushSettings{})
		p.Handle(job)
		p.want(t, "HP: Setup OpenCode failed")
		job.OK = true
		p.Handle(job)
		p.want(t, "HP: Setup OpenCode finished")

		off := newPhone(config.PushSettings{SkipJobs: true})
		off.Handle(job)
		off.want(t)
		if list := off.hist.List(0); len(list) != 1 {
			t.Fatalf("history = %+v, want the job in the bell", list)
		}
	})
}

func TestOnlyARealFailureAfterFailoverIsPushed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPhone(config.PushSettings{})
		p.Handle(done("m1", 499, 2)) // the user pressed stop
		p.Handle(done("m1", 429, 2)) // all limited has its own alert
		p.Handle(done("m1", 502, 1)) // no failover
		p.Handle(done("m1", 200, 3))
		p.want(t)
		p.Handle(done("m1", 502, 2))
		p.want(t, "m1 failed after 2 tries, last on Home (HTTP 502)")
	})
}

func TestAWaitingRequestIsPushedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPhone(config.PushSettings{WaitMinutes: 10})
		until := time.Now().Add(2 * time.Hour)
		p.Handle(active("r1", "ses_1", "paused_peak", until))
		p.Handle(proxy.Event{Type: proxy.EventSessionWaiting, SessionID: "ses_1", Message: "paused for peak hours until 2000-01-01T02:00:00Z"})
		time.Sleep(9 * time.Minute)
		p.Handle(active("r2", "ses_1", "paused_peak", until)) // a second request does not start over
		p.want(t)
		time.Sleep(2 * time.Minute)
		p.want(t, "\"Fix login\" has waited 10 min: paused for peak hours. It goes on at "+until.Local().Format("15:04"))
		time.Sleep(time.Hour)
		p.want(t)
	})
}

// Without a session id (Codex, plain API clients) the request itself is what
// waits.
func TestAWaitForQuotaWithoutASessionIsPushed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPhone(config.PushSettings{WaitMinutes: 10})
		p.Handle(active("r1", "", "quota_wait", time.Now().Add(time.Hour)))
		p.Handle(active("r2", "", "quota_wait", time.Now().Add(time.Hour)))
		p.Handle(active("r2", "", "done", time.Time{}))
		time.Sleep(11 * time.Minute)
		p.want(t, "A request for m1 has waited 10 min: no account can take it yet.")
	})
}

func TestARequestThatGoesOnIsNotWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPhone(config.PushSettings{WaitMinutes: 10})
		until := time.Now().Add(time.Hour)
		wait := func(id string) {
			p.Handle(active(id, "ses_1", "paused_peak", until))
			p.Handle(proxy.Event{Type: proxy.EventSessionWaiting, SessionID: "ses_1", Message: "paused"})
		}
		// The pause ended after 5 minutes; the reply then streams for long.
		wait("r1")
		time.Sleep(5 * time.Minute)
		p.Handle(active("r1", "ses_1", "uploading", time.Time{}))
		time.Sleep(time.Hour)
		p.want(t)

		// Another request of the session (its title, on another model) goes
		// through: r2 still waits.
		wait("r2")
		p.Handle(active("r3", "ses_1", "streaming", time.Time{}))
		p.Handle(done("m2", 200, 1))
		p.Handle(active("r3", "ses_1", "done", time.Time{}))
		time.Sleep(11 * time.Minute)
		p.want(t, "has waited 10 min")

		// Only the session event is known: the finished request ends it.
		q := newPhone(config.PushSettings{WaitMinutes: 10})
		q.Handle(proxy.Event{Type: proxy.EventSessionWaiting, SessionID: "ses_1", Message: "paused"})
		q.Handle(done("m1", 200, 1))
		time.Sleep(time.Hour)
		q.want(t)
	})
}

func TestTheWaitAlertCanBeTurnedOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPhone(config.PushSettings{WaitMinutes: -1})
		p.Handle(active("r1", "ses_1", "quota_wait", time.Now().Add(time.Hour)))
		time.Sleep(time.Hour)
		p.want(t)
	})
}

// A second try on the same account is a retry, not a failover.
func TestARetryOnTheSameAccountIsNoFailover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newPhone(config.PushSettings{})
		ev := done("m1", 502, 3)
		for i := range ev.Request.Tries {
			ev.Request.Tries[i].AccountID = "acc_1"
		}
		p.Handle(ev)
		if got := p.hist.List(10); len(got) != 0 {
			t.Errorf("alerts: %+v", got)
		}
		p.Handle(done("m1", 502, 2))
		if got := p.hist.List(10); len(got) != 1 {
			t.Errorf("%d alerts for a failed failover, want 1", len(got))
		}
	})
}

// GoProxy's own watchers are always there; they must not look like an open web
// UI, for which the providers are polled every 15 seconds.
func TestWatchersAreNoOpenWebUI(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		bus := proxy.NewEventBus()
		p := newPhone(config.PushSettings{})
		go p.Watch(ctx, bus)
		go NewDesktop(func() bool { return false }).Watch(ctx, bus)
		synctest.Wait()
		if n := bus.Subscribers(); n != 0 {
			t.Errorf("%d subscribers without a web UI", n)
		}
		bus.Publish(accountEvent("invalid"))
		synctest.Wait()
		if got := p.hist.List(10); len(got) != 1 {
			t.Errorf("the watcher got %d events, want 1", len(got))
		}
		_, leave := bus.Subscribe()
		if n := bus.Subscribers(); n != 1 {
			t.Errorf("%d subscribers with one web UI", n)
		}
		leave()
		cancel()
		synctest.Wait()
		if n := bus.Subscribers(); n != 0 {
			t.Errorf("%d subscribers at the end", n)
		}
	})
}
