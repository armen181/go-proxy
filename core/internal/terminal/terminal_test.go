//go:build !windows

package terminal

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
	"golang.org/x/crypto/ssh"
)

const waitLimit = 10 * time.Second

type closeInfo struct {
	d      time.Duration
	reason string
}

// harness serves one terminal per websocket connection over a shared SSH
// client connected to an in-process sshtest server.
type harness struct {
	t      *testing.T
	srv    *sshtest.Server
	url    string
	opened chan struct{}
	closed chan closeInfo
	served chan error
}

func newHarness(t *testing.T, m *Manager) *harness {
	t.Helper()
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	client, err := ssh.Dial("tcp", s.Addr, &ssh.ClientConfig{
		User:            "alice",
		Auth:            []ssh.AuthMethod{ssh.Password("pw")},
		HostKeyCallback: ssh.FixedHostKey(s.HostKey),
		Timeout:         waitLimit,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	h := &harness{
		t:      t,
		srv:    s,
		opened: make(chan struct{}, 16),
		closed: make(chan closeInfo, 16),
		served: make(chan error, 16),
	}
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			h.served <- err
			return
		}
		hooks := Hooks{
			Opened: func() { h.opened <- struct{}{} },
			Closed: func(d time.Duration, reason string) { h.closed <- closeInfo{d, reason} },
		}
		h.served <- serve(r.Context(), m, ws, client, hooks)
	}))
	t.Cleanup(httpSrv.Close)
	h.url = "ws" + strings.TrimPrefix(httpSrv.URL, "http")
	return h
}

// serve runs a shell that ends with its browser.
func serve(ctx context.Context, m *Manager, ws *websocket.Conn, client *ssh.Client, h Hooks) error {
	s, err := m.Start(client, Options{Cols: 80, Rows: 24, Hooks: h})
	if err != nil {
		_ = ws.Close(CloseBusy, err.Error())
		return err
	}
	s.Attach(ctx, ws, 0, 0)
	return nil
}

func (h *harness) dial() *websocket.Conn {
	h.t.Helper()
	c, _, err := websocket.Dial(h.t.Context(), h.url, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = c.CloseNow() })
	return c
}

func (h *harness) waitOpened() {
	h.t.Helper()
	select {
	case <-h.opened:
	case <-time.After(waitLimit):
		h.t.Fatal("terminal did not open")
	}
}

// waitServed returns the result of the next Serve call to finish.
func (h *harness) waitServed() error {
	h.t.Helper()
	select {
	case err := <-h.served:
		return err
	case <-time.After(waitLimit):
		h.t.Fatal("Serve did not return")
	}
	return nil
}

// waitClosed returns the single Closed hook call that must precede Serve's
// return.
func (h *harness) waitClosed() closeInfo {
	h.t.Helper()
	if n := len(h.closed); n != 1 {
		h.t.Fatalf("Closed hook called %d times, want 1", n)
	}
	return <-h.closed
}

func send(t *testing.T, c *websocket.Conn, typ websocket.MessageType, data string) {
	t.Helper()
	if err := c.Write(t.Context(), typ, []byte(data)); err != nil {
		t.Fatal(err)
	}
}

func readUntil(t *testing.T, c *websocket.Conn, want string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
	defer cancel()
	var got strings.Builder
	for !strings.Contains(got.String(), want) {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %q, got %q: %v", want, got.String(), err)
		}
		got.Write(data)
	}
	return got.String()
}

// expectClose reads until the server closes the websocket and returns the
// close code.
func expectClose(t *testing.T, c *websocket.Conn) websocket.StatusCode {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
	defer cancel()
	for {
		if _, _, err := c.Read(ctx); err != nil {
			return websocket.CloseStatus(err)
		}
	}
}

func expectWindow(t *testing.T, h *harness, cols, rows uint32) {
	t.Helper()
	select {
	case w := <-h.srv.WindowChanges():
		if w.Cols != cols || w.Rows != rows {
			t.Fatalf("window-change = %dx%d, want %dx%d", w.Cols, w.Rows, cols, rows)
		}
	case <-time.After(waitLimit):
		t.Fatal("no window-change request reached the SSH server")
	}
}

