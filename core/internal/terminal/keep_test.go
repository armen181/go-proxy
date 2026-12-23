//go:build !windows

package terminal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
)

// keepHarness serves kept terminals: "/" starts one, "/?terminal=<id>" goes on
// with it.
type keepHarness struct {
	t      *testing.T
	m      *Manager
	srv    *sshtest.Server
	url    string
	closed chan string
}

func newKeepHarness(t *testing.T, m *Manager) *keepHarness {
	t.Helper()
	h := &keepHarness{t: t, m: m, srv: sshtest.Start(t, sshtest.Options{Password: "pw"}), closed: make(chan string, 16)}
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		if id := r.URL.Query().Get("terminal"); id != "" {
			s := m.Find("pc", id)
			if s == nil {
				_ = ws.Close(CloseGone, "ended")
				return
			}
			s.Attach(r.Context(), ws, 90, 30)
			return
		}
		client, err := ssh.Dial("tcp", h.srv.Addr, &ssh.ClientConfig{User: "alice", Auth: []ssh.AuthMethod{ssh.Password("pw")},
			HostKeyCallback: ssh.FixedHostKey(h.srv.HostKey), Timeout: waitLimit})
		if err != nil {
			t.Error(err)
			return
		}
		s, err := m.Start(client, Options{PC: "pc", Keep: true, Cols: 80, Rows: 24,
			Hooks: Hooks{Closed: func(_ time.Duration, reason string) { h.closed <- reason }}})
		if err != nil {
			_ = client.Close()
			_ = ws.Close(CloseBusy, err.Error())
			return
		}
		s.Attach(r.Context(), ws, 0, 0)
	}))
	t.Cleanup(web.Close)
	t.Cleanup(func() { m.EndAll("pc") })
	h.url = "ws" + strings.TrimPrefix(web.URL, "http")
	return h
}

type hello struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Replay bool   `json:"replay"`
}

// open starts a terminal (id "") or goes on with one, and returns the first
// message.
func (h *keepHarness) open(id string) (*websocket.Conn, hello) {
	h.t.Helper()
	url := h.url
	if id != "" {
		url += "?terminal=" + id
	}
	c, _, err := websocket.Dial(h.t.Context(), url, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	c.SetReadLimit(8 << 20)
	h.t.Cleanup(func() { _ = c.CloseNow() })
	ctx, cancel := context.WithTimeout(h.t.Context(), waitLimit)
	defer cancel()
	typ, data, err := c.Read(ctx)
	var first hello
	if err != nil || typ != websocket.MessageText || json.Unmarshal(data, &first) != nil || first.Type != "terminal" {
		h.t.Fatalf("first message %v %q, %v", typ, data, err)
	}
	return c, first
}

// leftAlone waits until nobody looks at the PC's terminals.
func (h *keepHarness) leftAlone() Info {
	h.t.Helper()
	for end := time.Now().Add(waitLimit); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if l := h.m.List("pc"); len(l) == 1 && !l[0].Open {
			return l[0]
		}
	}
	h.t.Fatalf("terminals: %+v", h.m.List("pc"))
	return Info{}
}

func (h *keepHarness) endedWith(reason string) {
	h.t.Helper()
	select {
	case got := <-h.closed:
		if got != reason {
			h.t.Errorf("ended with %q, want %q", got, reason)
		}
	case <-time.After(waitLimit):
		h.t.Fatal("the shell goes on")
	}
	if l := h.m.List("pc"); len(l) != 0 {
		h.t.Errorf("still listed: %+v", l)
	}
	if n := len(h.m.slots); n != 0 {
		h.t.Errorf("%d slots taken", n)
	}
}

