//go:build linux

// Package keymon watches the system keyboards through /dev/input/event*
// (evdev) and reports when the configured key combination is pressed and
// released. This is the only way an ordinary Wayland application can observe
// global key state — the compositor does not forward keys to clients — and it
// needs read access to the input devices (the input group or a udev uaccess
// rule). No key is ever suppressed: the combination still reaches the focused
// application.
package keymon

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	evKey     = 0x01
	keyPress  = 1
	keyRepeat = 2
	keyMax    = 0x2ff
	eventSize = 24 // struct input_event on 64-bit Linux
)

// debugKeys logs every key event when GOPROXY_KEYMON_DEBUG_KEYS=1.
var debugKeys = os.Getenv("GOPROXY_KEYMON_DEBUG_KEYS") == "1"

// skipVirtual keeps injected-input devices (ydotoold) out of the monitor so
// the tray never reacts to keys it synthesizes itself. The live test flips it
// to use ydotool as a synthetic keyboard.
var skipVirtual = true

// comboIdleTimeout is how long an active combination may go without any key
// event before it is force-released. Holding a key generates autorepeat, so
// silence means the keyboard vanished mid-press (Bluetooth sleep, unplug).
const comboIdleTimeout = 5 * time.Second

// ErrNoKeyboard means no keyboard device was found at all.
var ErrNoKeyboard = errors.New("no keyboard device found")

// ErrPermission means keyboards exist but /dev/input/event* is not readable.
var ErrPermission = errors.New("permission denied on /dev/input/event* — add your user to the input group and re-login")

// Event is a press (Down) or release of the configured combination.
type Event struct{ Down bool }

// Combo is a parsed key combination: groups of alternative key codes (left /
// right modifiers) plus the main key.
type Combo struct {
	Name    string
	groups  [][]uint16
	main    uint16
	allowed map[uint16]bool
}

// Monitor owns the device readers and the combination state machine.
type Monitor struct {
	events chan Event

	mu      sync.Mutex
	combo   Combo
	pressed map[uint16]bool
	active  bool
	capture bool
	onCap   func(Combo)

	devices   map[string]*device
	stop      chan struct{}
	wg        sync.WaitGroup
	lastEvent time.Time
}

// Start parses trigger (XDG syntax, e.g. "CTRL+ALT+space") and begins
// monitoring. It returns ErrNoKeyboard when the process cannot read any
// event device.
func Start(trigger string) (*Monitor, error) {
	combo, err := Parse(trigger)
	if err != nil {
		return nil, err
	}
	m := &Monitor{
		events:  make(chan Event, 8),
		combo:   combo,
		pressed: make(map[uint16]bool),
		devices: make(map[string]*device),
		stop:    make(chan struct{}),
	}
	if err := m.scan(); err != nil {
		return nil, err
	}
	m.wg.Add(2)
	go m.rescanLoop()
	go m.watchdog()
	return m, nil
}

// Events delivers combination presses and releases.
func (m *Monitor) Events() <-chan Event { return m.events }

// Trigger returns the normalized combination name.
func (m *Monitor) Trigger() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.combo.Name
}

// SetTrigger swaps the watched combination.
func (m *Monitor) SetTrigger(trigger string) error {
	combo, err := Parse(trigger)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.combo = combo
	m.pressed = make(map[uint16]bool)
	m.active = false
	m.mu.Unlock()
	return nil
}

// Capture puts the monitor in capture mode: the next non-modifier key press
// is reported to fn (with the modifiers held at that moment) and becomes
// inert until the keys are released.
func (m *Monitor) Capture(fn func(Combo)) {
	m.mu.Lock()
	m.capture = true
	m.onCap = fn
	m.pressed = make(map[uint16]bool)
	m.active = false
	m.mu.Unlock()
}

// CancelCapture leaves capture mode without a new combination.
func (m *Monitor) CancelCapture() {
	m.mu.Lock()
	m.capture = false
	m.onCap = nil
	m.mu.Unlock()
}

// Close stops all readers.
func (m *Monitor) Close() {
	close(m.stop)
	m.wg.Wait()
	m.mu.Lock()
	for _, d := range m.devices {
		d.close()
	}
	m.devices = make(map[string]*device)
	m.mu.Unlock()
}

