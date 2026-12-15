//go:build linux

package keymon

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

func newTestMonitor(t *testing.T, trigger string) *Monitor {
	t.Helper()
	combo, err := Parse(trigger)
	if err != nil {
		t.Fatalf("Parse(%q): %v", trigger, err)
	}
	return &Monitor{
		events:  make(chan Event, 8),
		combo:   combo,
		pressed: make(map[uint16]bool),
	}
}

func expectEvent(t *testing.T, m *Monitor, down bool) {
	t.Helper()
	select {
	case ev := <-m.events:
		if ev.Down != down {
			t.Fatalf("event Down=%v, want %v", ev.Down, down)
		}
	case <-time.After(time.Second):
		t.Fatalf("no event, want Down=%v", down)
	}
}

func expectNoEvent(t *testing.T, m *Monitor) {
	t.Helper()
	select {
	case ev := <-m.events:
		t.Fatalf("unexpected event %+v", ev)
	case <-time.After(30 * time.Millisecond):
	}
}

// TestParseTriggers: XDG spellings map to the expected key codes.
func TestParseTriggers(t *testing.T) {
	cases := map[string]uint16{
		"CTRL+ALT+space":  57,
		"Control+Shift+a": 30,
		"LOGO+p":          25,
		"CTRL+F9":         67,
		"F9":              67,
	}
	for trigger, wantKey := range cases {
		combo, err := Parse(trigger)
		if err != nil {
			t.Fatalf("Parse(%q): %v", trigger, err)
		}
		if combo.main != wantKey {
			t.Errorf("Parse(%q).main = %d, want %d", trigger, combo.main, wantKey)
		}
	}
	if _, err := Parse("bogus+key"); err == nil {
		t.Error("Parse accepted a bogus modifier")
	}
	if _, err := Parse("CTRL+nosuchkey"); err == nil {
		t.Error("Parse accepted an unknown key")
	}
	if _, err := Parse("q"); err == nil {
		t.Error("Parse accepted a bare letter")
	}
	if _, err := Parse("F9"); err != nil {
		t.Errorf("Parse(F9): %v", err)
	}
}

// TestMatchPressRelease: the configured combination emits Down when all keys
// are held and Up as soon as the main key is released.
func TestMatchPressRelease(t *testing.T) {
	m := newTestMonitor(t, "CTRL+ALT+space")
	m.handleKey(keyLeftCtrl, keyPress)
	expectNoEvent(t, m)
	m.handleKey(keyLeftAlt, keyPress)
	expectNoEvent(t, m)
	m.handleKey(57, keyPress)
	expectEvent(t, m, true)
	m.handleKey(57, 0)
	expectEvent(t, m, false)
}

// TestModifierReleaseKeepsActive: letting go of a modifier first does not end
// the session while the main key is still held.
func TestModifierReleaseKeepsActive(t *testing.T) {
	m := newTestMonitor(t, "CTRL+ALT+space")
	m.handleKey(keyLeftCtrl, keyPress)
	m.handleKey(keyLeftAlt, keyPress)
	m.handleKey(57, keyPress)
	expectEvent(t, m, true)

	m.handleKey(keyLeftAlt, 0)
	expectNoEvent(t, m)
	if !m.ComboHeld() {
		t.Fatal("ComboHeld = false, want true while the main key is held")
	}
	m.handleKey(57, 0)
	expectEvent(t, m, false)
	m.handleKey(keyLeftCtrl, 0)
	if m.ComboHeld() {
		t.Fatal("ComboHeld = true after all keys released")
	}
}

// TestExtraKeyBlocks: a third unrelated key prevents the match.
func TestExtraKeyBlocks(t *testing.T) {
	m := newTestMonitor(t, "CTRL+ALT+space")
	m.handleKey(keyLeftCtrl, keyPress)
	m.handleKey(keyLeftAlt, keyPress)
	m.handleKey(30, keyPress) // 'a' also held
	m.handleKey(57, keyPress)
	expectNoEvent(t, m)
}

// TestRightModifierVariant: either Ctrl key satisfies the modifier group.
func TestRightModifierVariant(t *testing.T) {
	m := newTestMonitor(t, "CTRL+space")
	m.handleKey(keyRightCtrl, keyPress)
	m.handleKey(57, keyPress)
	expectEvent(t, m, true)
}

// TestCaptureCombination: capture mode reports held modifiers plus the key.
func TestCaptureCombination(t *testing.T) {
	m := newTestMonitor(t, "CTRL+ALT+space")
	got := make(chan Combo, 1)
	m.Capture(func(c Combo) { got <- c })
	m.handleKey(keyLeftCtrl, keyPress)
	m.handleKey(25, keyPress) // p
	select {
	case c := <-got:
		if c.Name != "CTRL+p" {
			t.Fatalf("captured %q, want CTRL+p", c.Name)
		}
	case <-time.After(time.Second):
		t.Fatal("capture callback not called")
	}
}

