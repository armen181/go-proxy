package machines

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx"
)

// GoProxy's part of a connected dsh: its provider with the models and limits,
// the default model, the compaction thresholds and the quota plugin. The file
// dshRevFile on the PC says which state of it was written last, so the monitor
// sees when this GoProxy would write something else (a new GoProxy version, a
// changed setting or model list) and brings the PC up to date by itself.

const dshRevFile = ".local/share/goproxy/dsh/goproxy.rev"

type dshPart struct {
	models   int
	provider dshProvider
	def      *dshDefault
	policies []dshCompactionPolicy
}

// dshPartFor is what GoProxy writes to the PC now.
func (s *Service) dshPartFor(ctx context.Context, m config.Machine, pcIP net.IP, uid, wantDefault string) (dshPart, error) {
	d := s.opencodeDeps()
	if d.Server == nil || d.DSHModels == nil {
		return dshPart{}, errors.New("DeepSeek Harness setup is not available")
	}
	server := d.Server(pcIP)
	if !serverRe.MatchString(server) {
		return dshPart{}, errors.New(invalidServerText)
	}
	models := d.DSHModels(ctx, uid)
	if len(models) == 0 {
		return dshPart{}, errors.New("GoProxy offers no models to this PC; choose some in its Models list")
	}
	settings := s.live.Get().Settings
	wait := config.PCHeaderTimeoutSec(settings.Opencode, m)
	return dshPart{
		models:   len(models),
		provider: dshProviderFor(strings.TrimSuffix(server, "/console")+"/v1", models, wait),
		def:      dshDefaultFor(wantDefault, models),
		policies: dshCompactionPolicies(settings, m, models),
	}, nil
}

// patch puts the part into dsh's home patch src.
func (p dshPart) patch(src []byte) ([]byte, error) {
	out, err := editDSHPatch(src, p.provider, p.def)
	if err != nil {
		return nil, err
	}
	return editDSHCompaction(out, p.policies)
}

// rev names this state of the part: the hash of what it writes into an empty
// patch and of the plugin's files.
func (p dshPart) rev() (string, error) {
	h := sha256.New()
	out, err := p.patch(nil)
	if err != nil {
		return "", err
	}
	h.Write(out)
	for _, name := range dshPluginFiles {
		data, err := dshPluginFS.ReadFile("dshplugin/" + name)
		if err != nil {
			return "", err
		}
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// dshWritePart writes GoProxy's part to the PC. dsh reads the patch on its
// next request; a changed plugin waits for dsh's next start.
func (s *Service) dshWritePart(ctx context.Context, c *sshx.Client, m config.Machine, pcIP net.IP, uid, wantDefault string, emit func(string)) error {
	p, err := s.dshPartFor(ctx, m, pcIP, uid, wantDefault)
	if err != nil {
		return err
	}
	files, err := readHomeFiles(ctx, c, ".dsh", "cordis.patch.yml")
	if err != nil {
		return err
	}
	patch, err := p.patch(files["cordis.patch.yml"])
	if err != nil {
		return err
	}
	write := func(rel string, data []byte, mode string) error {
		script, err := sshx.WriteHomeFileScript(rel, data, mode)
		if err != nil {
			return errors.New("could not write ~/" + rel)
		}
		return runOK(ctx, c, script, "could not write ~/"+rel)
	}
	if err := write(".dsh/cordis.patch.yml", patch, "600"); err != nil {
		return err
	}
	emit(fmt.Sprintf("DSH lists %s; the default is %s", countOf(p.models, "GoProxy model"), p.def.Model))
	if err := s.dshInstallPlugin(ctx, c, emit); err != nil {
		return err
	}
	rev, err := p.rev()
	if err != nil {
		return err
	}
	return write(dshRevFile, []byte(rev+"\n"), "644")
}

// dshPartTry is the last time the monitor brought a PC's part up to date.
type dshPartTry struct {
	rev string
	at  time.Time
}

// keepDSHPart starts a dsh-refresh when a connected dsh has another state of
// GoProxy's part than this GoProxy writes. It restarts nothing. A PC where it
// does not work is tried again after an hour.
func (s *Service) keepDSHPart(ctx context.Context, v View) {
	if !v.Status.Online || !v.Status.DSHConnected || (v.Job != nil && !v.Job.Waiting) {
		return
	}
	pcIP, err := s.checkAddress(ctx, v.Host)
	if err != nil {
		return
	}
	p, err := s.dshPartFor(ctx, v.Machine, pcIP, v.DSHUserID, v.DefaultModel)
	if err != nil {
		return
	}
	rev, err := p.rev()
	if err != nil || rev == v.Status.dshRev {
		return
	}
	now := s.now()
	s.mu.Lock()
	last := s.partTries[v.ID]
	again := last.rev != rev || now.Sub(last.at) >= time.Hour
	if again {
		s.partTries[v.ID] = dshPartTry{rev, now}
	}
	s.mu.Unlock()
	if again {
		_, _ = s.Start(v.ID, ActionDSHRefresh, ActionParams{Quiet: true}) // busy: the next round
	}
}
