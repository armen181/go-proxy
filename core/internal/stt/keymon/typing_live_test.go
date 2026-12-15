//go:build linux

package keymon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/stt/output"
	"golang.org/x/sys/unix"
)

// TestLivePasteInjection validates the typing path against the real system
// without any window interaction: the text must land on the clipboard, and
// ydotool must actually inject the paste chord into the input subsystem
// (observed by reading the ydotoold virtual device back). Opt-in:
//
//	GOPROXY_TYPING_TEST=1 go test ./internal/stt/keymon -run TestLivePasteInjection -v
func TestLivePasteInjection(t *testing.T) {
	if os.Getenv("GOPROXY_TYPING_TEST") != "1" {
		t.Skip("set GOPROXY_TYPING_TEST=1 to run the live typing test")
	}
	if _, err := exec.LookPath("ydotool"); err != nil {
		t.Skip("ydotool not installed")
	}
	if _, err := exec.LookPath("wl-paste"); err != nil {
		t.Skip("wl-paste not installed")
	}
	d := findDeviceByName("ydotoold")
	if d == nil {
		t.Skip("ydotoold virtual device not readable")
	}
	defer d.close()

	const text = "GoProxy typing test 123 — բարև"
	if err := output.CopyText(text); err != nil {
		t.Fatalf("CopyText: %v", err)
	}
	clip, err := exec.Command("wl-paste").Output()
	if err != nil {
		t.Fatalf("wl-paste: %v", err)
	}
	if strings.TrimSpace(string(clip)) != text {
		t.Fatalf("clipboard = %q, want %q", clip, text)
	}

	cases := []struct {
		name     string
		shortcut output.PasteShortcut
		want     []uint16 // ordered press/release codes
	}{
		{"ctrl+v", output.PasteCtrlV, []uint16{29, 47, 47, 29}},
		{"shift+insert", output.PasteShiftInsert, []uint16{42, 110, 110, 42}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			codes := captureKeys(t, d, 1500*time.Millisecond, func() error {
				return output.Paste(tc.shortcut)
			})
			if !orderedSubsequence(codes, tc.want) {
				t.Fatalf("injected key codes %v, want ordered %v", codes, tc.want)
			}
		})
	}
}

// findDeviceByName opens the first readable input device whose name contains
// substr.
func findDeviceByName(substr string) *device {
	paths, _ := filepath.Glob("/dev/input/event*")
	for _, path := range paths {
		d, err := openDevice(path)
		if err != nil {
			continue
		}
		if strings.Contains(strings.ToLower(d.name), substr) {
			return d
		}
		d.close()
	}
	return nil
}

// captureKeys records EV_KEY press/release codes while action runs.
func captureKeys(t *testing.T, d *device, window time.Duration, action func() error) []uint16 {
	t.Helper()
	drainDevice(d)

	ch := make(chan uint16, 128)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, eventSize)
		for {
			select {
			case <-stop:
				return
			default:
			}
			n, err := unix.Read(d.fd, buf)
			if err != nil {
				if err == unix.EAGAIN || err == unix.EINTR {
					_, _ = unix.Poll([]unix.PollFd{{Fd: int32(d.fd), Events: unix.POLLIN}}, 50)
					continue
				}
				return
			}
			if n < eventSize {
				continue
			}
			typ := uint16(buf[16]) | uint16(buf[17])<<8
			code := uint16(buf[18]) | uint16(buf[19])<<8
			value := int32(uint32(buf[20]) | uint32(buf[21])<<8 | uint32(buf[22])<<16 | uint32(buf[23])<<24)
			if typ == evKey && (value == 1 || value == 0) {
				select {
				case ch <- code:
				default:
				}
			}
		}
	}()

	if err := action(); err != nil {
		t.Fatalf("inject: %v", err)
	}
	time.Sleep(window)
	close(stop)
	<-done

	var codes []uint16
	for {
		select {
		case c := <-ch:
			codes = append(codes, c)
		default:
			return codes
		}
	}
}

func drainDevice(d *device) {
	buf := make([]byte, eventSize)
	for {
		if _, err := unix.Read(d.fd, buf); err != nil {
			return
		}
	}
}

func orderedSubsequence(hay, want []uint16) bool {
	i := 0
	for _, h := range hay {
		if i < len(want) && h == want[i] {
			i++
		}
	}
	return i == len(want)
}
