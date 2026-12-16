// Package console serves the OpenCode-Console-compatible sign-in and usage
// routes that let opencode use GoProxy natively.
package console

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"
)

// IssueFunc mints a console token pair for an approved sign-in. The label is
// the sign-in's IP, shown in the admin UI.
type IssueFunc func(userID, label string) (access, refresh string, err error)

// Pending describes a sign-in waiting for approval in the admin UI.
type Pending struct {
	UserCode, IP, UserAgent string
	Created, Expires        time.Time
}

// PollStatus is the answer to a device-token poll.
type PollStatus string

const (
	PollPending  PollStatus = "pending"
	PollSlowDown PollStatus = "slow_down"
	PollApproved PollStatus = "approved"
	PollDenied   PollStatus = "denied"
	PollExpired  PollStatus = "expired"
)

// PollResult is the answer to a poll. Access and Refresh are set only once,
// for the poll that sees an approval.
type PollResult struct {
	Status          PollStatus
	Access, Refresh string
}

var (
	ErrRateLimited = errors.New("rate limited")
	ErrNotFound    = errors.New("not found")
)

const (
	codeLifetime      = 10 * time.Minute
	pollInterval      = 2 * time.Second
	startWindow       = time.Minute
	maxStartsPerIP    = 10
	maxPending        = 50
	userCodeAlphabet  = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	userCodeGroupSize = 4
)

type entry struct {
	deviceCode string
	userCode   string
	ip         string
	userAgent  string
	created    time.Time
	expires    time.Time
	lastPoll   time.Time
	status     PollStatus // PollPending, PollApproved or PollDenied
	approving  bool       // an Approve is running its issue call
	access     string
	refresh    string
}

// DeviceStore holds the in-memory device sign-ins. Nothing is persisted: a
// restart drops pending sign-ins, and opencode starts a new one.
type DeviceStore struct {
	issue IssueFunc
	now   func() time.Time

	mu      sync.Mutex
	entries map[string]*entry // keyed by device code
	starts  map[string][]time.Time
	onStart func(Pending)
}

// NewDeviceStore returns an empty store. now is the clock; tests inject a
// fake one.
func NewDeviceStore(issue IssueFunc, now func() time.Time) *DeviceStore {
	return &DeviceStore{
		issue:   issue,
		now:     now,
		entries: map[string]*entry{},
		starts:  map[string][]time.Time{},
	}
}

// OnStart registers a hook called after each successful Start. It runs
// outside the store's lock.
func (d *DeviceStore) OnStart(fn func(Pending)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.onStart = fn
}

// Start opens a sign-in and returns its device code (secret, polled by
// opencode) and user code (typed into the admin UI).
func (d *DeviceStore) Start(ip, userAgent string) (deviceCode, userCode string, err error) {
	dc, err := randomHex(32)
	if err != nil {
		return "", "", err
	}
	uc, err := newUserCode()
	if err != nil {
		return "", "", err
	}

	d.mu.Lock()
	now := d.now()
	d.prune(now)

	recent := d.starts[ip][:0]
	for _, t := range d.starts[ip] {
		if now.Sub(t) < startWindow {
			recent = append(recent, t)
		}
	}
	recent = append(recent, now)
	d.starts[ip] = recent
	if len(recent) > maxStartsPerIP {
		d.mu.Unlock()
		return "", "", ErrRateLimited
	}
	if d.pendingCount() >= maxPending {
		d.mu.Unlock()
		return "", "", ErrRateLimited
	}

	e := &entry{
		deviceCode: dc,
		userCode:   uc,
		ip:         ip,
		userAgent:  userAgent,
		created:    now,
		expires:    now.Add(codeLifetime),
		status:     PollPending,
	}
	d.entries[dc] = e
	hook := d.onStart
	p := e.pending()
	d.mu.Unlock()

	if hook != nil {
		hook(p)
	}
	return dc, uc, nil
}

