package ptt

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/stt/output"
	"github.com/goproxy/goproxy-core/internal/stt/settings"
	"github.com/goproxy/goproxy-core/internal/stt/testsupport"
)

// fakeRecorder replays a fixed PCM buffer through the capture callback, as if
// it were coming from the microphone.
type fakeRecorder struct {
	pcm   []int16
	stop  chan struct{}
	done  chan struct{}
	once  sync.Once
	delay time.Duration
}

func newFakeRecorder(pcm []int16, onChunk func([]int16)) *fakeRecorder {
	r := &fakeRecorder{
		pcm:   pcm,
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
		delay: 200 * time.Millisecond, // real-time pacing
	}
	go func() {
		defer close(r.done)
		const chunk = 3200 // 200 ms at 16 kHz
		for off := 0; off < len(pcm); off += chunk {
			select {
			case <-r.stop:
				return
			default:
			}
			end := off + chunk
			if end > len(pcm) {
				end = len(pcm)
			}
			onChunk(pcm[off:end])
			time.Sleep(r.delay)
		}
	}()
	return r
}

func (r *fakeRecorder) Stop() []int16 {
	r.once.Do(func() { close(r.stop) })
	<-r.done
	return r.pcm
}

func (r *fakeRecorder) Done() <-chan struct{} { return r.done }

func readRawPCM(t *testing.T, path string) []int16 {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	pcm := make([]int16, len(raw)/2)
	for i := range pcm {
		pcm[i] = int16(binary.LittleEndian.Uint16(raw[2*i:]))
	}
	return pcm
}

// TestLiveEndToEnd drives the whole push-to-talk pipeline with a recorded
// Armenian sample: fake capture -> streaming interims -> batch final ->
// delivery. It hits the real Google service, so it is opt-in:
//
//	GOPROXY_STT_LIVE=1 GOPROXY_STT_RAW=/path/to/16k-mono-s16le.raw \
//	  go test ./internal/stt/ptt -run TestLiveEndToEnd -v -timeout 2m
func TestLiveEndToEnd(t *testing.T) {
	if os.Getenv("GOPROXY_STT_LIVE") != "1" {
		t.Skip("set GOPROXY_STT_LIVE=1 to run the live end-to-end test")
	}
	rawPath := os.Getenv("GOPROXY_STT_RAW")
	if rawPath == "" {
		t.Skip("set GOPROXY_STT_RAW to a 16 kHz mono s16le sample")
	}
	pcm := readRawPCM(t, rawPath)

	var mu sync.Mutex
	seen := map[State]bool{}
	status := func(state State, _ string) {
		mu.Lock()
		seen[state] = true
		mu.Unlock()
	}

	delivered := make(chan string, 1)
	oldCapture, oldDeliver := startCapture, deliver
	startCapture = func(_ int, _ string, onChunk func([]int16)) (recorder, error) {
		return newFakeRecorder(pcm, onChunk), nil
	}
	deliver = func(_ output.Config, text string) error {
		delivered <- text
		return nil
	}
	defer func() { startCapture, deliver = oldCapture, oldDeliver }()

	ctl := New(settings.Default(), status)
	ctl.Start()

	select {
	case text := <-delivered:
		t.Logf("transcript: %q", text)
		if !strings.Contains(text, "ես") && !strings.Contains(text, "Ես") {
			t.Fatalf("unexpected transcript %q", text)
		}
	case <-time.After(45 * time.Second):
		t.Fatal("no transcript delivered")
	}

	// The worker serializes commands, so once delivery happened the state is
	// idle again shortly after.
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		listening, transcribing := seen[StateListening], seen[StateTranscribing]
		mu.Unlock()
		if listening && transcribing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("state machine never left idle: listening=%v transcribing=%v", listening, transcribing)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestLiveStreamInterim drives only the streaming leg with the same sample
// and asserts an interim or final transcript arrives.
func TestLiveStreamInterim(t *testing.T) {
	if os.Getenv("GOPROXY_STT_LIVE") != "1" {
		t.Skip("set GOPROXY_STT_LIVE=1 to run the live streaming test")
	}
	rawPath := os.Getenv("GOPROXY_STT_RAW")
	if rawPath == "" {
		t.Skip("set GOPROXY_STT_RAW to a 16 kHz mono s16le sample")
	}
	pcm := readRawPCM(t, rawPath)

	var mu sync.Mutex
	interim := ""
	status := func(state State, detail string) {
		if state != StateListening || detail == "" {
			return
		}
		mu.Lock()
		interim = detail
		mu.Unlock()
	}

	oldCapture, oldDeliver := startCapture, deliver
	startCapture = func(_ int, _ string, onChunk func([]int16)) (recorder, error) {
		return newFakeRecorder(pcm, onChunk), nil
	}
	deliver = func(_ output.Config, _ string) error { return nil }
	defer func() { startCapture, deliver = oldCapture, oldDeliver }()

	cfg := settings.Default()
	cfg.FinalSource = "stream"
	ctl := New(cfg, status)
	ctl.Start()

	deadline := time.Now().Add(30 * time.Second)
	for {
		mu.Lock()
		got := interim
		mu.Unlock()
		if got != "" {
			t.Logf("interim: %q", got)
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no interim transcript arrived")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestLiveSamplePipeline runs every sample through the complete push-to-talk
// pipeline: fake capture -> streaming interims -> batch final -> delivery.
// Opt-in:
//
//	GOPROXY_STT_LIVE=1 GOPROXY_STT_SAMPLES_DIR=/path/to/wavs \
//	  go test ./internal/stt/ptt -run TestLiveSamplePipeline -v -timeout 5m
func TestLiveSamplePipeline(t *testing.T) {
	if os.Getenv("GOPROXY_STT_LIVE") != "1" {
		t.Skip("set GOPROXY_STT_LIVE=1 to run the live end-to-end tests")
	}
	dir := os.Getenv("GOPROXY_STT_SAMPLES_DIR")
	if dir == "" {
		t.Skip("set GOPROXY_STT_SAMPLES_DIR to a directory of 16 kHz mono WAV samples")
	}
	cases := []struct {
		file string
		want string
	}{
		{"anun_16k.wav", "անուն"},
		{"barev_16k.wav", "ինչպես"},
		{"hayastan_16k.wav", "հայաստան"},
		{"zham_16k.wav", "ժամ"},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			pcm, err := testsupport.ReadWAV(filepath.Join(dir, tc.file))
			if err != nil {
				t.Fatal(err)
			}
			delivered := make(chan string, 1)
			oldCapture, oldDeliver := startCapture, deliver
			startCapture = func(_ int, _ string, onChunk func([]int16)) (recorder, error) {
				return newFakeRecorder(pcm, onChunk), nil
			}
			deliver = func(_ output.Config, text string) error {
				delivered <- text
				return nil
			}
			defer func() { startCapture, deliver = oldCapture, oldDeliver }()

			ctl := New(settings.Default(), func(State, string) {})
			ctl.Start()
			select {
			case text := <-delivered:
				t.Logf("transcript: %q", text)
				if !strings.Contains(strings.ToLower(text), strings.ToLower(tc.want)) {
					t.Fatalf("transcript %q does not contain %q", text, tc.want)
				}
			case <-time.After(45 * time.Second):
				t.Fatal("no transcript delivered")
			}
		})
	}
}
