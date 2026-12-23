// Package terminal bridges a browser websocket to an interactive SSH login
// shell with a PTY. It enforces a limit on open shells, an idle timeout, and
// clamped resize requests.
//
// A shell either ends with its browser or is kept (Options.Keep): the browser
// may go away, as a phone does all the time, and the next one goes on with the
// same shell and sees its last output.
package terminal

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/goproxy/goproxy-core/internal/guard"
)

// Close codes sent to the browser, in addition to 1000 (shell exited) and
// 1009 (message too big).
const (
	CloseIdle      websocket.StatusCode = 4001
	CloseBusy      websocket.StatusCode = 4002
	CloseSSHFailed websocket.StatusCode = 4004
	CloseMoved     websocket.StatusCode = 4005 // a kept shell was opened elsewhere
	CloseGone      websocket.StatusCode = 4006 // a kept shell has ended
)

const (
	termType     = "xterm-256color"
	defCols      = 80
	defRows      = 24
	maxCols      = 500
	maxRows      = 200
	bufSize      = 32 << 10
	maxMessage   = 64 << 10
	writeTimeout = 10 * time.Second
	setupTimeout = 15 * time.Second
	// maxLag is how far a browser may fall behind the shell's output before
	// the shell has to wait. It is less than historyKeep.
	maxLag = 64 << 10
	// KeepFor is how long a kept shell goes on after the browser left it.
	KeepFor = 24 * time.Hour
)

// ErrBusy is returned when the limit of open shells is reached.
var ErrBusy = errors.New("too many open terminals")

// Hooks are called around one shell. Opened runs once it has started; Closed
// runs once, after it has ended, with its duration and a short reason. Either
// may be nil.
type Hooks struct {
	Opened func()
	Closed func(d time.Duration, reason string)
	// Changed: a browser came, or the last one went and the shell goes on.
	Changed func()
}

// Manager limits open shells, applies the idle timeout and keeps the shells
// that go on without a browser.
type Manager struct {
	slots   chan struct{}
	idle    time.Duration
	keepFor time.Duration

	mu   sync.Mutex
	kept []*Shell
}

// NewManager allows up to limit open shells at once. A browser's terminal with
// no bytes in either direction for idle is closed.
func NewManager(limit int, idle time.Duration) *Manager {
	if limit < 1 {
		limit = 1
	}
	return &Manager{slots: make(chan struct{}, limit), idle: idle, keepFor: KeepFor}
}

// Options describe a shell to start.
type Options struct {
	PC         string // machine id, for Find, List and EndAll
	Keep       bool   // goes on when the browser goes away
	Cols, Rows int
	Hooks      Hooks
}

// Info is a kept shell as a list shows it. Left is when the last browser went
// away (zero while one is there: Open).
type Info struct {
	ID            string
	Started, Left time.Time
	Open          bool
}

type endReason struct {
	code   websocket.StatusCode
	reason string
}

// Shell is one login shell on a PC. It owns its SSH connection: closing that is
// the only way to end reads and writes on a PC that stopped answering.
type Shell struct {
	id      string
	pc      string
	keep    bool
	m       *Manager
	client  *ssh.Client
	sess    *ssh.Session
	stdin   io.Writer
	hooks   Hooks
	started time.Time
	wake    chan struct{} // the watcher looks at the clock again
	done    chan struct{} // closed when the shell has ended

	mu       sync.Mutex
	cond     *sync.Cond // out, eof, view or ended changed
	out      history
	eof      *endReason // the shell's side is over; out may hold its last words
	view     *view      // the browser that looks at it, or nil
	seen     bool       // a browser has looked at it before
	left     time.Time  // when the last one went
	last     time.Time  // the last byte in either direction
	ended    bool
	released func()
}

// view is one browser at a shell. pos is the end of what was sent to it.
type view struct {
	ws     *websocket.Conn
	pos    int64
	gone   bool
	once   sync.Once
	closed chan struct{} // the browser was told why
}

// close closes the websocket. Its context must not end before: the browser
// would not get the code.
func (v *view) close(code websocket.StatusCode, reason string) {
	v.once.Do(func() {
		_ = v.ws.Close(code, reason)
		close(v.closed)
	})
}

