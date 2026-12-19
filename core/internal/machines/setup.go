package machines

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx"
)

// webUIUser is the user name opencode's web UI expects.
const webUIUser = "opencode"

const (
	minWebUIPassword = 8
	maxWebUIPassword = 128
)

var errWebUIPassword = fmt.Errorf("the web UI password must be %d to %d characters: letters, digits, spaces and common symbols", minWebUIPassword, maxWebUIPassword)

// checkWebUIPassword accepts printable ASCII only: browsers disagree on how
// to send anything else in a login. The error never repeats the password.
func checkWebUIPassword(pw string) error {
	if len(pw) < minWebUIPassword || len(pw) > maxWebUIPassword {
		return errWebUIPassword
	}
	for _, r := range pw {
		if r < ' ' || r > '~' {
			return errWebUIPassword
		}
	}
	return nil
}

// setupFirstStep says what has to happen to the PC's opencode before it can
// be connected; "" means nothing.
func setupFirstStep(version string, installed bool) Action {
	switch {
	case !installed:
		return ActionInstall
	case opencodeTooOld(version):
		return ActionUpdate
	}
	return ""
}

// setupPC takes a PC from whatever state its opencode is in to a working web
// UI: install or update, connect to GoProxy, set the default model, turn on
// the web UI, and check that it answers and that opencode has the models.
// Finished steps are skipped, so it can be run again.
func (s *Service) setupPC(ctx context.Context, m config.Machine, p ActionParams, emit func(string)) error {
	version, signedIn, err := s.opencodeState(ctx, m)
	if err != nil && !errors.Is(err, errNotInstall) {
		return err
	}
	installed := err == nil
	// Chosen before the sign-in, so the first list opencode reads is short.
	if m, err = s.chooseSetupModels(m, p.DefaultModel); err != nil {
		return err
	}
	// The MCP step comes before the web UI, whose service restart loads it.
	total := 4
	if p.MCPKey != "" || p.MCPRemove {
		total = 5
	}
	step := func(n int, what string) { emit(fmt.Sprintf("Step %d of %d: %s", n, total, what)) }
	switch first := setupFirstStep(version, installed); first {
	case ActionInstall, ActionUpdate:
		if first == ActionInstall {
			step(1, "installing OpenCode 2")
		} else {
			step(1, "updating opencode "+version+" to OpenCode 2")
		}
		if err := s.installOrUpdate(ctx, m, first, emit); err != nil {
			return err
		}
	default:
		step(1, "opencode "+version+" is already installed")
	}

	if signedIn {
		step(2, "already connected to GoProxy")
	} else {
		step(2, "connecting opencode to GoProxy")
		if err := s.connectPC(ctx, m, emit); err != nil {
			return err
		}
	}

	step(3, "setting the default model")
	if err := s.writeDefaultModel(ctx, m, emit); err != nil {
		return err
	}

	if total == 5 {
		step(4, "AI access to Remote PCs")
		if err := s.writeMCPAccess(ctx, m, p, emit); err != nil {
			return err
		}
	}

	step(total, "turning on the web UI")
	if err := s.setWebUI(ctx, m, p, emit); err != nil {
		return err
	}
	now, ok := s.find(m.ID)
	if !ok {
		return ErrNotFound
	}
	port := portOrDefault(now.WebUIPort)
	if err := s.waitForWebUI(ctx, now, port); err != nil {
		return err
	}
	c, err := s.connect(ctx, now)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if err := s.confirmLive(ctx, c, now, emit); err != nil {
		return err
	}
	s.Check(ctx, m.ID)
	emit(fmt.Sprintf("Ready. Open http://%s and sign in as %q.", net.JoinHostPort(m.Host, strconv.Itoa(port)), webUIUser))
	return nil
}

// opencodeState returns the version of the PC's opencode and whether it is
// signed in to this GoProxy with a sign-in that still works. A PC without
// opencode gives errNotInstall.
func (s *Service) opencodeState(ctx context.Context, m config.Machine) (version string, signedIn bool, err error) {
	c, err := s.connect(ctx, m)
	if err != nil {
		return "", false, err
	}
	defer func() { _ = c.Close() }()
	version, err = installedOpencode(ctx, c)
	if err != nil || opencodeTooOld(version) {
		return version, false, err
	}
	d := s.opencodeDeps()
	if d.Users == nil || d.Workspace == nil || m.ConsoleUserID == "" || d.Users.ConsoleTokenCount(m.ConsoleUserID) == 0 {
		return version, false, nil
	}
	// GoProxy's side is there; opencode may have been signed out or reinstalled.
	res, err := c.Run(ctx, findOpencodeSh+"\"$GP_OC\" auth list --format json </dev/null\n")
	if err != nil || res.Exit != 0 {
		return version, false, nil
	}
	ids, err := credentialIDs(res.Stdout, d.Workspace())
	return version, err == nil && len(ids) > 0, nil
}

// waitForWebUI waits until the PC's web UI accepts the login from GoProxy's
// side of the network, which is what the owner's browser will do.
func (s *Service) waitForWebUI(ctx context.Context, m config.Machine, port int) error {
	ip, err := sshx.CheckAddress(ctx, m.Host, s.resolve)
	if err != nil {
		return err
	}
	url := "http://" + net.JoinHostPort(ip.String(), strconv.Itoa(port)) + "/"
	client := &http.Client{
		Timeout:       5 * time.Second,
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	deadline := time.Now().Add(s.webUIWait)
	refused := false
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		req.SetBasicAuth(webUIUser, m.WebUIPassword)
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode < http.StatusBadRequest {
				return nil
			}
			refused = resp.StatusCode == http.StatusUnauthorized
		}
		if !time.Now().Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(500*time.Millisecond, s.webUIWait)):
		}
	}
	if refused {
		return errors.New("the web UI answers but does not accept the new login yet; press Setup OpenCode again in a minute")
	}
	return fmt.Errorf("opencode is set up, but GoProxy cannot reach its web UI on port %d. If the PC has a firewall, allow the port there, for example: sudo ufw allow %d/tcp", port, port)
}
