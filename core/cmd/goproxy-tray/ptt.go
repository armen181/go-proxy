//go:build linux

package main

import (
	_ "embed"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/getlantern/systray"
	"github.com/goproxy/goproxy-core/internal/stt/capture"
	"github.com/goproxy/goproxy-core/internal/stt/keymon"
	"github.com/goproxy/goproxy-core/internal/stt/output"
	"github.com/goproxy/goproxy-core/internal/stt/ptt"
	"github.com/goproxy/goproxy-core/internal/stt/settings"
)

//go:embed icon-rec.png
var recPNG []byte

// inputFixCmd is what the user needs to run once to grant evdev access.
const inputFixCmd = "sudo usermod -aG input $USER"

// modifierReleaseGrace is how long the tray waits for held modifiers to be
// released before starting transcription/delivery.
const modifierReleaseGrace = 1500 * time.Millisecond

// pttUI owns the push-to-talk menu, the controller, and the keyboard monitor.
// Its status callback runs on capture/worker goroutines, so everything that
// touches systray state goes through the mutex.
type pttUI struct {
	mu       sync.Mutex
	cfg      settings.Settings
	cfgPath  string
	url      string
	ctl      *ptt.Controller
	monitor  *keymon.Monitor
	peak     bool
	busy     bool
	lastNote string

	mEnable     *systray.MenuItem
	mStatus     *systray.MenuItem
	mShortcut   *systray.MenuItem
	mHint       *systray.MenuItem
	mType       *systray.MenuItem
	mClip       *systray.MenuItem
	mPasteCtrlV *systray.MenuItem
	mPasteShift *systray.MenuItem
	mBatch      *systray.MenuItem
	mStream     *systray.MenuItem
	mForce      *systray.MenuItem
	mMicDefault *systray.MenuItem
	micItems    map[string]*systray.MenuItem
	micNames    map[string]string
	langItems   map[string]*systray.MenuItem
}

func newPTTUI(cfgPath string, cfg settings.Settings, url string, peak bool) *pttUI {
	return &pttUI{
		cfg:     cfg,
		cfgPath: cfgPath,
		url:     url,
		peak:    peak,
	}
}

// buildMenu adds the push-to-talk items and starts the controller and
// keyboard monitor.
func (u *pttUI) buildMenu() {
	u.ctl = ptt.New(u.cfg, u.onStatus)

	u.mEnable = systray.AddMenuItemCheckbox("Push-to-talk",
		"Hold the shortcut to dictate into the focused window", u.cfg.Enabled)
	u.mStatus = systray.AddMenuItem("Idle", "Push-to-talk status")
	u.mStatus.Disable()
	u.mShortcut = systray.AddMenuItem("Shortcut: …",
		"Click, then press the new key combination (Esc cancels)")
	u.mForce = systray.AddMenuItem("Force stop listening", "Cancel the current push-to-talk session")
	u.mForce.Hide()
	u.mHint = systray.AddMenuItem("Keyboard access denied — click for the fix",
		"Read /dev/input/event* is required to watch keys")
	u.mHint.Hide()

	mMic := systray.AddMenuItem("Microphone", "Input device used for push-to-talk")
	u.micItems = make(map[string]*systray.MenuItem)
	u.micNames = make(map[string]string)
	u.mMicDefault = mMic.AddSubMenuItemCheckbox("System default",
		"Use the current default input source", u.cfg.MicDevice == "")
	mMicRescan := mMic.AddSubMenuItem("Rescan microphones", "Look for newly connected input devices")
	u.addMicSources(mMic)

	mLang := systray.AddMenuItem("Language", "Speech recognition language")
	u.langItems = make(map[string]*systray.MenuItem, len(settings.Locales))
	for _, loc := range settings.Locales {
		item := mLang.AddSubMenuItemCheckbox(
			fmt.Sprintf("%s (%s)", loc.Name, loc.Code), loc.Code, loc.Code == u.cfg.Language)
		u.langItems[loc.Code] = item
		go u.watchLanguage(loc.Code, item)
	}

	mOutput := systray.AddMenuItem("Output", "How the transcript is delivered")
	u.mType = mOutput.AddSubMenuItemCheckbox("Type into active window",
		"Type the transcript with wtype", u.cfg.TypeIntoWindow)
	u.mClip = mOutput.AddSubMenuItemCheckbox("Copy to clipboard",
		"Also copy the transcript to the clipboard", u.cfg.CopyToClipboard)
	mPaste := mOutput.AddSubMenuItem("Paste shortcut",
		"Key chord used to paste the transcript (Shift+Insert works in terminals)")
	u.mPasteCtrlV = mPaste.AddSubMenuItemCheckbox("Ctrl+V",
		"Paste with Ctrl+V (most applications)", u.cfg.PasteShortcut != "shift+insert")
	u.mPasteShift = mPaste.AddSubMenuItemCheckbox("Shift+Insert",
		"Paste with Shift+Insert (works in terminals too)", u.cfg.PasteShortcut == "shift+insert")
	mFinal := mOutput.AddSubMenuItem("Final transcript", "Which result is used as the final text")
	u.mBatch = mFinal.AddSubMenuItemCheckbox("Batch (accurate)",
		"Use the batch endpoint for the final text; streaming only shows interims",
		u.cfg.FinalSource == "batch")
	u.mStream = mFinal.AddSubMenuItemCheckbox("Streaming (fast)",
		"Use the streaming final when it arrives; fall back to batch otherwise",
		u.cfg.FinalSource == "stream")

	go u.watchEnable()
	go u.watchShortcut()
	go u.watchForce()
	go u.watchOutput()
	go u.watchPaste()
	go u.watchFinalSource()
	go u.watchHint()
	go u.watchMicDefault()
	go u.watchMicRescan(mMic, mMicRescan)

	u.updateTray()
	if u.cfg.Enabled {
		go u.openMonitor()
	}
}