// Start starts a shell on client and owns client from then on, except on
// ErrBusy, where it is left to the caller.
func (m *Manager) Start(client *ssh.Client, o Options) (*Shell, error) {
	select {
	case m.slots <- struct{}{}:
	default:
		return nil, ErrBusy
	}
	fail := func(err error) (*Shell, error) {
		_ = client.Close()
		<-m.slots
		return nil, fmt.Errorf("terminal: %w", err)
	}
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return fail(err)
	}
	cols, rows := o.Cols, o.Rows
	if cols <= 0 {
		cols = defCols
	}
	if rows <= 0 {
		rows = defRows
	}
	cols, rows = clampSize(cols, rows)
	// The same way out covers a PC that vanishes while the shell is set up.
	setupStop := time.AfterFunc(setupTimeout, func() { _ = client.Close() })
	sess, stdin, stdout, err := startShell(client, cols, rows)
	setupStop.Stop()
	if err != nil {
		return fail(err)
	}
	now := time.Now()
	s := &Shell{
		id: hex.EncodeToString(id[:]), pc: o.PC, keep: o.Keep, m: m, client: client, sess: sess, stdin: stdin, hooks: o.Hooks,
		started: now, left: now, last: now, wake: make(chan struct{}, 1), done: make(chan struct{}),
	}
	s.cond = sync.NewCond(&s.mu)
	if o.Hooks.Opened != nil {
		o.Hooks.Opened()
	}
	if s.keep {
		m.mu.Lock()
		m.kept = append(m.kept, s)
		m.mu.Unlock()
	}
	go s.guarded(func() { s.read(stdout) })
	go s.guarded(s.watch)
	return s, nil
}

// Find returns a kept shell of the PC, or nil.
func (m *Manager) Find(pc, id string) *Shell {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i := slices.IndexFunc(m.kept, func(s *Shell) bool { return s.pc == pc && s.id == id }); i >= 0 {
		return m.kept[i]
	}
	return nil
}

func (m *Manager) keptOf(pc string) []*Shell {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(m.kept), func(s *Shell) bool { return s.pc != pc })
}

// List returns the PC's kept shells, the oldest first.
func (m *Manager) List(pc string) []Info {
	var list []Info
	for _, s := range m.keptOf(pc) {
		s.mu.Lock()
		i := Info{ID: s.id, Started: s.started, Open: s.view != nil}
		if !i.Open {
			i.Left = s.left
		}
		s.mu.Unlock()
		list = append(list, i)
	}
	return list
}

// EndAll ends the kept shells of a PC.
func (m *Manager) EndAll(pc string) {
	for _, s := range m.keptOf(pc) {
		s.finish(websocket.StatusNormalClosure, "ended")
	}
}

// End ends the shell. code and reason go to the browser that looks at it.
func (s *Shell) End(code websocket.StatusCode, reason string) { s.finish(code, reason) }

// Bind ties the shell to a login: release runs when it ends or is tied to
// another one.
func (s *Shell) Bind(release func()) {
	s.mu.Lock()
	old := s.released
	s.released = release
	if s.ended {
		s.released = nil
	}
	ended := s.ended
	s.mu.Unlock()
	if old != nil {
		old()
	}
	if ended && release != nil {
		release()
	}
}

// Attach shows the shell to a browser until one of them ends, and closes ws. A
// browser that is there already is sent away. cols and rows are the new
// browser's size (0: as it is). A kept shell sends {"type":"terminal","id",
// "replay"} first; with replay, the next frame is what the screen showed so
// far, and the browser must not answer the questions in it to the shell.
func (s *Shell) Attach(ctx context.Context, ws *websocket.Conn, cols, rows int) {
	ws.SetReadLimit(maxMessage)
	v := &view{ws: ws, closed: make(chan struct{})}
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		_ = ws.Close(CloseGone, "the terminal has ended")
		return
	}
	if old := s.view; old != nil {
		old.gone = true
		go old.close(CloseMoved, "opened on another device")
	}
	s.view, s.last = v, time.Now()
	var replay []byte
	again := s.seen
	if again {
		replay, v.pos = s.out.replay(), s.out.end()
	}
	s.seen = true
	redraw := again && s.out.altScreen()
	s.changed()
	s.mu.Unlock()
	if s.hooks.Changed != nil {
		s.hooks.Changed()
	}
	if cols > 0 && rows > 0 {
		cols, rows = clampSize(cols, rows)
		if redraw {
			// A full-screen program draws itself again only when the size
			// changes.
			_ = s.sess.WindowChange(rows, max(1, cols-1))
		}
		// A failed resize is harmless; the shell keeps running.
		_ = s.sess.WindowChange(rows, cols)
	}

	// The websocket drops the connection (without a close frame) when the
	// context of a Read ends, so the pumps run on their own context and ctx is
	// only watched, which closes politely first.
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	var out, in sync.WaitGroup
	out.Go(func() { s.guarded(func() { s.pumpOut(runCtx, v, again, replay) }) })
	in.Go(func() { s.guarded(func() { s.pumpIn(runCtx, v) }) })
	stop := context.AfterFunc(ctx, func() {
		if s.keep {
			s.leave(v, websocket.StatusGoingAway, "session ended")
			return
		}
		s.finish(websocket.StatusGoingAway, "session ended")
	})
	defer stop()
	out.Wait()
	<-v.closed
	cancel()
	if s.keep {
		return // pumpIn can hang in a write to a PC that does not answer; it ends with the shell
	}
	<-s.done
	in.Wait()
}