// TestCaptureBareLetterStaysCapturing: a modifier-less letter is rejected and
// capture continues until Escape cancels it.
func TestCaptureBareLetterStaysCapturing(t *testing.T) {
	m := newTestMonitor(t, "CTRL+ALT+space")
	got := make(chan Combo, 1)
	m.Capture(func(c Combo) { got <- c })
	m.handleKey(30, keyPress) // bare 'a': not usable
	select {
	case c := <-got:
		t.Fatalf("capture completed with %q, want none", c.Name)
	case <-time.After(30 * time.Millisecond):
	}
	m.handleKey(keyEscape, keyPress)
	select {
	case c := <-got:
		if c.Name != "" {
			t.Fatalf("cancel returned %q, want empty", c.Name)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel callback not called")
	}
}

// TestCaptureFKeyAlone: F-keys are usable without a modifier.
func TestCaptureFKeyAlone(t *testing.T) {
	m := newTestMonitor(t, "CTRL+ALT+space")
	got := make(chan Combo, 1)
	m.Capture(func(c Combo) { got <- c })
	m.handleKey(67, keyPress) // F9
	select {
	case c := <-got:
		if c.Name != "F9" {
			t.Fatalf("captured %q, want F9", c.Name)
		}
	case <-time.After(time.Second):
		t.Fatal("capture callback not called")
	}
}

// TestLiveMonitor opens the real devices and logs press/release events.
// Opt-in: GOPROXY_KEYMON_TEST=1 go test ./internal/stt/keymon -run TestLiveMonitor -v
func TestLiveMonitor(t *testing.T) {
	if os.Getenv("GOPROXY_KEYMON_TEST") != "1" {
		t.Skip("set GOPROXY_KEYMON_TEST=1 to exercise real devices")
	}
	trigger := os.Getenv("GOPROXY_KEYMON_TRIGGER")
	if trigger == "" {
		trigger = "CTRL+ALT+space"
	}
	m, err := Start(trigger)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer m.Close()
	t.Logf("monitoring %q; press the combination within 60s", m.Trigger())
	deadline := time.After(60 * time.Second)
	for {
		select {
		case ev := <-m.Events():
			t.Logf("event: Down=%v", ev.Down)
		case <-deadline:
			t.Log("no events in the window")
			return
		}
	}
}

func TestDebugDevices(t *testing.T) {
	if os.Getenv("GOPROXY_KEYMON_DEBUG") != "1" {
		t.Skip("set GOPROXY_KEYMON_DEBUG=1")
	}
	for _, path := range []string{"/dev/input/event3", "/dev/input/event20", "/dev/input/event21", "/dev/input/event0"} {
		d, err := openDevice(path)
		if err != nil {
			t.Logf("%s: open: %v", path, err)
			continue
		}
		types := ioctlBits(d.fd, eviocgbit(0, 8))
		keys := ioctlBits(d.fd, eviocgbit(evKey, (keyMax+7)/8))
		t.Logf("%s name=%q keyboard=%v types=% x keysA=%v keysSpace=%v keysZ=%v",
			path, d.name, d.isKeyboard, types, bitSet(keys, 30), bitSet(keys, 57), bitSet(keys, 44))
		d.close()
	}
}

// TestLiveYdotool validates the real device path (uinput -> evdev) without a
// physical keyboard: ydotool injects the combination and the monitor must
// report press and release. Opt-in:
//
//	GOPROXY_KEYMON_TEST=1 go test ./internal/stt/keymon -run TestLiveYdotool -v
func TestLiveYdotool(t *testing.T) {
	if os.Getenv("GOPROXY_KEYMON_TEST") != "1" {
		t.Skip("set GOPROXY_KEYMON_TEST=1 to exercise real devices")
	}
	if _, err := exec.LookPath("ydotool"); err != nil {
		t.Skip("ydotool not installed")
	}
	oldSkip := skipVirtual
	skipVirtual = false
	defer func() { skipVirtual = oldSkip }()

	cases := []struct {
		trigger string
		down    []string
		up      []string
	}{
		{"CTRL+ALT+space", []string{"29:1", "56:1", "57:1"}, []string{"57:0", "56:0", "29:0"}},
		{"ALT+Shift_L", []string{"56:1", "42:1"}, []string{"42:0", "56:0"}},
	}
	for _, tc := range cases {
		t.Run(tc.trigger, func(t *testing.T) {
			m, err := Start(tc.trigger)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			defer m.Close()

			go func() {
				time.Sleep(300 * time.Millisecond)
				_ = exec.Command("ydotool", append([]string{"key"}, tc.down...)...).Run()
				time.Sleep(400 * time.Millisecond)
				_ = exec.Command("ydotool", append([]string{"key"}, tc.up...)...).Run()
			}()

			expectEvent(t, m, true)
			expectEvent(t, m, false)
		})
	}
}

// TestParseSideSpecificModifier: ALT+Shift_L names left shift as the main key.
func TestParseSideSpecificModifier(t *testing.T) {
	combo, err := Parse("ALT+Shift_L")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if combo.main != 42 {
		t.Fatalf("main = %d, want 42 (KEY_LEFTSHIFT)", combo.main)
	}
	if combo.Name != "ALT+Shift_L" {
		t.Fatalf("name = %q", combo.Name)
	}
}

// TestMatchAltLeftShift: the default combination triggers on left Alt + left
// Shift and ends when left Shift is released.
func TestMatchAltLeftShift(t *testing.T) {
	m := newTestMonitor(t, "ALT+Shift_L")
	m.handleKey(keyLeftAlt, keyPress)
	expectNoEvent(t, m)
	m.handleKey(keyLeftShift, keyPress)
	expectEvent(t, m, true)
	m.handleKey(keyLeftShift, 0)
	expectEvent(t, m, false)
}

// TestCaptureSecondModifier: during capture, a second modifier completes the
// combination (Alt then left Shift -> ALT+Shift_L).
func TestCaptureSecondModifier(t *testing.T) {
	m := newTestMonitor(t, "ALT+s")
	got := make(chan Combo, 1)
	m.Capture(func(c Combo) { got <- c })
	m.handleKey(keyLeftAlt, keyPress)
	m.handleKey(keyLeftShift, keyPress)
	select {
	case c := <-got:
		if c.Name != "ALT+Shift_L" {
			t.Fatalf("captured %q, want ALT+Shift_L", c.Name)
		}
	case <-time.After(time.Second):
		t.Fatal("capture callback not called")
	}
}
