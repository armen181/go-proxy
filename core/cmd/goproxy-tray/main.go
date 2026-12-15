//go:build linux

// Command goproxy-tray is the optional tray companion for goproxyd.
// It is spawned by the daemon when settings.trayEnabled (default ON; toggle
// in web Settings). Click opens the web dashboard at
// http://localhost:<adminPort>/. The daemon kills this process when the toggle
// is turned off — zero extra RAM beyond the ~16 MB daemon when disabled.
// During DeepSeek peak hours (01–04 & 06–10 UTC, 2× price on
// deepseek-v4-flash/pro) the icon turns warm (amber/red) so you know it's
// expensive to code then.
//
// Push-to-talk: hold the configured key combination (default CTRL+s) to
// dictate. The combination is detected by watching /dev/input/event* (evdev)
// directly — no compositor/portal dependency — which needs one-time read
// access to the input devices (see the tray's "Keyboard access denied" hint).
// Audio goes to Google's free dictation STT (the esp32s3-voice-assistant
// reference engine); the transcript is typed into the focused window and/or
// copied to the clipboard. Language, output sinks, and the shortcut are
// configurable from the tray menu (persisted in ~/.config/goproxy/tray.json).
//
// Build with: go build -o goproxyd-tray ./cmd/goproxy-tray
// (CGO_ENABLED=1, needs libgtk-3-dev + libappindicator3-dev). The headless
// goproxyd build does NOT link it.

package main

import (
	_ "embed"
	"flag"
	"fmt"
	"os/exec"
	"runtime"
	"time"

	"github.com/getlantern/systray"
	"github.com/goproxy/goproxy-core/internal/stt/settings"
)

//go:embed icon.png
var clockPNG []byte

//go:embed icon-peak.png
var clockPeakPNG []byte

func main() {
	var adminPort int
	flag.IntVar(&adminPort, "admin-port", 4881, "admin/web UI port")
	flag.Parse()
	if adminPort <= 0 {
		adminPort = 4881
	}
	systray.Run(func() { onReady(adminPort) }, onExit)
}

func isDeepSeekPeak(t time.Time) bool {
	h := t.UTC().Hour()
	return (h >= 1 && h < 4) || (h >= 6 && h < 10)
}

func onReady(adminPort int) {
	url := fmt.Sprintf("http://localhost:%d/", adminPort)
	peak := isDeepSeekPeak(time.Now())
	systray.SetTitle("GoProxy")

	ui := newPTTUI(settings.DefaultPath(), settings.Load(settings.DefaultPath()), url, peak)

	mOpen := systray.AddMenuItem("Open dashboard", "Open web UI in browser")
	mPeak := systray.AddMenuItemCheckbox("", "", false)
	mPeak.Disable()
	updatePeakMenu(mPeak, peak)
	systray.AddSeparator()

	ui.buildMenu()

	systray.AddSeparator()
	mQuit := systray.AddMenuItem("Quit tray", "Close the tray icon (daemon keeps running; re-enable in web Settings)")
	_ = runtime.GOOS

	go func() {
		tk := time.NewTicker(time.Minute)
		defer tk.Stop()
		for {
			select {
			case <-mOpen.ClickedCh:
				openURL(url)
			case <-mQuit.ClickedCh:
				ui.shutdown()
				systray.Quit()
				return
			case now := <-tk.C:
				next := isDeepSeekPeak(now)
				if next != peak {
					peak = next
					updatePeakMenu(mPeak, peak)
					ui.setPeak(peak)
				}
			}
		}
	}()
}

func updatePeakMenu(m *systray.MenuItem, peak bool) {
	if peak {
		m.SetTitle("⚠ DeepSeek PEAK — expensive now (01–04 & 06–10 UTC)")
	} else {
		m.SetTitle("DeepSeek off-peak — cheaper now")
	}
}

func onExit() {}

func openURL(url string) {
	for _, try := range [][]string{{"xdg-open", url}, {"gio", "open", url}, {"sensible-browser", url}} {
		if _, err := exec.LookPath(try[0]); err == nil {
			_ = exec.Command(try[0], try[1:]...).Start()
			return
		}
	}
}
