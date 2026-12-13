package capture

import "testing"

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
