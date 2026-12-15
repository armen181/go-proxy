// Package capture records 16 kHz mono int16 PCM from the default microphone
// by driving an existing PipeWire/PulseAudio/ALSA CLI. Using a subprocess
// keeps the tray free of CGO audio dependencies and works on both native
// PipeWire and PulseAudio desktops.
package capture

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// startupGrace is how long Start waits for the first audio chunk before
// declaring success anyway; a recorder that dies sooner is treated as an
// error (e.g. no sound server).
const startupGrace = 400 * time.Millisecond

// commandTimeout bounds short helper commands (pactl) so a wedged sound server
// cannot freeze the tray menu.
const commandTimeout = 5 * time.Second

// stopGrace is how long a recorder gets to exit on SIGINT before SIGKILL.
const stopGrace = 700 * time.Millisecond

type backend struct {
	name string
	// args builds the command line for the selected device ("" = default).
	args func(device string) []string
}

// backends are tried in order; all emit raw s16le 16 kHz mono on stdout.
var backends = []backend{
	{"parec", func(device string) []string {
		if device == "" {
			device = "@DEFAULT_SOURCE@"
		}
		return []string{
			"--device=" + device,
			"--format=s16le", "--rate=16000", "--channels=1", "--raw",
			"--client-name=goproxy-tray", "--stream-name=goproxy-ptt",
		}
	}},
	{"pw-record", func(device string) []string {
		args := []string{"--format=s16", "--rate=16000", "--channels=1", "--raw"}
		if device != "" {
			args = append(args, "--target", device)
		}
		return append(args, "-")
	}},
	{"arecord", func(device string) []string {
		args := []string{"-f", "S16_LE", "-r", "16000", "-c", "1", "-t", "raw", "-q"}
		if device != "" {
			args = append(args, "-D", device)
		}
		return append(args, "-")
	}},
}

// Recorder is one live capture. Samples accumulate in memory (capped by
// maxSeconds) and are also forwarded to the onChunk callback, if any.
type Recorder struct {
	cmd     *exec.Cmd
	onChunk func([]int16)

	maxSamples int
	readDone   chan struct{}
	exited     chan struct{}
	waitErr    error
	stderr     limitedBuffer

	mu        sync.Mutex
	pcm       []int16
	err       error
	truncated bool
	stopped   bool
}

// Start launches the first available recorder for device ("" = system
// default). onChunk, when non-nil, is called from the reader goroutine with
// each freshly read chunk; it must not block for long.
func Start(maxSeconds int, device string, onChunk func([]int16)) (*Recorder, error) {
	if maxSeconds <= 0 {
		maxSeconds = 120
	}
	var lastErr error
	for _, b := range backends {
		path, err := exec.LookPath(b.name)
		if err != nil {
			continue
		}
		r, err := startBackend(path, b.name, b.args(device), maxSeconds, onChunk)
		if err == nil {
			return r, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("none of parec/pw-record/arecord found in PATH")
	}
	return nil, fmt.Errorf("microphone capture failed: %w", lastErr)
}

// Source is one selectable input device.
type Source struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Sources lists the available microphone sources, newest pactl first. Output
// monitors are filtered out; a missing pactl yields an empty list.
func Sources() []Source {
	path, err := exec.LookPath("pactl")
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "-f", "json", "list", "sources").Output()
	if err != nil {
		return nil
	}
	return parseSources(out)
}

// parseSources filters output monitors out of pactl's JSON and gives every
// source a display name.
func parseSources(raw []byte) []Source {
	var all []Source
	if err := json.Unmarshal(raw, &all); err != nil {
		return nil
	}
	sources := make([]Source, 0, len(all))
	for _, s := range all {
		if strings.HasSuffix(s.Name, ".monitor") {
			continue
		}
		if s.Description == "" {
			s.Description = s.Name
		}
		sources = append(sources, s)
	}
	return sources
}

