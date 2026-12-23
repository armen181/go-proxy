package machines

import (
	"context"
	"embed"
	"errors"
	"regexp"
	"strings"

	"github.com/goproxy/goproxy-core/internal/sshx"
)

// GoProxy's quota plugin for dsh: it shows GoProxy's quota in dsh's composer
// bar, read from the DSH gateway (see core/internal/admin/dshproxy.go). Set up
// DSH writes it to the PC and turns it on with an insert row in the home
// patch; Disconnect takes both away.
//
//go:embed dshplugin/package.json dshplugin/index.js dshplugin/client.js
var dshPluginFS embed.FS

// dshPluginDir is the plugin's folder under the PC's home.
const dshPluginDir = ".local/share/goproxy/dsh/plugin"

var dshPluginFiles = []string{"package.json", "index.js", "client.js"}

// homeRe accepts an absolute home path that can stand in a YAML scalar.
var homeRe = regexp.MustCompile(`^/[^\x00-\x1f'"\\]*$`)

// dshInstallPlugin writes the plugin and turns it on.
func (s *Service) dshInstallPlugin(ctx context.Context, c *sshx.Client, emit func(string)) error {
	for _, name := range dshPluginFiles {
		data, err := dshPluginFS.ReadFile("dshplugin/" + name)
		if err != nil {
			return errors.New("GoProxy's DSH plugin is missing from this build")
		}
		script, err := sshx.WriteHomeFileScript(dshPluginDir+"/"+name, data, "644")
		if err != nil {
			return errors.New("could not write GoProxy's DSH plugin")
		}
		if err := runOK(ctx, c, script, "could not write GoProxy's DSH plugin"); err != nil {
			return err
		}
	}
	res, err := c.Run(ctx, "printf '%s' \"$HOME\"\n")
	if err != nil || res.Exit != 0 {
		return errors.New(failureText(ctx, err, "could not read the PC's home folder"))
	}
	home := strings.TrimRight(string(res.Stdout), "/")
	if !homeRe.MatchString(home) {
		return errors.New("the PC's home folder has a name GoProxy cannot use for DSH's plugin")
	}
	if err := s.dshPluginRow(ctx, c, home+"/"+dshPluginDir+"/index.js"); err != nil {
		return err
	}
	emit("DSH shows GoProxy's quota in its composer bar (when opened with Open DSH)")
	return nil
}

// dshPluginRow sets (index != "") or removes the plugin's insert row.
func (s *Service) dshPluginRow(ctx context.Context, c *sshx.Client, index string) error {
	files, err := readHomeFiles(ctx, c, ".dsh", "cordis.patch.yml")
	if err != nil {
		return err
	}
	out, changed, err := editDSHPlugin(files["cordis.patch.yml"], index)
	if err != nil || !changed {
		return err
	}
	w, err := sshx.WriteHomeFileScript(".dsh/cordis.patch.yml", out, "600")
	if err != nil {
		return errors.New("could not write ~/.dsh/cordis.patch.yml")
	}
	return runOK(ctx, c, w, "could not write ~/.dsh/cordis.patch.yml")
}

// dshRemovePluginSh deletes the plugin's files (the folder only when empty).
const dshRemovePluginSh = `GP_P="$HOME/.local/share/goproxy/dsh/plugin"
rm -f "$GP_P/package.json" "$GP_P/index.js" "$GP_P/client.js"
rmdir "$GP_P" 2>/dev/null
exit 0
`
