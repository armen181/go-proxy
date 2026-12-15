package upstream

import (
	"errors"
	"io"
	"strings"
	"testing"
)

// TestScanLinesTrailingLineNoNewline: a final line without a newline is still
// delivered, and a clean EOF is not an error.
func TestScanLinesTrailingLineNoNewline(t *testing.T) {
	var got []string
	stopped, err := ScanLines(strings.NewReader("a\nb"), func(line string) bool {
		got = append(got, line)
		return false
	})
	if stopped || err != nil {
		t.Fatalf("stopped=%v err=%v", stopped, err)
	}
	if strings.Join(got, "|") != "a|b" {
		t.Fatalf("lines = %q", got)
	}
}

// TestScanLinesReadErrorKeepsTrailingLine: a read failure is returned to the
// caller, and the partial line received before it is still delivered.
func TestScanLinesReadErrorKeepsTrailingLine(t *testing.T) {
	src := io.MultiReader(strings.NewReader("{\"a\":1}\n{\"type\":\"text-d"), errTest{io.ErrUnexpectedEOF})
	var got []string
	_, err := ScanLines(src, func(line string) bool {
		got = append(got, line)
		return false
	})
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want ErrUnexpectedEOF", err)
	}
	if len(got) != 2 || got[1] != `{"type":"text-d` {
		t.Fatalf("lines = %q", got)
	}
}

// TestScanLinesLineCap: a line that never ends is rejected once it passes
// MaxStreamLine, rather than buffered without bound.
func TestScanLinesLineCap(t *testing.T) {
	src := &endlessX{}
	_, err := ScanLines(src, func(string) bool { return false })
	if !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("err = %v, want ErrLineTooLong", err)
	}
	if src.n > MaxStreamLine+64<<10 {
		t.Fatalf("read %d bytes before the cap, want <= %d", src.n, MaxStreamLine+64<<10)
	}
}

// TestScanLinesLongStreamNotCut: a stream far larger than the line cap is
// fine as long as every individual line is under it.
func TestScanLinesLongStreamNotCut(t *testing.T) {
	line := strings.Repeat("y", 1000)
	const lines = 20000 // ~20 MB in total, each line 1 KB
	src := io.MultiReader(&repeatLines{line: line, n: lines})
	count := 0
	_, err := ScanLines(src, func(string) bool { count++; return false })
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if count != lines {
		t.Fatalf("count = %d, want %d", count, lines)
	}
}

type errTest struct{ err error }

func (e errTest) Read([]byte) (int, error) { return 0, e.err }

type endlessX struct{ n int }

func (e *endlessX) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'x'
	}
	e.n += len(p)
	return len(p), nil
}

type repeatLines struct {
	line string
	n    int
	off  int
}

func (r *repeatLines) Read(p []byte) (int, error) {
	if r.n == 0 {
		return 0, io.EOF
	}
	unit := r.line + "\n"
	written := 0
	for written < len(p) && r.n > 0 {
		k := copy(p[written:], unit[r.off:])
		written += k
		r.off += k
		if r.off == len(unit) {
			r.off = 0
			r.n--
		}
	}
	return written, nil
}
