package store

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"github.com/goproxy/goproxy-core/internal/guard"
)

// StorageMode says where the store keeps its data and how often it writes.
type StorageMode struct {
	LowWrite      bool
	RequestsBytes int64 // memory cap of the request list in low-write mode
	BodiesBytes   int64 // memory cap of captured bodies in low-write mode
}

const (
	// normalStateEvery and lowWriteStateEvery bound state.json writes made
	// through SaveStateThrottled. SaveState ignores them.
	normalStateEvery   = time.Minute
	lowWriteStateEvery = 30 * time.Minute
	// flusherTick is how often StartFlusher checks what is due.
	flusherTick = 5 * time.Second
	// plausibleYear: a timestamp before it is treated as unknown (a device without
	// a clock reports 1970 or zero at boot).
	plausibleYear = 2000
)

// plausibleTime returns t, or the zero time when t is unknown or implausible.
func plausibleTime(t time.Time) time.Time {
	if t.IsZero() || t.Year() < plausibleYear {
		return time.Time{}
	}
	return t
}

// SetMode switches the store between normal and low-write mode. It is safe
// with concurrent appends and reads: no record is lost, the request and body
// logs keep their order, and the ledger and state writes change interval.
func (s *Store) SetMode(m StorageMode) error {
	s.modeMu.Lock()
	defer s.modeMu.Unlock()
	var errs []error
	if s.Log != nil {
		if err := s.Log.setMode(m.LowWrite, m.RequestsBytes); err != nil {
			errs = append(errs, fmt.Errorf("requests.log: %w", err))
		}
	}
	if s.Bodies != nil {
		if err := s.Bodies.setMode(m.LowWrite, m.BodiesBytes); err != nil {
			errs = append(errs, fmt.Errorf("request_bodies.log: %w", err))
		} else if m.LowWrite {
			// Captured prompts live in memory now. A copy left on disk would
			// escape the retention window and "delete recorded requests".
			if err := s.Bodies.emptyFile(); err != nil {
				errs = append(errs, fmt.Errorf("request_bodies.log: %w", err))
			}
		}
	}
	if s.Ledger != nil {
		every := ledgerFlushNormal
		if m.LowWrite {
			every = ledgerFlushLowWrite
		}
		s.Ledger.SetFlushInterval(every)
	}
	if s.Hours != nil {
		every := hoursFlushNormal
		if m.LowWrite {
			every = hoursFlushLowWrite
		}
		s.Hours.setFlushInterval(every)
	}
	every := normalStateEvery
	if m.LowWrite {
		every = lowWriteStateEvery
	}
	s.mu.Lock()
	s.stateEvery = every
	s.mu.Unlock()
	return errors.Join(errs...)
}

// flushDue writes what is due now.
func (s *Store) flushDue(now time.Time) {
	if s.Ledger != nil {
		if err := s.Ledger.flushIfDue(now); err != nil {
			log.Printf("store: usage ledger flush: %v", err)
		}
	}
	if err := s.Hours.flushIfDue(now); err != nil {
		log.Printf("store: usage hours flush: %v", err)
	}
	if err := s.flushStateDue(now); err != nil {
		log.Printf("store: state flush: %v", err)
	}
}

// StartFlusher writes whatever is due (the usage ledger, a throttled state
// snapshot) until ctx ends. Close flushes everything regardless.
func (s *Store) StartFlusher(ctx context.Context) {
	go func() {
		t := time.NewTicker(flusherTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				guard.Do("store flusher", func() { s.flushDue(now) })
			}
		}
	}()
}

// SaveStateThrottled records a snapshot without writing it at once. An
// identical snapshot (apart from SavedAt) is never written. Otherwise the write
// waits until the state interval has passed; the flusher or Close writes it.
func (s *Store) SaveStateThrottled(snap StateSnapshot) error {
	snap.ErrorsClearedAt = s.ErrorsClearedAt()
	snap.ContextRatios = s.contextRatios()
	key := stateKeyOf(snap)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stateKey != nil && bytes.Equal(key, s.stateKey) {
		s.statePending, s.statePendingKey = nil, nil
		return nil
	}
	snap.SavedAt = time.Now().UTC()
	if snap.Version == 0 {
		snap.Version = 1
	}
	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	s.statePending, s.statePendingKey = data, key
	if s.stateLast.IsZero() || time.Since(s.stateLast) >= s.stateEvery {
		return s.writePendingStateLocked()
	}
	return nil
}

