package notify

import (
	"sync"
	"time"
)

// Entry is one notification-history item shown by the web bell and returned
// by GET /api/events/history. It never contains prompts, keys or passwords.
type Entry struct {
	Time      time.Time `json:"time"`
	Type      string    `json:"type"`
	Title     string    `json:"title"`
	Message   string    `json:"message"`
	Severity  string    `json:"severity,omitempty"` // info | warn | error
	AccountID string    `json:"accountId,omitempty"`
	MachineID string    `json:"machineId,omitempty"`
	SessionID string    `json:"sessionId,omitempty"`
}

// History is a bounded in-memory ring of the newest notification entries.
type History struct {
	mu    sync.Mutex
	max   int
	items []Entry
}

// NewHistory returns a history keeping the newest max entries (default 50).
func NewHistory(max int) *History {
	if max <= 0 {
		max = 50
	}
	return &History{max: max}
}

// Add appends an entry, dropping the oldest beyond the cap.
func (h *History) Add(e Entry) {
	if h == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	h.mu.Lock()
	h.items = append(h.items, e)
	if len(h.items) > h.max {
		h.items = append([]Entry(nil), h.items[len(h.items)-h.max:]...)
	}
	h.mu.Unlock()
}

// List returns the newest entries first, up to n (0 = all kept).
func (h *History) List(n int) []Entry {
	if h == nil {
		return []Entry{}
	}
	h.mu.Lock()
	items := append([]Entry(nil), h.items...)
	h.mu.Unlock()
	for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
		items[i], items[j] = items[j], items[i]
	}
	if n > 0 && len(items) > n {
		items = items[:n]
	}
	return items
}