func startBackend(path, name string, args []string, maxSeconds int, onChunk func([]int16)) (*Recorder, error) {
	r := &Recorder{
		onChunk:    onChunk,
		maxSamples: maxSeconds * 16000,
		readDone:   make(chan struct{}),
		exited:     make(chan struct{}),
	}
	cmd := exec.Command(path, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = &r.stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	r.cmd = cmd

	firstChunk := make(chan struct{}, 1)
	go r.readLoop(stdout, firstChunk)
	go func() {
		<-r.readDone
		r.waitErr = cmd.Wait()
		close(r.exited)
	}()

	select {
	case <-firstChunk:
		return r, nil
	case <-r.exited:
		return nil, fmt.Errorf("%s exited: %v: %s", name, r.waitErr, r.stderr.String())
	case <-time.After(startupGrace):
		return r, nil
	}
}

func (r *Recorder) readLoop(stdout io.ReadCloser, firstChunk chan<- struct{}) {
	defer close(r.readDone)
	buf := make([]byte, 16384)
	// carry holds a trailing odd byte: a 16-bit sample can be split across
	// two reads, and decoding it alone would shift every later sample.
	var carry []byte
	first := true
	for {
		n, err := stdout.Read(buf)
		if n > 0 {
			data := append(carry, buf[:n]...)
			even := len(data) &^ 1
			carry = append([]byte(nil), data[even:]...)
			if even > 0 {
				samples := make([]int16, even/2)
				for i := range samples {
					samples[i] = int16(data[2*i]) | int16(data[2*i+1])<<8
				}
				r.append(samples)
				if r.onChunk != nil {
					r.onChunk(samples)
				}
			}
			if first {
				first = false
				select {
				case firstChunk <- struct{}{}:
				default:
				}
			}
		}
		if err != nil {
			if err != io.EOF && !r.processExited() {
				r.mu.Lock()
				r.err = err
				r.mu.Unlock()
			}
			return
		}
	}
}

func (r *Recorder) append(samples []int16) {
	r.mu.Lock()
	defer r.mu.Unlock()
	room := r.maxSamples - len(r.pcm)
	if room <= 0 {
		if !r.truncated {
			r.truncated = true
			go r.signalStop()
		}
		return
	}
	if len(samples) > room {
		samples = samples[:room]
		r.truncated = true
		go r.signalStop()
	}
	r.pcm = append(r.pcm, samples...)
}

// Stop ends the capture and returns all recorded PCM. Safe to call twice.
func (r *Recorder) Stop() []int16 {
	r.mu.Lock()
	if r.stopped {
		pcm := append([]int16(nil), r.pcm...)
		r.mu.Unlock()
		return pcm
	}
	r.stopped = true
	r.mu.Unlock()

	r.signalStop()
	select {
	case <-r.readDone:
	case <-time.After(2 * time.Second):
	}
	r.mu.Lock()
	pcm := append([]int16(nil), r.pcm...)
	r.mu.Unlock()
	return pcm
}

// Done is closed when the recorder stops reading (user Stop, cap reached, or
// the backend died).
func (r *Recorder) Done() <-chan struct{} { return r.readDone }

// Err returns the first read error, if any.
func (r *Recorder) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// Truncated reports whether the maxSeconds cap cut the recording short.
func (r *Recorder) Truncated() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.truncated
}

func (r *Recorder) processExited() bool {
	select {
	case <-r.exited:
		return true
	default:
		return false
	}
}

func (r *Recorder) signalStop() {
	if r.cmd == nil || r.cmd.Process == nil {
		return
	}
	_ = r.cmd.Process.Signal(os.Interrupt)
	select {
	case <-r.exited:
	case <-time.After(stopGrace):
		_ = r.cmd.Process.Kill()
		select {
		case <-r.exited:
		case <-time.After(time.Second):
		}
	}
}

// limitedBuffer keeps the first few KB of stderr for error messages.
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < 4096 {
		_, _ = b.buf.Write(p)
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
