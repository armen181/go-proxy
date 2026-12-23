package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/guard"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/store"
)

// Names turns ids into what the owner calls things. A nil func, or an empty
// answer, gives a general word: an id says nothing on a phone.
type Names struct {
	Account func(id string) string
	Machine func(id string) string
	Session func(id string) string
	// Job is what a Remote PC job does ("Setup OpenCode").
	Job func(machineID, jobID string) string
}

func nameOr(f func(string) string, id, other string) string {
	if f != nil && id != "" {
		if n := f(id); n != "" {
			return n
		}
	}
	return other
}

const (
	// rejectedQuiet: the requests that were open when a key was rejected all
	// report it; they are one alert.
	rejectedQuiet = 10 * time.Minute
	// outageQuiet: an "all accounts limited" this long after the last one is
	// a new outage, also when nothing was asked for in between.
	outageQuiet = 24 * time.Hour
)

// Pusher watches the event bus, records what the owner must act on or wait
// for in the history and sends it to ntfy / Gotify / a generic webhook when
// configured. One account on the bench is not such a thing: another serves.
type Pusher struct {
	settings func() config.Settings
	history  *History
	names    Names
	client   *http.Client
	now      func() time.Time

	mu       sync.Mutex
	waits    map[string]*wait     // sessions (or single requests) on hold
	rejected map[string]time.Time // account id: last "key rejected" alert
	// out is when each model last found every account limited, until it is
	// served again; served tells that any request was, since the last alert.
	out     map[string]time.Time
	lastOut time.Time
	served  bool
	bus     *proxy.EventBus
}

// wait is one session (or a request without one) held for peak hours or
// quota. reqs are its held requests, as far as request.active named them.
type wait struct {
	timer *time.Timer
	reqs  map[string]bool
}

// NewPusher builds a notifier. settings is read on every event, so a saved
// change applies without a restart.
func NewPusher(settings func() config.Settings, h *History, names Names) *Pusher {
	return &Pusher{settings: settings, history: h, names: names,
		client: &http.Client{Timeout: 5 * time.Second}, now: time.Now,
		waits: map[string]*wait{}, rejected: map[string]time.Time{}, out: map[string]time.Time{}}
}

// Watch handles bus events until ctx ends.
func (p *Pusher) Watch(ctx context.Context, bus *proxy.EventBus) {
	if bus == nil {
		return
	}
	p.bus = bus
	ch, cancel := bus.Watch()
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			p.stop()
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			p.Handle(ev)
		}
	}
}

func (p *Pusher) stop() {
	p.mu.Lock()
	for key, w := range p.waits {
		w.timer.Stop()
		delete(p.waits, key)
	}
	p.mu.Unlock()
}

func (p *Pusher) pushSettings() *config.PushSettings {
	if p.settings == nil {
		return nil
	}
	return p.settings().Push
}

// Handle processes one bus event.
func (p *Pusher) Handle(ev proxy.Event) {
	switch ev.Type {
	case proxy.EventAllLimited:
		if p.newOutage(ev) {
			msg := strings.TrimPrefix(ev.Message, "all accounts limited: ")
			p.emit(Entry{Type: ev.Type, Title: "All accounts limited", Message: msg + p.goesOn(ev.Until), Severity: "error"})
		}
	case proxy.EventCacheBlocked:
		p.emit(Entry{Type: ev.Type, Title: "Session stopped (cache guard)", Message: ev.Message, Severity: "warn"})
	case proxy.EventAccountState:
		if ev.State == "invalid" && ev.PrevState != ev.State && p.newRejection(ev.AccountID) {
			p.emit(Entry{Type: ev.Type, Title: "Account key rejected",
				Message:  nameOr(p.names.Account, ev.AccountID, "An account") + ": the provider does not accept its key. Enter a new one in Accounts.",
				Severity: "error", AccountID: ev.AccountID})
		}
	case proxy.EventMachineJob:
		if ev.Done {
			p.jobEnded(ev)
		}
	case proxy.EventMachineAlert:
		title := ev.Title
		if title == "" {
			title = "Remote PC alert"
		}
		p.emit(Entry{Type: ev.Type, Title: title, Message: ev.Message, Severity: "error", MachineID: ev.MachineID})
	case proxy.EventBackupFailed:
		p.emit(Entry{Type: ev.Type, Title: "Nightly backup failed", Message: ev.Message, Severity: "error"})
	case proxy.EventSessionWaiting:
		if ev.SessionID != "" {
			why := ev.Message
			if ev.Until.After(p.now()) {
				why += "." + p.goesOn(ev.Until)
			}
			p.startWait(ev.SessionID, "", ev.SessionID, "", why)
		}
	case proxy.EventActive:
		if ev.Active != nil {
			p.activeChanged(*ev.Active)
		}
	case proxy.EventRequestDone:
		if ev.Request != nil {
			p.requestDone(*ev.Request)
		}
	}
}

