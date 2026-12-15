package notify

import (
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/proxy"
)

// sentinelID names the barrier account: events for it always fire, so once
// their post arrives the notifier has judged every earlier event.
const sentinelID = "sentinel"

// waitFor polls until cond holds (the notifier's send is async).
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met within deadline")
}

// recorder is an httptest server that captures webhook POSTs.
type recorder struct {
	mu      sync.Mutex
	posts   []post
	handler http.Handler
}

type post struct {
	headers http.Header
	body    map[string]any
}

func newRecorder(t *testing.T) *recorder {
	t.Helper()
	r := &recorder{}
	r.handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()
		p := post{headers: req.Header.Clone()}
		if err := json.NewDecoder(req.Body).Decode(&p.body); err != nil {
			p.body = map[string]any{"_decode_error": err.Error()}
		}
		r.posts = append(r.posts, p)
		w.WriteHeader(http.StatusOK)
	})
	return r
}

func (r *recorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.posts)
}

func (r *recorder) last() post {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.posts[len(r.posts)-1]
}

func (r *recorder) start(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(r.handler)
	t.Cleanup(srv.Close)
	return srv
}

func TestPayloadJSONShape(t *testing.T) {
	bus := proxy.NewEventBus()
	rec := newRecorder(t)
	srv := rec.start(t)
	n := New(bus, srv.URL, "secret123", []string{"all.limited"}, nil)
	defer n.Stop()
	bus.Publish(proxy.Event{
		Type: proxy.EventAllLimited, AccountID: "a1",
		Message: "all accounts limited: window exhausted",
	})
	waitFor(t, func() bool { return rec.count() >= 1 })
	p := rec.last()
	if p.headers.Get("X-Webhook-Secret") != "secret123" {
		t.Fatalf("secret header = %q", p.headers.Get("X-Webhook-Secret"))
	}
	if p.headers.Get("User-Agent") != UserAgent {
		t.Fatalf("user-agent = %q", p.headers.Get("User-Agent"))
	}
	if p.body["event"] != "all.limited" {
		t.Fatalf("event = %v", p.body["event"])
	}
	if p.body["accountId"] != "a1" {
		t.Fatalf("accountId = %v", p.body["accountId"])
	}
	if p.body["message"] != "all accounts limited: window exhausted" {
		t.Fatalf("message = %v", p.body["message"])
	}
	// time must be a valid RFC3339 timestamp.
	ts, ok := p.body["time"].(string)
	if !ok {
		t.Fatalf("time = %v (%T), want string", p.body["time"], p.body["time"])
	}
	if _, err := time.Parse(time.RFC3339, ts); err != nil {
		t.Fatalf("time %q not RFC3339: %v", ts, err)
	}
	// No secret leaks into the body.
	if _, ok := p.body["secret"]; ok {
		t.Fatalf("body must not contain the secret")
	}
}

func TestSecretHeaderAbsentWhenEmpty(t *testing.T) {
	bus := proxy.NewEventBus()
	rec := newRecorder(t)
	srv := rec.start(t)
	n := New(bus, srv.URL, "", []string{"all.limited"}, nil)
	defer n.Stop()

	bus.Publish(proxy.Event{Type: proxy.EventAllLimited})
	waitFor(t, func() bool { return rec.count() >= 1 })
	if h := rec.last().headers.Get("X-Webhook-Secret"); h != "" {
		t.Fatalf("secret header = %q, want empty", h)
	}
}

func TestDefaultEventList(t *testing.T) {
	bus := proxy.NewEventBus()
	rec := newRecorder(t)
	srv := rec.start(t)
	// Empty events + URL set → defaults (all.limited + account.state).
	n := New(bus, srv.URL, "", nil, nil)
	defer n.Stop()

	bus.Publish(proxy.Event{Type: proxy.EventAllLimited, AccountID: "a1"})
	bus.Publish(proxy.Event{
		Type: proxy.EventAccountState, AccountID: "a1", State: "rate-limited",
	})
	bus.Publish(proxy.Event{Type: proxy.EventConfigChanged})
	// Sentinel that must fire. Events are handled in publish order, so once it
	// is posted, config.changed has already been judged; it must not have fired.
	bus.Publish(proxy.Event{Type: proxy.EventAllLimited, AccountID: sentinelID})
	waitFor(t, func() bool { return rec.count() >= 3 })
	if got := rec.count(); got != 3 {
		t.Fatalf("posts = %d, want 3 (config.changed must not fire)", got)
	}
}