// changed tells the pumps and the watcher. s.mu is held.
func (s *Shell) changed() {
	s.cond.Broadcast()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// leave takes a browser away. A shell that is not kept ends with it, and so
// does one that is over already.
func (s *Shell) leave(v *view, code websocket.StatusCode, reason string) {
	s.mu.Lock()
	v.gone = true
	if s.view == v {
		s.view, s.left = nil, time.Now()
	}
	over := s.eof
	alone := s.view == nil
	s.changed()
	s.mu.Unlock()
	defer v.close(code, reason)
	switch {
	case !alone:
	case over != nil:
		s.finish(over.code, over.reason)
	case !s.keep:
		s.finish(websocket.StatusNormalClosure, "client closed")
	case s.hooks.Changed != nil:
		s.hooks.Changed()
	}
}

// finish ends the shell, once.
func (s *Shell) finish(code websocket.StatusCode, reason string) {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	v, release := s.view, s.released
	s.view, s.released = nil, nil
	s.changed()
	s.mu.Unlock()

	// Closing the SSH side unblocks its reader and writer, closing the
	// websocket unblocks the browser's.
	_ = s.client.Close() // first: a vanished PC never answers a session close
	_ = s.sess.Close()
	s.m.mu.Lock()
	s.m.kept = slices.DeleteFunc(s.m.kept, func(x *Shell) bool { return x == s })
	s.m.mu.Unlock()
	<-s.m.slots
	if release != nil {
		release()
	}
	if v != nil {
		v.close(code, reason)
	}
	if s.hooks.Closed != nil {
		s.hooks.Closed(time.Since(s.started), reason)
	}
	close(s.done)
}

// watch closes a page nobody uses, and ends a kept shell nobody comes back to.
func (s *Shell) watch() {
	t := time.NewTimer(0)
	defer t.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-s.wake:
		case <-t.C:
		}
		s.mu.Lock()
		v, end := s.view, s.last.Add(s.m.idle)
		if v == nil {
			end = s.left.Add(s.m.keepFor)
		}
		s.mu.Unlock()
		wait := time.Until(end)
		switch {
		case wait > 0:
			t.Reset(wait)
		case v == nil && s.keep:
			s.finish(websocket.StatusNormalClosure, "kept long enough")
		case v == nil:
			// Started, and its browser is about to come.
			t.Reset(time.Second)
		case s.keep:
			s.leave(v, CloseIdle, "idle timeout")
		default:
			s.finish(CloseIdle, "idle timeout")
		}
	}
}

// read collects the shell's output. A browser that is far behind holds it back.
func (s *Shell) read(stdout io.Reader) {
	buf := make([]byte, bufSize)
	for {
		n, err := stdout.Read(buf)
		alone, over := s.took(buf[:n], err)
		if over != nil {
			if alone { // else pumpOut sends the last words first
				s.finish(over.code, over.reason)
			}
			return
		}
	}
}

// took keeps output that was read, and why reading ended. alone tells that no
// browser is there.
func (s *Shell) took(data []byte, err error) (alone bool, over *endReason) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(data) > 0 {
		for !s.ended && s.view != nil && s.out.end()-s.view.pos >= maxLag {
			s.cond.Wait()
		}
		s.out.add(data)
		s.last = time.Now()
	}
	if err != nil {
		over = &endReason{websocket.StatusInternalError, "ssh error"}
		if errors.Is(err, io.EOF) {
			over = &endReason{websocket.StatusNormalClosure, "shell exited"}
		}
		s.eof = over
	}
	s.cond.Broadcast()
	return s.view == nil, over
}

