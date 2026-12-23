// Package sessions keeps a small registry of the opencode sessions that used
// the proxy recently (last 25 hours): a human name (opencode's own title,
// else the start of the first prompt), activity statistics, and the
// per-session "Pause in peak hours" switch. It persists to a JSON file so
// names and switches survive restarts. opencode runs on another machine, so
// everything here comes from the requests the proxy sees.
package sessions

import (
	"encoding/json"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/goproxy/goproxy-core/internal/atomicfile"
	"github.com/goproxy/goproxy-core/internal/guard"
	"github.com/goproxy/goproxy-core/internal/peak"
)

// Retention is how long an idle session stays listed.
const Retention = 25 * time.Hour

// KeepFor is how long a session (and its name) is kept after its last
// request, so statistics can name sessions over a 7-day window.
const KeepFor = 14 * 24 * time.Hour

const (
	maxPromptName = 60
	maxTitle      = 100
	// maxPromptFull caps the full first prompt kept for the title dialog.
	maxPromptFull = 2000
)

// Request is one proxied request of a session.
type Request struct {
	ID       string
	ParentID string
	Model    string
	Account  string
	Time     time.Time
	// FirstPrompt is the user's message text when this is the session's
	// first request (later values are ignored).
	FirstPrompt           string
	Input, Cached, Output int
	// Paused marks an attempt the proxy held back for peak hours: it keeps
	// the session listed as active and waiting, but is not a request.
	Paused bool
}

// View is a session as shown in the UI.
type View struct {
	ID          string `json:"id"`
	ParentID    string `json:"parentId,omitempty"`
	Name        string `json:"name"`
	Title       string `json:"title,omitempty"`
	FirstPrompt string `json:"firstPrompt,omitempty"`
	// FirstPromptFull is the first prompt up to 2000 runes (for the title dialog).
	FirstPromptFull string    `json:"firstPromptFull,omitempty"`
	Model           string    `json:"model,omitempty"`
	Account         string    `json:"account,omitempty"`
	FirstSeen       time.Time `json:"firstSeen"`
	LastSeen        time.Time `json:"lastSeen"`
	Requests        int       `json:"requests"`
	InputTokens     int       `json:"inputTokens"`
	CachedTokens    int       `json:"cachedTokens"`
	OutputTokens    int       `json:"outputTokens"`
	PausePeak       bool      `json:"pausePeak"`
	ResumedUntil    time.Time `json:"resumedUntil,omitempty"`
	// LastPaused is the last attempt held back for peak hours.
	LastPaused time.Time `json:"lastPaused,omitempty"`
	// PauseWindows are this session's own pause hours (UTC); empty = the
	// global peak schedule. Subagents inherit their parent's.
	PauseWindows []peak.WindowSpec `json:"pauseWindows,omitempty"`
}

type session struct {
	View
}

// Registry is safe for concurrent use.
type Registry struct {
	mu       sync.Mutex
	path     string
	sessions map[string]*session
	dirty    bool
	// defaultPause, when set, decides whether a new root session starts with
	// "Pause in peak hours" on.
	defaultPause func() bool
	// flushEvery is the interval set by SetFlushInterval; flushSet tells that
	// it was set, so RunFlusher's own argument no longer overrides it.
	flushEvery time.Duration
	flushSet   bool
	// flushWake tells a running RunFlusher that the interval changed.
	flushWake chan struct{}
}

// SetFlushInterval sets how often a running (or the next) RunFlusher writes
// the registry. 0 means only at stop; the final write at stop always happens.
// It takes effect at once on a running flusher.
func (r *Registry) SetFlushInterval(d time.Duration) {
	if d < 0 {
		d = 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flushEvery = d
	r.flushSet = true
	if r.flushWake == nil {
		r.flushWake = make(chan struct{}, 1)
	}
	select {
	case r.flushWake <- struct{}{}:
	default:
	}
}

// SetDefaultPause sets the function that tells whether new root sessions
// start paused. Existing sessions are never changed by it.
func (r *Registry) SetDefaultPause(f func() bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.defaultPause = f
}

// New returns a registry persisted at path ("" = memory only), loading any
// saved sessions.
func New(path string) *Registry {
	r := &Registry{path: path, sessions: map[string]*session{}}
	if path != "" {
		b, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			log.Printf("WARN sessions: %v", err)
		}
		var saved []View
		if len(b) > 0 && json.Unmarshal(b, &saved) != nil {
			aside := path + ".corrupt-" + strconv.FormatInt(time.Now().Unix(), 10)
			if rerr := os.Rename(path, aside); rerr == nil {
				log.Printf("WARN sessions: %s is corrupt; kept as %s", path, aside)
			} else {
				log.Printf("WARN sessions: %s is corrupt and could not be moved aside: %v", path, rerr)
			}
			if bak, berr := os.ReadFile(path + ".bak"); berr == nil {
				if json.Unmarshal(bak, &saved) == nil {
					log.Printf("WARN sessions: loaded %s.bak instead", path)
				}
			}
		}
		for _, v := range saved {
			if v.ID != "" {
				s := &session{View: v}
				r.sessions[v.ID] = s
			}
		}
	}
	return r
}

