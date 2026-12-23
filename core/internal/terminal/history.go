package terminal

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"unicode/utf8"
)

// historyKeep is about how much output a shell remembers for the next browser;
// it holds up to twice as much. A cut may go up to lineSearch further to begin
// at a line. What is left always holds everything the slowest browser still
// needs: it is less than maxLag behind before a block of bufSize is added.
const (
	historyKeep = 128 << 10
	lineSearch  = historyKeep - maxLag - bufSize
)

// history is the last output of a shell: the bytes base to end() of all it has
// printed, and the terminal modes that were set before them.
type history struct {
	buf   []byte
	base  int64
	modes map[int]bool
}

func (h *history) end() int64 { return h.base + int64(len(h.buf)) }

func (h *history) add(p []byte) {
	h.buf = append(h.buf, p...)
	if len(h.buf) <= 2*historyKeep {
		return
	}
	// Start at a line, or at least at a whole character.
	cut := len(h.buf) - historyKeep
	if nl := bytes.IndexByte(h.buf[cut:], '\n'); nl >= 0 && nl < lineSearch {
		cut += nl + 1
	} else {
		for i := 0; i < utf8.UTFMax && cut > 0 && !utf8.RuneStart(h.buf[cut]); i++ {
			cut--
		}
	}
	h.modes = setModes(h.modes, h.buf[:cut])
	h.base += int64(cut)
	h.buf = slices.Clone(h.buf[cut:])
}

// from returns a copy of the output from pos on, at most limit bytes, and the
// position after it. Output that is no longer there is left out.
func (h *history) from(pos int64, limit int) ([]byte, int64) {
	pos = max(pos, h.base)
	b := h.buf[pos-h.base:]
	b = b[:min(len(b), limit)]
	return slices.Clone(b), pos + int64(len(b))
}

// replay is what brings an empty terminal to where the shell's is.
func (h *history) replay() []byte {
	var b bytes.Buffer
	nums := make([]int, 0, len(h.modes))
	for n := range h.modes {
		nums = append(nums, n)
	}
	slices.Sort(nums)
	for _, n := range nums {
		c := 'l'
		if h.modes[n] {
			c = 'h'
		}
		fmt.Fprintf(&b, "\x1b[?%d%c", n, c)
	}
	b.Write(h.buf)
	return b.Bytes()
}

// altScreen reports whether a full-screen program (an editor, a pager) has the
// screen.
func (h *history) altScreen() bool {
	m := map[int]bool{}
	for n, on := range h.modes {
		m[n] = on
	}
	m = setModes(m, h.buf)
	return m[1049] || m[1047] || m[47]
}

// modeRe is a DEC private mode set (h) or reset (l): the alternate screen, the
// mouse, the cursor, and so on.
var modeRe = regexp.MustCompile(`\x1b\[\?([0-9;]{1,32})([hl])`)

func setModes(m map[int]bool, out []byte) map[int]bool {
	for _, f := range modeRe.FindAllSubmatch(out, -1) {
		for _, s := range bytes.Split(f[1], []byte(";")) {
			n, err := strconv.Atoi(string(s))
			if err != nil || n == 2026 { // 2026 holds the drawing back until it is reset
				continue
			}
			if m == nil {
				m = map[int]bool{}
			}
			m[n] = f[2][0] == 'h'
		}
	}
	return m
}
