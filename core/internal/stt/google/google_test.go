package google

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/stt/testsupport"
)

// --- protobuf test encoding helpers ---

func encVarint(v uint64) []byte {
	var out []byte
	for v >= 0x80 {
		out = append(out, byte(v)|0x80)
		v >>= 7
	}
	return append(out, byte(v))
}

func encTag(field, wire int) []byte { return encVarint(uint64(field<<3 | wire)) }

func encVarintField(field int, v uint64) []byte {
	return append(encTag(field, 0), encVarint(v)...)
}

func encBytesField(field int, b []byte) []byte {
	out := append(encTag(field, 2), encVarint(uint64(len(b)))...)
	return append(out, b...)
}

func encFloatField(field int, f float32) []byte {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], math.Float32bits(f))
	return append(encTag(field, 5), b[:]...)
}

func encResult(final bool, transcript string, confidence float32) []byte {
	alt := encBytesField(1, []byte(transcript))
	alt = append(alt, encFloatField(2, confidence)...)
	res := encBytesField(1, alt)
	if final {
		res = append(res, encVarintField(2, 1)...)
	}
	return res
}

// TestDecodeSpeechEventFinal: a final result with an Armenian transcript.
func TestDecodeSpeechEventFinal(t *testing.T) {
	frame := encVarintField(1, 0)
	frame = append(frame, encBytesField(2, encResult(true, "բարև աշխարհ", 0.87))...)
	frame = append(frame, encVarintField(4, 2)...)

	ev, ok := decodeSpeechEvent(frame)
	if !ok {
		t.Fatal("decodeSpeechEvent returned !ok")
	}
	if ev.status != 0 || ev.endpointer != 2 {
		t.Fatalf("status=%d endpointer=%d, want 0/2", ev.status, ev.endpointer)
	}
	if len(ev.results) != 1 {
		t.Fatalf("results=%d, want 1", len(ev.results))
	}
	r := ev.results[0]
	if !r.isFinal || r.transcript != "բարև աշխարհ" || r.confidence != 0.87 {
		t.Fatalf("result=%+v", r)
	}
}

// TestDecodeSpeechEventInterim: a non-final result with a stability value.
func TestDecodeSpeechEventInterim(t *testing.T) {
	res := encBytesField(1, encBytesField(1, []byte("hello")))
	res = append(res, encFloatField(3, 0.4)...)
	frame := encBytesField(2, res)

	ev, ok := decodeSpeechEvent(frame)
	if !ok || len(ev.results) != 1 {
		t.Fatalf("ok=%v results=%d", ok, len(ev.results))
	}
	if ev.results[0].isFinal || ev.results[0].transcript != "hello" ||
		ev.results[0].stability != 0.4 {
		t.Fatalf("result=%+v", ev.results[0])
	}
}

// TestDecodeSpeechEventNoSpeech: status 1 maps to an empty final.
func TestDecodeSpeechEventNoSpeech(t *testing.T) {
	ev, ok := decodeSpeechEvent(encVarintField(1, 1))
	if !ok || ev.status != 1 || len(ev.results) != 0 {
		t.Fatalf("ok=%v event=%+v", ok, ev)
	}
}

// TestDecodeSpeechEventUnknownWire: unknown wire types are rejected so the
// reader can resynchronize instead of trusting a bogus frame.
func TestDecodeSpeechEventUnknownWire(t *testing.T) {
	frame := append(encTag(3, 3), 0x01, 0x02, 0x03, 0x04)
	if _, ok := decodeSpeechEvent(frame); ok {
		t.Fatal("decodeSpeechEvent accepted wire type 3")
	}
}

// TestParseBatch: the best-confidence alternative across NDJSON lines wins;
// later lines break ties.
func TestParseBatch(t *testing.T) {
	body := []byte(`{"result":[]}
{"result":[{"alternative":[{"transcript":"բարև","confidence":0.6},{"transcript":"բարեւ","confidence":0.9}]}]}
{"result":[{"alternative":[{"transcript":"վերջին","confidence":0.9}]}]}
`)
	if got := ParseBatch(body); got != "վերջին" {
		t.Fatalf("ParseBatch = %q, want %q", got, "վերջին")
	}
}

// TestParseBatchEmpty: no recognizable speech yields an empty transcript.
func TestParseBatchEmpty(t *testing.T) {
	if got := ParseBatch([]byte("{\"result\":[]}\n")); got != "" {
		t.Fatalf("ParseBatch = %q, want empty", got)
	}
}

// livePCM returns one second of silence, or the raw s16le 16 kHz mono file
// named by GOPROXY_STT_RAW when set.
func livePCM(t *testing.T) []int16 {
	t.Helper()
	path := os.Getenv("GOPROXY_STT_RAW")
	if path == "" {
		return make([]int16, 16000)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read GOPROXY_STT_RAW: %v", err)
	}
	pcm := make([]int16, len(raw)/2)
	for i := range pcm {
		pcm[i] = int16(binary.LittleEndian.Uint16(raw[2*i:]))
	}
	return pcm
}

