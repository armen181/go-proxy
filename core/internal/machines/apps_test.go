//go:build !windows

package machines

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

func TestSavedApps(t *testing.T) {
	f, v := mcpFixture(t)
	a, err := f.svc.AddApp(v.ID, "  Shop ", 5173)
	if err != nil || a.ID == "" || a.Name != "Shop" || a.Port != 5173 {
		t.Fatalf("AddApp: %+v, %v", a, err)
	}
	b, err := f.svc.AddApp(v.ID, "", 3000)
	if err != nil || b.Name != "Port 3000" || b.ID == a.ID {
		t.Fatalf("without a name: %+v, %v", b, err)
	}
	for want, c := range map[string]struct {
		name string
		port int
	}{"in the list already": {"Other", 5173}, "1 to 65535": {"x", 0}, "to 65535": {"x", 65536}, "name": {strings.Repeat("я", maxNameLen+1), 1}, "SSH": {"x", v.Port}} {
		if _, err := f.svc.AddApp(v.ID, c.name, c.port); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: %v, want %q", c, err, want)
		}
	}
	if _, err := f.svc.AddApp("nope", "x", 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("another PC: %v", err)
	}
	if got, ok := f.svc.App(v.ID, b.ID); !ok || got != b {
		t.Errorf("App = %+v, %v", got, ok)
	}
	if err := f.svc.RemoveApp(v.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.RemoveApp(v.ID, a.ID); !errors.Is(err, ErrNoApp) {
		t.Errorf("removed twice: %v", err)
	}
	if got := f.live.Get().Machines[0].Apps; !reflect.DeepEqual(got, []config.PCApp{b}) {
		t.Errorf("saved: %+v", got)
	}
	for port := 1; len(f.live.Get().Machines[0].Apps) < maxApps; port++ {
		if _, err := f.svc.AddApp(v.ID, "", port); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.svc.AddApp(v.ID, "", 60000); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Errorf("too many: %v", err)
	}
}

// An app that is not running must not cost the connection the others use.
func TestAppDial(t *testing.T) {
	f, v := mcpFixture(t)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") }))
	defer app.Close()
	port := app.Listener.Addr().(*net.TCPAddr).Port
	ctx := context.Background()
	conn, err := f.svc.AppDial(ctx, v.ID, port)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	down, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	downPort := down.Addr().(*net.TCPAddr).Port
	_ = down.Close()
	if _, err := f.svc.AppDial(ctx, v.ID, downPort); !errors.Is(err, ErrAppDown) {
		t.Errorf("an app that is not running: %v", err)
	}
	f.srv.NoForwarding.Store(true)
	if _, err := f.svc.AppDial(ctx, v.ID, port); err == nil || !strings.Contains(err.Error(), "AllowTcpForwarding") {
		t.Errorf("a PC that forbids it: %v", err)
	}
	f.srv.NoForwarding.Store(false)
	if _, err := io.WriteString(conn, "GET / HTTP/1.0\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(conn); err != nil || !strings.HasSuffix(string(b), "hello") {
		t.Errorf("the open connection: %q, %v", b, err)
	}

	// DSH's connection is its own: a restart of its web UI closes that one.
	conn2, err := f.svc.AppDial(ctx, v.ID, port)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	f.svc.CloseDSHTunnel(v.ID)
	if _, err := io.WriteString(conn2, "GET / HTTP/1.0\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(conn2); err != nil || !strings.HasSuffix(string(b), "hello") {
		t.Errorf("after DSH's tunnel closed: %q, %v", b, err)
	}

	// The PC is removed: nothing goes there any more.
	conn3, err := f.svc.AppDial(ctx, v.ID, port)
	if err != nil {
		t.Fatal(err)
	}
	defer conn3.Close()
	if err := f.svc.Remove(ctx, v.ID, false); err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(conn3); len(b) != 0 {
		t.Errorf("after the removal: %q", b)
	}
	if _, err := f.svc.AppDial(ctx, v.ID, port); !errors.Is(err, ErrNotFound) {
		t.Errorf("a removed PC: %v", err)
	}
}