// scan opens every readable keyboard device; ErrNoKeyboard when none is
// readable (permission denied is the common case).
func (m *Monitor) scan() error {
	paths, _ := filepath.Glob("/dev/input/event*")
	sort.Strings(paths)
	denied := false
	opened := 0
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, path := range paths {
		if _, ok := m.devices[path]; ok {
			continue
		}
		d, err := openDevice(path)
		if err != nil {
			if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
				denied = true
			}
			continue
		}
		if !d.isKeyboard || (skipVirtual && d.isVirtual()) {
			d.close()
			continue
		}
		d.keys = make(map[uint16]bool)
		m.devices[path] = d
		opened++
		m.wg.Add(1)
		go m.readLoop(d)
		log.Printf("[keymon] monitoring %s (%s)", path, d.name)
	}
	if opened == 0 {
		if denied {
			return ErrPermission
		}
		return ErrNoKeyboard
	}
	return nil
}

// watchdog force-releases a combination when its keyboard stops reporting
// (a held key always autorepeats, so silence means the device went away).
func (m *Monitor) watchdog() {
	defer m.wg.Done()
	tk := time.NewTicker(2 * time.Second)
	defer tk.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-tk.C:
			m.mu.Lock()
			if m.active && time.Since(m.lastEvent) > comboIdleTimeout {
				log.Printf("[keymon] no key activity for %v while active; releasing", comboIdleTimeout)
				m.clearKeysLocked()
				m.active = false
				m.emit(Event{Down: false})
			}
			m.mu.Unlock()
		}
	}
}

func (m *Monitor) clearKeysLocked() {
	m.pressed = make(map[uint16]bool)
	for _, d := range m.devices {
		d.keys = make(map[uint16]bool)
	}
}

func (m *Monitor) rescanLoop() {
	defer m.wg.Done()
	tk := time.NewTicker(5 * time.Second)
	defer tk.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-tk.C:
			_ = m.scan()
			m.dropGone()
		}
	}
}

func (m *Monitor) dropGone() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for path, d := range m.devices {
		if !d.dead() {
			continue
		}
		log.Printf("[keymon] device gone: %s (%s)", path, d.name)
		m.releaseDeviceKeysLocked(d)
		d.close()
		delete(m.devices, path)
	}
}

// releaseDeviceKeysLocked drops the keys a vanishing device was holding and
// ends the session if that leaves the combination incomplete, so a keyboard
// that drops a release cannot leave push-to-talk stuck.
func (m *Monitor) releaseDeviceKeysLocked(d *device) {
	for code := range d.keys {
		held := false
		for _, other := range m.devices {
			if other != d && other.keys[code] {
				held = true
				break
			}
		}
		if !held {
			delete(m.pressed, code)
		}
	}
	d.keys = nil
	if m.active && !m.comboHeldLocked() {
		m.active = false
		m.emit(Event{Down: false})
	}
}

// Reset clears all tracked key state (used by the tray's force-stop action).
func (m *Monitor) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.clearKeysLocked()
	m.active = false
}

func (m *Monitor) readLoop(d *device) {
	defer m.wg.Done()
	buf := make([]byte, eventSize)
	for {
		select {
		case <-m.stop:
			return
		default:
		}
		if d.closed() {
			return
		}
		n, err := unix.Read(d.fd, buf)
		if err != nil {
			if err == unix.EAGAIN || err == unix.EINTR {
				_, _ = unix.Poll([]unix.PollFd{{Fd: int32(d.fd), Events: unix.POLLIN}}, 200)
				continue
			}
			d.markDead()
			return
		}
		if n < eventSize {
			continue
		}
		typ := uint16(buf[16]) | uint16(buf[17])<<8
		code := uint16(buf[18]) | uint16(buf[19])<<8
		value := int32(uint32(buf[20]) | uint32(buf[21])<<8 | uint32(buf[22])<<16 | uint32(buf[23])<<24)
		if typ != evKey {
			continue
		}
		m.handleKeyFrom(d, code, value)
	}
}

// handleKey is the device-less entry point used by tests.
func (m *Monitor) handleKey(code uint16, value int32) { m.handleKeyFrom(nil, code, value) }