func (u *pttUI) watchEnable() {
	for range u.mEnable.ClickedCh {
		u.mu.Lock()
		u.cfg.Enabled = !u.cfg.Enabled
		enabled := u.cfg.Enabled
		u.mu.Unlock()
		if enabled {
			u.mEnable.Check()
			go u.openMonitor()
		} else {
			u.mEnable.Uncheck()
			u.ctl.Cancel()
		}
		u.save()
		u.updateTray()
	}
}

// watchShortcut handles the "Shortcut:" item: when the monitor is running it
// enters capture mode, so the next combination the user presses becomes the
// new trigger.
func (u *pttUI) watchShortcut() {
	for range u.mShortcut.ClickedCh {
		u.mu.Lock()
		mon := u.monitor
		u.mu.Unlock()
		if mon == nil {
			go u.openMonitor()
			continue
		}
		u.mStatus.SetTitle("Press the new combination… (Esc cancels)")
		mon.Capture(func(c keymon.Combo) {
			if c.Name == "" {
				u.updateShortcutLabel()
				u.mStatus.SetTitle("Idle")
				return
			}
			trigger := settings.NormalizeTrigger(c.Name)
			if trigger == "" {
				u.mStatus.SetTitle("Idle — combination not usable")
				return
			}
			if err := mon.SetTrigger(trigger); err != nil {
				log.Printf("[tray] setting trigger: %v", err)
			}
			u.mu.Lock()
			u.cfg.PreferredTrigger = trigger
			u.mu.Unlock()
			u.save()
			u.updateShortcutLabel()
			u.mStatus.SetTitle("Idle — shortcut set to " + trigger)
		})
	}
}

// watchForce cancels a stuck session (missed key release, hung backend) and
// clears the monitor's key state so the next press starts fresh.
func (u *pttUI) watchForce() {
	for range u.mForce.ClickedCh {
		u.mu.Lock()
		ctl, mon := u.ctl, u.monitor
		u.mu.Unlock()
		if ctl != nil {
			ctl.Cancel()
		}
		if mon != nil {
			mon.Reset()
		}
		u.mStatus.SetTitle("Idle")
		u.updateTray()
	}
}

// addMicSources appends any not-yet-listed input sources to the Microphone
// menu.
func (u *pttUI) addMicSources(parent *systray.MenuItem) {
	sources := capture.Sources()
	present := make(map[string]bool, len(sources))
	for _, src := range sources {
		present[src.Name] = true
	}

	// Prune sources that disappeared (unplugged, suspended) so the menu and
	// the maps stay in step with the sound server. Hide outside the lock.
	var stale []*systray.MenuItem
	u.mu.Lock()
	for name, item := range u.micItems {
		if !present[name] {
			stale = append(stale, item)
			delete(u.micItems, name)
			delete(u.micNames, name)
		}
	}
	u.mu.Unlock()
	for _, item := range stale {
		item.Hide()
	}

	for _, src := range sources {
		u.mu.Lock()
		_, exists := u.micItems[src.Name]
		selected := u.cfg.MicDevice == src.Name
		u.mu.Unlock()
		if exists {
			continue
		}
		item := parent.AddSubMenuItemCheckbox(src.Description, src.Name, selected)
		u.mu.Lock()
		u.micItems[src.Name] = item
		u.micNames[src.Name] = src.Description
		u.mu.Unlock()
		go func(name string, item *systray.MenuItem) {
			for range item.ClickedCh {
				u.setMicDevice(name)
			}
		}(src.Name, item)
	}
}

