package mcp

import (
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

// HistoryFile is the file in the data folder with the tool calls of MCP keys.
const HistoryFile = "mcp-history.log"

const (
	historyMaxBytes = 2 << 20 // roughly 8000 calls
	historyKeep     = 90 * 24 * time.Hour
	// In low-write mode the calls wait in memory for so long, or until there
	// are so many of them.
	historyEvery   = 30 * time.Minute
	historyWaiting = 1000
	// HistoryListMax is the most calls List returns.
	HistoryListMax = 1000
)

// Call is one line of the history: a tool call, also a refused one. Detail is
// the command, the path or the job, without the secrets GoProxy recognizes and
// cut; never output or the content of a file.
type Call struct {
	Time  time.Time `json:"time"`
	KeyID string    `json:"keyId"`
	Key   string    `json:"key"` // the key's name at that time
	// PCID is empty for a PC the key may not use; PC is then what it asked for.
	PCID   string `json:"pcId,omitempty"`
	PC     string `json:"pc,omitempty"`
	Tool   string `json:"tool"`
	Detail string `json:"detail,omitempty"`
	Result string `json:"result"`
	Failed bool   `json:"failed,omitempty"` // refused, or it did not work
	MS     int64  `json:"ms"`
}

// NameOf is a key or a PC that is in the history, by its newest name.
type NameOf struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// HistoryPage is what List returns. PCs and Keys are all there are in the
// history, deleted ones too, whatever the filter is.
type HistoryPage struct {
	Entries []Call   `json:"entries"`
	PCs     []NameOf `json:"pcs"`
	Keys    []NameOf `json:"keys"`
}

// History saves the tool calls. A nil *History records nothing.
type History struct {
	lowWrite func() bool
	log      func(format string, args ...any)
	every    time.Duration

	mu      sync.Mutex
	file    *store.RequestLog
	waiting []Call // not in the file yet, the oldest first
	timer   *time.Timer
}

// OpenHistory opens the history file (mode 0600). lowWrite says whether
// low-write mode is on now.
func OpenHistory(path string, lowWrite func() bool, log func(format string, args ...any)) (*History, error) {
	f, err := store.NewRequestLogWithRetention(path, historyMaxBytes, historyKeep)
	if err != nil {
		return nil, err
	}
	if err := f.Prune(); err != nil {
		log("mcp: history: %v", err)
	}
	return &History{file: f, lowWrite: lowWrite, log: log, every: historyEvery}, nil
}

// add writes c to the file, or keeps it in memory for a while in low-write mode.
func (h *History) add(c Call) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.waiting = append(h.waiting, c)
	if h.lowWrite() && len(h.waiting) < historyWaiting {
		if h.timer == nil {
			h.timer = time.AfterFunc(h.every, func() {
				h.mu.Lock()
				defer h.mu.Unlock()
				h.writeLocked()
			})
		}
		return
	}
	h.writeLocked()
}

// writeLocked moves the waiting calls to the file. Those that could not be
// written stay for the next time, but not without end.
func (h *History) writeLocked() {
	if h.timer != nil {
		h.timer.Stop()
		h.timer = nil
	}
	for i, c := range h.waiting {
		if err := h.file.AppendRaw(c); err != nil {
			h.log("mcp: history: %v", err)
			h.waiting = slices.Clone(h.waiting[max(i, len(h.waiting)-historyWaiting):])
			return
		}
	}
	h.waiting = nil
}

// Close writes what waits and closes the file.
func (h *History) Close() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.writeLocked()
	return h.file.Close()
}

// List returns the newest calls first, at most limit, of one PC and one key
// (ids; "" for all).
func (h *History) List(pc, key string, limit int) (HistoryPage, error) {
	page := HistoryPage{Entries: []Call{}, PCs: []NameOf{}, Keys: []NameOf{}}
	if h == nil {
		return page, nil
	}
	note := func(list []NameOf, id, name string) []NameOf {
		if id == "" || slices.ContainsFunc(list, func(n NameOf) bool { return n.ID == id }) {
			return list
		}
		return append(list, NameOf{ID: id, Name: name})
	}
	oldest := time.Now().Add(-historyKeep)
	visit := func(c Call) {
		if c.Time.Before(oldest) {
			return
		}
		page.PCs, page.Keys = note(page.PCs, c.PCID, c.PC), note(page.Keys, c.KeyID, c.Key)
		if len(page.Entries) < limit && (pc == "" || c.PCID == pc) && (key == "" || c.KeyID == key) {
			page.Entries = append(page.Entries, c)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range slices.Backward(h.waiting) {
		visit(c)
	}
	err := h.file.Find(func(line []byte) bool {
		var c Call
		if json.Unmarshal(line, &c) == nil {
			visit(c)
		}
		return false
	})
	if err != nil {
		return page, errors.New("the history could not be read")
	}
	return page, nil
}
