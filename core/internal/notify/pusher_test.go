package notify

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/proxy"
)

func TestHistoryRingNewestFirst(t *testing.T) {
	h := NewHistory(3)
	for i := 0; i < 5; i++ {
		h.Add(Entry{Type: "t", Title: string(rune('a' + i))})
	}
	got := h.List(0)
	if len(got) != 3 || got[0].Title != "e" || got[2].Title != "c" {
		t.Fatalf("history = %+v", got)
	}
	if got := h.List(2); len(got) != 2 || got[0].Title != "e" {
		t.Fatalf("limited = %+v", got)
	}
}

func TestPusherEmitsHistoryAndChannels(t *testing.T) {
	var mu sync.Mutex
	var ntfyTitle, ntfyBody, gotifyKey string
	var gotifyBody map[string]any
	var webhook Entry
	var wg sync.WaitGroup
	wg.Add(3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/topic":
			b := make([]byte, 1024)
			n, _ := r.Body.Read(b)
			mu.Lock()
			ntfyTitle = r.Header.Get("Title")
			ntfyBody = string(b[:n])
			mu.Unlock()
			wg.Done()
		case "/message":
			var m map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			mu.Lock()
			gotifyKey = r.Header.Get("X-Gotify-Key")
			gotifyBody = m
			mu.Unlock()
			wg.Done()
		case "/hook":
			var e Entry
			_ = json.NewDecoder(r.Body).Decode(&e)
			mu.Lock()
			webhook = e
			mu.Unlock()
			wg.Done()
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	ps := &config.PushSettings{NtfyURL: srv.URL + "/topic", GotifyURL: srv.URL, GotifyToken: "tok", WebhookURL: srv.URL + "/hook"}
	settings := func() config.Settings { return config.Settings{Push: ps} }
	hist := NewHistory(50)
	p := NewPusher(settings, hist, nil)
	bus := proxy.NewEventBus()
	p.bus = bus
	ch, cancel := bus.Subscribe()
	defer cancel()
	p.Handle(proxy.Event{Type: proxy.EventAllLimited, Message: "all accounts are out"})
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	if ntfyTitle != "All accounts limited" || !strings.Contains(ntfyBody, "all accounts are out") {
		t.Fatalf("ntfy = %q %q", ntfyTitle, ntfyBody)
	}
	if gotifyKey != "tok" || gotifyBody["title"] != "All accounts limited" {
		t.Fatalf("gotify = %q %+v", gotifyKey, gotifyBody)
	}
	if webhook.Title != "All accounts limited" || webhook.Severity != "error" {
		t.Fatalf("webhook = %+v", webhook)
	}
	if list := hist.List(0); len(list) != 1 || list[0].Title != "All accounts limited" {
		t.Fatalf("history = %+v", list)
	}
	select {
	case ev := <-ch:
		if ev.Type != proxy.EventNotification || ev.Title != "All accounts limited" {
			t.Fatalf("event = %+v", ev)
		}
	default:
		t.Fatal("no notification SSE event published")
	}
}

func TestPusherMachineOfflineTransition(t *testing.T) {
	online := true
	hist := NewHistory(10)
	p := NewPusher(nil, hist, func(string) bool { return online })
	ev := proxy.Event{Type: proxy.EventMachineUpdated, MachineID: "pc1"}
	p.Handle(ev)
	if len(hist.List(0)) != 0 {
		t.Fatal("online PC alerted")
	}
	online = false
	p.Handle(ev)
	p.Handle(ev) // duplicate offline must not spam
	if list := hist.List(0); len(list) != 1 || list[0].Type != "machine.offline" {
		t.Fatalf("history = %+v", list)
	}
	online = true
	p.Handle(ev)
	online = false
	p.Handle(ev)
	if list := hist.List(0); len(list) != 2 {
		t.Fatalf("re-offline history = %+v", list)
	}
}