func (u *pttUI) watchMicRescan(parent *systray.MenuItem, rescan *systray.MenuItem) {
	for range rescan.ClickedCh {
		u.addMicSources(parent)
	}
}

func (u *pttUI) watchMicDefault() {
	for range u.mMicDefault.ClickedCh {
		u.setMicDevice("")
	}
}

func (u *pttUI) setMicDevice(name string) {
	u.mu.Lock()
	u.cfg.MicDevice = name
	label := u.micNames[name]
	// Snapshot the items under the lock; rescans mutate micItems concurrently.
	items := make(map[string]*systray.MenuItem, len(u.micItems))
	for n, item := range u.micItems {
		items[n] = item
	}
	u.mu.Unlock()
	if label == "" {
		label = "system default"
	}
	setChecked(u.mMicDefault, name == "")
	for n, item := range items {
		setChecked(item, n == name)
	}
	u.save()
	u.mStatus.SetTitle("Idle — microphone: " + label)
}

// watchHint copies the input-group fix command to the clipboard when the
// keyboard-access item is clicked.
func (u *pttUI) watchHint() {
	for range u.mHint.ClickedCh {
		if err := output.CopyText(inputFixCmd); err != nil {
			log.Printf("[tray] clipboard: %v", err)
		}
		output.Notify("GoProxy push-to-talk",
			"Copied \""+inputFixCmd+"\" to the clipboard. Run it, then log out and back in.")
	}
}

func (u *pttUI) watchOutput() {
	for {
		select {
		case <-u.mType.ClickedCh:
			u.mu.Lock()
			u.cfg.TypeIntoWindow = !u.cfg.TypeIntoWindow
			on := u.cfg.TypeIntoWindow
			u.mu.Unlock()
			setChecked(u.mType, on)
			u.save()
		case <-u.mClip.ClickedCh:
			u.mu.Lock()
			u.cfg.CopyToClipboard = !u.cfg.CopyToClipboard
			on := u.cfg.CopyToClipboard
			u.mu.Unlock()
			setChecked(u.mClip, on)
			u.save()
		}
	}
}

func (u *pttUI) watchPaste() {
	for {
		select {
		case <-u.mPasteCtrlV.ClickedCh:
			u.setPasteShortcut("ctrl+v")
		case <-u.mPasteShift.ClickedCh:
			u.setPasteShortcut("shift+insert")
		}
	}
}

func (u *pttUI) setPasteShortcut(sc string) {
	u.mu.Lock()
	u.cfg.PasteShortcut = sc
	u.mu.Unlock()
	setChecked(u.mPasteCtrlV, sc == "ctrl+v")
	setChecked(u.mPasteShift, sc == "shift+insert")
	u.save()
}

func (u *pttUI) watchFinalSource() {
	for {
		select {
		case <-u.mBatch.ClickedCh:
			u.setFinalSource("batch")
		case <-u.mStream.ClickedCh:
			u.setFinalSource("stream")
		}
	}
}

func (u *pttUI) setFinalSource(src string) {
	u.mu.Lock()
	u.cfg.FinalSource = src
	u.mu.Unlock()
	setChecked(u.mBatch, src == "batch")
	setChecked(u.mStream, src == "stream")
	u.save()
}

func (u *pttUI) setLanguage(code string) {
	u.mu.Lock()
	prev := u.cfg.Language
	u.cfg.Language = code
	u.mu.Unlock()
	if it, ok := u.langItems[prev]; ok {
		it.Uncheck()
	}
	if it, ok := u.langItems[code]; ok {
		it.Check()
	}
	u.save()
	u.updateTray()
}

func (u *pttUI) watchLanguage(code string, item *systray.MenuItem) {
	for range item.ClickedCh {
		u.setLanguage(code)
	}
}

func (u *pttUI) save() {
	u.mu.Lock()
	cfg := u.cfg
	u.mu.Unlock()
	if err := settings.Save(u.cfgPath, cfg); err != nil {
		log.Printf("[tray] saving settings: %v", err)
	}
}