// Observe records one request.
func (r *Registry) Observe(q Request) {
	if q.ID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.sessions[q.ID]
	if s == nil {
		s = &session{View: View{ID: q.ID, FirstSeen: q.Time}}
		if q.ParentID == "" && r.defaultPause != nil && r.defaultPause() {
			s.PausePeak = true
		}
		r.sessions[q.ID] = s
	}
	if q.ParentID != "" {
		s.ParentID = q.ParentID
	}
	if s.FirstPrompt == "" && q.FirstPrompt != "" {
		s.FirstPrompt = shortPrompt(q.FirstPrompt)
		s.FirstPromptFull = fullPrompt(q.FirstPrompt)
	}
	if q.Model != "" {
		s.Model = q.Model
	}
	if q.Account != "" {
		s.Account = q.Account
	}
	if q.Time.After(s.LastSeen) {
		s.LastSeen = q.Time
	}
	if s.FirstSeen.IsZero() || q.Time.Before(s.FirstSeen) {
		s.FirstSeen = q.Time
	}
	r.dirty = true
	if q.Paused {
		if q.Time.After(s.LastPaused) {
			s.LastPaused = q.Time
		}
		return
	}
	s.Requests++
	s.InputTokens += q.Input
	s.CachedTokens += q.Cached
	s.OutputTokens += q.Output
	r.dirty = true
}

// Known reports whether the session has been seen.
func (r *Registry) Known(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessions[id] != nil
}

// EnsureRoot creates a top-level session with a title when it is unknown,
// with the default "Pause in peak hours" (as Observe gives a new one). For
// clients that send no session id (DeepSeek Harness).
func (r *Registry) EnsureRoot(id, title string) {
	title = cleanTitle(title)
	if id == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions[id] != nil {
		return
	}
	now := time.Now()
	s := &session{View: View{ID: id, FirstSeen: now, LastSeen: now, Title: title}}
	if r.defaultPause != nil && r.defaultPause() {
		s.PausePeak = true
	}
	r.sessions[id] = s
	r.dirty = true
}

// SetTitle stores opencode's generated title for a session.
func (r *Registry) SetTitle(id, title string) {
	title = cleanTitle(title)
	if id == "" || title == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.sessions[id]
	if s == nil {
		s = &session{View: View{ID: id, FirstSeen: time.Now(), LastSeen: time.Now()}}
		r.sessions[id] = s
	}
	s.Title = title
	r.dirty = true
}

// SetPausePeak sets a session's switch; false when the session is unknown.
func (r *Registry) SetPausePeak(id string, on bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.sessions[id]
	if s == nil {
		return false
	}
	s.PausePeak = on
	if !on {
		s.ResumedUntil = time.Time{}
	}
	r.dirty = true
	return true
}

// SetPauseWindows sets a session's own pause hours (nil/empty = back to the
// global schedule); false when the session is unknown. Callers validate.
func (r *Registry) SetPauseWindows(id string, windows []peak.WindowSpec) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.sessions[id]
	if s == nil {
		return false
	}
	if len(windows) == 0 {
		s.PauseWindows = nil
	} else {
		s.PauseWindows = append([]peak.WindowSpec(nil), windows...)
	}
	s.ResumedUntil = time.Time{}
	r.dirty = true
	return true
}

// PauseWindows returns the session's own pause hours, or its parent's for a
// subagent; nil when it follows the global schedule.
func (r *Registry) PauseWindows(id, parentID string) []peak.WindowSpec {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[id]; s != nil {
		if len(s.PauseWindows) > 0 {
			return append([]peak.WindowSpec(nil), s.PauseWindows...)
		}
		if parentID == "" {
			parentID = s.ParentID
		}
	}
	if p := r.sessions[parentID]; parentID != "" && p != nil && len(p.PauseWindows) > 0 {
		return append([]peak.WindowSpec(nil), p.PauseWindows...)
	}
	return nil
}

// PausePeak reports whether the session (or, for a subagent, its parent) has
// "Pause in peak hours" on.
func (r *Registry) PausePeak(id, parentID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[id]; s != nil && s.PausePeak {
		return true
	}
	if parentID == "" {
		if s := r.sessions[id]; s != nil {
			parentID = s.ParentID
		}
	}
	if p := r.sessions[parentID]; parentID != "" && p != nil && p.PausePeak {
		return true
	}
	return false
}

// ResumeUntil lifts the pause for a session until t (the end of the current
// peak window); false when the session is unknown.
func (r *Registry) ResumeUntil(id string, t time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.sessions[id]
	if s == nil {
		return false
	}
	s.ResumedUntil = t
	r.dirty = true
	return true
}