func (m *Monitor) handleKeyFrom(d *device, code uint16, value int32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastEvent = time.Now()
	if debugKeys {
		log.Printf("[keymon] key code=%d value=%d active=%v capture=%v", code, value, m.active, m.capture)
	}
	switch value {
	case keyPress:
		if d != nil {
			d.keys[code] = true
		}
		if m.capture {
			if _, ok := modifierGroup(code); ok {
				// The first modifier is held; a second one becomes the main
				// key, which is how combinations like ALT+Shift_L are set.
				if !m.modifierHeldLocked() {
					m.pressed[code] = true
					return
				}
			} else if code == keyEscape {
				m.capture = false
				fn := m.onCap
				m.onCap = nil
				if fn != nil {
					go fn(Combo{}) // empty combo = cancelled
				}
				return
			}
			m.pressed[code] = true
			combo, ok := m.comboFromPressed(code)
			if !ok {
				return // keep capturing until a usable combination arrives
			}
			m.capture = false
			fn := m.onCap
			m.onCap = nil
			if fn != nil {
				go fn(combo)
			}
			return
		}
		m.pressed[code] = true
		if !m.active && m.matchesLocked() {
			m.active = true
			m.emit(Event{Down: true})
		}
	case keyRepeat:
		// No state change.
	case 0:
		if d != nil {
			delete(d.keys, code)
		}
		delete(m.pressed, code)
		if m.active && m.combo.allowed[code] {
			// Releasing the main key ends the session immediately; releasing a
			// modifier first keeps it alive while the main key is still held.
			// The all-released branch is a fallback for a missed main release.
			if code == m.combo.main || !m.comboHeldLocked() {
				m.active = false
				m.emit(Event{Down: false})
			}
		}
	}
}

func (m *Monitor) emit(ev Event) {
	select {
	case m.events <- ev:
	default:
	}
}

// ComboHeld reports whether any key of the configured combination is still
// physically pressed. The tray uses it to avoid typing while a modifier is
// held (which would turn the typed text into shortcuts).
func (m *Monitor) ComboHeld() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.comboHeldLocked()
}

// modifierHeldLocked reports whether a modifier is already being held during
// capture (the current key is not yet recorded).
func (m *Monitor) modifierHeldLocked() bool {
	for code := range m.pressed {
		if _, ok := modifierGroup(code); ok {
			return true
		}
	}
	return false
}

func (m *Monitor) comboHeldLocked() bool {
	for allowed := range m.combo.allowed {
		if m.pressed[allowed] {
			return true
		}
	}
	return false
}

func (m *Monitor) matchesLocked() bool {
	for _, group := range m.combo.groups {
		held := false
		for _, code := range group {
			if m.pressed[code] {
				held = true
				break
			}
		}
		if !held {
			return false
		}
	}
	if !m.pressed[m.combo.main] {
		return false
	}
	for code := range m.pressed {
		if !m.combo.allowed[code] {
			return false
		}
	}
	return true
}

// comboFromPressed builds a combination from the modifiers held right now
// plus the key just pressed. ok is false when the key or combination is not
// usable (unknown key, or a bare letter that would trigger while typing).
func (m *Monitor) comboFromPressed(main uint16) (Combo, bool) {
	name := keyName(main)
	if name == "" {
		return Combo{}, false
	}
	mods := make([]string, 0, 4)
	for _, spec := range []struct {
		name  string
		codes []uint16
	}{
		{"CTRL", []uint16{keyLeftCtrl, keyRightCtrl}},
		{"ALT", []uint16{keyLeftAlt, keyRightAlt}},
		{"SHIFT", []uint16{keyLeftShift, keyRightShift}},
		{"LOGO", []uint16{keyLeftMeta, keyRightMeta}},
		{"NUM", []uint16{keyNumLock}},
	} {
		// A modifier used as the main key (ALT+Shift_L) is not also a
		// modifier group of the same combination.
		if containsCode(spec.codes, main) {
			continue
		}
		for _, code := range spec.codes {
			if m.pressed[code] {
				mods = append(mods, spec.name)
				break
			}
		}
	}
	combo, err := Parse(strings.Join(append(mods, name), "+"))
	if err != nil {
		return Combo{}, false
	}
	return combo, true
}