// flushStateDue writes the pending snapshot when the state interval has passed.
func (s *Store) flushStateDue(now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.statePending == nil {
		return nil
	}
	if !s.stateLast.IsZero() && now.Sub(s.stateLast) < s.stateEvery {
		return nil
	}
	return s.writePendingStateLocked()
}

// flushStatePending writes the pending snapshot now (used by Close).
func (s *Store) flushStatePending() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writePendingStateLocked()
}

func (s *Store) writePendingStateLocked() error {
	if s.statePending == nil {
		return nil
	}
	if err := s.writeStateFileLocked(s.statePending, s.statePendingKey); err != nil {
		return err
	}
	s.statePending, s.statePendingKey = nil, nil
	return nil
}

// inMemory reports whether the log currently keeps its content in memory.
func (l *RequestLog) inMemory() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.mem
}

// emptyFile truncates the file a memory-held log left behind, if it has any
// content. It never touches a log that still writes to its file.
func (l *RequestLog) emptyFile() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.mem {
		return nil
	}
	fi, err := os.Stat(l.path)
	if os.IsNotExist(err) || (err == nil && fi.Size() == 0) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.Truncate(l.path, 0)
}

// growLocked makes room for n more bytes without passing the cap: append's own
// growth would overshoot it by a quarter.
func (l *RequestLog) growLocked(n int) {
	need := len(l.buf) + n
	if need <= cap(l.buf) {
		return
	}
	size := max(need, min(2*cap(l.buf), int(l.capLocked())))
	l.buf = append(make([]byte, 0, size), l.buf...)
}

// Find calls match with each line, newest first, until it returns true. Lines
// of a memory-held log are not copied, so match must not keep them.
func (l *RequestLog) Find(match func(line []byte) bool) error {
	l.mu.Lock()
	if !l.mem {
		l.mu.Unlock()
		lines, err := l.readAllLines(0)
		if err != nil {
			return err
		}
		for _, line := range lines {
			if match(line) {
				break
			}
		}
		return nil
	}
	defer l.mu.Unlock()
	for rest := bytes.TrimSuffix(l.buf, []byte("\n")); len(rest) > 0; {
		line := rest
		if i := bytes.LastIndexByte(rest, '\n'); i >= 0 {
			line, rest = rest[i+1:], rest[:i]
		} else {
			rest = nil
		}
		if match(line) {
			return nil
		}
	}
	return nil
}

// setMax changes the file cap (normal mode). The memory backend keeps its own
// cap; a shrink takes effect on the next append.
func (l *RequestLog) setMax(max int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if max > 0 {
		l.max = max
	}
}

// capLocked is the size cap of the active backend.
func (l *RequestLog) capLocked() int64 {
	if l.mem && l.memMax > 0 {
		return l.memMax
	}
	return l.max
}

// setMode moves the log to the memory backend (on) or back to the file (off).
// On: the newest records that fit memBytes are loaded and the file is closed,
// left on disk unchanged. Off: the memory content is written atomically to the
// file, then appends go to the file again. If a step fails the log stays in
// its current mode with its records intact.
func (l *RequestLog) setMode(on bool, memBytes int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if memBytes > 0 {
		l.memMax = memBytes
	} else {
		l.memMax = 0
	}
	if on == l.mem {
		return nil
	}
	if on {
		data, err := readFile(l.path)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		memCap := l.memMax
		if memCap <= 0 {
			memCap = l.max
		}
		buf := append([]byte(nil), trimKeep(data, memCap)...)
		if l.f != nil {
			_ = l.f.Close()
			l.f = nil
		}
		l.mem = true
		l.buf = buf
		l.size = int64(len(buf))
		l.oldest = plausibleTime(firstLineTime(buf))
		return nil
	}
	keep := l.buf
	if int64(len(keep)) > l.max {
		keep = trimKeep(keep, l.max/2)
	}
	if err := l.writeAtomicLocked(keep); err != nil {
		return err
	}
	l.mem = false
	l.buf = nil
	return l.reopenLocked(int64(len(keep)), plausibleTime(firstLineTime(keep)))
}

// gzipBytes compresses b (fast level: small devices are slow, bodies are large).
func gzipBytes(b []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(b); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// gunzipBytes reverses gzipBytes.
func gunzipBytes(b []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()
	return io.ReadAll(zr)
}
