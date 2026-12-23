package proxy

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

// Event types published on the bus (Section 5.6).
const (
	EventQuotaUpdated    = "quota.updated"
	EventAccountState    = "account.state"
	EventRequestDone     = "request.done"
	EventRouteChanged    = "route.changed"
	EventConfigChanged   = "config.changed"
	EventModelsRefreshed = "models.refreshed"
	// EventAllLimited fires when the router synthesizes a GoUsageLimitError
	// because no account is eligible (ARCHITECTURE.md §7: "All accounts
	// limited → … optional desktop notification").
	EventAllLimited = "all.limited"
	// EventGroupChanged fires when a provider group is created, updated or
	// deleted (SSE clients resync the group list).
	EventGroupChanged = "group.changed"
	// EventCacheBlocked fires when the cache guard blocks a session whose
	// prompt cache keeps missing (Message names the session).
	EventCacheBlocked = "cache.blocked"
	// EventOpencodeSigninPending fires when opencode starts a device sign-in
	// that waits for approval in the admin UI (UserCode and IP are set).
	EventOpencodeSigninPending = "opencode.signin.pending"
	// EventMachineUpdated fires after a remote PC action or status check
	// (MachineID is set); the UI re-reads that PC.
	EventMachineUpdated = "machine.updated"
	// EventMachineJob fires for each output line of a remote PC job and once
	// when it ends (MachineID and JobID are set; Done and OK on the end).
	// The lines themselves are not sent; the UI fetches the job.
	EventMachineJob = "machine.job"
	// EventActive fires when an open request starts, changes phase or ends
	// (Active is set); the Now panel updates in place.
	EventActive = "request.active"
	// EventSessionWaiting fires when a session starts waiting for peak hours;
	// the notification watcher raises "waiting > N min" from it.
	EventSessionWaiting = "session.waiting"
	// EventMachineAlert is published by the core-side PC monitor for offline,
	// disk-full and failed-DSH alerts.
	EventMachineAlert = "machine.alert"
	// EventBackupFailed is published when the nightly backup did not work
	// (Message says why), once until one works again.
	EventBackupFailed = "backup.failed"
	// EventNotification announces a new entry in the notification history
	// (Title and Severity are set; the web bell updates from it).
	EventNotification = "notification"
)

// Event is one bus event. Payload is kept small and JSON-friendly.
type Event struct {
	Type      string    `json:"type"`
	Time      time.Time `json:"time"`
	AccountID string    `json:"accountId,omitempty"`
	State     string    `json:"state,omitempty"`
	PrevState string    `json:"prevState,omitempty"`
	// Until is set on account.state events when the account is benched until
	// a known reset time (a quota window or rate-limit reset). omitzero: with
	// omitempty the zero time is still sent, and clients show it as a time.
	Until   time.Time            `json:"until,omitzero"`
	Request *store.RequestRecord `json:"request,omitempty"`
	Message string               `json:"message,omitempty"`
	// UserCode and IP are set on opencode.signin.pending events.
	UserCode string `json:"userCode,omitempty"`
	IP       string `json:"ip,omitempty"`
	// MachineID is set on machine.updated and machine.job events.
	MachineID string `json:"machineId,omitempty"`
	// JobID, Done and OK are set on machine.job events; OK only when Done.
	JobID string `json:"jobId,omitempty"`
	Done  bool   `json:"done,omitempty"`
	OK    bool   `json:"ok,omitempty"`
	// Active is set on request.active events (phase "done" when it ended).
	Active *ActiveRequest `json:"active,omitempty"`
	// SessionID is set on session.waiting events.
	SessionID string `json:"sessionId,omitempty"`
	// Title and Severity are set on notification events.
	Title    string `json:"title,omitempty"`
	Severity string `json:"severity,omitempty"`
}

// EventBus is a small fan-out broadcaster for SSE subscribers. Subscribers
// receive events on a bounded channel; slow subscribers drop events rather
// than block the data path.
type EventBus struct {
	mu   sync.Mutex
	next int64
	subs map[int64]chan Event
	// subCount is the number of clients (Subscribe) for lock-free reads
	// (poller fast-mode detection).
	subCount atomic.Int64
}

// NewEventBus creates an empty bus.
func NewEventBus() *EventBus {
	return &EventBus{subs: map[int64]chan Event{}}
}

// Publish marshals-free fan-out. Each subscriber gets the event; full
// subscriber buffers are skipped (non-blocking).
func (b *EventBus) Publish(e Event) {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	b.mu.Lock()
	for _, ch := range b.subs {
		select {
		case ch <- e:
		default:
		}
	}
	b.mu.Unlock()
}

// Subscribe registers a subscriber and returns a receive channel plus a
// cancel function. The channel is buffered (256) — events are dropped when the
// consumer falls behind.
func (b *EventBus) Subscribe() (<-chan Event, func()) { return b.subscribe(1) }

// Watch is Subscribe for GoProxy's own watchers (notifications). They are
// always there, so Subscribers does not count them.
func (b *EventBus) Watch() (<-chan Event, func()) { return b.subscribe(0) }

func (b *EventBus) subscribe(clients int64) (<-chan Event, func()) {
	ch := make(chan Event, 256)
	b.mu.Lock()
	id := b.next
	b.next++
	b.subs[id] = ch
	b.mu.Unlock()
	b.subCount.Add(clients)

	var once sync.Once
	cancel := func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, id)
			b.mu.Unlock()
			b.subCount.Add(-clients)
			close(ch)
		})
	}
	return ch, cancel
}

// Subscribers returns the current number of clients (used by the
// poller's fast-mode detection).
func (b *EventBus) Subscribers() int {
	return int(b.subCount.Load())
}
