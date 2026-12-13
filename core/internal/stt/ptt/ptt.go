// Package ptt is the push-to-talk state machine. It records while the global
// shortcut is held, feeds the audio to Google's full-duplex STT for live
// interim text, and on release produces the final transcript — the batch
// endpoint by default (more accurate for Armenian), with the streaming final
// and a batch retry as fallbacks. The finished text is typed into the focused
// window and/or copied to the clipboard.
package ptt

import (
	"context"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goproxy/goproxy-core/internal/stt/capture"
	"github.com/goproxy/goproxy-core/internal/stt/google"
	"github.com/goproxy/goproxy-core/internal/stt/output"
	"github.com/goproxy/goproxy-core/internal/stt/settings"
)

// State is the controller's coarse state, reported through StatusFunc.
type State int

const (
	StateIdle State = iota
	StateListening
	StateTranscribing
)

func (s State) String() string {
	switch s {
	case StateListening:
		return "listening"
	case StateTranscribing:
		return "transcribing"
	default:
		return "idle"
	}
}

// StatusFunc receives every state/detail change. detail carries the live
// interim text while listening and the final transcript (or an error note)
// when going idle. It is called from several goroutines, so implementations
// must be safe for concurrent use.
type StatusFunc func(state State, detail string)

// minBatchSamples is the shortest utterance (100 ms) worth a batch request.
const minBatchSamples = 1600

// streamFinalTimeout bounds how long a release waits for the streaming final
// before falling back to batch.
const streamFinalTimeout = 6 * time.Second

type command int

const (
	cmdStart command = iota
	cmdStop
	cmdCancel
)

// recorder is the capture surface the controller needs; capture.Recorder
// implements it and tests inject a replaying fake.
type recorder interface {
	Stop() []int16
	Done() <-chan struct{}
}

// captureFunc starts a recording; swapped in tests.
type captureFunc func(maxSeconds int, device string, onChunk func([]int16)) (recorder, error)

// deliverFunc ships a finished transcript; swapped in tests.
type deliverFunc func(cfg output.Config, text string) error

// Hooks for tests; production uses the real implementations.
var (
	startCapture captureFunc = func(maxSeconds int, device string, onChunk func([]int16)) (recorder, error) {
		return capture.Start(maxSeconds, device, onChunk)
	}
	deliver deliverFunc = output.Deliver
)

type liveSession struct {
	rec    recorder
	client *google.Client
	cancel context.CancelFunc
	cfg    settings.Settings

	mu         sync.Mutex
	stream     *google.Stream
	buffered   []int16
	streamDone bool
}

// push feeds captured audio to the streaming session. Until the stream is
// paired (the duplex handshake takes a moment) audio is buffered and replayed
// so the first words are not lost.
func (s *liveSession) push(chunk []int16) {
	s.mu.Lock()
	if s.stream == nil {
		if !s.streamDone {
			s.buffered = append(s.buffered, chunk...)
		}
		s.mu.Unlock()
		return
	}
	stream := s.stream
	s.mu.Unlock()
	stream.Push(chunk)
}

// interim returns the latest live transcript, or "".
func (s *liveSession) interim() string {
	s.mu.Lock()
	stream := s.stream
	s.mu.Unlock()
	if stream == nil {
		return ""
	}
	return strings.TrimSpace(stream.Interim())
}

// setStream installs the paired stream and replays buffered audio.
func (s *liveSession) setStream(stream *google.Stream) {
	s.mu.Lock()
	if s.streamDone {
		s.mu.Unlock()
		stream.Abort()
		return
	}
	s.stream = stream
	buffered := s.buffered
	s.buffered = nil
	s.mu.Unlock()
	if len(buffered) > 0 {
		stream.Push(buffered)
	}
}

// takeStream detaches the stream for finishing; a stream that arrives after
// this call is aborted by setStream.
func (s *liveSession) takeStream() *google.Stream {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.streamDone = true
	stream := s.stream
	s.stream = nil
	return stream
}

// Controller serializes PTT lifecycle commands on a worker goroutine.
type Controller struct {
	status StatusFunc
	cmds   chan command

	// gen identifies the current session so a stale auto-stop watcher from a
	// finished session cannot stop the next one.
	gen atomic.Int64

	mu  sync.Mutex
	cfg settings.Settings
}

// New starts the controller worker. Call Update when settings change and
// Start/Stop from the shortcut events.
func New(cfg settings.Settings, status StatusFunc) *Controller {
	c := &Controller{
		status: status,
		cmds:   make(chan command, 8),
		cfg:    cfg,
	}
	go c.loop()
	return c
}

// Start begins listening; ignored unless idle.
func (c *Controller) Start() { c.send(cmdStart) }

