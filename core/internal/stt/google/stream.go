package google

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/stt/flacenc"
)

const (
	// streamConnectTimeout bounds how long StartStream waits for the
	// downstream GET to return response headers.
	streamConnectTimeout = 8 * time.Second
	// streamPairDelay mirrors the reference: the upstream POST is opened
	// ~300 ms after the downstream GET so Google pairs the two legs.
	streamPairDelay = 300 * time.Millisecond
	// streamQueueChunks buffers FLAC chunks between the capture loop and the
	// upload writer; if it ever fills, chunks are dropped (audio gap) rather
	// than stalling the recorder.
	streamQueueChunks = 256
)

// Stream is a live full-duplex STT session. Push audio while the user talks,
// Finish on key release, then WaitFinal for the transcript. Call Abort to
// tear down early.
type Stream struct {
	client *Client
	pair   string

	ctx    context.Context
	cancel context.CancelFunc
	pw     *io.PipeWriter

	flacMu sync.Mutex
	flac   flacenc.Stream
	pushed int

	qmu     sync.Mutex
	queue   chan []byte
	qClosed bool
	dropped int

	done     chan struct{}
	doneOnce sync.Once

	mu       sync.Mutex
	interim  string
	final    string
	hasFinal bool
	failed   error
}

// StartStream opens the downstream/upstream pair. The returned stream is
// live until Finish/Abort; canceling ctx also tears it down.
func (c *Client) StartStream(ctx context.Context) (*Stream, error) {
	ctx, cancel := context.WithCancel(ctx)
	s := &Stream{
		client: c,
		pair:   randomPair(),
		ctx:    ctx,
		cancel: cancel,
		queue:  make(chan []byte, streamQueueChunks),
		done:   make(chan struct{}),
	}
	// The two legs must be open at the same time: Google only answers the
	// downstream GET once the matching upstream POST arrives, so waiting for
	// down headers before opening up would deadlock into a 400. Start the
	// GET, then the POST ~300 ms later, exactly like the reference tasks.
	type downResult struct {
		resp *http.Response
		err  error
	}
	downCh := make(chan downResult, 1)
	go func() {
		resp, err := s.doDown()
		downCh <- downResult{resp: resp, err: err}
	}()
	time.Sleep(streamPairDelay)
	s.startUpload()

	select {
	case r := <-downCh:
		if r.err != nil {
			cancel()
			return nil, r.err
		}
		if r.resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(r.resp.Body, 4096))
			r.resp.Body.Close()
			cancel()
			return nil, &HTTPError{StatusCode: r.resp.StatusCode, Body: string(body)}
		}
		go s.readDown(r.resp.Body)
		return s, nil
	case <-time.After(streamConnectTimeout):
		cancel()
		return nil, fmt.Errorf("google STT downstream connect timed out")
	case <-s.ctx.Done():
		cancel()
		return nil, s.ctx.Err()
	}
}

func (s *Stream) doDown() (*http.Response, error) {
	query := fmt.Sprintf("key=%s&pair=%s&output=pb",
		url.QueryEscape(s.client.Key), s.pair)
	req, err := http.NewRequestWithContext(s.ctx, http.MethodGet,
		duplexURL+"/down?"+query, nil)
	if err != nil {
		return nil, err
	}
	// The duplex endpoint rejects requests without an Origin header (400)
	// even though the batch endpoint does not; Chromium sends its own.
	req.Header.Set("Origin", "https://www.google.com")
	return s.client.HTTP.Do(req)
}

func (s *Stream) startUpload() {
	pr, pw := io.Pipe()
	s.pw = pw
	query := fmt.Sprintf("key=%s&pair=%s&output=pb&lang=%s&pFilter=0&app=chromium&endpoint=1&interim",
		url.QueryEscape(s.client.Key), s.pair, url.QueryEscape(s.client.Lang))
	req, err := http.NewRequestWithContext(s.ctx, http.MethodPost, duplexURL+"/up?"+query, pr)
	if err != nil {
		s.setFailed(err)
		return
	}
	req.ContentLength = -1 // unknown length -> chunked transfer encoding
	req.Header.Set("Content-Type", "audio/x-flac; rate=16000")
	req.Header.Set("Origin", "https://www.google.com")
	go func() {
		resp, err := s.client.HTTP.Do(req)
		if err != nil {
			s.setFailed(err)
			return
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			s.setFailed(&HTTPError{StatusCode: resp.StatusCode})
		}
	}()
	go s.uploadLoop(pw)
}

func (s *Stream) uploadLoop(pw *io.PipeWriter) {
	defer pw.Close()
	for chunk := range s.queue {
		if _, err := pw.Write(chunk); err != nil {
			s.setFailed(err)
			return
		}
	}
}

