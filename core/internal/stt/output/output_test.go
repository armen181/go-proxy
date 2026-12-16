package output

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeFake creates an executable shell script in dir and returns its path.
func writeFake(t *testing.T, dir, name, script string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatalf("write fake %s: %v", name, err)
	}
	return path
}

// TestTypeTextFallsBackToPaste proves the production fallback: when wtype is
// unavailable/failing, TypeText must put the text on the clipboard AND
// synthesize the paste chord with ydotool — clipboard alone is not enough.
func TestTypeTextFallsBackToPaste(t *testing.T) {
	dir := t.TempDir()
	clipOut := filepath.Join(dir, "clipboard.txt")
	ydotoolOut := filepath.Join(dir, "ydotool.args")

	writeFake(t, dir, "wtype", `echo "Compositor does not support the virtual keyboard protocol" >&2; exit 1`)
	writeFake(t, dir, "wl-copy", `cat > "$FAKE_CLIP_OUT"`)
	writeFake(t, dir, "ydotool", `printf '%s\n' "$@" > "$FAKE_YDOTOOL_OUT"`)

	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("WAYLAND_DISPLAY", "test-wayland")
	t.Setenv("FAKE_CLIP_OUT", clipOut)
	t.Setenv("FAKE_YDOTOOL_OUT", ydotoolOut)

	const text = "GoProxy typing test 123 — բարև"
	if err := TypeText(text, PasteCtrlV); err != nil {
		t.Fatalf("TypeText: %v", err)
	}

	clip, err := os.ReadFile(clipOut)
	if err != nil {
		t.Fatalf("clipboard not set: %v", err)
	}
	if string(clip) != text {
		t.Fatalf("clipboard = %q, want %q", clip, text)
	}

	args, err := os.ReadFile(ydotoolOut)
	if err != nil {
		t.Fatalf("ydotool was not invoked: %v", err)
	}
	want := "key\n29:1\n47:1\n47:0\n29:0\n"
	if string(args) != want {
		t.Fatalf("ydotool args = %q, want %q", args, want)
	}
}

// TestTypeTextShiftInsert: the terminal-friendly paste chord is selectable.
func TestTypeTextShiftInsert(t *testing.T) {
	dir := t.TempDir()
	ydotoolOut := filepath.Join(dir, "ydotool.args")
	writeFake(t, dir, "wtype", `exit 1`)
	writeFake(t, dir, "wl-copy", `cat > /dev/null`)
	writeFake(t, dir, "ydotool", `printf '%s\n' "$@" > "$FAKE_YDOTOOL_OUT"`)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("WAYLAND_DISPLAY", "test-wayland")
	t.Setenv("FAKE_YDOTOOL_OUT", ydotoolOut)

	if err := TypeText("x", PasteShiftInsert); err != nil {
		t.Fatalf("TypeText: %v", err)
	}
	args, err := os.ReadFile(ydotoolOut)
	if err != nil {
		t.Fatalf("ydotool was not invoked: %v", err)
	}
	want := "key\n42:1\n110:1\n110:0\n42:0\n"
	if string(args) != want {
		t.Fatalf("ydotool args = %q, want %q", args, want)
	}
}

// TestTypeTextUsesWtypeWhenAvailable: when wtype works, no paste happens.
func TestTypeTextUsesWtypeWhenAvailable(t *testing.T) {
	dir := t.TempDir()
	typedOut := filepath.Join(dir, "typed.txt")
	ydotoolOut := filepath.Join(dir, "ydotool.args")
	writeFake(t, dir, "wtype", `cat > "$FAKE_TYPED_OUT"`)
	writeFake(t, dir, "wl-copy", `cat > /dev/null`)
	writeFake(t, dir, "ydotool", `printf '%s\n' "$@" > "$FAKE_YDOTOOL_OUT"`)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("WAYLAND_DISPLAY", "test-wayland")
	t.Setenv("FAKE_TYPED_OUT", typedOut)
	t.Setenv("FAKE_YDOTOOL_OUT", ydotoolOut)

	const text = "typed directly"
	if err := TypeText(text, PasteCtrlV); err != nil {
		t.Fatalf("TypeText: %v", err)
	}
	typed, err := os.ReadFile(typedOut)
	if err != nil {
		t.Fatalf("wtype did not receive the text: %v", err)
	}
	if string(typed) != text {
		t.Fatalf("wtype got %q, want %q", typed, text)
	}
	if _, err := os.Stat(ydotoolOut); err == nil {
		t.Fatal("ydotool was invoked even though wtype succeeded")
	}
}

// TestDeliverTypeAndClipboard: both sinks run, and typing failures surface.
func TestDeliverTypeAndClipboard(t *testing.T) {
	dir := t.TempDir()
	clipOut := filepath.Join(dir, "clipboard.txt")
	writeFake(t, dir, "wtype", `exit 1`)
	writeFake(t, dir, "wl-copy", `cat > "$FAKE_CLIP_OUT"`)
	writeFake(t, dir, "ydotool", `exit 0`)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("WAYLAND_DISPLAY", "test-wayland")
	t.Setenv("FAKE_CLIP_OUT", clipOut)

	if err := Deliver(Config{TypeIntoWindow: true, CopyToClipboard: true, PasteShortcut: PasteCtrlV}, "hello"); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if b, _ := os.ReadFile(clipOut); strings.TrimSpace(string(b)) != "hello" {
		t.Fatalf("clipboard = %q", b)
	}
}

// TestOutputCommandTimeout: a hung ydotool must not hang the tray; Paste gives
// up well before the 10 s the fake binary would take.
func TestOutputCommandTimeout(t *testing.T) {
	dir := t.TempDir()
	writeFake(t, dir, "ydotool", "sleep 10")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("XDG_RUNTIME_DIR", "")

	start := time.Now()
	err := Paste(PasteCtrlV)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Paste with a hung ydotool returned nil")
	}
	if elapsed > 6*time.Second {
		t.Fatalf("Paste took %v, want a timeout within 6s", elapsed)
	}
}
