package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
)

// Pusher watches the event bus, records notification-worthy events in the
// history and sends them to ntfy / Gotify / a generic webhook when configured.
type Pusher struct {
	settings func() config.Settings
	history  *History
	online   func(machineID string) bool // nil: treat as online
	client   *http.Client
	now      func() time.Time

	mu      sync.Mutex
	pending map[string]*time.Timer // session waiting alert
	offline map[string]bool        // PCs already alerted offline
	bus     *proxy.EventBus
}

// NewPusher builds a notifier. settings is read on every event, so a saved
// change applies without a restart.
func NewPusher(settings func() config.Settings, h *History, online func(string) bool) *Pusher {
	return &Pusher{settings: settings, history: h, online: online,
		client: &http.Client{Timeout: 5 * time.Second}, now: time.Now,
		pending: map[string]*time.Timer{}, offline: map[string]bool{}}
}

// Watch handles bus events until ctx ends.
func (p *Pusher) Watch(ctx context.Context, bus *proxy.EventBus) {
	if bus == nil {
		return
	}
	p.bus = bus
	ch, cancel := bus.Subscribe()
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
	for id, t := range p.pending {
		t.Stop()
		delete(p.pending, id)
	}
	p.mu.Unlock()
}

// Handle processes one bus event.
func (p *Pusher) Handle(ev proxy.Event) {
	switch ev.Type {
	case proxy.EventAllLimited:
		p.emit(Entry{Type: ev.Type, Title: "All accounts limited", Message: ev.Message, Severity: "error"})
	case proxy.EventCacheBlocked:
		p.emit(Entry{Type: ev.Type, Title: "Session stopped (cache guard)", Message: ev.Message, Severity: "warn"})
	case proxy.EventAccountState:
		if ev.State == ev.PrevState || ev.State == "" || ev.AccountID == "" {
			return
		}
		if ev.State == "rate-limited" || ev.State == "invalid" || ev.State == "cooldown" {
			p.emit(Entry{Type: ev.Type, Title: "Account " + ev.State, Message: "account " + ev.AccountID + " is " + ev.State,
				Severity: "warn", AccountID: ev.AccountID})
		}
	case proxy.EventMachineJob:
		if !ev.Done {
			return
		}
		title := "Remote PC job done"
		sev := "info"
		if !ev.OK {
			title = "Remote PC job failed"
			sev = "error"
		}
		p.emit(Entry{Type: ev.Type, Title: title, Message: "machine " + ev.MachineID + " job " + ev.JobID, Severity: sev, MachineID: ev.MachineID})
	case proxy.EventMachineAlert:
		p.emit(Entry{Type: ev.Type, Title: "Remote PC alert", Message: ev.Message, Severity: "error", MachineID: ev.MachineID})
	case proxy.EventMachineUpdated:
		if p.online == nil || ev.MachineID == "" {
			return
		}
		off := !p.online(ev.MachineID)
		p.mu.Lock()
		was := p.offline[ev.MachineID]
		if off {
			p.offline[ev.MachineID] = true
		} else {
			delete(p.offline, ev.MachineID)
		}
		p.mu.Unlock()
		if off && !was {
			p.emit(Entry{Type: "machine.offline", Title: "Remote PC offline", Message: "machine " + ev.MachineID + " is not answering", Severity: "error", MachineID: ev.MachineID})
		}
	case proxy.EventSessionWaiting:
		if ev.SessionID == "" {
			return
		}
		var ps *config.PushSettings
		if p.settings != nil {
			ps = p.settings().Push
		}
		wait := ps.EffectiveWait()
		if wait <= 0 {
			return
		}
		p.mu.Lock()
		if old := p.pending[ev.SessionID]; old != nil {
			old.Stop()
		}
		id := ev.SessionID
		msg := ev.Message
		p.pending[id] = time.AfterFunc(wait, func() {
			p.mu.Lock()
			_, still := p.pending[id]
			if still {
				delete(p.pending, id)
			}
			p.mu.Unlock()
			if still {
				p.emit(Entry{Type: "session.waiting", Title: "Session waiting", Message: "session " + id + " has been waiting: " + msg, Severity: "warn", SessionID: id})
			}
		})
		p.mu.Unlock()
	case proxy.EventRequestDone:
		if ev.Request != nil {
			p.mu.Lock()
			if t := p.pending[ev.Request.SessionID]; t != nil {
				t.Stop()
				delete(p.pending, ev.Request.SessionID)
			}
			p.mu.Unlock()
			if ev.Request.Failed() && len(ev.Request.Tries) > 1 {
				p.emit(Entry{Type: "request.failed", Title: "Request failed after failover",
					Message: ev.Request.Model + " failed with status " + itoa(ev.Request.Status), Severity: "error", AccountID: ev.Request.AccountID})
			}
		}
	}
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	b := make([]byte, 0, 8)
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	return string(b)
}

// emit records the entry in history, announces it on SSE and pushes it to
// every configured channel. Push failures are logged without the secret URL.
func (p *Pusher) emit(e Entry) {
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
	if p.settings == nil {
		return
	}
	ps := p.settings().Push
	if !ps.PushEnabled() {
		return
	}
	go p.push(ps, e)
}

func (p *Pusher) push(ps *config.PushSettings, e Entry) {
	body := e.Title + "\n" + e.Message
	if e.Time.IsZero() {
		e.Time = p.now()
	}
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
