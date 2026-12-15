package ptt

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/stt/google"
	"github.com/goproxy/goproxy-core/internal/stt/output"
	"github.com/goproxy/goproxy-core/internal/stt/settings"
)

// These tests run the state machine with a fake recorder and a fake engine.
// The engine is a google.Client whose HTTP transport answers in memory, so no
// test reaches the Google speech service. Delivery is swapped for a recorder.

// stubRecorder is a recorder whose audio is fixed and whose Stop is counted.
type stubRecorder struct {
	pcm   []int16
	done  chan struct{}
	stops atomic.Int32
}

func newStubRecorder(pcm []int16) *stubRecorder {
	return &stubRecorder{pcm: pcm, done: make(chan struct{})}
}

func (r *stubRecorder) Stop() []int16 {
	r.stops.Add(1)
	return r.pcm
}

func (r *stubRecorder) Done() <-chan struct{} { return r.done }

// roundTripFunc adapts a function to http.RoundTripper.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// fakeEngine returns a google.Client that answers every request with status
// and body and counts the requests it receives.
func fakeEngine(status int, body string, calls *atomic.Int32) *google.Client {
	return &google.Client{
		Key:  "sk-test",
		Lang: "hy-AM",
		HTTP: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			return &http.Response{
				StatusCode: status,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    r,
			}, nil
		})},
	}
}

const fakeTranscript = `{"result":[{"alternative":[{"transcript":"barev","confidence":0.9}]}]}`

// fullUtterance is long enough for a batch request (minBatchSamples).
func fullUtterance() []int16 { return make([]int16, minBatchSamples) }

// deliveryRecorder swaps the delivery hook for the duration of a test.
type deliveryRecorder struct {
	calls []string
	cfgs  []output.Config
	err   error
}

func captureDelivery(t *testing.T, err error) *deliveryRecorder {
	t.Helper()
	rec := &deliveryRecorder{err: err}
	old := deliver
	deliver = func(cfg output.Config, text string) error {
		rec.cfgs = append(rec.cfgs, cfg)
		rec.calls = append(rec.calls, text)
		return rec.err
	}
	t.Cleanup(func() { deliver = old })
	return rec
}

// statusLog collects status updates in order. Reads have a failure-only
// deadline; nothing waits on a timer to synchronise.
type statusLog struct{ ch chan statusEvent }

type statusEvent struct {
	state  State
	detail string
}

func newStatusLog() *statusLog { return &statusLog{ch: make(chan statusEvent, 32)} }

func (l *statusLog) fn(state State, detail string) { l.ch <- statusEvent{state, detail} }

func (l *statusLog) next(t *testing.T) statusEvent {
	t.Helper()
	select {
	case ev := <-l.ch:
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no status update arrived")
		return statusEvent{}
	}
}

// noNotifyTool makes output.Notify return without running notify-send.
func noNotifyTool(t *testing.T) {
	t.Helper()
	t.Setenv("PATH", "")
}

// TestFinishDeliversBatchTranscript: a full utterance goes to the batch engine,
// the transcript is delivered with the configured sinks, the session's
// cancel runs, and the controller reports idle with the text.
func TestFinishDeliversBatchTranscript(t *testing.T) {
	rec := captureDelivery(t, nil)
	var calls atomic.Int32
	log := newStatusLog()
	c := &Controller{status: log.fn}
	cancels := 0
	s := &liveSession{
		rec:    newStubRecorder(fullUtterance()),
		client: fakeEngine(http.StatusOK, fakeTranscript, &calls),
		cancel: func() { cancels++ },
		cfg: settings.Settings{
			FinalSource:     "batch",
			TypeIntoWindow:  true,
			CopyToClipboard: true,
			PasteShortcut:   "ctrl+shift+v",
		},
	}

	c.finish(s)

	if got := calls.Load(); got != 1 {
		t.Fatalf("batch requests = %d, want 1", got)
	}
	if len(rec.calls) != 1 || rec.calls[0] != "barev" {
		t.Fatalf("delivered %v, want [barev]", rec.calls)
	}
	cfg := rec.cfgs[0]
	if !cfg.TypeIntoWindow || !cfg.CopyToClipboard || cfg.PasteShortcut != output.PasteShortcut("ctrl+shift+v") {
		t.Errorf("delivery config = %+v, want the session's sinks and paste chord", cfg)
	}
	if ev := log.next(t); ev.state != StateIdle || ev.detail != "barev" {
		t.Errorf("final status = %v %q, want idle with the transcript", ev.state, ev.detail)
	}
	if cancels != 1 {
		t.Errorf("session cancel ran %d times, want 1", cancels)
	}
	if n := s.rec.(*stubRecorder).stops.Load(); n != 1 {
		t.Errorf("recorder stopped %d times, want 1", n)
	}
}

