package machines

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/goproxy/goproxy-core/internal/config"
)

// Reading and writing one file on a PC for the MCP tools. A key can do the
// same with a command; here a path or a text needs no quoting by the client,
// and a file is never left half written.

const (
	// MaxFileRead is the most one ReadFile call returns.
	MaxFileRead = 64 << 10
	// MaxFileWrite is the most one WriteFile call takes: with JSON's escapes
	// it still fits into a request.
	MaxFileWrite = 256 << 10
	// maxAppendTo is the largest file WriteFile appends to: it makes a copy.
	maxAppendTo = 64 << 20
	maxPathLen  = 4096
)

// FilePart is a piece of a file: Text starts at byte Start, Next is the offset
// to go on from, Size the size of the whole file. NotUTF8 says that some bytes
// are no text in UTF-8 and stand as "�" in Text.
type FilePart struct {
	Text              string
	Start, Next, Size int64
	NotUTF8           bool
}

// errBinary is returned for a file with NUL bytes.
var errBinary = errors.New("this is a binary file; use run_command on it (file, xxd), or get_ssh_access and scp to copy it")

func init() {
	for code, text := range map[string]string{
		"missing":  "the file does not exist",
		"folder":   "this is a folder, not a file",
		"special":  "this is not a regular file",
		"perm":     "no permission: this user may not open the file",
		"nofolder": "the folder does not exist; set create_folders to true to make it",
		"mkdir":    "could not make the folder",
		"dirperm":  "no permission to write in the file's folder",
		"owner":    "the file's owner and group could not be kept, so nothing was changed; use run_command",
		"big":      fmt.Sprintf("the file is larger than %d MB; append to it with run_command", maxAppendTo>>20),
		"write":    "could not write the file (is the disk full?); nothing was changed",
	} {
		scriptErrors[code] = errors.New(text)
	}
}

// pathWord turns a path from a client into one shell word. It is always
// absolute, so it can neither leave its quotes nor look like an option. "~/x"
// and "x" are in the home folder, where run_command starts too.
func pathWord(p string) (string, error) {
	switch {
	case p == "":
		return "", errors.New("the path is empty")
	case len(p) > maxPathLen:
		return "", fmt.Errorf("the path is too long (at most %d bytes)", maxPathLen)
	case strings.ContainsRune(p, 0):
		return "", errors.New("the path contains a NUL byte")
	case strings.HasPrefix(p, "/"):
		return shellQuote(p), nil
	case p == "~":
		return `"$HOME"`, nil
	}
	return `"$HOME"/` + shellQuote(strings.TrimPrefix(p, "~/")), nil
}

// filePath is pathWord for a file: a path that ends in a slash is a folder.
func filePath(p string) (string, error) {
	if strings.HasSuffix(p, "/") {
		return "", scriptErrors["folder"]
	}
	return pathWord(p)
}

// ReadFile returns at most limit bytes of a file on the PC, from offset on.
func (s *Service) ReadFile(ctx context.Context, id string, by Actor, path string, offset int64, limit int) (FilePart, error) {
	m, ok := s.find(id)
	if !ok {
		return FilePart{}, ErrNotFound
	}
	word, err := filePath(path)
	if err != nil {
		return FilePart{}, err
	}
	if offset < 0 || limit < 1 || limit > MaxFileRead {
		return FilePart{}, errors.New("the offset or the limit is out of range")
	}
	part, err := s.readFile(ctx, m, word, offset, limit)
	s.record(id, "File read by "+by.Name, resultOf(err), s.Shorten(path))
	return part, err
}

func (s *Service) readFile(ctx context.Context, m config.Machine, word string, offset int64, limit int) (FilePart, error) {
	out, err := s.runScript(ctx, m, readFileScript(word, offset, limit))
	if err != nil {
		return FilePart{}, err
	}
	head, data, _ := bytes.Cut(out, []byte("\n"))
	size, err := strconv.ParseInt(strings.TrimPrefix(string(head), "@@FILE "), 10, 64)
	if err != nil {
		return FilePart{}, errBadAnswer
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return FilePart{}, errBinary
	}
	part := FilePart{Start: offset}
	if len(data) == 0 {
		part.Start = min(offset, size)
	}
	end := part.Start + int64(len(data))
	part.Size = max(size, end) // a file in /proc says 0
	from, to := cutRunes(data, part.Start > 0, end < part.Size)
	if from == to {
		from, to = 0, len(data) // no whole character: show the bytes, or nobody gets past them
	}
	part.Start += int64(from)
	part.Next = part.Start + int64(to-from)
	text := string(data[from:to])
	part.Text = strings.ToValidUTF8(text, "�")
	part.NotUTF8 = part.Text != text
	return part, nil
}

