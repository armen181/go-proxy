package capture

import (
	"io"
	"testing"
)

// TestParseSources: pactl JSON is filtered to real microphones and monitors
// are dropped.
func TestParseSources(t *testing.T) {
	raw := []byte(`[
	  {"index":54,"name":"alsa_input.usb-Mic-01.analog-stereo","description":"USB Mic"},
	  {"index":60,"name":"alsa_output.pci.HDMI1__sink.monitor","description":"Monitor of HDMI1"},
	  {"index":61,"name":"alsa_input.pci.HiFi__Mic2__source","description":""}
	]`)
	sources := parseSources(raw)
	if len(sources) != 2 {
		t.Fatalf("got %d sources, want 2: %+v", len(sources), sources)
	}
	if sources[0].Name != "alsa_input.usb-Mic-01.analog-stereo" || sources[0].Description != "USB Mic" {
		t.Fatalf("source[0] = %+v", sources[0])
	}
	if sources[1].Description != sources[1].Name {
		t.Fatalf("empty description not filled: %+v", sources[1])
	}
}

// TestParseSourcesBadJSON: malformed input yields no sources, not a panic.
func TestParseSourcesBadJSON(t *testing.T) {
	if got := parseSources([]byte("not json")); got != nil {
		t.Fatalf("parseSources(bad) = %+v, want nil", got)
	}
}

// TestReadLoopOddChunkBoundaries: a PCM sample split across two reads must be
// reassembled, not shifted by one byte for the rest of the recording.
func TestReadLoopOddChunkBoundaries(t *testing.T) {
	ref := []byte{0x01, 0x00, 0xff, 0x7f, 0x00, 0x80, 0x34, 0x12, 0xfe, 0xff, 0x10, 0x00}
	want := []int16{1, 32767, -32768, 0x1234, -2, 16}

	pr, pw := io.Pipe()
	go func() {
		off := 0
		for _, n := range []int{1, 3, 2, 5, 1} {
			if _, err := pw.Write(ref[off : off+n]); err != nil {
				return
			}
			off += n
		}
		_ = pw.Close()
	}()

	var got []int16
	r := &Recorder{
		maxSamples: 1000,
		readDone:   make(chan struct{}),
		exited:     make(chan struct{}),
		onChunk:    func(s []int16) { got = append(got, s...) },
	}
	r.readLoop(pr, make(chan struct{}, 1))

	if len(got) != len(want) {
		t.Fatalf("decoded %d samples, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("sample %d = %d, want %d (all: %v)", i, got[i], want[i], got)
		}
	}
}