// TestFinishStreamSourceFallsBackToBatch: with the stream final selected but no
// stream paired, the empty stream text falls through to the batch request.
func TestFinishStreamSourceFallsBackToBatch(t *testing.T) {
	rec := captureDelivery(t, nil)
	var calls atomic.Int32
	log := newStatusLog()
	c := &Controller{status: log.fn}
	s := &liveSession{
		rec:    newStubRecorder(fullUtterance()),
		client: fakeEngine(http.StatusOK, fakeTranscript, &calls),
		cfg:    settings.Settings{FinalSource: "stream"},
	}

	c.finish(s)

	if calls.Load() != 1 {
		t.Fatalf("batch requests = %d, want 1 after the stream gave no text", calls.Load())
	}
	if len(rec.calls) != 1 || rec.calls[0] != "barev" {
		t.Fatalf("delivered %v, want [barev]", rec.calls)
	}
	if ev := log.next(t); ev.state != StateIdle || ev.detail != "barev" {
		t.Errorf("final status = %v %q, want idle with the transcript", ev.state, ev.detail)
	}
}

// TestFinishNoSpeechPaths: each path that yields no text reports "no speech
// recognized" and delivers nothing.
func TestFinishNoSpeechPaths(t *testing.T) {
	tests := []struct {
		name      string
		pcm       []int16
		status    int
		body      string
		wantCalls int32
	}{
		{"utterance shorter than 100 ms skips the engine", make([]int16, minBatchSamples-1), http.StatusOK, fakeTranscript, 0},
		{"engine answers with an HTTP error", fullUtterance(), http.StatusInternalServerError, "boom", 1},
		{"engine recognizes no speech", fullUtterance(), http.StatusOK, `{"result":[]}`, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := captureDelivery(t, nil)
			var calls atomic.Int32
			log := newStatusLog()
			c := &Controller{status: log.fn}
			s := &liveSession{
				rec:    newStubRecorder(tc.pcm),
				client: fakeEngine(tc.status, tc.body, &calls),
				cfg:    settings.Settings{FinalSource: "batch"},
			}

			c.finish(s)

			if calls.Load() != tc.wantCalls {
				t.Errorf("engine requests = %d, want %d", calls.Load(), tc.wantCalls)
			}
			if len(rec.calls) != 0 {
				t.Errorf("delivered %v for a session with no speech", rec.calls)
			}
			if ev := log.next(t); ev.state != StateIdle || ev.detail != "no speech recognized" {
				t.Errorf("final status = %v %q, want idle with \"no speech recognized\"", ev.state, ev.detail)
			}
		})
	}
}

// TestFinishDeliveryErrorStillReportsTranscript: a failed delivery is logged
// and notified, but the controller still returns to idle with the text.
func TestFinishDeliveryErrorStillReportsTranscript(t *testing.T) {
	noNotifyTool(t)
	rec := captureDelivery(t, errors.New("no window"))
	var calls atomic.Int32
	log := newStatusLog()
	c := &Controller{status: log.fn}
	s := &liveSession{
		rec:    newStubRecorder(fullUtterance()),
		client: fakeEngine(http.StatusOK, fakeTranscript, &calls),
		cfg:    settings.Settings{FinalSource: "batch"},
	}

	c.finish(s)

	if len(rec.calls) != 1 {
		t.Fatalf("delivery attempted %d times, want 1", len(rec.calls))
	}
	if ev := log.next(t); ev.state != StateIdle || ev.detail != "barev" {
		t.Errorf("final status = %v %q, want idle with the transcript", ev.state, ev.detail)
	}
}

// TestBeginMicrophoneUnavailable: when capture cannot start, begin returns no
// session and the engine is never contacted.
func TestBeginMicrophoneUnavailable(t *testing.T) {
	noNotifyTool(t)
	old := startCapture
	startCapture = func(int, string, func([]int16)) (recorder, error) {
		return nil, errors.New("no device")
	}
	t.Cleanup(func() { startCapture = old })

	c := &Controller{cfg: settings.Default(), status: func(State, string) {}}
	if s := c.begin(); s != nil {
		t.Fatalf("begin returned a session without a microphone")
	}
}

