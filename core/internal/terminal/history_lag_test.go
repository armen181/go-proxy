package terminal

import (
	"bytes"
	"testing"
)

// The slowest browser allowed (maxLag-1 behind) still finds everything it needs
// after the shell printed another block and the history was cut, wherever the
// next line begins. It used to read from before the start, which ended GoProxy.
func TestHistoryKeepsWhatTheSlowestBrowserNeeds(t *testing.T) {
	for _, nl := range []int{-1, 0, lineSearch - 1, lineSearch, historyKeep/2 - 1, historyKeep / 2} {
		h := &history{buf: bytes.Repeat([]byte("x"), 2*historyKeep)} // full, not cut yet
		block := bytes.Repeat([]byte("y"), bufSize)
		if nl >= 0 { // counted from where the cut looks for a line
			h.buf[len(h.buf)+len(block)-historyKeep+nl] = '\n'
		}
		pos := h.end() - (maxLag - 1)
		want := maxLag - 1 + bufSize
		h.add(block)
		if h.base > pos {
			t.Fatalf("line at %d: the output from %d on is gone, the browser is at %d", nl, h.base, pos)
		}
		got := 0
		for {
			data, next := h.from(pos, bufSize)
			if len(data) == 0 {
				break
			}
			got, pos = got+len(data), next
		}
		if got != want {
			t.Errorf("line at %d: the browser got %d bytes, want %d", nl, got, want)
		}
	}
}

// A position before the history begins must not bring GoProxy down.
func TestHistoryFromBeforeItsStart(t *testing.T) {
	h := &history{buf: []byte("abc"), base: 100}
	if data, next := h.from(90, 2); string(data) != "ab" || next != 102 {
		t.Fatalf("got %q, next %d", data, next)
	}
}