// next waits for output that v has not got yet. more is false when v is done
// with this shell; no data means that the shell ended, for the reason over.
func (s *Shell) next(v *view) (data []byte, over *endReason, more bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for !v.gone && !s.ended && s.eof == nil && v.pos == s.out.end() {
		s.cond.Wait()
	}
	if v.gone || s.ended {
		return nil, nil, false
	}
	data, v.pos = s.out.from(v.pos, bufSize)
	s.cond.Broadcast()
	return data, s.eof, true
}

// guarded runs one of the shell's goroutines. A panic ends this shell only.
func (s *Shell) guarded(fn func()) {
	if !guard.Do("terminal", fn) {
		s.finish(websocket.StatusInternalError, "internal error")
	}
}

// pumpOut sends the shell's output to a browser as binary frames.
func (s *Shell) pumpOut(ctx context.Context, v *view, again bool, replay []byte) {
	write := func(typ websocket.MessageType, data []byte) bool {
		wctx, cancel := context.WithTimeout(ctx, writeTimeout)
		defer cancel()
		if v.ws.Write(wctx, typ, data) != nil {
			s.leave(v, websocket.StatusNormalClosure, "client closed")
			return false
		}
		return true
	}
	if s.keep {
		first, _ := json.Marshal(map[string]any{"type": "terminal", "id": s.id, "replay": again})
		if !write(websocket.MessageText, first) || again && !write(websocket.MessageBinary, replay) {
			return
		}
	}
	for {
		data, over, more := s.next(v)
		if !more {
			return
		}
		if len(data) == 0 {
			s.finish(over.code, over.reason)
			return
		}
		if !write(websocket.MessageBinary, data) {
			return
		}
	}
}

// pumpIn copies browser messages to the shell: binary frames are input, text
// frames are JSON control messages, and anything else is ignored.
func (s *Shell) pumpIn(ctx context.Context, v *view) {
	for {
		typ, data, err := v.ws.Read(ctx)
		if err != nil {
			if !s.keep && websocket.CloseStatus(err) == websocket.StatusMessageTooBig {
				s.finish(websocket.StatusMessageTooBig, "message too big")
			}
			s.leave(v, websocket.StatusNormalClosure, "client closed")
			return
		}
		switch typ {
		case websocket.MessageBinary:
			s.mu.Lock()
			s.last = time.Now()
			gone := v.gone
			s.mu.Unlock()
			if gone {
				return // the shell is somebody else's now
			}
			if _, err := s.stdin.Write(data); err != nil {
				s.finish(websocket.StatusInternalError, "ssh error")
				return
			}
		case websocket.MessageText:
			if cols, rows, ok := parseResize(data); ok {
				_ = s.sess.WindowChange(rows, cols)
			} else if s.keep && isEnd(data) {
				s.finish(websocket.StatusNormalClosure, "ended")
				return
			}
		}
	}
}

func startShell(client *ssh.Client, cols, rows int) (*ssh.Session, io.WriteCloser, io.Reader, error) {
	sess, err := client.NewSession()
	if err != nil {
		return nil, nil, nil, err
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		_ = sess.Close()
		return nil, nil, nil, err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		return nil, nil, nil, err
	}
	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}
	if err := sess.RequestPty(termType, rows, cols, modes); err != nil {
		_ = sess.Close()
		return nil, nil, nil, err
	}
	if err := sess.Shell(); err != nil {
		_ = sess.Close()
		return nil, nil, nil, err
	}
	return sess, stdin, stdout, nil
}

type control struct {
	Type string `json:"type"`
	Cols *int   `json:"cols"`
	Rows *int   `json:"rows"`
}

// isEnd reports a {"type":"end"}: the owner ends the shell.
func isEnd(data []byte) bool {
	var c control
	return json.Unmarshal(data, &c) == nil && c.Type == "end"
}

// parseResize accepts {"type":"resize","cols":N,"rows":N} with both sizes
// present. Sizes are clamped to the allowed range. Anything else is ignored.
func parseResize(data []byte) (cols, rows int, ok bool) {
	var c control
	if err := json.Unmarshal(data, &c); err != nil {
		return 0, 0, false
	}
	if c.Type != "resize" || c.Cols == nil || c.Rows == nil {
		return 0, 0, false
	}
	cols, rows = clampSize(*c.Cols, *c.Rows)
	return cols, rows, true
}

// clampSize limits a size to 1..maxCols by 1..maxRows.
func clampSize(cols, rows int) (int, int) {
	return clamp(cols, 1, maxCols), clamp(rows, 1, maxRows)
}

func clamp(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
