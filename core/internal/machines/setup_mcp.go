package machines

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx"
)

const (
	// mcpServerName is the opencode MCP server for the Remote PCs: the same
	// name as in the setup texts (/skill.md, Settings → MCP).
	mcpServerName = "goproxy-pcs"
	// mcpKeyFile holds the PC's MCP key next to opencode's config (mode 600).
	mcpKeyFile = "goproxy-mcp.key"
	// mcpExecTimeoutMS lets run_command use its full 600 s, as the snippets do.
	mcpExecTimeoutMS = 620000
)

// writeMCPAccess gives opencode on the PC the Remote PCs through GoProxy's MCP
// server, or (p.MCPRemove) takes that away. The key goes into its own mode-600
// file that opencode reads with {file:…}, so it is in no config file, command
// line or job line. opencode loads the change when its service restarts (the
// web UI step that follows).
func (s *Service) writeMCPAccess(ctx context.Context, m config.Machine, p ActionParams, emit func(string)) error {
	url := ""
	if !p.MCPRemove {
		d := s.opencodeDeps()
		if d.Server == nil {
			return errors.New("OpenCode sign-in is not set up")
		}
		pcIP, err := sshx.CheckAddress(ctx, m.Host, s.resolve)
		if err != nil {
			return err
		}
		server := d.Server(pcIP)
		if !serverRe.MatchString(server) {
			return errors.New(invalidServerText)
		}
		url = strings.TrimSuffix(server, "/console") + "/mcp"
	}
	c, err := s.connect(ctx, m)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	files, err := readOpencodeFiles(ctx, c, opencodeConfigNames...)
	if err != nil {
		return err
	}
	stamp := s.now().Format("20060102-150405")
	backupAndWrite := func(name string, old, out []byte) error {
		if len(old) > 0 {
			if err := writeFile(ctx, c, "opencode/"+name+".bak-goproxy-"+stamp+"-mcp", old, "600"); err != nil {
				return err
			}
		}
		return writeFile(ctx, c, "opencode/"+name, out, "600")
	}

	if p.MCPRemove {
		for _, name := range opencodeConfigNames {
			raw, ok := files[name]
			if !ok {
				continue
			}
			out, removed, err := RemoveJSONMember(raw, "mcp", "servers", mcpServerName)
			if err != nil {
				if strings.Contains(string(raw), mcpServerName) {
					return fmt.Errorf("could not edit opencode/%s: remove mcp.servers.%s there by hand", name, mcpServerName)
				}
				continue
			}
			if removed {
				if err := backupAndWrite(name, raw, out); err != nil {
					return err
				}
			}
		}
		script, err := sshx.RemoveFileScript("opencode/" + mcpKeyFile)
		if err != nil {
			return err
		}
		if res, err := c.Run(ctx, script); err != nil || res.Exit != 0 {
			return errors.New("could not remove opencode/" + mcpKeyFile)
		}
		emit("AI access to Remote PCs: removed from opencode")
		return nil
	}

	dir, err := configDir(ctx, c)
	if err != nil {
		return err
	}
	keyPath := dir + "/opencode/" + mcpKeyFile
	value, err := json.Marshal(map[string]any{
		"type":    "remote",
		"url":     url,
		"headers": map[string]string{"Authorization": "Bearer {file:" + keyPath + "}"},
		"timeout": map[string]int{"execution": mcpExecTimeoutMS},
	})
	if err != nil {
		return err
	}
	// The file that already has MCP servers, else the first config file,
	// else a new opencode.json.
	target := ""
	for _, name := range opencodeConfigNames {
		raw, ok := files[name]
		if !ok {
			continue
		}
		if hasJSONKey(raw, "mcp") {
			target = name
			break
		}
		if target == "" {
			target = name
		}
	}
	raw := files[target]
	if target == "" {
		target = "opencode.json"
	}
	base := raw
	if len(raw) == 0 {
		base = []byte("{\n  \"$schema\": \"https://opencode.ai/config.json\"\n}\n")
	}
	out, changed, err := SetJSONValue(base, value, "mcp", "servers", mcpServerName)
	if err != nil {
		return fmt.Errorf("could not add the Remote PCs to opencode/%s: %v", target, err)
	}
	if err := writeFile(ctx, c, "opencode/"+mcpKeyFile, []byte(p.MCPKey), "600"); err != nil {
		return err
	}
	if changed {
		if err := backupAndWrite(target, raw, out); err != nil {
			return err
		}
	}
	emit("AI access to Remote PCs: opencode reaches them at " + url + " (MCP server " + mcpServerName + ")")
	return nil
}

// configDir returns the PC's ${XDG_CONFIG_HOME:-$HOME/.config} as an absolute
// path that is safe inside a JSON string and a {file:…} reference.
func configDir(ctx context.Context, c *sshx.Client) (string, error) {
	res, err := c.Run(ctx, "printf '%s' \"${XDG_CONFIG_HOME:-$HOME/.config}\"\n")
	if err != nil || res.Exit != 0 {
		return "", errors.New("could not find the PC's config directory")
	}
	dir := strings.TrimRight(string(res.Stdout), "/")
	bad := !strings.HasPrefix(dir, "/") || strings.ContainsAny(dir, "{}\"\\") ||
		strings.IndexFunc(dir, unicode.IsControl) >= 0
	if bad {
		return "", errors.New("the PC's config directory has a name GoProxy cannot use")
	}
	return dir, nil
}