// Resumed reports whether a "Resume now" (on the session or its parent) is
// in effect at now.
func (r *Registry) Resumed(id, parentID string, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[id]; s != nil {
		if now.Before(s.ResumedUntil) {
			return true
		}
		if parentID == "" {
			parentID = s.ParentID
		}
	}
	if p := r.sessions[parentID]; parentID != "" && p != nil && now.Before(p.ResumedUntil) {
		return true
	}
	return false
}

// Get returns one session's view (zero View when unknown).
func (r *Registry) Get(id string) View {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[id]; s != nil {
		return s.view()
	}
	return View{}
}

// List returns sessions seen within Retention of now, most recent first.
func (r *Registry) List(now time.Time) []View {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]View, 0, len(r.sessions))
	for _, s := range r.sessions {
		if now.Sub(s.LastSeen) <= Retention {
			out = append(out, s.view())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	return out
}

// Flush prunes sessions idle longer than KeepFor and writes the registry
// (atomically) when it changed.
func (r *Registry) Flush() error {
	r.mu.Lock()
	now := time.Now()
	for id, s := range r.sessions {
		if now.Sub(s.LastSeen) > KeepFor {
			delete(r.sessions, id)
			r.dirty = true
		}
	}
	if r.path == "" || !r.dirty {
		r.mu.Unlock()
		return nil
	}
	b, err := r.encodeLocked()
	r.dirty = false
	r.mu.Unlock()
	if err == nil {
		_ = atomicfile.Backup(r.path)
		err = atomicfile.WriteFile(r.path, b, 0o600)
	}
	if err != nil {
		r.mu.Lock()
		r.dirty = true // the next round tries again
		r.mu.Unlock()
	}
	return err
}

// flushLogged is Flush for the flusher. A panic does not end it.
func (r *Registry) flushLogged() {
	guard.Do("sessions flusher", func() {
		if err := r.Flush(); err != nil {
			log.Printf("sessions: not saved: %v", err)
		}
	})
}

// encodeLocked is the content of the file.
func (r *Registry) encodeLocked() ([]byte, error) {
	views := make([]View, 0, len(r.sessions))
	for _, s := range r.sessions {
		views = append(views, s.View)
	}
	return json.Marshal(views)
}

// Snapshot is what the file would hold if it were written now, for a backup.
// It writes nothing: low-write mode saves the sessions only at a clean stop.
func (r *Registry) Snapshot() ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.encodeLocked()
}

// RunFlusher flushes every interval until stop is closed, and once more at
// stop. every is the starting interval unless SetFlushInterval was called; a
// later SetFlushInterval changes the running flusher.
func (r *Registry) RunFlusher(stop <-chan struct{}, every time.Duration) {
	r.mu.Lock()
	if !r.flushSet {
		r.flushEvery = every
	}
	if r.flushWake == nil {
		r.flushWake = make(chan struct{}, 1)
	}
	wake := r.flushWake
	interval := r.flushEvery
	r.mu.Unlock()

	var tick <-chan time.Time
	var t *time.Ticker
	reset := func(d time.Duration) {
		if t != nil {
			t.Stop()
			t, tick = nil, nil
		}
		if d > 0 {
			t = time.NewTicker(d)
			tick = t.C
		}
	}
	reset(interval)
	defer func() {
		if t != nil {
			t.Stop()
		}
	}()
	for {
		select {
		case <-stop:
			r.flushLogged()
			return
		case <-tick:
			r.mu.Lock()
			on := r.flushEvery > 0 // it may have been turned off since the tick
			r.mu.Unlock()
			if on {
				r.flushLogged()
			}
		case <-wake:
			r.mu.Lock()
			d := r.flushEvery
			r.mu.Unlock()
			reset(d)
		}
	}
}

func (s *session) view() View {
	v := s.View
	switch {
	case v.Title != "":
		v.Name = v.Title
	case v.FirstPrompt != "":
		v.Name = v.FirstPrompt
	default:
		id := v.ID
		if len(id) > 6 {
			id = id[len(id)-6:]
		}
		v.Name = "Session …" + id
	}
	return v
}

// shortPrompt collapses whitespace and cuts to ~60 characters at a word
// boundary.
func shortPrompt(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= maxPromptName {
		return s
	}
	r := []rune(s)[:maxPromptName]
	cut := string(r)
	if i := strings.LastIndex(cut, " "); i > maxPromptName*2/3 {
		cut = cut[:i]
	}
	return strings.TrimSpace(cut) + "…"
}

// fullPrompt trims the first prompt and cuts it to maxPromptFull runes.
func fullPrompt(s string) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) > maxPromptFull {
		s = string([]rune(s)[:maxPromptFull])
	}
	return s
}

// cleanTitle keeps the first non-empty line, without surrounding quotes,
// at most 100 characters.
func cleanTitle(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.Trim(strings.TrimSpace(line), "\"'`*#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if utf8.RuneCountInString(line) > maxTitle {
			line = string([]rune(line)[:maxTitle]) + "…"
		}
		return line
	}
	return ""
}
