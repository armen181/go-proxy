// Package logbuf keeps the daemon log in memory: a bounded ring of lines that
// an io.Writer (log.SetOutput) fills. Every line is kept; in quiet mode only
// lines that look like warnings or errors also reach the real output (stderr),
// so a Raspberry Pi SD card sees almost no log writes.
package logbuf

import (
	"io"
	"strings"
	"sync"
)

// DefaultMaxBytes is used when New gets a size of zero or less.
const DefaultMaxBytes = 1 << 20

// lineOverhead is what keeping a line costs beside its text (the string
// header), so a flood of empty lines is bounded too.
const lineOverhead = 16

// Buffer is safe for concurrent use. Memory is bounded by maxBytes: the
// oldest lines go first, and a single line longer than the cap is cut.
type Buffer struct {
	mu       sync.Mutex
	out      io.Writer
	quiet    bool
	maxBytes int
	lines    []string
	used     int
	partial  []byte
}

// New returns a buffer holding at most maxBytes of lines. Complete lines are
// also written to out (nil discards them).
func New(maxBytes int, out io.Writer) *Buffer {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if out == nil {
		out = io.Discard
	}
	return &Buffer{out: out, maxBytes: maxBytes}
}

// SetQuiet selects which lines reach the output: all of them (false), or only
// those containing warn, error, fail, panic or fatal, any case (true). Every
// line is kept in memory either way.
func (b *Buffer) SetQuiet(on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.quiet = on
}

// Write accepts any chunk: several lines, or a partial line that completes in
// a later write. It always reports the full length.
func (b *Buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		i := indexNewline(p)
		if i < 0 {
			b.partial = append(b.partial, p...)
			if len(b.partial) > b.maxBytes {
				b.emitLocked(string(b.partial))
				b.partial = b.partial[:0]
			}
			break
		}
		b.partial = append(b.partial, p[:i]...)
		b.emitLocked(string(b.partial))
		b.partial = b.partial[:0]
		p = p[i+1:]
	}
	return n, nil
}

func indexNewline(p []byte) int {
	for i, c := range p {
		if c == '\n' {
			return i
		}
	}
	return -1
}

// emitLocked keeps one line and passes it on when the quiet rule allows.
func (b *Buffer) emitLocked(line string) {
	if len(line) > b.maxBytes {
		line = line[:b.maxBytes]
	}
	b.lines = append(b.lines, line)
	b.used += len(line) + lineOverhead
	for b.used > b.maxBytes && len(b.lines) > 0 {
		b.used -= len(b.lines[0]) + lineOverhead
		b.lines[0] = ""
		b.lines = b.lines[1:]
	}
	if !b.quiet || important(line) {
		_, _ = io.WriteString(b.out, line+"\n")
	}
}

var importantWords = []string{"warn", "error", "fail", "panic", "fatal"}

func important(line string) bool {
	l := strings.ToLower(line)
	for _, w := range importantWords {
		if strings.Contains(l, w) {
			return true
		}
	}
	return false
}

// Lines returns the newest n lines, oldest first (all of them when n <= 0).
func (b *Buffer) Lines(n int) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	src := b.lines
	if n > 0 && n < len(src) {
		src = src[len(src)-n:]
	}
	return append([]string(nil), src...)
}

// Bytes reports the memory the kept lines use.
func (b *Buffer) Bytes() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used
}

// SetMaxBytes changes the memory cap, dropping the oldest lines when the kept
// lines no longer fit. A value of zero or less means DefaultMaxBytes.
func (b *Buffer) SetMaxBytes(maxBytes int) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.maxBytes = maxBytes
	for b.used > b.maxBytes && len(b.lines) > 0 {
		b.used -= len(b.lines[0]) + lineOverhead
		b.lines[0] = ""
		b.lines = b.lines[1:]
	}
}
