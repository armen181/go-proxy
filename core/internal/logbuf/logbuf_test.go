package logbuf

import (
	"bytes"
	"fmt"
	"strings"
	"sync"
	"testing"
)

func TestSplitsSeveralLinesAndPartialLines(t *testing.T) {
	var out bytes.Buffer
	b := New(1<<20, &out)
	_, _ = b.Write([]byte("one\ntwo\nthr"))
	_, _ = b.Write([]byte("ee\n"))
	_, _ = b.Write([]byte("four"))
	got := b.Lines(0)
	if strings.Join(got, "|") != "one|two|three" {
		t.Fatalf("lines = %q", got)
	}
	_, _ = b.Write([]byte("\n"))
	if l := b.Lines(1); len(l) != 1 || l[0] != "four" {
		t.Fatalf("newest line = %q", l)
	}
	if out.String() != "one\ntwo\nthree\nfour\n" {
		t.Fatalf("out = %q", out.String())
	}
}

func TestLinesNewestLastAndLimit(t *testing.T) {
	b := New(1<<20, nil)
	for i := 0; i < 10; i++ {
		fmt.Fprintf(b, "line %d\n", i)
	}
	got := b.Lines(3)
	if strings.Join(got, ",") != "line 7,line 8,line 9" {
		t.Fatalf("Lines(3) = %q", got)
	}
}

func TestMemoryStaysWithinMaxBytes(t *testing.T) {
	b := New(1000, nil)
	line := strings.Repeat("x", 99) + "\n"
	for i := 0; i < 1000; i++ {
		_, _ = b.Write([]byte(line))
	}
	if used := b.Bytes(); used > 1000 {
		t.Fatalf("used %d bytes, cap 1000", used)
	}
	if n := len(b.Lines(0)); n == 0 || n > 10 {
		t.Fatalf("kept %d lines", n)
	}
	// One huge line is cut, never unbounded.
	_, _ = b.Write([]byte(strings.Repeat("y", 5000) + "\n"))
	if used := b.Bytes(); used > 1000 {
		t.Fatalf("huge line: used %d bytes, cap 1000", used)
	}
	// An unterminated partial line is bounded too.
	_, _ = b.Write([]byte(strings.Repeat("z", 5000)))
	if used := b.Bytes(); used > 1000 {
		t.Fatalf("partial line: used %d bytes, cap 1000", used)
	}
}

func TestQuietPassesOnlyWarningsToOut(t *testing.T) {
	var out bytes.Buffer
	b := New(1<<20, &out)
	b.SetQuiet(true)
	_, _ = b.Write([]byte("routine start\nWARN slow upstream\nerror: boom\nFAIL check\npanic now\nFatal exit\nall fine\n"))
	want := "WARN slow upstream\nerror: boom\nFAIL check\npanic now\nFatal exit\n"
	if out.String() != want {
		t.Fatalf("quiet out = %q", out.String())
	}
	if n := len(b.Lines(0)); n != 7 {
		t.Fatalf("every line must be kept in memory, have %d", n)
	}
	b.SetQuiet(false)
	_, _ = b.Write([]byte("routine again\n"))
	if !strings.HasSuffix(out.String(), "routine again\n") {
		t.Fatal("non-quiet must pass every line")
	}
}

func TestConcurrentWriters(t *testing.T) {
	var out bytes.Buffer
	b := New(64<<10, &out)
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				fmt.Fprintf(b, "w%d line %d\n", w, i)
				_ = b.Lines(5)
			}
		}(w)
	}
	wg.Wait()
	if b.Bytes() > 64<<10 {
		t.Fatalf("over cap: %d", b.Bytes())
	}
}

func TestEmptyLinesAreBounded(t *testing.T) {
	b := New(1600, nil)
	for range 10_000 {
		_, _ = b.Write([]byte("\n"))
	}
	if n := len(b.Lines(0)); n > 100 {
		t.Errorf("%d empty lines kept, want at most 100", n)
	}
}

func TestSetMaxBytesDropsOldestLines(t *testing.T) {
	b := New(1<<20, nil)
	for i := 0; i < 50; i++ {
		_, _ = b.Write([]byte(strings.Repeat("x", 100) + "\n"))
	}
	b.SetMaxBytes(1024)
	if b.Bytes() > 1024 {
		t.Fatalf("memory %d after SetMaxBytes(1024)", b.Bytes())
	}
	lines := b.Lines(0)
	if len(lines) == 0 || len(lines) >= 50 {
		t.Fatalf("kept %d lines, want the newest few", len(lines))
	}
}