// TestLiveBatch hits the real service with one second of silence. It is
// opt-in: GOPROXY_STT_LIVE=1 go test ./internal/stt/google -run TestLiveBatch -v
// Set GOPROXY_STT_RAW=/path/to/16k-mono-s16le.raw to transcribe a sample.
func TestLiveBatch(t *testing.T) {
	if os.Getenv("GOPROXY_STT_LIVE") != "1" {
		t.Skip("set GOPROXY_STT_LIVE=1 to run the live STT test")
	}
	c := New("", DefaultLang)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	text, err := c.Batch(ctx, livePCM(t))
	if err != nil {
		t.Fatalf("live batch: %v", err)
	}
	t.Logf("live batch transcript: %q", text)
}

// TestLiveStream opens the full-duplex pair, pushes one second of silence,
// finishes, and waits for a final. Opt-in like TestLiveBatch.
func TestLiveStream(t *testing.T) {
	if os.Getenv("GOPROXY_STT_LIVE") != "1" {
		t.Skip("set GOPROXY_STT_LIVE=1 to run the live STT test")
	}
	c := New("", DefaultLang)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := c.StartStream(ctx)
	if err != nil {
		t.Fatalf("StartStream: %v", err)
	}
	defer s.Abort()
	pcm := livePCM(t)
	s.Push(pcm)
	s.Finish()
	text, err := s.WaitFinal(ctx, 15*time.Second)
	if err != nil {
		t.Fatalf("WaitFinal: %v", err)
	}
	t.Logf("live stream final: %q (interim %q, dropped %d bytes)",
		text, s.Interim(), s.DroppedBytes())
}

// TestLiveSamples transcribes a directory of real Armenian recordings through
// both the batch and streaming endpoints and checks the expected words. It is
// opt-in:
//
//	GOPROXY_STT_LIVE=1 GOPROXY_STT_SAMPLES_DIR=/path/to/wavs \
//	  go test ./internal/stt/google -run TestLiveSamples -v -timeout 5m
func TestLiveSamples(t *testing.T) {
	if os.Getenv("GOPROXY_STT_LIVE") != "1" {
		t.Skip("set GOPROXY_STT_LIVE=1 to run the live STT tests")
	}
	dir := os.Getenv("GOPROXY_STT_SAMPLES_DIR")
	if dir == "" {
		t.Skip("set GOPROXY_STT_SAMPLES_DIR to a directory of 16 kHz mono WAV samples")
	}
	cases := []struct {
		file string
		want string // case-insensitive substring; empty = silence
	}{
		{"anun_16k.wav", "անուն"},
		{"barev_16k.wav", "ինչպես"},
		{"hayastan_16k.wav", "հայաստան"},
		{"zham_16k.wav", "ժամ"},
		{"silence_1s_16k.wav", ""},
	}
	client := New("", DefaultLang)
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			pcm, err := testsupport.ReadWAV(filepath.Join(dir, tc.file))
			if err != nil {
				t.Fatal(err)
			}

			t.Run("batch", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				text, err := client.Batch(ctx, pcm)
				if err != nil {
					t.Fatalf("Batch: %v", err)
				}
				t.Logf("batch: %q", text)
				checkTranscript(t, text, tc.want)
			})

			t.Run("stream", func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
				defer cancel()
				s, err := client.StartStream(ctx)
				if err != nil {
					t.Fatalf("StartStream: %v", err)
				}
				defer s.Abort()
				for off := 0; off < len(pcm); off += 3200 {
					end := off + 3200
					if end > len(pcm) {
						end = len(pcm)
					}
					s.Push(pcm[off:end])
					time.Sleep(200 * time.Millisecond) // real-time pacing
				}
				s.Finish()
				text, err := s.WaitFinal(ctx, 15*time.Second)
				t.Logf("stream: %q (interim %q, err %v)", text, s.Interim(), err)
				// The full-duplex path is less accurate than batch (that is why
				// batch is the default final) and may not report a final at all
				// for silence. Assert only that speech produces something and
				// silence produces nothing.
				if tc.want == "" {
					if strings.TrimSpace(text) != "" {
						t.Fatalf("silence transcribed as %q", text)
					}
					return
				}
				if err != nil {
					t.Fatalf("WaitFinal: %v", err)
				}
				if strings.TrimSpace(text) == "" {
					t.Fatalf("streaming returned no transcript for %s", tc.file)
				}
			})
		})
	}
}

// checkTranscript asserts want appears in text, or that text is empty for the
// silence case.
func checkTranscript(t *testing.T, text, want string) {
	t.Helper()
	if want == "" {
		if strings.TrimSpace(text) != "" {
			t.Fatalf("silence transcribed as %q", text)
		}
		return
	}
	if !strings.Contains(strings.ToLower(text), strings.ToLower(want)) {
		t.Fatalf("transcript %q does not contain %q", text, want)
	}
}
