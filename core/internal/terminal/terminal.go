// Package terminal bridges a browser websocket to an interactive SSH login
// shell with a PTY. It enforces a limit on concurrent terminals, an idle
// timeout, and clamped resize requests.
package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
)

// Close codes sent to the browser, in addition to 1000 (shell exited) and
// 1009 (message too big).
const (
	CloseIdle      websocket.StatusCode = 4001
	CloseBusy      websocket.StatusCode = 4002
	CloseSSHFailed websocket.StatusCode = 4004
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
)

// ErrBusy is returned by Serve when the concurrent-terminal limit is reached.
var ErrBusy = errors.New("too many open terminals")

// Hooks are called around one terminal. Opened runs once the shell has
// started; Closed runs once, after the bridge has stopped, with the session
// duration and a short reason. Either may be nil.
type Hooks struct {
	Opened func()
	Closed func(d time.Duration, reason string)
}

// Manager limits concurrent terminals and applies the idle timeout.
type Manager struct {
	slots chan struct{}
	idle  time.Duration
}

// NewManager allows up to limit open terminals at once. A terminal with no
// bytes in either direction for idle is closed.
func NewManager(limit int, idle time.Duration) *Manager {
	if limit < 1 {
		limit = 1
	}
	return &Manager{slots: make(chan struct{}, limit), idle: idle}
}

type endReason struct {
	code   websocket.StatusCode
	reason string
}

// Serve runs one terminal: the websocket on one side, a PTY shell on client on
// the other. It owns both: it closes ws and client before returning (except
// on ErrBusy, where client is left to the caller). It returns ErrBusy when the limit
// is reached (ws closes with 4002), and a wrapped error when the SSH session
// cannot start (ws closes with 4004). Otherwise it returns nil once either side
// ends.
func (m *Manager) Serve(ctx context.Context, ws *websocket.Conn, client *ssh.Client, cols, rows int, h Hooks) error {
	select {
	case m.slots <- struct{}{}:
	default:
		_ = ws.Close(CloseBusy, ErrBusy.Error())
		return ErrBusy
	}
	defer func() { <-m.slots }()

	ws.SetReadLimit(maxMessage)
	if cols <= 0 {
		cols = defCols
	}
	if rows <= 0 {
		rows = defRows
	}
	cols, rows = clampSize(cols, rows)

	// Serve owns the SSH connection from here: closing it is the only way to
	// end reads and writes on a PC that stopped answering. The same limit
	// covers a PC that vanishes while the shell is being set up.
	setupStop := time.AfterFunc(setupTimeout, func() { _ = client.Close() })
	sess, stdin, stdout, err := startShell(client, cols, rows)
	setupStop.Stop()
	if err != nil {
		_ = client.Close()
		_ = ws.Close(CloseSSHFailed, "ssh failed")
		return fmt.Errorf("terminal: %w", err)
	}

	started := time.Now()
	if h.Opened != nil {
		h.Opened()
	}

	// The websocket drops the connection (without a close frame) when the
	// context of a Read ends, so the pumps run on their own context and ctx is
	// only watched below, which closes politely first.
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()

	activity := make(chan struct{}, 1)
	touch := func() {
		select {
		case activity <- struct{}{}:
		default:
		}
	}
	ended := make(chan endReason, 1)
	finish := func(code websocket.StatusCode, reason string) {
		select {
		case ended <- endReason{code, reason}:
		default:
		}
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		pumpIn(runCtx, ws, sess, stdin, touch, finish)
	}()
	go func() {
		defer wg.Done()
		pumpOut(runCtx, ws, stdout, touch, finish)
	}()

	timer := time.NewTimer(m.idle)
	defer timer.Stop()
	var end endReason
loop:
	for {
		select {
		case end = <-ended:
			break loop
		case <-activity:
			timer.Reset(m.idle)
		case <-timer.C:
			end = endReason{CloseIdle, "idle timeout"}
			break loop
		case <-ctx.Done():
			end = endReason{websocket.StatusGoingAway, "session ended"}
			break loop
		}
	}

	// Closing the session unblocks the SSH side; closing the websocket
	// unblocks its reader. Cancelling then unblocks any pending write.
	_ = client.Close() // first: a vanished PC never answers a session close
	_ = sess.Close()
	_ = ws.Close(end.code, end.reason)
	cancel()
	wg.Wait()

	if h.Closed != nil {
		h.Closed(time.Since(started), end.reason)
	}
	return nil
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

// pumpIn copies browser messages to the shell: binary frames are input, text
// frames are JSON control messages, and anything else is ignored.
func pumpIn(ctx context.Context, ws *websocket.Conn, sess *ssh.Session, stdin io.Writer, touch func(), finish func(websocket.StatusCode, string)) {
	for {
		typ, data, err := ws.Read(ctx)
		if err != nil {
			if websocket.CloseStatus(err) == websocket.StatusMessageTooBig {
				finish(websocket.StatusMessageTooBig, "message too big")
			} else {
				finish(websocket.StatusNormalClosure, "client closed")
			}
			return
		}
		switch typ {
		case websocket.MessageBinary:
			touch()
			if _, err := stdin.Write(data); err != nil {
				finish(websocket.StatusInternalError, "ssh error")
				return
			}
		case websocket.MessageText:
			if cols, rows, ok := parseResize(data); ok {
				// A failed resize is harmless; the shell keeps running.
				_ = sess.WindowChange(rows, cols)
			}
		}
	}
}

// pumpOut copies shell output to the browser as binary frames.
func pumpOut(ctx context.Context, ws *websocket.Conn, stdout io.Reader, touch func(), finish func(websocket.StatusCode, string)) {
	buf := make([]byte, bufSize)
	for {
		n, err := stdout.Read(buf)
		if n > 0 {
			touch()
			wctx, cancel := context.WithTimeout(ctx, writeTimeout)
			werr := ws.Write(wctx, websocket.MessageBinary, buf[:n])
			cancel()
			if werr != nil {
				finish(websocket.StatusNormalClosure, "client closed")
				return
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				finish(websocket.StatusNormalClosure, "shell exited")
			} else {
				finish(websocket.StatusInternalError, "ssh error")
			}
			return
		}
	}
}

type control struct {
	Type string `json:"type"`
	Cols *int   `json:"cols"`
	Rows *int   `json:"rows"`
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