// TestLoopStartWithoutMicrophoneReturnsIdle: a start command with no
// microphone reports listening, then idle with the reason. A stop while idle is
// ignored, so the next update is the cancel's idle report.
func TestLoopStartWithoutMicrophoneReturnsIdle(t *testing.T) {
	noNotifyTool(t)
	old := startCapture
	startCapture = func(int, string, func([]int16)) (recorder, error) {
		return nil, errors.New("no device")
	}
	t.Cleanup(func() { startCapture = old })

	log := newStatusLog()
	c := New(settings.Default(), log.fn)

	c.Start()
	if ev := log.next(t); ev.state != StateListening || ev.detail != "" {
		t.Fatalf("first status = %v %q, want listening", ev.state, ev.detail)
	}
	if ev := log.next(t); ev.state != StateIdle || ev.detail != "microphone unavailable" {
		t.Fatalf("second status = %v %q, want idle \"microphone unavailable\"", ev.state, ev.detail)
	}

	c.Stop()
	c.Cancel()
	if ev := log.next(t); ev.state != StateIdle || ev.detail != "" {
		t.Errorf("status after stop-while-idle = %v %q, want the cancel's idle report", ev.state, ev.detail)
	}
}

// TestTeardownStopsRecorderAndCancels: cancelling a session stops the capture,
// aborts the stream (none here) and runs the session context's cancel once.
func TestTeardownStopsRecorderAndCancels(t *testing.T) {
	rec := newStubRecorder(nil)
	cancels := 0
	s := &liveSession{rec: rec, cancel: func() { cancels++ }}

	s.teardown()

	if rec.stops.Load() != 1 {
		t.Errorf("recorder stopped %d times, want 1", rec.stops.Load())
	}
	if cancels != 1 {
		t.Errorf("cancel ran %d times, want 1", cancels)
	}
}

// TestTeardownWithoutRecorderOrCancel: a session that never started capture
// (no recorder, no cancel) tears down without panicking.
func TestTeardownWithoutRecorderOrCancel(t *testing.T) {
	(&liveSession{}).teardown()
}

// TestLiveSessionBuffersUntilStreamClosed: audio pushed before the stream pairs
// is buffered; once the stream is taken, later audio is dropped.
func TestLiveSessionBuffersUntilStreamClosed(t *testing.T) {
	s := &liveSession{}
	s.push([]int16{1, 2})
	s.push([]int16{3})
	if len(s.buffered) != 3 {
		t.Fatalf("buffered %d samples, want 3", len(s.buffered))
	}
	if got := s.interim(); got != "" {
		t.Errorf("interim without a stream = %q, want empty", got)
	}
	if st := s.takeStream(); st != nil {
		t.Fatalf("takeStream returned a stream that was never set")
	}
	s.push([]int16{4})
	if len(s.buffered) != 3 {
		t.Errorf("audio pushed after takeStream was buffered: %d samples", len(s.buffered))
	}
}

// TestControllerSendDropsWhenQueueIsFull: a full command queue drops the
// command instead of blocking the shortcut handler.
func TestControllerSendDropsWhenQueueIsFull(t *testing.T) {
	c := &Controller{cmds: make(chan command, 1)}
	c.send(cmdStart)
	c.send(cmdStop)
	if len(c.cmds) != 1 {
		t.Fatalf("queue holds %d commands, want 1", len(c.cmds))
	}
	if got := <-c.cmds; got != cmdStart {
		t.Errorf("queued command = %v, want the first one (cmdStart)", got)
	}
}

// TestStateString names each coarse state.
func TestStateString(t *testing.T) {
	tests := map[State]string{
		StateIdle:         "idle",
		StateListening:    "listening",
		StateTranscribing: "transcribing",
		State(99):         "idle",
	}
	for s, want := range tests {
		if got := s.String(); got != want {
			t.Errorf("State(%d).String() = %q, want %q", int(s), got, want)
		}
	}
}

// TestUpdateReplacesSessionSettings: the next session reads the updated
// settings through snapshot.
func TestUpdateReplacesSessionSettings(t *testing.T) {
	c := &Controller{cfg: settings.Default()}
	next := settings.Default()
	next.Language = "en-US"
	next.FinalSource = "stream"
	c.Update(next)
	if got := c.snapshot(); got.Language != "en-US" || got.FinalSource != "stream" {
		t.Errorf("snapshot = %+v, want the updated settings", got)
	}
}

// TestSetStreamInstallsPairedStream: a stream that pairs before the session is
// taken becomes the session's stream, is read by interim, and is handed back
// by takeStream. The zero-value stream is used only as an opaque handle: no
// audio is pushed, so no network-backed state is touched.
func TestSetStreamInstallsPairedStream(t *testing.T) {
	s := &liveSession{}
	stream := &google.Stream{}
	s.setStream(stream)
	if got := s.interim(); got != "" {
		t.Errorf("interim of a fresh stream = %q, want empty", got)
	}
	if got := s.takeStream(); got != stream {
		t.Fatalf("takeStream = %p, want the paired stream %p", got, stream)
	}
	if got := s.takeStream(); got != nil {
		t.Errorf("second takeStream returned %p, want nil", got)
	}
}