// Stop ends listening and transcribes; ignored unless listening.
func (c *Controller) Stop() { c.send(cmdStop) }

// Cancel aborts a session without transcribing.
func (c *Controller) Cancel() { c.send(cmdCancel) }

// Update swaps the settings used by the next session.
func (c *Controller) Update(cfg settings.Settings) {
	c.mu.Lock()
	c.cfg = cfg
	c.mu.Unlock()
}

func (c *Controller) send(cmd command) {
	select {
	case c.cmds <- cmd:
	default:
		log.Printf("[ptt] command queue full, dropping %v", cmd)
	}
}

func (c *Controller) snapshot() settings.Settings {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg
}

func (c *Controller) loop() {
	state := StateIdle
	var session *liveSession
	for cmd := range c.cmds {
		switch cmd {
		case cmdStart:
			if state != StateIdle {
				continue
			}
			state = StateListening
			c.status(StateListening, "")
			session = c.begin()
			if session == nil {
				state = StateIdle
				c.status(StateIdle, "microphone unavailable")
				continue
			}
			gen := c.gen.Add(1)
			go func(rec recorder, gen int64) {
				<-rec.Done()
				if c.gen.Load() == gen {
					c.send(cmdStop)
				}
			}(session.rec, gen)
		case cmdStop:
			if state != StateListening || session == nil {
				continue
			}
			state = StateTranscribing
			c.status(StateTranscribing, "")
			c.finish(session)
			session = nil
			state = StateIdle
		case cmdCancel:
			if session != nil {
				session.teardown()
				session = nil
			}
			state = StateIdle
			c.status(StateIdle, "")
		}
	}
}

func (c *Controller) begin() *liveSession {
	cfg := c.snapshot()
	ctx, cancel := context.WithCancel(context.Background())
	client := google.New(cfg.APIKey, cfg.Language)
	s := &liveSession{client: client, cancel: cancel, cfg: cfg}

	// Capture starts immediately so a quick tap still records; the streaming
	// leg connects in parallel and receives the buffered audio once paired.
	rec, err := startCapture(cfg.MaxSeconds, cfg.MicDevice, func(chunk []int16) {
		s.push(chunk)
		if interim := s.interim(); interim != "" {
			c.status(StateListening, interim)
		}
	})
	if err != nil {
		cancel()
		log.Printf("[ptt] capture failed: %v", err)
		output.Notify("GoProxy push-to-talk", "Microphone unavailable: "+err.Error())
		return nil
	}
	s.rec = rec
	go func() {
		stream, err := client.StartStream(ctx)
		if err != nil {
			log.Printf("[ptt] streaming STT unavailable, interims disabled: %v", err)
			return
		}
		s.setStream(stream)
	}()
	return s
}

func (s *liveSession) teardown() {
	if s.rec != nil {
		s.rec.Stop()
	}
	if stream := s.takeStream(); stream != nil {
		stream.Abort()
	}
	if s.cancel != nil {
		s.cancel()
	}
}

func (c *Controller) finish(s *liveSession) {
	pcm := s.rec.Stop()
	stream := s.takeStream()

	// In batch mode the streaming leg is only there for live interims, so
	// there is no reason to wait for its final: abort it and go straight to
	// the batch request (which is both faster and more accurate).
	streamText := ""
	if stream != nil && s.cfg.FinalSource == "stream" {
		stream.Finish()
		ctx, cancel := context.WithTimeout(context.Background(), streamFinalTimeout)
		streamText, _ = stream.WaitFinal(ctx, streamFinalTimeout)
		cancel()
	}
	if stream != nil {
		stream.Abort()
	}
	if s.cancel != nil {
		s.cancel()
	}

	text := strings.TrimSpace(streamText)
	if s.cfg.FinalSource == "batch" || text == "" {
		if len(pcm) >= minBatchSamples {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			batchText, err := s.client.Batch(ctx, pcm)
			cancel()
			if err != nil {
				log.Printf("[ptt] batch STT failed: %v", err)
			} else if t := strings.TrimSpace(batchText); t != "" {
				text = t
			}
		}
	}

	if text == "" {
		c.status(StateIdle, "no speech recognized")
		return
	}
	if err := deliver(output.Config{
		TypeIntoWindow:  s.cfg.TypeIntoWindow,
		CopyToClipboard: s.cfg.CopyToClipboard,
		PasteShortcut:   output.PasteShortcut(s.cfg.PasteShortcut),
	}, text); err != nil {
		log.Printf("[ptt] deliver failed: %v", err)
		output.Notify("GoProxy push-to-talk", "Could not deliver transcript: "+err.Error())
	}
	c.status(StateIdle, text)
}