func TestFindApps(t *testing.T) {
	const ss = `State  Recv-Q Send-Q Local Address:Port Peer Address:Port Process
LISTEN 0 511 127.0.0.1:5173 0.0.0.0:* users:(("node",pid=1200,fd=23))
LISTEN 0 511 [::1]:5173 [::]:* users:(("node",pid=1200,fd=24))
LISTEN 0 4096 *:8080 *:*
LISTEN 0 128 0.0.0.0:22 0.0.0.0:*
LISTEN 0 4096 127.0.0.53%lo:53 0.0.0.0:*
LISTEN 0 4096 192.168.1.20:3080 0.0.0.0:* users:(("node",pid=9,fd=1))
LISTEN 0 4096 192.168.1.20:9000 0.0.0.0:* users:(("php",pid=9,fd=1))
LISTEN 0 50 [::ffff:127.0.0.1]:63342 *:* users:(("java",pid=77,fd=9),("sh",pid=2,fd=1))
LISTEN 0 5 127.0.0.1:631 0.0.0.0:*
LISTEN 0 5 0.0.0.0:80 0.0.0.0:*
LISTEN 0 5 127.0.0.1:4096 0.0.0.0:* users:(("opencode",pid=3,fd=1))
LISTEN 0 5 garbage
`
	const proc = `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 0100007F:1435 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000 0 1 1 0 100 0 0 10 0
   1: 00000000:0BB8 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000 0 1 1 0 100 0 0 10 0
   2: 1401A8C0:0BB9 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000 0 1 1 0 100 0 0 10 0
   3: 0100007F:1F90 0100007F:9C40 01 00000000:00000000 00:00000000 00000000  1000 0 1 1 0 100 0 0 10 0
  sl  local_address                         remote_address                        st
   0: 00000000000000000000000001000000:1F91 00000000000000000000000000000000:0000 0A 0 0 0 1000
`
	const lsof = "p501\ncnode\nf23\nn127.0.0.1:5173\nf24\nn[::1]:5173\np77\ncControlCenter\nf9\nn*:7000\np12\ncpython3.12\nf3\nn*:8000\nf4\nn192.168.1.20:9001\n"
	for name, c := range map[string]struct {
		out  string
		want []FoundApp
	}{
		"ss":         {"@@SS\n" + ss, []FoundApp{{5173, "node"}, {63342, "java"}, {80, ""}, {8080, ""}}},
		"proc":       {"@@PROC\n" + proc, []FoundApp{{3000, ""}, {5173, ""}, {8081, ""}}},
		"macOS":      {"@@LSOF\n" + lsof, []FoundApp{{5173, "node"}, {8000, "python3.12"}}},
		"nothing":    {"@@SS\n", nil},
		"no answer":  {"", nil},
		"other text": {"hello 127.0.0.1:99\n", nil},
	} {
		if got := parseListening([]byte(c.out), 22, 4096, 3080); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %+v, want %+v", name, got, c.want)
		}
	}
}

// The script finds a program of this very computer, with and without ss.
func TestFindAppsOnThePC(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	for _, noSS := range []bool{false, true} {
		f, v := mcpFixture(t)
		if noSS {
			// A PC without ss: the shell finds no such program.
			sh := "#!/bin/sh\n[ \"$1\" = -s ] || exec /bin/sh \"$@\"\nsed 's/command -v ss/command -v no-such-tool/' | /bin/sh -s\n"
			if err := os.WriteFile(filepath.Join(f.srv.Bin, "sh"), []byte(sh), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		found, err := f.svc.FindApps(context.Background(), v.ID)
		if err != nil {
			t.Fatal(err)
		}
		ok := false
		for _, a := range found {
			ok = ok || a.Port == port
			if a.Port == v.Port {
				t.Error("the SSH port is offered")
			}
		}
		if !ok {
			t.Errorf("without ss %v: port %s is not in %+v", noSS, strconv.Itoa(port), found)
		}
	}
}
