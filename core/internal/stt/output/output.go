// Package output delivers a finished transcript to the desktop: type it into
// the focused window (wtype), copy it to the clipboard (wl-copy/xclip), and
// post notifications (notify-send). All sinks are best-effort subprocesses so
// the tray keeps working when one of them is missing.
package output

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Timeouts bound every helper subprocess so a wedged compositor, clipboard
// owner or notification daemon cannot hang the tray. Clipboard and
// notification tools are quick by design, so they get the shorter bound.
const (
	typeTimeout    = 5 * time.Second
	ydotoolTimeout = 5 * time.Second
	clipTimeout    = 2 * time.Second
	notifyTimeout  = 2 * time.Second
)

// Config selects the delivery sinks.
type Config struct {
	TypeIntoWindow  bool
	CopyToClipboard bool
	PasteShortcut   PasteShortcut
}

// Deliver sends text to every enabled sink. It returns an error only when at
// least one enabled sink failed, so the caller can surface it.
func Deliver(cfg Config, text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var errs []string
	if cfg.TypeIntoWindow {
		if err := TypeText(text, cfg.PasteShortcut); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if cfg.CopyToClipboard {
		if err := CopyText(text); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// PasteShortcut selects the key chord used for paste-based typing.
type PasteShortcut string

const (
	PasteCtrlV       PasteShortcut = "ctrl+v"
	PasteShiftInsert PasteShortcut = "shift+insert"
)

// TypeText types text into the currently focused window. It prefers wtype's
// virtual keyboard; compositors that do not expose that protocol (KWin) get
// the clipboard + a synthesized paste instead, which also carries Unicode
// (Armenian) text that keycode injection cannot express.
func TypeText(text string, shortcut PasteShortcut) error {
	var wtypeErr error
	if path, err := exec.LookPath("wtype"); err == nil {
		if err := runWithStdin(typeTimeout, path, []string{"-"}, text); err == nil {
			return nil
		} else {
			wtypeErr = err
		}
	} else {
		wtypeErr = err
	}
	if err := CopyText(text); err != nil {
		return fmt.Errorf("wtype: %v; clipboard for paste: %w", wtypeErr, err)
	}
	if err := Paste(shortcut); err != nil {
		return fmt.Errorf("wtype: %v; %w", wtypeErr, err)
	}
	return nil
}

// Paste synthesizes the paste chord with ydotool (uinput), which works on
// Wayland compositors that do not implement the virtual keyboard protocol.
func Paste(shortcut PasteShortcut) error {
	path, err := exec.LookPath("ydotool")
	if err != nil {
		return fmt.Errorf("ydotool not installed (cannot paste)")
	}
	var keys []string
	switch shortcut {
	case PasteShiftInsert:
		// Shift down, Insert down, Insert up, Shift up.
		keys = []string{"42:1", "110:1", "110:0", "42:0"}
	default:
		// Ctrl down, V down, V up, Ctrl up.
		keys = []string{"29:1", "47:1", "47:0", "29:0"}
	}
	time.Sleep(80 * time.Millisecond) // let the clipboard offer settle
	ctx, cancel := context.WithTimeout(context.Background(), ydotoolTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, append([]string{"key"}, keys...)...)
	// A helper that forks children can keep the stderr pipe open after it
	// is killed; WaitDelay stops Wait from blocking on that pipe.
	cmd.WaitDelay = 500 * time.Millisecond
	if os.Getenv("YDOTOOL_SOCKET") == "" {
		if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
			socket := filepath.Join(runtimeDir, ".ydotool_socket")
			if _, err := os.Stat(socket); err == nil {
				cmd.Env = append(os.Environ(), "YDOTOOL_SOCKET="+socket)
			}
		}
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			return fmt.Errorf("ydotool paste failed: %v", err)
		}
		return fmt.Errorf("ydotool paste failed: %s", msg)
	}
	return nil
}

// CopyText puts text on the clipboard, preferring the Wayland clipboard.
func CopyText(text string) error {
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		if path, err := exec.LookPath("wl-copy"); err == nil {
			if err := runWithStdin(clipTimeout, path, nil, text); err == nil {
				return nil
			}
		}
	}
	for _, cand := range [][]string{
		{"xclip", "-selection", "clipboard"},
		{"xsel", "--clipboard", "--input"},
	} {
		if path, err := exec.LookPath(cand[0]); err == nil {
			return runWithStdin(clipTimeout, path, cand[1:], text)
		}
	}
	return fmt.Errorf("no clipboard tool (wl-copy/xclip/xsel)")
}

// Notify posts a desktop notification; failures are ignored.
func Notify(summary, body string) {
	path, err := exec.LookPath("notify-send")
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()
	_ = exec.CommandContext(ctx, path, "-a", "GoProxy", "-i", "dialog-information", summary, body).Run()
}

func runWithStdin(timeout time.Duration, path string, args []string, text string) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.WaitDelay = 500 * time.Millisecond
	cmd.Stdin = strings.NewReader(text)

	// Clipboard owners (wl-copy, xclip) fork a daemon that inherits the
	// stderr pipe. A Go-managed pipe would never reach EOF, hanging
	// cmd.Run(); a temp file avoids that while still capturing errors.
	errFile, err := os.CreateTemp("", "goproxy-stderr-*")
	if err != nil {
		cmd.Stderr = nil
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s failed: %v", path, err)
		}
		return nil
	}
	defer func() {
		name := errFile.Name()
		_ = errFile.Close()
		_ = os.Remove(name)
	}()
	cmd.Stderr = errFile

	if err := cmd.Run(); err != nil {
		if _, seekErr := errFile.Seek(0, io.SeekStart); seekErr == nil {
			if raw, readErr := io.ReadAll(io.LimitReader(errFile, 4096)); readErr == nil {
				if msg := strings.TrimSpace(string(raw)); msg != "" {
					return fmt.Errorf("%s failed: %s", path, msg)
				}
			}
		}
		return fmt.Errorf("%s failed: %v", path, err)
	}
	return nil
}