// newOutage reports whether an "all accounts limited" event is news. Every
// retry of every waiting client raises one, so the owner is told once, until
// an account serves again.
func (p *Pusher) newOutage(ev proxy.Event) bool {
	model := ""
	if ev.Request != nil {
		model = bareModel(ev.Request.Model)
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	last, told := p.out[model]
	// A model only one provider has can be out for days while others are
	// served; its own retries are never news.
	repeat := model != "" && told && now.Sub(last) < outageQuiet ||
		!p.lastOut.IsZero() && !p.served && now.Sub(p.lastOut) < outageQuiet
	p.out[model], p.lastOut = now, now
	if repeat {
		return false
	}
	p.served = false
	return true
}

func bareModel(m string) string {
	return m[strings.LastIndex(m, "/")+1:]
}

func (p *Pusher) newRejection(accountID string) bool {
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	last, ok := p.rejected[accountID]
	p.rejected[accountID] = now
	return !ok || now.Sub(last) >= rejectedQuiet
}

func (p *Pusher) jobEnded(ev proxy.Event) {
	what := "a job"
	if p.names.Job != nil {
		if n := p.names.Job(ev.MachineID, ev.JobID); n != "" {
			what = n
		}
	}
	e := Entry{Type: ev.Type, Title: "Remote PC job done", Severity: "info", MachineID: ev.MachineID,
		Message: nameOr(p.names.Machine, ev.MachineID, "A Remote PC") + ": " + what + " finished"}
	if !ev.OK {
		e.Title, e.Severity = "Remote PC job failed", "error"
		e.Message = strings.TrimSuffix(e.Message, "finished") + "failed"
	}
	if ps := p.pushSettings(); ps != nil && ps.SkipJobs {
		p.record(e)
		return
	}
	p.emit(e)
}

// requestDone re-arms the "all limited" alert when an account served, and
// alerts for a request that failed on more than one account. A usage limit
// (429) has its own alert.
func (p *Pusher) requestDone(rec store.RequestRecord) {
	p.mu.Lock()
	if rec.Status >= 200 && rec.Status < 400 && rec.AccountID != "" {
		delete(p.out, bareModel(rec.Model))
		p.served = true
	}
	p.mu.Unlock()
	p.endWait(rec.SessionID, "")
	if !rec.Failed() || rec.Failovers() == 0 || rec.Status == http.StatusTooManyRequests {
		return
	}
	msg := fmt.Sprintf("%s failed after %d tries", rec.Model, len(rec.Tries))
	if n := nameOr(p.names.Account, rec.AccountID, ""); n != "" {
		msg += ", last on " + n
	}
	p.emit(Entry{Type: "request.failed", Title: "Request failed after failover",
		Message: fmt.Sprintf("%s (HTTP %d)", msg, rec.Status), Severity: "error", AccountID: rec.AccountID})
}

// activeChanged follows a request in and out of a hold. A request without a
// session (Codex, plain API clients) waits on its own.
func (p *Pusher) activeChanged(a proxy.ActiveRequest) {
	key := a.SessionID
	if key == "" {
		key = "request " + a.ID
	}
	switch a.Phase {
	case "paused_peak":
		p.startWait(key, a.ID, a.SessionID, a.Model, "paused for peak hours."+p.goesOn(a.Until))
	case "quota_wait":
		p.startWait(key, a.ID, a.SessionID, a.Model, "no account can take it yet."+p.goesOn(a.Until))
	default:
		p.endWait(key, a.ID)
	}
}

// startWait starts the clock of a hold. More requests of the same session
// join the running one: the owner is told once, counted from the first.
func (p *Pusher) startWait(key, reqID, sessionID, model, why string) {
	after := p.pushSettings().EffectiveWait()
	if after <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.waits[key]
	if w == nil {
		w = &wait{reqs: map[string]bool{}}
		p.waits[key] = w
		w.timer = time.AfterFunc(after, func() {
			p.mu.Lock()
			still := p.waits[key] == w
			p.mu.Unlock()
			if !still {
				return
			}
			who := "A session"
			if model != "" {
				who = "A request for " + model
			}
			if n := nameOr(p.names.Session, sessionID, ""); n != "" {
				who = "\"" + n + "\""
			}
			p.emit(Entry{Type: proxy.EventSessionWaiting, Title: "Session waiting", Severity: "warn", SessionID: sessionID,
				Message: fmt.Sprintf("%s has waited %d min: %s", who, int(after.Minutes()), why)})
		})
	}
	if reqID != "" {
		w.reqs[reqID] = true
	}
}

// endWait takes a request out of its hold and stops the clock when none is
// left. Another request of the session (reqID "" when request.done does not
// tell which) leaves the held ones waiting.
func (p *Pusher) endWait(key, reqID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.waits[key]
	if w == nil {
		return
	}
	delete(w.reqs, reqID)
	if len(w.reqs) == 0 {
		w.timer.Stop()
		delete(p.waits, key)
	}
}

// goesOn is " It goes on at 14:20 (in 3 h 10 min)." for a time ahead, with
// the day when it is not today, else "".
func (p *Pusher) goesOn(at time.Time) string {
	now := p.now()
	if !at.After(now) {
		return ""
	}
	layout := "15:04"
	if at.Local().Format(time.DateOnly) != now.Local().Format(time.DateOnly) {
		layout = "Mon 2 Jan 15:04"
	}
	left := int(at.Sub(now).Round(time.Minute).Minutes())
	in := fmt.Sprintf("%d min", left)
	if left >= 60 {
		in = fmt.Sprintf("%d h %d min", left/60, left%60)
	}
	return " It goes on at " + at.Local().Format(layout) + " (in " + in + ")."
}

// record puts the entry in the history and announces it on SSE.
func (p *Pusher) record(e Entry) Entry {
	if e.Time.IsZero() {
		e.Time = p.now()
	}
	if p.history != nil {
		p.history.Add(e)
	}
	if p.bus != nil {
		p.bus.Publish(proxy.Event{Type: proxy.EventNotification, Message: e.Message, Title: e.Title, Severity: e.Severity,
			AccountID: e.AccountID, MachineID: e.MachineID, SessionID: e.SessionID})
	}
	return e
}

// emit records the entry and pushes it to every configured channel. Push
// failures are logged without the secret URL.
func (p *Pusher) emit(e Entry) {
	e = p.record(e)
	if ps := p.pushSettings(); ps.PushEnabled() {
		go guard.Do("push notification", func() { p.push(ps, e) })
	}
}

func (p *Pusher) push(ps *config.PushSettings, e Entry) {
	body := e.Title + "\n" + e.Message
	if ps.NtfyURL != "" {
		p.post(ps.NtfyURL, "text/plain", []byte(body), map[string]string{
			"Title": e.Title, "Priority": "high", "Tags": "goproxy",
		})
	}
	if ps.GotifyURL != "" {
		payload, _ := json.Marshal(map[string]any{"title": e.Title, "message": e.Message, "priority": 5})
		p.post(strings.TrimRight(ps.GotifyURL, "/")+"/message", "application/json", payload, map[string]string{
			"X-Gotify-Key": ps.GotifyToken,
		})
	}
	if ps.WebhookURL != "" {
		payload, _ := json.Marshal(e)
		p.post(ps.WebhookURL, "application/json", payload, nil)
	}
}

func (p *Pusher) post(url, contentType string, body []byte, headers map[string]string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		log.Printf("notify: invalid push URL")
		return
	}
	req.Header.Set("Content-Type", contentType)
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := p.client.Do(req)
	if err != nil {
		log.Printf("notify: push failed")
		return
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		log.Printf("notify: push answered HTTP %d", resp.StatusCode)
	}
}