// Poll reports the state of a device code. An approved or denied answer is
// returned once; the entry is then removed, so the next poll is expired.
func (d *DeviceStore) Poll(deviceCode string) PollResult {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now()
	d.prune(now)

	e, ok := d.entries[deviceCode]
	if !ok {
		return PollResult{Status: PollExpired}
	}
	if !e.lastPoll.IsZero() && now.Sub(e.lastPoll) < pollInterval {
		e.lastPoll = now
		return PollResult{Status: PollSlowDown}
	}
	e.lastPoll = now

	switch e.status {
	case PollApproved:
		delete(d.entries, deviceCode)
		return PollResult{Status: PollApproved, Access: e.access, Refresh: e.refresh}
	case PollDenied:
		delete(d.entries, deviceCode)
		return PollResult{Status: PollDenied}
	default:
		return PollResult{Status: PollPending}
	}
}

// Approve issues tokens for the user to the pending sign-in with this user
// code. The next poll returns them. If issue fails, the sign-in stays pending.
//
// The issue function runs without d.mu held, so polls are not blocked while it
// persists config. The entry is marked approving meanwhile: a second Approve
// returns ErrNotFound. If the sign-in is denied or expires while issue runs,
// the issued tokens are dropped and ErrNotFound is returned.
func (d *DeviceStore) Approve(userCode, userID, label string) error {
	d.mu.Lock()
	d.prune(d.now())
	e := d.findPending(userCode)
	if e == nil || e.approving {
		d.mu.Unlock()
		return ErrNotFound
	}
	e.approving = true
	d.mu.Unlock()

	access, refresh, err := d.issue(userID, label)

	d.mu.Lock()
	defer d.mu.Unlock()
	e.approving = false
	if err != nil {
		return err
	}
	if d.entries[e.deviceCode] != e || !d.now().Before(e.expires) || e.status != PollPending {
		return ErrNotFound
	}
	e.status = PollApproved
	e.access = access
	e.refresh = refresh
	return nil
}

// Deny rejects the pending sign-in with this user code.
func (d *DeviceStore) Deny(userCode string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.prune(d.now())

	e := d.findPending(userCode)
	if e == nil {
		return ErrNotFound
	}
	e.status = PollDenied
	return nil
}

// List returns the pending, unexpired sign-ins, oldest first.
func (d *DeviceStore) List() []Pending {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.prune(d.now())

	var out []Pending
	for _, e := range d.entries {
		if e.status == PollPending {
			out = append(out, e.pending())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Created.Before(out[j].Created)
	})
	return out
}

// prune drops expired entries and start records older than the rate window.
// The caller holds d.mu.
func (d *DeviceStore) prune(now time.Time) {
	for dc, e := range d.entries {
		if !now.Before(e.expires) {
			delete(d.entries, dc)
		}
	}
	for ip, times := range d.starts {
		kept := times[:0]
		for _, t := range times {
			if now.Sub(t) < startWindow {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(d.starts, ip)
		} else {
			d.starts[ip] = kept
		}
	}
}

// pendingCount counts unexpired pending sign-ins. The caller holds d.mu.
func (d *DeviceStore) pendingCount() int {
	n := 0
	for _, e := range d.entries {
		if e.status == PollPending {
			n++
		}
	}
	return n
}

// findPending returns the pending entry for a user code, or nil. The caller
// holds d.mu.
func (d *DeviceStore) findPending(userCode string) *entry {
	want := strings.ToUpper(strings.TrimSpace(userCode))
	for _, e := range d.entries {
		if e.status == PollPending && e.userCode == want {
			return e
		}
	}
	return nil
}

func (e *entry) pending() Pending {
	return Pending{
		UserCode:  e.userCode,
		IP:        e.ip,
		UserAgent: e.userAgent,
		Created:   e.created,
		Expires:   e.expires,
	}
}

// randomHex returns n random bytes, hex-encoded.
func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// newUserCode returns XXXX-XXXX drawn from userCodeAlphabet. The alphabet has
// 32 symbols, so a masked byte is uniform.
func newUserCode() (string, error) {
	const n = 2 * userCodeGroupSize
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	var sb strings.Builder
	for i, c := range b {
		if i == userCodeGroupSize {
			sb.WriteByte('-')
		}
		sb.WriteByte(userCodeAlphabet[int(c)&31])
	}
	return sb.String(), nil
}