func TestTerminalEchoAndExit(t *testing.T) {
	h := newHarness(t, NewManager(4, time.Minute))
	c := h.dial()
	h.waitOpened()

	send(t, c, websocket.MessageBinary, "echo hi-term\n")
	readUntil(t, c, "hi-term")
	send(t, c, websocket.MessageBinary, "exit\n")

	if got := expectClose(t, c); got != websocket.StatusNormalClosure {
		t.Fatalf("close code = %d, want 1000", got)
	}
	if err := h.waitServed(); err != nil {
		t.Fatalf("Serve = %v, want nil", err)
	}
	if ci := h.waitClosed(); ci.reason != "shell exited" {
		t.Fatalf("closed reason = %q, want %q", ci.reason, "shell exited")
	}
}

func TestTerminalResizeClamped(t *testing.T) {
	h := newHarness(t, NewManager(4, time.Minute))
	c := h.dial()
	h.waitOpened()

	send(t, c, websocket.MessageText, `{"type":"resize","cols":99999,"rows":5}`)
	send(t, c, websocket.MessageText, `{"type":"resize","cols":0,"rows":-3}`)
	send(t, c, websocket.MessageText, `not json`)
	send(t, c, websocket.MessageText, `{"type":"resize","cols":"wide"}`)
	send(t, c, websocket.MessageText, `{"type":"resize","rows":1e300,"cols":1}`)
	send(t, c, websocket.MessageBinary, "echo hi-term\n")
	readUntil(t, c, "hi-term")

	expectWindow(t, h, 500, 5)
	expectWindow(t, h, 1, 1)

	send(t, c, websocket.MessageBinary, "exit\n")
	if got := expectClose(t, c); got != websocket.StatusNormalClosure {
		t.Fatalf("close code = %d, want 1000", got)
	}
	if err := h.waitServed(); err != nil {
		t.Fatal(err)
	}
}

func TestTerminalOversizedMessageEndsSession(t *testing.T) {
	h := newHarness(t, NewManager(4, time.Minute))
	c := h.dial()
	h.waitOpened()

	// Writes may fail once the server has closed; the close code is what counts.
	_ = c.Write(t.Context(), websocket.MessageBinary, []byte(strings.Repeat("a", 256<<10)))
	if got := expectClose(t, c); got != websocket.StatusMessageTooBig {
		t.Fatalf("close code = %d, want 1009", got)
	}
	if err := h.waitServed(); err != nil {
		t.Fatal(err)
	}
	h.waitClosed()
}

func TestTerminalBusyFifth(t *testing.T) {
	h := newHarness(t, NewManager(4, time.Minute))
	var open []*websocket.Conn
	for i := range 4 {
		c := h.dial()
		h.waitOpened()
		send(t, c, websocket.MessageBinary, "echo ready-"+strconv.Itoa(i)+"\n")
		readUntil(t, c, "ready-"+strconv.Itoa(i))
		open = append(open, c)
	}

	c5 := h.dial()
	if got := expectClose(t, c5); got != 4002 {
		t.Fatalf("fifth terminal close code = %d, want 4002", got)
	}
	if err := h.waitServed(); !errors.Is(err, ErrBusy) {
		t.Fatalf("fifth Serve = %v, want ErrBusy", err)
	}

	for i, c := range open {
		marker := "still-" + strconv.Itoa(i)
		send(t, c, websocket.MessageBinary, "echo "+marker+"\n")
		readUntil(t, c, marker)
	}
	for _, c := range open {
		send(t, c, websocket.MessageBinary, "exit\n")
		if got := expectClose(t, c); got != websocket.StatusNormalClosure {
			t.Fatalf("close code = %d, want 1000", got)
		}
		if err := h.waitServed(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTerminalIdleTimeout(t *testing.T) {
	h := newHarness(t, NewManager(4, 200*time.Millisecond))
	c := h.dial()
	h.waitOpened()

	if got := expectClose(t, c); got != 4001 {
		t.Fatalf("close code = %d, want 4001", got)
	}
	if err := h.waitServed(); err != nil {
		t.Fatal(err)
	}
	if ci := h.waitClosed(); ci.reason != "idle timeout" {
		t.Fatalf("closed reason = %q, want %q", ci.reason, "idle timeout")
	}
}

func TestTerminalClientCloseEndsSession(t *testing.T) {
	h := newHarness(t, NewManager(4, time.Minute))
	c := h.dial()
	h.waitOpened()
	send(t, c, websocket.MessageBinary, "echo alive\n")
	readUntil(t, c, "alive")

	// Abrupt close: the browser tab goes away without a close handshake.
	_ = c.CloseNow()

	if err := h.waitServed(); err != nil {
		t.Fatalf("Serve = %v, want nil", err)
	}
	h.waitClosed()
	select {
	case <-h.srv.SessionEnded():
	case <-time.After(waitLimit):
		t.Fatal("SSH session channel was not closed")
	}
}