// Parse converts an XDG trigger ("CTRL+ALT+space") to a Combo.
func Parse(trigger string) (Combo, error) {
	parts := strings.Split(strings.TrimSpace(trigger), "+")
	if len(parts) == 0 || strings.TrimSpace(parts[len(parts)-1]) == "" {
		return Combo{}, fmt.Errorf("invalid trigger %q", trigger)
	}
	combo := Combo{allowed: map[uint16]bool{}}
	mods := make([]string, 0, len(parts)-1)
	for _, p := range parts[:len(parts)-1] {
		mod, codes, ok := modifierByName(p)
		if !ok {
			return Combo{}, fmt.Errorf("unknown modifier %q", p)
		}
		mods = append(mods, mod)
		combo.groups = append(combo.groups, codes)
		for _, code := range codes {
			combo.allowed[code] = true
		}
	}
	keyPart := strings.TrimSpace(parts[len(parts)-1])
	code, ok := keyCode(keyPart)
	if !ok {
		return Combo{}, fmt.Errorf("unknown key %q", keyPart)
	}
	if len(combo.groups) == 0 && !isSafeSoloKey(code) {
		return Combo{}, fmt.Errorf("shortcut %q needs a modifier (or use an F-key)", trigger)
	}
	combo.main = code
	combo.allowed[code] = true
	combo.Name = strings.Join(append(mods, keyName(code)), "+")
	return combo, nil
}

func modifierByName(name string) (string, []uint16, bool) {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "CTRL", "CONTROL":
		return "CTRL", []uint16{keyLeftCtrl, keyRightCtrl}, true
	case "ALT":
		return "ALT", []uint16{keyLeftAlt, keyRightAlt}, true
	case "SHIFT":
		return "SHIFT", []uint16{keyLeftShift, keyRightShift}, true
	case "LOGO", "SUPER", "META":
		return "LOGO", []uint16{keyLeftMeta, keyRightMeta}, true
	case "NUM":
		return "NUM", []uint16{keyNumLock}, true
	}
	return "", nil, false
}

func modifierGroup(code uint16) ([]uint16, bool) {
	for _, codes := range [][]uint16{
		{keyLeftCtrl, keyRightCtrl},
		{keyLeftAlt, keyRightAlt},
		{keyLeftShift, keyRightShift},
		{keyLeftMeta, keyRightMeta},
		{keyNumLock},
	} {
		for _, c := range codes {
			if c == code {
				return codes, true
			}
		}
	}
	return nil, false
}

func isSafeSoloKey(code uint16) bool {
	return (code >= keyF1 && code <= keyF10) || code == keyF11 || code == keyF12 || code == keyPrint
}

// keyCode resolves an XDG keysym-style name to an evdev key code.
func keyCode(name string) (uint16, bool) {
	if code, ok := keyNames[name]; ok {
		return code, true
	}
	if code, ok := keyNames[strings.ToLower(name)]; ok {
		return code, true
	}
	return 0, false
}

func keyName(code uint16) string {
	for name, c := range keyNames {
		if c == code && preferredName[name] {
			return name
		}
	}
	for name, c := range keyNames {
		if c == code {
			return name
		}
	}
	return ""
}

// preferredName marks canonical spellings when several names share a code.
var preferredName = map[string]bool{
	"Return": true, "Escape": true, "space": true, "BackSpace": true,
}

// keyNames maps XDG/xkbcommon keysym names (without the XKB_KEY_ prefix) to
// Linux input key codes.
var keyNames = map[string]uint16{
	"a": 30, "b": 48, "c": 46, "d": 32, "e": 18, "f": 33, "g": 34, "h": 35,
	"i": 23, "j": 36, "k": 37, "l": 38, "m": 50, "n": 49, "o": 24, "p": 25,
	"q": 16, "r": 19, "s": 31, "t": 20, "u": 22, "v": 47, "w": 17, "x": 45,
	"y": 21, "z": 44,
	"1": 2, "2": 3, "3": 4, "4": 5, "5": 6, "6": 7, "7": 8, "8": 9, "9": 10, "0": 11,
	"space": 57, "Return": 28, "Enter": 28, "Tab": 15, "Escape": 1, "Esc": 1,
	"BackSpace": 14, "Delete": 111, "Insert": 110, "Home": 102, "End": 107,
	"Page_Up": 104, "Page_Down": 109, "Up": 103, "Down": 108, "Left": 105, "Right": 106,
	"F1": 59, "F2": 60, "F3": 61, "F4": 62, "F5": 63, "F6": 64,
	"F7": 65, "F8": 66, "F9": 67, "F10": 68, "F11": 87, "F12": 88,
	"grave": 41, "minus": 12, "equal": 13,
	"bracketleft": 26, "bracketright": 27, "backslash": 43,
	"semicolon": 39, "apostrophe": 40, "comma": 51, "period": 52, "slash": 53,
	"Caps_Lock": 58, "Print": 210, "Scroll_Lock": 70, "Pause": 119, "Menu": 127,
	// Side-specific modifier keysyms, so combinations like ALT+Shift_L can
	// name one physical modifier as the main key.
	"Shift_L": 42, "Shift_R": 54,
	"Control_L": 29, "Control_R": 97,
	"Alt_L": 56, "Alt_R": 100,
	"Super_L": 125, "Super_R": 126,
}