func TestCustomEventList(t *testing.T) {
	bus := proxy.NewEventBus()
	rec := newRecorder(t)
	srv := rec.start(t)
	n := New(bus, srv.URL, "", []string{"config.changed"}, nil)
	defer n.Stop()

	bus.Publish(proxy.Event{Type: proxy.EventConfigChanged})
	bus.Publish(proxy.Event{Type: proxy.EventAllLimited})
	// Sentinel in the listed type: once posted, the unlisted all.limited event
	// has been judged and must not have produced a post.
	bus.Publish(proxy.Event{Type: proxy.EventConfigChanged, AccountID: sentinelID})
	waitFor(t, func() bool { return rec.count() >= 2 })
	if got := rec.count(); got != 2 {
		t.Fatalf("posts = %d, want 2 (all.limited is not in the list)", got)
	}
	if p := rec.last(); p.body["event"] != "config.changed" {
		t.Fatalf("event = %v", p.body["event"])
	}
	if p := rec.last(); p.body["event"] != "config.changed" {
		t.Fatalf("event = %v", p.body["event"])
	}
}

// newNotifier builds a notifier with a short debounce (so state-gating tests
// are not conflated with the 10s debounce window).
func newNotifier(t *testing.T, bus *proxy.EventBus, url, secret string, events []string) *WebhookNotifier {
	t.Helper()
	n := New(bus, url, secret, events, nil)
	n.debounce = time.Millisecond
	n.retryDelay = time.Millisecond
	t.Cleanup(n.Stop)
	return n
}

func TestAccountStateGating(t *testing.T) {
	bus := proxy.NewEventBus()
	rec := newRecorder(t)
	srv := rec.start(t)
	newNotifier(t, bus, srv.URL, "", []string{"all.limited", "account.state"})

	// rate-limited and invalid fire; ok / near-limit do not.
	bus.Publish(proxy.Event{Type: proxy.EventAccountState, AccountID: "a1", State: "rate-limited"})
	waitFor(t, func() bool { return rec.count() >= 1 })

	bus.Publish(proxy.Event{Type: proxy.EventAccountState, AccountID: "a1", State: "invalid"})
	waitFor(t, func() bool { return rec.count() >= 2 })

	bus.Publish(proxy.Event{Type: proxy.EventAccountState, AccountID: "a1", State: "ok"})
	bus.Publish(proxy.Event{Type: proxy.EventAccountState, AccountID: "a1", State: "near-limit"})
	bus.Publish(proxy.Event{Type: proxy.EventAllLimited, AccountID: sentinelID})
	waitFor(t, func() bool { return rec.count() >= 3 })
	if got := rec.count(); got != 3 {
		t.Fatalf("posts = %d, want 3 (ok/near-limit must not fire)", got)
	}
}

func TestQuotaUpdatedOnlyOnStateChange(t *testing.T) {
	bus := proxy.NewEventBus()
	rec := newRecorder(t)
	srv := rec.start(t)
	newNotifier(t, bus, srv.URL, "", []string{"quota.updated"})

	bus.Publish(proxy.Event{Type: proxy.EventQuotaUpdated, AccountID: "a1", State: "ok"})
	waitFor(t, func() bool { return rec.count() >= 1 })
	// Same state again → no webhook.
	bus.Publish(proxy.Event{Type: proxy.EventQuotaUpdated, AccountID: "a1", State: "ok"})
	// State change → fires. Handled after the unchanged "ok" above, so once it
	// is posted, the unchanged event has been judged.
	bus.Publish(proxy.Event{Type: proxy.EventQuotaUpdated, AccountID: "a1", State: "rate-limited"})
	waitFor(t, func() bool { return rec.count() >= 2 })
	if got := rec.count(); got != 2 {
		t.Fatalf("posts = %d, want 2 (unchanged state must not fire)", got)
	}
	if p := rec.last(); p.body["state"] != "rate-limited" {
		t.Fatalf("last state = %v, want rate-limited", p.body["state"])
	}
}

