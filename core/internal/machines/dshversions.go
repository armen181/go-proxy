package machines

import (
	"context"
	"errors"
	"fmt"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx"
)

// dsh copies on a PC. Each version has its own folder, versions/<v>, and npm
// is a link to the one in use. An update is installed beside the running copy,
// so nothing changes under a running web UI, and the copy before it stays, so
// there is a way back. The mark .goproxy-ok says that a copy is complete.

// dshVersionsSh has the functions for it. They run in $GP_D.
const dshVersionsSh = `gp_version() { sed -n 's/^[[:space:]]*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$1/lib/node_modules/@deepseek-ai/dsh/package.json" 2>/dev/null | head -n 1; }
gp_use() { ln -s "versions/$1" npm.new && rm -f npm && mv npm.new npm; }
# The first GoProxy versions had one copy, in the folder npm.
gp_keep_old_layout() {
  rm -f npm.new
  if [ ! -d npm ] || [ -L npm ]; then return 0; fi
  GP_V=$(gp_version npm)
  case "$GP_V" in ""|*[!0-9A-Za-z.+-]*) rm -rf npm; return;; esac
  mkdir -p versions && rm -rf "versions/$GP_V" && mv npm "versions/$GP_V" && ln -s "versions/$GP_V" npm && : > "versions/$GP_V/.goproxy-ok"
}
`

// dshSwitchSh changes to the copy $GP_TO.
const dshSwitchSh = `cd "$HOME/.local/share/goproxy/dsh" || exit 1
` + dshVersionsSh + `[ -f "versions/$GP_TO/.goproxy-ok" ] || { echo "that version is not on this PC any more" >&2; exit 1; }
gp_use "$GP_TO"
`

// dshUse changes the PC to another dsh copy it has.
func dshUse(ctx context.Context, c *sshx.Client, version string) error {
	if dshVersionOK(version) == "" {
		return errors.New("invalid version")
	}
	return runOK(ctx, c, "GP_TO='"+version+"'\n"+dshSwitchSh, "could not change to DeepSeek Harness "+version)
}

// dshSkip remembers the version "Update everything" leaves alone on this PC
// ("" for none).
func (s *Service) dshSkip(id, version string) error {
	return s.updateMachine(id, func(x *config.Machine) { x.DSHSkipVersion = version })
}

// dshUpdate installs the newest Node and dsh, then restarts a web UI that was
// set up. When the new version's web UI does not come up, the PC goes back to
// the version before.
func (s *Service) dshUpdate(ctx context.Context, m config.Machine, emit func(string)) error {
	c, err := s.connect(ctx, m)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	was, err := s.readStatus(ctx, c)
	if err != nil {
		return err
	}
	if was.DSHVersion == "" {
		return errDSHMissing
	}
	if err := s.dshInstall(ctx, c, emit); err != nil {
		return err
	}
	st, err := s.readStatus(ctx, c)
	if err != nil {
		return err
	}
	if err := s.dshRefresh(ctx, c, m, st, emit); err != nil {
		return err
	}
	changed := st.DSHVersion != was.DSHVersion || st.DSHNode != was.DSHNode
	if st.DSHListen != "" && (changed || st.DSHService != "active") {
		emit("Restarting the web UI")
		if err := s.dshRestartOn(ctx, c, m, emit); err != nil {
			if st.DSHVersion == was.DSHVersion {
				return err
			}
			return s.dshGoBack(ctx, c, m, was.DSHVersion, st.DSHVersion, err, emit)
		}
	}
	s.Check(ctx, m.ID)
	return s.dshSkip(m.ID, "")
}

// dshGoBack undoes an update whose web UI failed with cause.
func (s *Service) dshGoBack(ctx context.Context, c *sshx.Client, m config.Machine, old, bad string, cause error, emit func(string)) error {
	emit(cause.Error())
	emit("Going back to DeepSeek Harness " + old)
	if err := s.dshSkip(m.ID, bad); err != nil {
		return err
	}
	if err := dshUse(ctx, c, old); err != nil {
		return err
	}
	if err := s.dshRestartOn(ctx, c, m, emit); err != nil {
		return fmt.Errorf("DeepSeek Harness %s did not start, and %s does not start any more either: %w", bad, old, err)
	}
	return fmt.Errorf("DeepSeek Harness %s did not start on this PC; %s runs again", bad, old)
}

// dshRollback changes to the other dsh copy on the PC and restarts a web UI
// that was set up.
func (s *Service) dshRollback(ctx context.Context, m config.Machine, emit func(string)) error {
	c, err := s.connect(ctx, m)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	st, err := s.readStatus(ctx, c)
	if err != nil {
		return err
	}
	if st.DSHVersion == "" {
		return errDSHMissing
	}
	if st.DSHPrevious == "" {
		return errors.New("there is no older version of DeepSeek Harness on this PC; GoProxy keeps one from the next update on")
	}
	if err := dshUse(ctx, c, st.DSHPrevious); err != nil {
		return err
	}
	emit("Changed from DeepSeek Harness " + st.DSHVersion + " to " + st.DSHPrevious)
	skip := st.DSHVersion
	if m.DSHSkipVersion == st.DSHPrevious {
		skip = "" // the owner wants that version after all
	}
	if err := s.dshSkip(m.ID, skip); err != nil {
		return err
	}
	if st.DSHListen != "" {
		emit("Restarting the web UI")
		return s.dshRestartOn(ctx, c, m, emit)
	}
	s.Check(ctx, m.ID)
	return nil
}
