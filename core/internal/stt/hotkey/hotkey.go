// Package hotkey binds a push-to-talk shortcut through the XDG desktop portal
// (org.freedesktop.portal.GlobalShortcuts). On KDE Wayland this is the only
// way for an application to receive global key events: the compositor owns
// the keyboard, and the portal emits Activated when the shortcut is pressed
// and Deactivated when it is released — exactly the hold-to-talk semantics
// PTT needs. The portal's own dialog (opened via Configure) is where the user
// chooses the actual key combination.
package hotkey

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

// debugf logs portal traffic when GOPROXY_HOTKEY_DEBUG=1; the tray keeps it
// off, but it makes portal misbehavior diagnosable from a terminal.
func debugf(format string, args ...interface{}) {
	if os.Getenv("GOPROXY_HOTKEY_DEBUG") == "1" {
		fmt.Fprintf(os.Stderr, "[hotkey] "+format+"\n", args...)
	}
}

const (
	portalName   = "org.freedesktop.portal.Desktop"
	portalPath   = dbus.ObjectPath("/org/freedesktop/portal/desktop")
	ifaceGlobal  = "org.freedesktop.portal.GlobalShortcuts"
	ifaceRequest = "org.freedesktop.portal.Request"
	ifaceSession = "org.freedesktop.portal.Session"
	ifaceReg     = "org.freedesktop.host.portal.Registry"

	// appID keeps the shortcut binding stable across tray restarts.
	appID = "org.goproxy.Tray"

	// requestTimeout bounds CreateSession/BindShortcuts round trips; the user
	// has to answer a dialog on first bind, so this is generous.
	requestTimeout = 120 * time.Second
)

// ErrCancelled is returned when the user dismisses the portal's bind dialog.
var ErrCancelled = errors.New("shortcut binding cancelled")

// Binding describes the one shortcut this process wants.
type Binding struct {
	ID          string // stable action id, e.g. "push-to-talk"
	Description string // shown in the portal dialog
	Preferred   string // XDG trigger hint, e.g. "CTRL+ALT+space"
}

// Event is one shortcut press or release.
type Event struct {
	ID   string
	Down bool
}

// Portal owns a GlobalShortcuts session.
type Portal struct {
	conn    *dbus.Conn
	session dbus.ObjectPath
	binding Binding
	events  chan Event
	sigs    chan *dbus.Signal

	mu      sync.Mutex
	trigger string
	bound   bool
	closed  bool
}

// Open registers the shortcut with the desktop portal. When the portal has no
// stored binding yet it shows its configuration dialog; the caller should be
// prepared for that on first run. Open succeeds even if the user cancels the
// dialog (Bound reports false) so the tray can offer Configure.
func Open(ctx context.Context, b Binding) (*Portal, error) {
	if b.ID == "" {
		b.ID = "push-to-talk"
	}
	if b.Description == "" {
		b.Description = "Push-to-talk dictation"
	}
	if b.Preferred == "" {
		b.Preferred = "CTRL+ALT+space"
	}
	conn, err := dbus.SessionBus()
	if err != nil {
		return nil, fmt.Errorf("session bus: %w", err)
	}
	p := &Portal{
		conn:    conn,
		binding: b,
		events:  make(chan Event, 16),
		sigs:    make(chan *dbus.Signal, 64),
	}
	// Signals must be flowing before the first portal call: CreateSession's
	// Response can arrive as soon as the method returns.
	conn.Signal(p.sigs)

	// Best effort: give the portal a stable app id so the shortcut survives
	// tray restarts. Host apps that skip this may be treated as anonymous.
	_ = conn.Object(portalName, portalPath).
		Call(ifaceReg+".Register", 0, appID, map[string]dbus.Variant{}).Err

	if err := p.createSession(ctx); err != nil {
		return nil, err
	}
	if err := p.bindShortcuts(ctx); err != nil {
		// A cancelled dialog still leaves a usable session for Configure.
		if errors.Is(err, ErrCancelled) {
			p.startDispatch()
			return p, nil
		}
		p.Close()
		return nil, err
	}
	p.startDispatch()
	return p, nil
}

