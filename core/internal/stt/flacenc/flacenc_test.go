package flacenc

import (
	"bytes"
	"encoding/binary"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func testSamples(n int) []int16 {
	s := make([]int16, n)
	for i := range s {
		s[i] = int16(math.Sin(2*math.Pi*440*float64(i)/SampleRate) * 12000)
	}
	s[0], s[1] = -32768, 32767
	return s
}

func decodeWithFLAC(t *testing.T, enc []byte) []byte {
	t.Helper()
	flacBin, err := exec.LookPath("flac")
	if err != nil {
		t.Skip("flac CLI not installed; skipping decode verification")
	}
	dir := t.TempDir()
	in := filepath.Join(dir, "in.flac")
	if err := os.WriteFile(in, enc, 0o600); err != nil {
		t.Fatalf("write flac: %v", err)
	}
	if out, err := exec.Command(flacBin, "-t", "--silent", in).CombinedOutput(); err != nil {
		t.Fatalf("flac -t rejected the stream: %v\n%s", err, out)
	}
	raw, err := exec.Command(flacBin, "-d", "--force-raw-format",
		"--endian=little", "--sign=signed", "--silent", "-c", in).Output()
	if err != nil {
		t.Fatalf("flac -d: %v", err)
	}
	return raw
}

func wantRaw(samples []int16) []byte {
	raw := make([]byte, 2*len(samples))
	for i, v := range samples {
		binary.LittleEndian.PutUint16(raw[2*i:], uint16(v))
	}
	return raw
}

// TestEncodeDecodesIdentically: the one-shot encoder produces a stream the
// reference FLAC tool decodes back to the exact input samples.
func TestEncodeDecodesIdentically(t *testing.T) {
	samples := testSamples(BlockSize*2 + 123)
	raw := decodeWithFLAC(t, Encode(samples))
	if !bytes.Equal(raw, wantRaw(samples)) {
		t.Fatalf("decoded %d bytes, want %d (first mismatch around %d)",
			len(raw), len(samples)*2, firstDiff(raw, wantRaw(samples)))
	}
}

// TestStreamDecodesIdentically: the incremental encoder flushes partial
// blocks on Finish and still round-trips through the FLAC tool.
func TestStreamDecodesIdentically(t *testing.T) {
	samples := testSamples(BlockSize*3 + 7)
	var s Stream
	for _, chunk := range [][]int16{samples[:1], samples[1:2000], samples[2000:BlockSize], samples[BlockSize:]} {
		s.Write(chunk)
	}
	s.Finish()
	raw := decodeWithFLAC(t, s.Bytes())
	if !bytes.Equal(raw, wantRaw(samples)) {
		t.Fatalf("decoded %d bytes, want %d (first mismatch around %d)",
			len(raw), len(samples)*2, firstDiff(raw, wantRaw(samples)))
	}
}

// TestEncodeEmpty: an empty stream still carries a valid STREAMINFO block.
func TestEncodeEmpty(t *testing.T) {
	enc := Encode(nil)
	if len(enc) != 42 {
		t.Fatalf("empty encode = %d bytes, want 42 (marker+STREAMINFO)", len(enc))
	}
	if string(enc[:4]) != "fLaC" {
		t.Fatalf("missing fLaC marker: %q", enc[:4])
	}
}

func firstDiff(a, b []byte) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	for i := 0; i < n; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}
