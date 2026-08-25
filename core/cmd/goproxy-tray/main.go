// Command goproxy-tray is the optional tray companion for goproxyd.
// It is spawned by the daemon when settings.trayEnabled (default ON; toggle
// in web Settings). Click opens the web dashboard at
// http://localhost:<adminPort>/. The daemon kills this process when the toggle
// is turned off — zero extra RAM beyond the ~16 MB daemon when disabled.
//
// Build with: go build -tags tray -o goproxy-tray ./cmd/goproxy-tray
// (CGO_ENABLED=1, needs libgtk-3-dev + libappindicator3-dev). The headless
// goproxyd build does NOT link it.

package main

import (
	_ "embed"
	"flag"
	"fmt"
	"os/exec"
	"runtime"

	"github.com/getlantern/systray"
)

//go:embed icon.png
var clockPNG []byte

func main() {
	var adminPort int
	flag.IntVar(&adminPort, "admin-port", 4881, "admin/web UI port")
	flag.Parse()
	if adminPort <= 0 {
		adminPort = 4881
	}
	systray.Run(func() { onReady(adminPort) }, onExit)
}

func onReady(adminPort int) {
	url := fmt.Sprintf("http://localhost:%d/", adminPort)
	systray.SetIcon(clockPNG)
	systray.SetTitle("GoProxy")
	systray.SetTooltip(fmt.Sprintf("GoProxy — %s", url))

	mOpen := systray.AddMenuItem("Open dashboard", "Open web UI in browser")
	systray.AddSeparator()
	mQuit := systray.AddMenuItem("Quit tray", "Close the tray icon (daemon keeps running; re-enable in web Settings)")
	_ = runtime.GOOS

	go func() {
		for {
			select {
			case <-mOpen.ClickedCh:
				openURL(url)
			case <-mQuit.ClickedCh:
				systray.Quit()
				return
			}
		}
	}()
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