func (p *Portal) createSession(ctx context.Context) error {
	token := newToken("create")
	sessionToken := newToken("session")
	handle := p.requestPath(token)
	if err := p.addMatch(handle); err != nil {
		return err
	}
	call := p.portal().Call(ifaceGlobal+".CreateSession", 0, map[string]dbus.Variant{
		"handle_token":         dbus.MakeVariant(token),
		"session_handle_token": dbus.MakeVariant(sessionToken),
	})
	if call.Err != nil {
		return fmt.Errorf("CreateSession: %w", call.Err)
	}
	var actual dbus.ObjectPath
	if err := call.Store(&actual); err == nil {
		debugf("CreateSession predicted=%s actual=%s", handle, actual)
	}
	results, err := p.waitResponse(ctx, handle)
	if err != nil {
		return fmt.Errorf("CreateSession: %w", err)
	}
	debugf("CreateSession results=%v", results)
	path, _ := results["session_handle"].Value().(string)
	if path == "" {
		return fmt.Errorf("CreateSession: portal returned no session handle")
	}
	p.session = dbus.ObjectPath(path)
	_ = p.conn.Export(sessionObject{}, p.session, ifaceSession)
	return nil
}

func (p *Portal) bindShortcuts(ctx context.Context) error {
	token := newToken("bind")
	handle := p.requestPath(token)
	if err := p.addMatch(handle); err != nil {
		return err
	}
	shortcuts := []shortcutTuple{{
		ID: p.binding.ID,
		Opts: map[string]dbus.Variant{
			"description":       dbus.MakeVariant(p.binding.Description),
			"preferred_trigger": dbus.MakeVariant(p.binding.Preferred),
		},
	}}
	call := p.portal().Call(ifaceGlobal+".BindShortcuts", 0,
		p.session, shortcuts, "",
		map[string]dbus.Variant{"handle_token": dbus.MakeVariant(token)})
	if call.Err != nil {
		return fmt.Errorf("BindShortcuts: %w", call.Err)
	}
	results, err := p.waitResponse(ctx, handle)
	if raw, ok := results["shortcuts"]; ok {
		p.applyShortcuts(shortcutsFrom(raw))
	}
	debugf("BindShortcuts err=%v results=%v bound=%v trigger=%q", err, results, p.Bound(), p.Trigger())
	if err != nil {
		var reqErr *requestError
		if errors.As(err, &reqErr) && reqErr.Code == 1 {
			return ErrCancelled
		}
		return fmt.Errorf("BindShortcuts: %w", err)
	}
	if !p.Bound() {
		return ErrCancelled
	}
	return nil
}

func (p *Portal) applyShortcuts(list []shortcutTuple) {
	for _, sc := range list {
		if sc.ID != p.binding.ID {
			continue
		}
		p.mu.Lock()
		p.bound = true
		if v, ok := sc.Opts["trigger_description"]; ok {
			if s, ok := v.Value().(string); ok {
				p.trigger = s
			}
		}
		p.mu.Unlock()
	}
}

func (p *Portal) startDispatch() {
	// Receive Activated/Deactivated/ShortcutsChanged from the portal. The
	// per-request Response matches added during setup stay in place; extra
	// matches are harmless.
	_ = p.conn.AddMatchSignal(
		dbus.WithMatchObjectPath(portalPath),
		dbus.WithMatchInterface(ifaceGlobal),
	)
	go func() {
		for sig := range p.sigs {
			switch sig.Name {
			case ifaceGlobal + ".Activated", ifaceGlobal + ".Deactivated":
				if len(sig.Body) < 2 {
					continue
				}
				session, _ := sig.Body[0].(dbus.ObjectPath)
				id, _ := sig.Body[1].(string)
				if session != p.session || id != p.binding.ID {
					continue
				}
				p.mu.Lock()
				closed := p.closed
				p.mu.Unlock()
				if closed {
					continue
				}
				select {
				case p.events <- Event{ID: id, Down: sig.Name == ifaceGlobal+".Activated"}:
				default:
				}
			case ifaceGlobal + ".ShortcutsChanged":
				if len(sig.Body) < 2 {
					continue
				}
				if session, ok := sig.Body[0].(dbus.ObjectPath); ok && session != p.session {
					continue
				}
				p.applyShortcuts(shortcutsFrom(sig.Body[1]))
			}
		}
	}()
}

// Events delivers press/release events for the bound shortcut.
func (p *Portal) Events() <-chan Event { return p.events }

// Bound reports whether the shortcut was accepted by the portal.
func (p *Portal) Bound() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.bound
}

// Trigger returns the human-readable key combination, when the portal
// reported one.
func (p *Portal) Trigger() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.trigger
}

