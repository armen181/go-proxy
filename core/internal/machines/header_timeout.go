package machines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx"
)

// SetHeaderTimeout stores how long opencode on one PC waits for the first
// answer; 0 follows the general setting. The value is live once the header
// timeout action has restarted opencode on the PC.
func (s *Service) SetHeaderTimeout(id string, sec int) error {
	if sec != 0 && (sec < config.MinHeaderTimeoutSec || sec > config.MaxHeaderTimeoutSec) {
		return fmt.Errorf("the wait must be 0 (the general value) or %d to %d seconds", config.MinHeaderTimeoutSec, config.MaxHeaderTimeoutSec)
	}
	return s.updateMachine(id, func(m *config.Machine) { m.HeaderTimeoutSec = sec })
}

// applyHeaderTimeout makes a saved wait live: it restarts opencode on the PC
// and checks that the running opencode has the new value in its provider
// settings. A PC that is offline, without opencode or not signed in keeps the
// stored value, which applies at the next start of opencode.
func (s *Service) applyHeaderTimeout(ctx context.Context, m config.Machine, emit func(string)) error {
	sec := config.PCHeaderTimeoutSec(s.live.Get().Settings.Opencode, m)
	emit("Saved in GoProxy: " + durationText(sec) + " for the first answer.")
	const later = " The value applies at the next start of opencode."
	version, signedIn, err := s.opencodeState(ctx, m)
	switch {
	case errors.Is(err, errNotInstall):
		emit("opencode is not installed on this PC yet." + later)
		return nil
	case err != nil:
		emit("This PC cannot be reached now." + later)
		return nil
	case opencodeTooOld(version) || !signedIn:
		emit("opencode on this PC is not connected to GoProxy yet." + later)
		return nil
	}
	c, err := s.connect(ctx, m)
	if err != nil {
		emit("This PC cannot be reached now." + later)
		return nil
	}
	defer func() { _ = c.Close() }()
	if err := restartWithNotice(ctx, c, emit); err != nil {
		return err
	}
	d := s.opencodeDeps()
	if d.HeaderTimeout == nil {
		return nil
	}
	want := d.HeaderTimeout(m.ConsoleUserID) * 1000
	emit("Checking that opencode has the new wait")
	provider := s.providerID()
	var got int
	ok, err := s.pollLive(ctx, func(ctx context.Context) (bool, error) {
		got, err = liveHeaderTimeoutMs(ctx, c, provider)
		return err == nil && got == want, err
	})
	switch {
	case ok:
		emit(fmt.Sprintf("opencode on %s now waits up to %s for the first answer.", m.Name, durationText(sec)))
		return nil
	case err != nil:
		return errors.New("opencode restarted, but does not answer: " + failureText(ctx, err, "no config"))
	}
	return fmt.Errorf("opencode restarted, but still waits %s instead of %s; save again in a minute", durationText(got/1000), durationText(sec))
}

// liveHeaderTimeoutMs is the provider's headerTimeout (milliseconds) in the
// config the running opencode uses.
func liveHeaderTimeoutMs(ctx context.Context, c *sshx.Client, provider string) (int, error) {
	res, err := c.Run(ctx, findOpencodeSh+"\"$GP_OC\" debug config </dev/null\n")
	if err != nil {
		return 0, err
	}
	if res.Exit != 0 {
		return 0, errors.New("opencode debug config failed")
	}
	var doc struct {
		Provider map[string]struct {
			Settings map[string]any `json:"settings"`
		} `json:"provider"`
	}
	if err := json.Unmarshal(res.Stdout, &doc); err != nil {
		return 0, errors.New("opencode did not print its config")
	}
	p, ok := doc.Provider[provider]
	if !ok {
		return 0, fmt.Errorf("opencode has no %s provider", provider)
	}
	v, ok := p.Settings["headerTimeout"].(float64)
	if !ok {
		return 0, errors.New("opencode has no headerTimeout")
	}
	return int(v), nil
}

// durationText says a wait in words: "10 minutes", "1 minute", "90 seconds".
func durationText(sec int) string {
	if sec%60 == 0 {
		return countOf(sec/60, "minute")
	}
	return countOf(sec, "second")
}
