//go:build !windows

package terminal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"

	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
)

// The PC drops off the network and the owner closes the browser tab: the
// terminal must end and free its slot, not wait for TCP to give up.
func TestTerminalEndsWhenPCVanishes(t *testing.T) {
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	p := sshtest.NewProxy(t, s.Addr)
	client, err := ssh.Dial("tcp", p.Addr, &ssh.ClientConfig{User: "alice", Auth: []ssh.AuthMethod{ssh.Password("pw")}, HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 5 * time.Second}) //nolint:gosec // loopback test server
	if err != nil {
		t.Fatal(err)
	}
	m := NewManager(1, time.Minute)
	served := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		_ = m.Serve(context.Background(), ws, client, 80, 24, Hooks{})
		close(served)
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Write(ctx, websocket.MessageBinary, []byte("echo ready\n")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ws.Read(ctx); err != nil { // the shell answers: it is running
		t.Fatal(err)
	}
	p.Freeze()
	_ = ws.Close(websocket.StatusNormalClosure, "tab closed")
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve still running 5 s after the browser closed on a vanished PC")
	}
	if len(m.slots) != 0 {
		t.Fatal("terminal slot not released")
	}
}