// readFileScript prints "@@FILE <size>" and then the bytes asked for.
func readFileScript(word string, offset int64, limit int) string {
	return "gp_main() {\n" + scriptFail + `GP_F=` + word + `
[ ! -d "$GP_F" ] || gp_fail folder
if [ ! -e "$GP_F" ]; then
  case $(LC_ALL=C ls -d "$GP_F" 2>&1) in *'ermission denied'*) gp_fail perm ;; esac
  gp_fail missing
fi
[ -f "$GP_F" ] || gp_fail special
[ -r "$GP_F" ] || gp_fail perm
GP_N=$(wc -c < "$GP_F") || gp_fail perm
echo "@@FILE $((GP_N))"
` + fmt.Sprintf(`tail -c +%d "$GP_F" | head -c %d`, offset+1, limit) + `
}
gp_main
`
}

// WriteFile writes data to a file on the PC, or (add) to its end, and returns
// the file's new size. The new content goes to a temporary file in the same
// folder that then takes the place of the old one: whoever reads the file sees
// all of it or nothing. The old file's mode, owner and group stay, and a
// symlink stays a symlink. mkdirs makes missing folders.
func (s *Service) WriteFile(ctx context.Context, id string, by Actor, path string, data []byte, add, mkdirs bool) (int64, error) {
	m, ok := s.find(id)
	if !ok {
		return 0, ErrNotFound
	}
	word, err := filePath(path)
	if err != nil {
		return 0, err
	}
	if len(data) > MaxFileWrite {
		return 0, fmt.Errorf("the content is too long (%d bytes, at most %d); write it in parts with append", len(data), MaxFileWrite)
	}
	var size int64
	out, err := s.runScript(ctx, m, writeFileScript(word, data, add, mkdirs))
	if err == nil {
		if size, err = strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(string(out), "@@OK ")), 10, 64); err != nil {
			err = errBadAnswer
		}
	}
	s.record(id, "File written by "+by.Name, resultOf(err), s.Shorten(path))
	return size, err
}

// writeFileScript prints "@@OK <size>" when the file is in place. The data
// travels as base64, whose alphabet has no "_": it cannot hold the line that
// ends it.
func writeFileScript(word string, data []byte, add, mkdirs bool) string {
	missing := "gp_fail nofolder"
	if mkdirs {
		missing = `mkdir -p "$GP_DIR" 2>/dev/null || gp_fail mkdir`
	}
	old := ""
	if add {
		old = `
  [ -r "$GP_F" ] || gp_fail perm
  [ $(wc -c < "$GP_F") -le ` + fmt.Sprint(maxAppendTo) + ` ] || gp_fail big
  cat "$GP_F" > "$GP_T" || gp_fail write`
	}
	return "gp_main() {\n" + scriptFail + `GP_F=` + word + `
if [ -L "$GP_F" ]; then
  GP_F=$(readlink -f "$GP_F") && [ -n "$GP_F" ] || gp_fail missing
fi
[ ! -d "$GP_F" ] || gp_fail folder
GP_DIR=${GP_F%/*}/
if [ ! -d "$GP_DIR" ]; then
  ` + missing + `
fi
if [ -e "$GP_F" ]; then
  [ -f "$GP_F" ] || gp_fail special
  [ -w "$GP_F" ] || gp_fail perm
fi
[ -w "$GP_DIR" ] && [ -x "$GP_DIR" ] || gp_fail dirperm
trap '[ -z "$GP_T" ] || rm -f "$GP_T"' EXIT
GP_T=$(mktemp "${GP_DIR}.goproxy-XXXXXX") || gp_fail dirperm
GP_M=$((0666 & ~$(umask)))
GP_M=$(printf %o "$GP_M")
if [ -e "$GP_F" ]; then` + old + `
  # GNU and busybox stat, or the one of macOS: mode, owner, group.
  GP_S=$(stat -c '%a %u:%g' "$GP_F" 2>/dev/null) || GP_S=$(stat -f '%Lp %u:%g' "$GP_F") || gp_fail owner
  GP_M=${GP_S% *}
  chown "${GP_S#* }" "$GP_T" 2>/dev/null || gp_fail owner
fi
if base64 -d </dev/null >/dev/null 2>&1; then GP_D=-d; else GP_D=-D; fi
base64 "$GP_D" >> "$GP_T" <<'GOPROXY_EOF' || gp_fail write
` + base64.StdEncoding.EncodeToString(data) + `
GOPROXY_EOF
chmod "$GP_M" "$GP_T" && GP_N=$(wc -c < "$GP_T") && mv -f "$GP_T" "$GP_F" || gp_fail write
GP_T=
echo "@@OK $((GP_N))"
}
gp_main
`
}