// The browser goes away without a word, the shell goes on, and the next
// browser sees what was on the screen and what came meanwhile.
func TestKeptTerminalGoesOn(t *testing.T) {
	h := newKeepHarness(t, NewManager(4, time.Minute))
	c, first := h.open("")
	if first.ID == "" || first.Replay {
		t.Errorf("a new terminal: %+v", first)
	}
	send(t, c, websocket.MessageBinary, "V=kept; echo before\n")
	readUntil(t, c, "before")
	_ = c.CloseNow()
	if i := h.leftAlone(); i.ID != first.ID || i.Left.IsZero() || i.Started.After(i.Left) {
		t.Errorf("listed as %+v", i)
	}

	c2, again := h.open(first.ID)
	if again.ID != first.ID || !again.Replay {
		t.Errorf("the second time: %+v", again)
	}
	send(t, c2, websocket.MessageBinary, "echo $V-on\n")
	readUntil(t, c2, "kept-on")
	if l := h.m.List("pc"); len(l) != 1 || !l[0].Open || !l[0].Left.IsZero() {
		t.Errorf("listed as %+v", l)
	}
	_ = c2.CloseNow()
	h.leftAlone()

	c3, _ := h.open(first.ID)
	if screen := readUntil(t, c3, "kept-on"); !strings.Contains(screen, "before") {
		t.Errorf("the screen: %q", screen)
	}
	expectWindow(t, h.harness(), 90, 30)
	send(t, c3, websocket.MessageBinary, "exit\n")
	if got := expectClose(t, c3); got != websocket.StatusNormalClosure {
		t.Errorf("close code %d", got)
	}
	h.endedWith("shell exited")
	gone, _, err := websocket.Dial(t.Context(), h.url+"?terminal="+first.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := expectClose(t, gone); got != CloseGone {
		t.Errorf("an ended terminal: %d", got)
	}
}

func (h *keepHarness) harness() *harness { return &harness{t: h.t, srv: h.srv} }

// An editor draws its screen again only when the size changes.
func TestFullScreenProgramIsDrawnAgain(t *testing.T) {
	h := newKeepHarness(t, NewManager(4, time.Minute))
	c, first := h.open("")
	send(t, c, websocket.MessageBinary, "printf '\\033[?1049h'; echo edit''or\n")
	readUntil(t, c, "editor")
	_ = c.CloseNow()
	h.leftAlone()
	h.open(first.ID)
	expectWindow(t, h.harness(), 89, 30)
	expectWindow(t, h.harness(), 90, 30)
}

// Output that comes while nobody looks is there later; the last line comes
// before the close, too.
func TestKeptTerminalCollectsOutput(t *testing.T) {
	h := newKeepHarness(t, NewManager(4, time.Minute))
	c, first := h.open("")
	send(t, c, websocket.MessageBinary, "while [ ! -e go ]; do sleep 0.02; done; i=0; while [ $i -lt 20000 ]; do echo line-$i-end; i=$((i+1)); done; echo all-done; read x; echo got-$x; exit\n")
	_ = c.CloseNow()
	h.leftAlone()
	if err := os.WriteFile(filepath.Join(h.srv.Home, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	c2, _ := h.open(first.ID)
	readUntil(t, c2, "all-done")
	send(t, c2, websocket.MessageBinary, "42\n")
	readUntil(t, c2, "got-42")
	if got := expectClose(t, c2); got != websocket.StatusNormalClosure {
		t.Errorf("close code %d", got)
	}
	h.endedWith("shell exited")
}

// The terminal is opened on a second device: the first one is told so, and
// the shell goes on in the second.
func TestKeptTerminalMovesToAnotherDevice(t *testing.T) {
	h := newKeepHarness(t, NewManager(4, time.Minute))
	c, first := h.open("")
	send(t, c, websocket.MessageBinary, "V=1; echo ready\n")
	readUntil(t, c, "ready")
	c2, _ := h.open(first.ID)
	if got := expectClose(t, c); got != CloseMoved {
		t.Errorf("the first device: %d, want %d", got, CloseMoved)
	}
	send(t, c2, websocket.MessageBinary, "echo v$V\n")
	readUntil(t, c2, "v1")
	if l := h.m.List("pc"); len(l) != 1 || !l[0].Open {
		t.Errorf("%+v", l)
	}
}

func TestKeptTerminalEnds(t *testing.T) {
	t.Run("the owner ends it", func(t *testing.T) {
		h := newKeepHarness(t, NewManager(4, time.Minute))
		c, _ := h.open("")
		send(t, c, websocket.MessageText, `{"type":"end"}`)
		if got := expectClose(t, c); got != websocket.StatusNormalClosure {
			t.Errorf("close code %d", got)
		}
		h.endedWith("ended")
	})
	t.Run("the PC is removed", func(t *testing.T) {
		h := newKeepHarness(t, NewManager(4, time.Minute))
		c, _ := h.open("")
		_ = c.CloseNow()
		h.leftAlone()
		h.m.EndAll("another PC")
		if len(h.m.List("pc")) != 1 {
			t.Error("the terminal of another PC was ended")
		}
		h.m.EndAll("pc")
		h.endedWith("ended")
	})
	t.Run("nobody comes back", func(t *testing.T) {
		m := NewManager(4, time.Minute)
		m.keepFor = 300 * time.Millisecond
		h := newKeepHarness(t, m)
		c, first := h.open("")
		_ = c.CloseNow()
		h.leftAlone()
		c2, _ := h.open(first.ID) // back in time: the clock starts again
		time.Sleep(500 * time.Millisecond)
		if len(h.m.List("pc")) != 1 {
			t.Fatal("ended although somebody is there")
		}
		_ = c2.CloseNow()
		began := h.leftAlone().Left
		h.endedWith("kept long enough")
		if kept := time.Since(began); kept < m.keepFor {
			t.Errorf("ended %s after the browser left", kept)
		}
	})
	t.Run("the login ends", func(t *testing.T) {
		h := newKeepHarness(t, NewManager(4, time.Minute))
		c, first := h.open("")
		s := h.m.Find("pc", first.ID)
		released := 0
		s.Bind(func() { released++ })
		s.Bind(func() { released += 10 })
		if released != 1 {
			t.Errorf("the first login is not released: %d", released)
		}
		s.End(websocket.StatusGoingAway, "session ended")
		if got := expectClose(t, c); got != websocket.StatusGoingAway {
			t.Errorf("close code %d", got)
		}
		h.endedWith("session ended")
		if released != 11 {
			t.Errorf("the second login is not released: %d", released)
		}
	})
}

// Half an hour without a key or a byte: the page closes, because anybody could
// sit down there. The shell goes on.
func TestKeptTerminalClosesAnIdlePage(t *testing.T) {
	h := newKeepHarness(t, NewManager(4, 200*time.Millisecond))
	c, first := h.open("")
	if got := expectClose(t, c); got != CloseIdle {
		t.Errorf("close code %d", got)
	}
	if i := h.leftAlone(); i.ID != first.ID {
		t.Errorf("%+v", i)
	}
}

func TestKeptTerminalsCountForTheLimit(t *testing.T) {
	h := newKeepHarness(t, NewManager(2, time.Minute))
	for range 2 {
		c, _ := h.open("")
		_ = c.CloseNow()
	}
	c, _, err := websocket.Dial(t.Context(), h.url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := expectClose(t, c); got != CloseBusy {
		t.Errorf("the third: %d", got)
	}
}

// Another PC's id does not lead to a terminal.
func TestFindChecksThePC(t *testing.T) {
	h := newKeepHarness(t, NewManager(2, time.Minute))
	_, first := h.open("")
	if h.m.Find("other", first.ID) != nil || h.m.Find("pc", "") != nil || h.m.Find("pc", first.ID) == nil {
		t.Error("Find")
	}
}

// A browser that does not read holds the shell back instead of filling the
// memory, and loses nothing, not even the last words of a shell that has ended.
func TestSlowBrowserGetsEverything(t *testing.T) {
	h := newKeepHarness(t, NewManager(1, time.Minute))
	c, _ := h.open("")
	const lines = 2000000 // more than the system keeps between the two
	send(t, c, websocket.MessageBinary, fmt.Sprintf("seq 0 %d; echo fin''ished; exit\n", lines-1))
	time.Sleep(700 * time.Millisecond)
	var got bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for !bytes.Contains(got.Bytes(), []byte("finished")) {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got.Write(data)
	}
	if code := expectClose(t, c); code != websocket.StatusNormalClosure {
		t.Errorf("close code %d", code)
	}
	next := 0
	for _, l := range strings.Split(strings.ReplaceAll(got.String(), "\r", ""), "\n") {
		if l == strconv.Itoa(next) {
			next++
		}
	}
	if next != lines {
		t.Errorf("%d of %d lines in order", next, lines)
	}
}

func TestHistory(t *testing.T) {
	var h history
	h.add([]byte("\x1b[?1049h\x1b[?25l\x1b[?1000;1006h\x1b[?2026h first\n"))
	if !h.altScreen() {
		t.Error("the alternate screen is on")
	}
	line := strings.Repeat("я", 50) + "\n"
	for h.base == 0 {
		h.add([]byte(line))
	}
	h.add([]byte("\x1b[?1006l"))
	if n := len(h.buf); n < historyKeep-len(line) || n > 2*historyKeep+len(line) {
		t.Errorf("%d bytes kept", n)
	}
	r := string(h.replay())
	const modes = "\x1b[?25l\x1b[?1000h\x1b[?1006h\x1b[?1049h"
	if !strings.HasPrefix(r, modes+line) {
		t.Errorf("starts with %q", r[:80])
	}
	if !strings.HasSuffix(r, line+"\x1b[?1006l") || strings.Contains(r, "2026") {
		t.Errorf("ends with %q", r[len(r)-40:])
	}
	if !h.altScreen() {
		t.Error("the alternate screen is still on")
	}
	h.add([]byte("\x1b[?1049l"))
	if h.altScreen() {
		t.Error("the alternate screen is off")
	}
	if got, _ := h.from(h.end()-3, 2); string(got) != "49" {
		t.Errorf("from the middle: %q", got)
	}

	// Without a line end near the cut it must not start inside a character.
	h = history{}
	h.add([]byte(strings.Repeat("я", 2*historyKeep) + "x"))
	if r := string(h.replay()); !strings.HasPrefix(r, "я") {
		t.Errorf("starts with %q", r[:6])
	}
}