func TestDebouncePerTypeAndAccount(t *testing.T) {
	bus := proxy.NewEventBus()
	rec := newRecorder(t)
	srv := rec.start(t)
	newNotifier(t, bus, srv.URL, "", []string{"all.limited", "account.state"})

	// Same type + account twice in quick succession → 1 POST.
	bus.Publish(proxy.Event{Type: proxy.EventAllLimited, AccountID: "a1"})
	bus.Publish(proxy.Event{Type: proxy.EventAllLimited, AccountID: "a1"})
	waitFor(t, func() bool { return rec.count() >= 1 })

	// Different account → separate key, fires. Handled after the debounced
	// duplicate, so once it is posted the duplicate has been judged.
	bus.Publish(proxy.Event{Type: proxy.EventAllLimited, AccountID: "a2"})
	waitFor(t, func() bool { return rec.count() >= 2 })
	if got := rec.count(); got != 2 {
		t.Fatalf("posts = %d, want 2 (duplicate must be debounced)", got)
	}

	// Different type, same account → separate key, fires.
	bus.Publish(proxy.Event{Type: proxy.EventAccountState, AccountID: "a1", State: "invalid"})
	waitFor(t, func() bool { return rec.count() >= 3 })
}

func TestRetryOnFailure(t *testing.T) {
	bus := proxy.NewEventBus()
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	newNotifier(t, bus, srv.URL, "", []string{"all.limited"})
	bus.Publish(proxy.Event{Type: proxy.EventAllLimited})
	waitFor(t, func() bool { return attempts.Load() >= 2 })
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2 (exactly one retry)", got)
	}
}

func TestInertWithoutURL(t *testing.T) {
	bus := proxy.NewEventBus()
	n := New(bus, "", "secret", []string{"all.limited"}, log.Default())
	if n.Enabled() {
		t.Fatalf("notifier without URL must be disabled")
	}
	// No panic, no subscription: publishing must be a no-op.
	if bus.Subscribers() != 0 {
		t.Fatalf("inert notifier must not subscribe (subscribers = %d)", bus.Subscribers())
	}
	bus.Publish(proxy.Event{Type: proxy.EventAllLimited})
	if n.Enabled() {
		t.Fatalf("still enabled")
	}
}

// TestValidateWebhookURL: scheme/host validation + link-local/unspecified IP
// literals rejected (SSRF), loopback and private targets allowed (a local
// notification server is legitimate; only an authenticated admin sets this).
func TestValidateWebhookURL(t *testing.T) {
	valid := []string{
		"https://hooks.example.com/goproxy",
		"http://127.0.0.1:8080/hook",
		"http://192.168.1.10/notify",
		"http://ntfy.local/topic",
	}
	for _, u := range valid {
		if err := ValidateWebhookURL(u); err != nil {
			t.Fatalf("valid URL %q rejected: %v", u, err)
		}
	}
	invalid := []string{
		"",
		"ftp://example.com",
		"not a url",
		"http://169.254.169.254/latest/meta-data/", // cloud metadata
		"http://0.0.0.0/hook",
		"https://[::]/hook",
	}
	for _, u := range invalid {
		if err := ValidateWebhookURL(u); err == nil {
			t.Fatalf("invalid URL %q accepted", u)
		}
	}
}

// TestWebhookRefusesRedirects: the client never follows redirects — the
// X-Webhook-Secret header must not be forwarded to a redirect target.
func TestWebhookRefusesRedirects(t *testing.T) {
	var leaked atomic.Int32
	// The redirect target counts arrivals (it must never be reached).
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Webhook-Secret") != "" {
			leaked.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)
	// The configured endpoint 302s to the target.
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	n := New(proxy.NewEventBus(), redirector.URL, "whsec", []string{"all.limited"}, nil)
	t.Cleanup(n.Stop)
	if err := n.post([]byte(`{}`)); err == nil {
		t.Fatalf("post to a redirector succeeded, want failure (redirects not followed)")
	}
	if leaked.Load() != 0 {
		t.Fatalf("secret leaked to the redirect target")
	}
}

// TestWebhookDialGuardBlocksLinkLocal: even if a link-local target slips past
// config validation (e.g. a hostname), the dial-time guard refuses it before
// any connection is made.
func TestWebhookDialGuardBlocksLinkLocal(t *testing.T) {
	n := New(proxy.NewEventBus(), "http://169.254.169.254/latest/meta-data/", "", []string{"all.limited"}, nil)
	t.Cleanup(n.Stop)
	err := n.post([]byte(`{}`))
	if err == nil {
		t.Fatalf("post to a link-local address succeeded")
	}
	if !strings.Contains(err.Error(), "disallowed") {
		t.Fatalf("unexpected error: %v", err)
	}
}
