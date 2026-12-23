package machines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx"
)

// applyModels makes a saved model choice live on the PC: it writes the
// default model, restarts opencode and waits until the running opencode has
// both. A PC that is not set up yet is left alone; setup uses the choice.
func (s *Service) applyModels(ctx context.Context, m config.Machine, emit func(string)) error {
	emit(fmt.Sprintf("Saved in GoProxy: %s, default %s.", countOf(len(m.Models), "model"), m.DefaultModel))
	// DSH's part is reported, not fatal: opencode still gets the choice.
	if err := s.dshApplyModels(ctx, m, emit); err != nil {
		emit("DSH: " + err.Error())
	}
	version, signedIn, err := s.opencodeState(ctx, m)
	switch {
	case errors.Is(err, errNotInstall):
		emit("opencode is not installed on this PC yet. Setup OpenCode will use this choice.")
		return nil
	case err != nil:
		return err
	case opencodeTooOld(version) || !signedIn:
		emit("opencode on this PC is not connected to GoProxy yet. Setup OpenCode will use this choice.")
		return nil
	}
	if err := s.writeDefaultModel(ctx, m, emit); err != nil {
		return err
	}
	c, err := s.connect(ctx, m)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	if err := restartWithNotice(ctx, c, emit); err != nil {
		return err
	}
	return s.confirmLive(ctx, c, m, emit)
}

// restartWithNotice tells how many sessions a restart stops, then restarts
// opencode. Used by every action that makes a new setting live.
func restartWithNotice(ctx context.Context, c *sshx.Client, emit func(string)) error {
	if n := workingSessions(ctx, c); n == 1 {
		emit("1 session was working in opencode. The restart stops it; tell it to continue.")
	} else if n > 1 {
		emit(fmt.Sprintf("%d sessions were working in opencode. The restart stops them; tell them to continue.", n))
	}
	emit("Restarting opencode")
	return restartOpencode(ctx, c, emit)
}

// pollLive calls check until it reports true or liveWait is over, and returns
// the last result. A restarted opencode has nothing for a moment, so one look
// is not enough.
func (s *Service) pollLive(ctx context.Context, check func(context.Context) (bool, error)) (bool, error) {
	deadline := time.Now().Add(s.liveWait)
	for {
		ok, err := check(ctx)
		if ok || !time.Now().Before(deadline) || ctx.Err() != nil {
			return ok, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(min(time.Second, s.liveWait/10)):
		}
	}
}

// restartOpencode restarts opencode's background service, which every open
// opencode window on the PC uses. It starts the service when it is not running.
func restartOpencode(ctx context.Context, c *sshx.Client, emit func(string)) error {
	res, err := c.RunStream(ctx, findOpencodeSh+"\"$GP_OC\" service restart </dev/null\n", streamTo(emit))
	if err != nil {
		return errors.New(failureText(ctx, err, "could not restart opencode"))
	}
	if res.Exit != 0 {
		return errors.New("could not restart opencode")
	}
	return nil
}

// workingSessions is how many sessions are answering a prompt right now; 0
// when opencode cannot tell.
func workingSessions(ctx context.Context, c *sshx.Client) int {
	var doc struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	res, err := c.Run(ctx, findOpencodeSh+"\"$GP_OC\" api GET /api/session/active </dev/null\n")
	if err != nil || res.Exit != 0 || json.Unmarshal(res.Stdout, &doc) != nil {
		return 0
	}
	return len(doc.Data)
}

// confirmLive asks the running opencode for its models and its default until
// both are what GoProxy offers this PC.
func (s *Service) confirmLive(ctx context.Context, c *sshx.Client, m config.Machine, emit func(string)) error {
	d := s.opencodeDeps()
	if d.Offered == nil || m.DefaultModel == "" {
		return nil
	}
	emit("Checking that opencode has the new models")
	provider := s.providerID()
	want := uniqueSorted(d.Offered(ctx, m.ConsoleUserID))
	wantDef := provider + "/" + m.DefaultModel
	var got []string
	var def string
	var err error
	ok, err := s.pollLive(ctx, func(ctx context.Context) (bool, error) {
		got, err = listedModels(ctx, c, provider)
		def = ""
		if err == nil {
			def, err = defaultModel(ctx, c)
		}
		return err == nil && slices.Equal(got, want) && def == wantDef, err
	})
	switch {
	case ok:
		emit(fmt.Sprintf("Live: opencode lists %s and starts with %s.", countOf(len(got), "model"), def))
		return nil
	case ctx.Err() != nil:
		return errors.New(failureText(ctx, ctx.Err(), "stopped while checking opencode"))
	case err != nil:
		return errors.New("opencode restarted, but does not answer: " + failureText(ctx, err, "no model list"))
	case !slices.Equal(got, want):
		return fmt.Errorf("opencode restarted, but still shows another model list (%d instead of %d); save again in a minute", len(got), len(want))
	case def == "":
		return errors.New("opencode restarted, but has no default model")
	}
	return fmt.Errorf("the models are live, but opencode starts with %s instead of %s; another opencode config file on this PC sets it", def, wantDef)
}

// listedModels is what "opencode models" shows for one provider, sorted.
func listedModels(ctx context.Context, c *sshx.Client, provider string) ([]string, error) {
	res, err := c.Run(ctx, findOpencodeSh+"\"$GP_OC\" models </dev/null\n")
	if err != nil {
		return nil, err
	}
	if res.Exit != 0 {
		return nil, errors.New("opencode models failed")
	}
	var ids []string
	for line := range strings.Lines(string(res.Stdout)) {
		if id, ok := strings.CutPrefix(strings.TrimSpace(line), provider+"/"); ok {
			ids = append(ids, id)
		}
	}
	return uniqueSorted(ids), nil
}

// defaultModel is the "<provider>/<model>" new sessions start with; "" when
// opencode has none.
func defaultModel(ctx context.Context, c *sshx.Client) (string, error) {
	res, err := c.Run(ctx, findOpencodeSh+"\"$GP_OC\" api GET /api/model/default </dev/null\n")
	if err != nil {
		return "", err
	}
	var doc struct {
		Data *struct {
			ID         string `json:"id"`
			ProviderID string `json:"providerID"`
		} `json:"data"`
	}
	if res.Exit != 0 || json.Unmarshal(res.Stdout, &doc) != nil {
		return "", errors.New("opencode did not say its default model")
	}
	if doc.Data == nil || doc.Data.ID == "" {
		return "", nil
	}
	return doc.Data.ProviderID + "/" + doc.Data.ID, nil
}

func countOf(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}
