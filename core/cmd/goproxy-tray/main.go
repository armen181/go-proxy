//go:build linux

// Command goproxy-tray is the optional tray companion for GoProxy. It is a
// separate program: goproxyd never starts it and does not know about it. You
// start it yourself (or from its XDG autostart entry) and point it at any
// GoProxy with --url, including one running in a container on another machine.
//
//	goproxy-tray --url http://localhost:4881 --token-file ~/.config/goproxy/tray-token
//
// With --token-file (a device token, mode 0600) it shows desktop notifications
// from the daemon's /api/events stream (notify-send). Without it the tray shows
// the menu only. Click opens the web dashboard at the --url address.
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
// Build with: go build -o goproxy-tray ./cmd/goproxy-tray
// (CGO_ENABLED=1, needs libgtk-3-dev + libappindicator3-dev). The goproxyd
// build does NOT link it.

package main

import (
	"context"
	_ "embed"
	"flag"
	"fmt"
	"log"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/getlantern/systray"
	"github.com/goproxy/goproxy-core/internal/notify"
	"github.com/goproxy/goproxy-core/internal/stt/settings"
	"github.com/goproxy/goproxy-core/internal/trayclient"
)

// Version is stamped at build time by scripts/version.sh (-X main.Version=...).
var Version = "dev"

//go:embed icon.png
var clockPNG []byte

//go:embed icon-peak.png
var clockPeakPNG []byte

var cancelEvents context.CancelFunc = func() {}

func main() {
	baseURL := flag.String("url", "http://localhost:4881", "GoProxy admin URL (web UI and API)")
	tokenFile := flag.String("token-file", "", "file (mode 0600) holding a device token; enables desktop notifications")
	adminPort := flag.Int("admin-port", 0, "alias for --url http://localhost:PORT (kept for old scripts)")
	showVersion := flag.Bool("version", false, "print the version and exit (reads no config)")
	flag.Parse()
	if *showVersion {
		fmt.Printf("goproxy-tray %s (%s/%s, %s)\n", Version, runtime.GOOS, runtime.GOARCH, runtime.Version())
		return
	}

	base := *baseURL
	urlSet, portSet := false, false
	flag.Visit(func(f *flag.Flag) {
		urlSet = urlSet || f.Name == "url"
		portSet = portSet || f.Name == "admin-port"
	})
	if portSet {
		if urlSet {
			log.Fatal("goproxy-tray: use either --url or --admin-port, not both")
		}
		if *adminPort <= 0 {
			log.Fatal("goproxy-tray: --admin-port must be a port number")
		}
		base = fmt.Sprintf("http://localhost:%d", *adminPort)
	}
	base = strings.TrimRight(base, "/")

	var token string
	if *tokenFile != "" {
		tok, err := trayclient.ReadToken(*tokenFile)
		if err != nil {
			log.Fatalf("goproxy-tray: %v", err)
		}
		token = tok
	}
	systray.Run(func() { onReady(base, token) }, onExit)
}

func isDeepSeekPeak(t time.Time) bool {
	h := t.UTC().Hour()
	return (h >= 1 && h < 4) || (h >= 6 && h < 10)
}

func onReady(base, token string) {
	peak := isDeepSeekPeak(time.Now())
	systray.SetTitle("GoProxy")
	dashboard := base + "/"

	var events context.Context
	events, cancelEvents = context.WithCancel(context.Background())
	if token != "" {
		// The desktop notifier is the same one the daemon uses, so the texts match.
		desk := notify.NewDesktop(func() bool { return true })
		go func() {
			err := trayclient.Run(events, trayclient.Options{
				URL: base, Token: token, Handle: desk.Handle, Logf: log.Printf,
			})
			if err != nil && events.Err() == nil {
				log.Printf("goproxy-tray: event client stopped: %v", err)
			}
		}()
	} else {
		log.Printf("goproxy-tray: no --token-file; desktop notifications are off")
	}

	mOpen := systray.AddMenuItem("Open dashboard", "Open web UI in browser")
	mPeak := systray.AddMenuItemCheckbox("", "", false)
	mPeak.Disable()
	updatePeakMenu(mPeak, peak)
	systray.AddSeparator()

	ui := newPTTUI(settings.DefaultPath(), settings.Load(settings.DefaultPath()), dashboard, peak)
	ui.buildMenu()

	systray.AddSeparator()
	mQuit := systray.AddMenuItem("Quit tray", "Close the tray icon (GoProxy keeps running)")

	go func() {
		tk := time.NewTicker(time.Minute)
		defer tk.Stop()
		for {
			select {
			case <-mOpen.ClickedCh:
				openURL(dashboard)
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

func onExit() { cancelEvents() }

func openURL(url string) {
	for _, try := range [][]string{{"xdg-open", url}, {"gio", "open", url}, {"sensible-browser", url}} {
		if _, err := exec.LookPath(try[0]); err == nil {
			_ = exec.Command(try[0], try[1:]...).Start()
			return
		}
	}
}