// Configure asks the portal to show its shortcut configuration dialog.
func (p *Portal) Configure() error {
	call := p.portal().Call(ifaceGlobal+".ConfigureShortcuts", 0, p.session, "",
		map[string]dbus.Variant{})
	return call.Err
}

// Close ends the session and stops signal delivery. Idempotent.
func (p *Portal) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	session := p.session
	p.mu.Unlock()

	p.conn.RemoveSignal(p.sigs)
	if session != "" {
		// The session object is implemented by the client: emit Closed so the
		// portal releases the binding, then unexport.
		_ = p.conn.Emit(session, ifaceSession+".Closed", map[string]dbus.Variant{})
		_ = p.conn.Export(nil, session, ifaceSession)
	}
}

func (p *Portal) portal() dbus.BusObject { return p.conn.Object(portalName, portalPath) }

func (p *Portal) addMatch(handle dbus.ObjectPath) error {
	return p.conn.AddMatchSignal(
		dbus.WithMatchObjectPath(handle),
		dbus.WithMatchInterface(ifaceRequest),
		dbus.WithMatchMember("Response"),
	)
}

// waitResponse reads the Response signal for handle. It is only used during
// setup, before the dispatch goroutine starts, so it can read p.sigs directly.
func (p *Portal) waitResponse(ctx context.Context, handle dbus.ObjectPath) (map[string]dbus.Variant, error) {
	timer := time.NewTimer(requestTimeout)
	defer timer.Stop()
	for {
		select {
		case sig := <-p.sigs:
			if sig.Name != ifaceRequest+".Response" || sig.Path != handle {
				continue
			}
			if len(sig.Body) < 2 {
				continue
			}
			code, _ := sig.Body[0].(uint32)
			results, _ := sig.Body[1].(map[string]dbus.Variant)
			if code != 0 {
				return results, &requestError{Code: code}
			}
			return results, nil
		case <-timer.C:
			return nil, fmt.Errorf("portal request timed out")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// requestPath predicts the Request object path the portal will use, so the
// Response match can be installed before the method call races it.
func (p *Portal) requestPath(token string) dbus.ObjectPath {
	sender := "unknown"
	if names := p.conn.Names(); len(names) > 0 {
		sender = names[0]
	}
	sender = strings.ReplaceAll(strings.TrimPrefix(sender, ":"), ".", "_")
	return dbus.ObjectPath("/org/freedesktop/portal/desktop/request/" + sender + "/" + token)
}

// shortcutTuple mirrors the portal's (s a{sv}) shortcut entry.
type shortcutTuple struct {
	ID   string
	Opts map[string]dbus.Variant
}

// shortcutsFrom normalizes the shapes godbus can produce for a(sa{sv}).
// Structs decode as []interface{} of field values, so an array of structs is
// [][]interface{} — plus the Variant wrapper for vardict values.
func shortcutsFrom(v interface{}) []shortcutTuple {
	if variant, ok := v.(dbus.Variant); ok {
		v = variant.Value()
	}
	switch t := v.(type) {
	case []shortcutTuple:
		return t
	case [][]interface{}:
		out := make([]shortcutTuple, 0, len(t))
		for _, fields := range t {
			if sc, ok := tupleFromFields(fields); ok {
				out = append(out, sc)
			}
		}
		return out
	case []interface{}:
		out := make([]shortcutTuple, 0, len(t))
		for _, item := range t {
			if fields, ok := item.([]interface{}); ok {
				if sc, ok := tupleFromFields(fields); ok {
					out = append(out, sc)
				}
			}
		}
		return out
	}
	return nil
}

func tupleFromFields(fields []interface{}) (shortcutTuple, bool) {
	if len(fields) < 2 {
		return shortcutTuple{}, false
	}
	id, _ := fields[0].(string)
	opts, _ := fields[1].(map[string]dbus.Variant)
	return shortcutTuple{ID: id, Opts: opts}, true
}

// requestError carries the portal's Response code (1 = cancelled by user).
type requestError struct{ Code uint32 }

func (e *requestError) Error() string {
	return fmt.Sprintf("portal request rejected (code %d)", e.Code)
}

type sessionObject struct{}

func (sessionObject) Close() *dbus.Error { return nil }

func newToken(prefix string) string {
	return fmt.Sprintf("goproxy_%s_%d", prefix, time.Now().UnixNano())
}