// Evdev modifier and special key codes.
const (
	keyEscape     = 1
	keyLeftCtrl   = 29
	keyRightCtrl  = 97
	keyLeftAlt    = 56
	keyRightAlt   = 100
	keyLeftShift  = 42
	keyRightShift = 54
	keyLeftMeta   = 125
	keyRightMeta  = 126
	keyNumLock    = 69
	keyF1         = 59
	keyF10        = 68
	keyF11        = 87
	keyF12        = 88
	keyPrint      = 210
)

type device struct {
	fd         int
	name       string
	isKeyboard bool
	mu         sync.Mutex
	isDead     bool
	isClosed   bool
	// keys tracks the codes this device currently holds so they can be
	// released if the device disappears mid-press (Bluetooth sleep, unplug).
	keys map[uint16]bool
}

func openDevice(path string) (*device, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	d := &device{fd: fd, name: ioctlString(fd, eviocgname(256))}
	d.isKeyboard = d.probeKeyboard()
	return d, nil
}

// isVirtual filters out injected-input devices (ydotoold's uinput device) so
// the monitor never reacts to keystrokes the tray itself synthesizes.
func (d *device) isVirtual() bool {
	name := strings.ToLower(d.name)
	return strings.Contains(name, "ydotoold") || strings.Contains(name, "virtual device")
}

func (d *device) probeKeyboard() bool {
	types := ioctlBits(d.fd, eviocgbit(0, 8))
	if !bitSet(types, evKey) {
		return false
	}
	keys := ioctlBits(d.fd, eviocgbit(evKey, (keyMax+7)/8))
	return bitSet(keys, 30) && bitSet(keys, 57) && bitSet(keys, 44)
}

func (d *device) close() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.isClosed {
		d.isClosed = true
		_ = unix.Close(d.fd)
	}
}

func (d *device) closed() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.isClosed
}

func (d *device) markDead() {
	d.mu.Lock()
	d.isDead = true
	d.mu.Unlock()
}

func (d *device) dead() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.isDead
}

// ioctl numbering helpers (asm-generic _IOC on Linux).
func iocRead(typ, nr, size uintptr) uintptr {
	return 2<<30 | size<<16 | typ<<8 | nr
}

func eviocgbit(ev, size int) uintptr { return iocRead('E', uintptr(0x20+ev), uintptr(size)) }
func eviocgname(size int) uintptr    { return iocRead('E', 0x06, uintptr(size)) }

func ioctlString(fd int, req uintptr) string {
	buf := make([]byte, 256)
	if err := ioctlPtr(fd, req, buf); err != nil {
		return ""
	}
	n := 0
	for n < len(buf) && buf[n] != 0 {
		n++
	}
	return string(buf[:n])
}

func ioctlBits(fd int, req uintptr) []byte {
	buf := make([]byte, 96)
	if err := ioctlPtr(fd, req, buf); err != nil {
		return nil
	}
	return buf
}

func ioctlPtr(fd int, req uintptr, buf []byte) error {
	if len(buf) == 0 {
		return fmt.Errorf("empty ioctl buffer")
	}
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), req, uintptr(unsafe.Pointer(&buf[0])))
	if errno != 0 {
		return errno
	}
	return nil
}

func bitSet(bits []byte, bit int) bool {
	if bits == nil || bit/8 >= len(bits) {
		return false
	}
	return bits[bit/8]&(1<<(bit%8)) != 0
}

func containsCode(codes []uint16, code uint16) bool {
	for _, c := range codes {
		if c == code {
			return true
		}
	}
	return false
}