// Push feeds 16 kHz mono PCM. It never blocks: when the upload queue is full
// the chunk is dropped (counted) so the recorder keeps running.
func (s *Stream) Push(pcm []int16) {
	if len(pcm) == 0 {
		return
	}
	s.mu.Lock()
	stop := s.failed != nil || s.hasFinal
	s.mu.Unlock()
	if stop {
		return
	}

	s.flacMu.Lock()
	s.flac.Write(pcm)
	all := s.flac.Bytes()
	var chunk []byte
	if len(all) > s.pushed {
		chunk = make([]byte, len(all)-s.pushed)
		copy(chunk, all[s.pushed:])
		s.pushed = len(all)
	}
	s.flacMu.Unlock()
	if len(chunk) > 0 {
		s.enqueue(chunk)
	}
}

// Finish flushes the final FLAC block and terminates the upload.
func (s *Stream) Finish() {
	s.flacMu.Lock()
	s.flac.Finish()
	all := s.flac.Bytes()
	var chunk []byte
	if len(all) > s.pushed {
		chunk = make([]byte, len(all)-s.pushed)
		copy(chunk, all[s.pushed:])
		s.pushed = len(all)
	}
	s.flacMu.Unlock()
	if len(chunk) > 0 {
		s.enqueue(chunk)
	}
	s.closeQueue()
}

// Interim returns the latest non-final transcript (may be empty).
func (s *Stream) Interim() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.interim
}

// WaitFinal blocks until a final transcript, a failure, or the timeout.
// It returns ("", nil) for an explicit no-speech result.
func (s *Stream) WaitFinal(ctx context.Context, timeout time.Duration) (string, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-s.done:
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.failed != nil {
			return "", s.failed
		}
		return s.final, nil
	case <-timer.C:
		return "", fmt.Errorf("google STT final result timed out")
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Abort tears down both legs; safe to call more than once.
func (s *Stream) Abort() {
	s.cancel()
	s.closeQueue()
	if s.pw != nil {
		_ = s.pw.CloseWithError(context.Canceled)
	}
}

func (s *Stream) enqueue(chunk []byte) {
	s.qmu.Lock()
	defer s.qmu.Unlock()
	if s.qClosed {
		return
	}
	select {
	case s.queue <- chunk:
	default:
		s.dropped += len(chunk)
	}
}

func (s *Stream) closeQueue() {
	s.qmu.Lock()
	if !s.qClosed {
		s.qClosed = true
		close(s.queue)
	}
	s.qmu.Unlock()
}

func (s *Stream) readDown(body io.ReadCloser) {
	defer body.Close()
	r := bufio.NewReaderSize(body, 32<<10)
	var hdr [4]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if s.ctx.Err() == nil {
				s.setFailed(fmt.Errorf("google STT downstream ended: %w", err))
			}
			return
		}
		n := int(binary.BigEndian.Uint32(hdr[:]))
		if n > maxStreamFrame {
			s.setFailed(fmt.Errorf("google STT downstream frame too large (%d bytes)", n))
			return
		}
		frame := make([]byte, n)
		if _, err := io.ReadFull(r, frame); err != nil {
			if s.ctx.Err() == nil {
				s.setFailed(fmt.Errorf("google STT downstream frame truncated: %w", err))
			}
			return
		}
		if ev, ok := decodeSpeechEvent(frame); ok {
			s.handleEvent(ev)
		}
	}
}

func (s *Stream) handleEvent(ev speechEvent) {
	switch ev.status {
	case 1: // NO_SPEECH
		s.setFinal("")
		return
	case 0:
	default:
		s.setFailed(fmt.Errorf("google STT event status %d", ev.status))
		return
	}
	for _, res := range ev.results {
		if res.isFinal {
			s.setFinal(res.transcript)
			return
		}
		if res.transcript != "" {
			s.mu.Lock()
			s.interim = res.transcript
			s.mu.Unlock()
		}
	}
}

func (s *Stream) setFinal(text string) {
	s.mu.Lock()
	if !s.hasFinal {
		s.hasFinal = true
		s.final = text
	}
	s.mu.Unlock()
	s.signalDone()
}

func (s *Stream) setFailed(err error) {
	s.mu.Lock()
	if s.failed == nil && !s.hasFinal {
		s.failed = err
	}
	s.mu.Unlock()
	s.signalDone()
}

func (s *Stream) signalDone() { s.doneOnce.Do(func() { close(s.done) }) }

// DroppedBytes reports FLAC bytes dropped due to upload backpressure.
func (s *Stream) DroppedBytes() int {
	s.qmu.Lock()
	defer s.qmu.Unlock()
	return s.dropped
}

func randomPair() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failure is not expected; fall back to a time-based id.
		now := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(now >> (8 * (i % 8)))
		}
	}
	return hex.EncodeToString(b[:])
}
