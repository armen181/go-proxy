package sshx

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

var (
	relPathRe = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	modeRe    = regexp.MustCompile(`^[0-7]{3,4}$`)
)

// validRelPath accepts a path made of safe characters that stays under the
// config directory: no "..", no leading or trailing slash, no empty path.
func validRelPath(rel string) error {
	switch {
	case !relPathRe.MatchString(rel):
		return fmt.Errorf("invalid path %q", rel)
	case strings.Contains(rel, ".."):
		return fmt.Errorf("path %q has a '..' element", rel)
	case strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/"):
		return fmt.Errorf("path %q must be relative and name a file", rel)
	}
	return nil
}

// newDelimiter returns a heredoc delimiter that is not a line of payload.
func newDelimiter(payload string) (string, error) {
	for range 16 {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		d := "GP_EOF_" + hex.EncodeToString(b[:])
		if !strings.Contains("\n"+payload+"\n", "\n"+d+"\n") {
			return d, nil
		}
	}
	return "", errors.New("could not pick a heredoc delimiter")
}

// WriteFileScript returns a POSIX script that atomically writes data to
// ${XDG_CONFIG_HOME:-$HOME/.config}/<relToConfigDir> with the given octal mode.
//
// The data travels base64-encoded inside a quoted heredoc. Base64 keeps quotes,
// dollar signs, backticks, backslashes, lines that look like the delimiter and a
// missing trailing newline exactly as they were. The script decodes into a temp
// file in the target directory, sets the mode, and renames it over the target.
func WriteFileScript(relToConfigDir string, data []byte, mode string) (string, error) {
	return writeFileScriptAt(`${XDG_CONFIG_HOME:-$HOME/.config}`, relToConfigDir, data, mode)
}

// WriteHomeFileScript is WriteFileScript for a file under $HOME, such as
// .dsh/cordis.patch.yml.
func WriteHomeFileScript(relToHome string, data []byte, mode string) (string, error) {
	return writeFileScriptAt(`$HOME`, relToHome, data, mode)
}

// writeFileScriptAt writes <base>/<rel>; base is a fixed shell expression.
func writeFileScriptAt(base, relToConfigDir string, data []byte, mode string) (string, error) {
	if err := validRelPath(relToConfigDir); err != nil {
		return "", err
	}
	if !modeRe.MatchString(mode) {
		return "", fmt.Errorf("invalid file mode %q", mode)
	}
	payload := base64.StdEncoding.EncodeToString(data)
	delim, err := newDelimiter(payload)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "umask 077\n")
	fmt.Fprintf(&b, "GP_TARGET=\"%s/%s\"\n", base, relToConfigDir)
	fmt.Fprintf(&b, "mkdir -p \"$(dirname \"$GP_TARGET\")\" || exit 1\n")
	fmt.Fprintf(&b, "GP_TMP=$(mktemp \"$GP_TARGET.XXXXXX\") || exit 1\n")
	fmt.Fprintf(&b, "GP_OUT=$(mktemp \"$GP_TARGET.XXXXXX\") || { rm -f \"$GP_TMP\"; exit 1; }\n")
	fmt.Fprintf(&b, "cat > \"$GP_TMP\" <<'%s' || { rm -f \"$GP_TMP\" \"$GP_OUT\"; exit 1; }\n", delim)
	b.WriteString(payload)
	b.WriteString("\n")
	fmt.Fprintf(&b, "%s\n", delim)
	// GNU base64 uses -d and macOS uses -D; the first form that works wins.
	fmt.Fprintf(&b, "if ! base64 -d < \"$GP_TMP\" > \"$GP_OUT\" 2>/dev/null; then\n")
	fmt.Fprintf(&b, "  base64 -D < \"$GP_TMP\" > \"$GP_OUT\" || { rm -f \"$GP_TMP\" \"$GP_OUT\"; exit 1; }\n")
	fmt.Fprintf(&b, "fi\n")
	fmt.Fprintf(&b, "rm -f \"$GP_TMP\"\n")
	fmt.Fprintf(&b, "chmod %s \"$GP_OUT\" || { rm -f \"$GP_OUT\"; exit 1; }\n", mode)
	fmt.Fprintf(&b, "mv -f \"$GP_OUT\" \"$GP_TARGET\" || { rm -f \"$GP_OUT\"; exit 1; }\n")
	return b.String(), nil
}

// RemoveFileScript returns a POSIX script that removes
// ${XDG_CONFIG_HOME:-$HOME/.config}/<relToConfigDir>. A file that is already
// gone is not an error.
func RemoveFileScript(relToConfigDir string) (string, error) {
	if err := validRelPath(relToConfigDir); err != nil {
		return "", err
	}
	return fmt.Sprintf("rm -f -- \"${XDG_CONFIG_HOME:-$HOME/.config}/%s\"\n", relToConfigDir), nil
}

// ReadConfigFilesScript returns a POSIX script that prints, for each named file
// that exists in ${XDG_CONFIG_HOME:-$HOME/.config}/opencode/, one line:
//
//	@@FILE <name> <base64 of the whole file on one line>
//
// A name that fails validation makes the script exit 2 without printing anything.
func ReadConfigFilesScript(names ...string) string {
	return readFilesScriptAt(`${XDG_CONFIG_HOME:-$HOME/.config}/opencode`, names)
}

// ReadHomeFilesScript is ReadConfigFilesScript for the files of a directory
// under $HOME, such as ".dsh". Its output parses with ParseConfigFiles.
func ReadHomeFilesScript(dirRelToHome string, names ...string) string {
	if err := validRelPath(dirRelToHome); err != nil {
		return "echo 'invalid directory name' >&2\nexit 2\n"
	}
	return readFilesScriptAt(`$HOME/`+dirRelToHome, names)
}

// readFilesScriptAt reads names from dir, a fixed shell expression.
func readFilesScriptAt(dir string, names []string) string {
	for _, n := range names {
		if err := validRelPath(n); err != nil {
			return "echo 'invalid config file name' >&2\nexit 2\n"
		}
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "GP_DIR=\"%s\"\n", dir)
	b.WriteString("for GP_N in")
	for _, n := range names {
		fmt.Fprintf(&b, " '%s'", n)
	}
	b.WriteString("; do\n")
	b.WriteString("  if [ -f \"$GP_DIR/$GP_N\" ]; then\n")
	// A file that exists but cannot be read must not look empty: the caller
	// would write a new one over it.
	b.WriteString("    [ -r \"$GP_DIR/$GP_N\" ] || { echo \"cannot read $GP_N\" >&2; exit 1; }\n")
	b.WriteString("    GP_B64=$(base64 < \"$GP_DIR/$GP_N\") || exit 1\n")
	b.WriteString("    printf '@@FILE %s ' \"$GP_N\"\n")
	b.WriteString("    printf '%s' \"$GP_B64\" | tr -d '\\n'\n")
	b.WriteString("    printf '\\n'\n")
	b.WriteString("  fi\n")
	b.WriteString("done\n")
	return b.String()
}

// ParseConfigFiles decodes the output of ReadConfigFilesScript. Lines that do
// not parse are skipped.
func ParseConfigFiles(stdout []byte) map[string][]byte {
	files := map[string][]byte{}
	for _, line := range strings.Split(string(stdout), "\n") {
		rest, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), "@@FILE ")
		if !ok {
			continue
		}
		name, payload, _ := strings.Cut(rest, " ")
		if name == "" {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			continue
		}
		files[name] = data
	}
	return files
}