// openMonitor starts the evdev keyboard monitor. It runs off the menu thread
// because it opens every /dev/input/event* device.
func (u *pttUI) openMonitor() {
	u.mu.Lock()
	enabled := u.cfg.Enabled
	trigger := u.cfg.PreferredTrigger
	u.mu.Unlock()
	if !enabled {
		return
	}
	mon, err := keymon.Start(trigger)
	if err != nil {
		log.Printf("[tray] keyboard monitor unavailable: %v", err)
		u.mShortcut.SetTitle("Shortcut: keyboard access denied")
		u.mShortcut.SetTooltip(err.Error() + " — run: " + inputFixCmd)
		u.mHint.Show()
		u.mStatus.SetTitle("Keyboard access denied — click the fix item below")
		output.Notify("GoProxy push-to-talk",
			"Cannot read /dev/input: run \""+inputFixCmd+"\" and log out/in.")
		return
	}
	u.mu.Lock()
	old := u.monitor
	u.monitor = mon
	u.mu.Unlock()
	if old != nil {
		old.Close()
	}
	u.mHint.Hide()
	u.updateShortcutLabel()
	go u.dispatchEvents(mon)
}

func (u *pttUI) dispatchEvents(mon *keymon.Monitor) {
	for ev := range mon.Events() {
		u.mu.Lock()
		current := u.monitor == mon
		enabled := u.cfg.Enabled
		u.mu.Unlock()
		if !current {
			return
		}
		if !enabled {
			continue
		}
		if ev.Down {
			u.ctl.Start()
		} else {
			// Give the user a moment to let go of the modifier keys: the
			// transcript is typed/pasted right after transcription, and a
			// held Alt/Ctrl would turn that into shortcuts.
			deadline := time.Now().Add(modifierReleaseGrace)
			for mon.ComboHeld() && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			u.ctl.Stop()
		}
	}
}

func (u *pttUI) updateShortcutLabel() {
	u.mu.Lock()
	mon := u.monitor
	u.mu.Unlock()
	if mon == nil {
		u.mShortcut.SetTitle("Shortcut: keyboard access denied — click to retry")
		return
	}
	u.mShortcut.SetTitle("Shortcut: " + mon.Trigger())
	u.mShortcut.SetTooltip("Click, then press the new key combination (Esc cancels)")
}

// onStatus runs on controller goroutines; it updates the menu and tray icon.
func (u *pttUI) onStatus(state ptt.State, detail string) {
	u.mu.Lock()
	changed := u.busy != (state != ptt.StateIdle)
	u.busy = state != ptt.StateIdle
	u.lastNote = detail
	u.mu.Unlock()
	if changed {
		// State transitions only; transcript text is never logged.
		log.Printf("[ptt] state=%v", state)
		if u.busy {
			u.mForce.Show()
		} else {
			u.mForce.Hide()
		}
	}

	switch state {
	case ptt.StateListening:
		title := "Listening…"
		if detail != "" {
			title = "Listening… " + truncate(detail, 40)
		}
		u.mStatus.SetTitle(title)
	case ptt.StateTranscribing:
		u.mStatus.SetTitle("Transcribing…")
	default:
		if detail == "" {
			u.mStatus.SetTitle("Idle")
		} else {
			u.mStatus.SetTitle("Idle — " + truncate(detail, 48))
		}
	}
	u.updateTray()
}

// shutdown stops the keyboard monitor and cancels any active recording.
func (u *pttUI) shutdown() {
	u.mu.Lock()
	mon := u.monitor
	u.monitor = nil
	ctl := u.ctl
	u.mu.Unlock()
	if mon != nil {
		mon.Close()
	}
	if ctl != nil {
		ctl.Cancel()
	}
}

// setPeak is called by the DeepSeek peak ticker in main.go.
func (u *pttUI) setPeak(peak bool) {
	u.mu.Lock()
	u.peak = peak
	u.mu.Unlock()
	u.updateTray()
}

// updateTray applies the icon and tooltip for the current peak/busy state.
func (u *pttUI) updateTray() {
	u.mu.Lock()
	busy, peak, note := u.busy, u.peak, u.lastNote
	enabled := u.cfg.Enabled
	u.mu.Unlock()

	switch {
	case busy:
		systray.SetIcon(recPNG)
	case peak:
		systray.SetIcon(clockPeakPNG)
	default:
		systray.SetIcon(clockPNG)
	}

	parts := []string{"GoProxy"}
	if peak {
		parts = append(parts, "PEAK hours (DeepSeek 2×)")
	}
	if !enabled {
		parts = append(parts, "push-to-talk off")
	} else if busy {
		parts = append(parts, "PTT active")
	}
	if note != "" {
		parts = append(parts, note)
	}
	parts = append(parts, u.url)
	systray.SetTooltip(strings.Join(parts, " — "))
}

func setChecked(item *systray.MenuItem, checked bool) {
	if checked {
		item.Check()
	} else {
		item.Uncheck()
	}
}

func truncate(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max]) + "…"
}
