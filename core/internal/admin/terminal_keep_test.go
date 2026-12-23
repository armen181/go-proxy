//go:build !windows

package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/terminal"
)

// keptTerm is a browser at a terminal that GoProxy keeps.
type keptTerm struct {
	ws     *websocket.Conn
	id     string
	replay bool
}

// openKept opens a kept terminal with login session: a new one, or the one with
// the id terminal.
func (f *termFixture) openKept(t *testing.T, id, session, terminal string) keptTerm {
	t.Helper()
	ws := f.dialTerm(t, id, f.mintTicket(t, id, session, map[string]any{"keep": true, "terminal": terminal}))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	typ, data, err := ws.Read(ctx)
	var first struct {
		Type, ID string
		Replay   bool
	}
	if err != nil || typ != websocket.MessageText || json.Unmarshal(data, &first) != nil || first.Type != "terminal" || first.ID == "" {
		t.Fatalf("first message: %v %q, %v", typ, data, err)
	}
	return keptTerm{ws, first.ID, first.Replay}
}

func (f *termFixture) dialTerm(t *testing.T, id, ticket string) *websocket.Conn {
	t.Helper()
	ws, _, err := websocket.Dial(t.Context(), f.wsURL(id, ticket), nil)
	if err != nil {
		t.Fatal(err)
	}
	ws.SetReadLimit(1 << 20)
	t.Cleanup(func() { _ = ws.CloseNow() })
	return ws
}

func (k keptTerm) run(t *testing.T, command, want string) {
	t.Helper()
	if err := k.ws.Write(t.Context(), websocket.MessageBinary, []byte(command+"\n")); err != nil {
		t.Fatal(err)
	}
	k.waitFor(t, want)
}

func (k keptTerm) waitFor(t *testing.T, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for got := ""; !strings.Contains(got, want); {
		_, data, err := k.ws.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %q after %q: %v", want, got, err)
		}
		got += string(data)
	}
}

func closeCode(t *testing.T, ws *websocket.Conn) websocket.StatusCode {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for {
		if _, _, err := ws.Read(ctx); err != nil {
			return websocket.CloseStatus(err)
		}
	}
}

type termJSON struct {
	ID, Started, Left string
	Open              bool
}

// terminals reads the PC's terminals from the API until ok accepts them.
func (f *termFixture) terminals(t *testing.T, id string, ok func([]termJSON) bool) []termJSON {
	t.Helper()
	var list []termJSON
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		_, out := f.call(t, http.MethodGet, "/api/machines/"+id, testToken, nil)
		raw, _ := json.Marshal(out["machine"].(map[string]any)["terminals"])
		list = nil
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatal(err)
		}
		if ok(list) {
			return list
		}
		if time.Now().After(end) {
			t.Fatalf("terminals = %s", raw)
		}
	}
}

func left(n int) func([]termJSON) bool {
	return func(l []termJSON) bool {
		for _, x := range l {
			if x.Open {
				return false
			}
		}
		return len(l) == n
	}
}

// A phone opens a terminal and goes to sleep; the PC's page then shows it, and
// another login goes on with it.
func TestKeptTerminalFromAnotherLogin(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)
	phone, desk := f.passwordLogin(t), f.passwordLogin(t)
	k := f.openKept(t, id, phone, "")
	if k.replay {
		t.Error("a new terminal has nothing to replay")
	}
	k.run(t, "V=from-phone; echo up", "up")
	_ = k.ws.CloseNow()
	l := f.terminals(t, id, left(1))
	if l[0].ID != k.id || l[0].Started == "" || l[0].Left == "" {
		t.Errorf("listed as %+v", l[0])
	}

	k2 := f.openKept(t, id, desk, k.id)
	if k2.id != k.id || !k2.replay {
		t.Errorf("went on with %+v, want %s", k2, k.id)
	}
	k2.run(t, "echo is-$V", "is-from-phone")
	f.terminals(t, id, func(l []termJSON) bool { return len(l) == 1 && l[0].Open && l[0].Left == "" })

	// It belongs to the login that used it last.
	if code, _ := f.call(t, http.MethodPost, "/api/auth/logout", phone, nil); code >= 300 {
		t.Fatalf("logout = %d", code)
	}
	time.Sleep(100 * time.Millisecond)
	k2.run(t, "echo still-$V", "still-from-phone")
	_ = k2.ws.CloseNow()
	f.terminals(t, id, left(1))
	if code, _ := f.call(t, http.MethodPost, "/api/auth/logout", desk, nil); code >= 300 {
		t.Fatalf("logout = %d", code)
	}
	f.terminals(t, id, left(0))
	acts := f.svc.Activity(id)
	for _, want := range []string{"Terminal opened", "Terminal opened again", "Terminal closed"} {
		if !hasAction(acts, want) {
			t.Errorf("%q is not in the activity: %+v", want, acts)
		}
	}
}

// A login that ends takes its terminals along while somebody looks, too.
func TestLogoutClosesAKeptTerminal(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)
	sess := f.passwordLogin(t)
	k := f.openKept(t, id, sess, "")
	k.run(t, "echo up", "up")
	f.call(t, http.MethodPost, "/api/auth/logout", sess, nil)
	if got := closeCode(t, k.ws); got != websocket.StatusGoingAway {
		t.Errorf("close code %d", got)
	}
	f.terminals(t, id, left(0))
}

func TestKeptTerminalThatIsGone(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)
	k := f.openKept(t, id, testToken, "")
	if err := k.ws.Write(t.Context(), websocket.MessageText, []byte(`{"type":"end"}`)); err != nil {
		t.Fatal(err)
	}
	if got := closeCode(t, k.ws); got != websocket.StatusNormalClosure {
		t.Errorf("ended with %d", got)
	}
	f.terminals(t, id, left(0))
	ws := f.dialTerm(t, id, f.mintTicket(t, id, testToken, map[string]any{"keep": true, "terminal": k.id}))
	if got := closeCode(t, ws); got != terminal.CloseGone {
		t.Errorf("a terminal that is gone: %d", got)
	}
}

// The page asks for nothing special: the shell ends with it, as before.
func TestTerminalWithoutKeepEndsWithThePage(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)
	k := keptTerm{ws: f.dialTerm(t, id, f.mintTicket(t, id, testToken, map[string]any{}))}
	k.run(t, "echo up", "up")
	f.terminals(t, id, left(0))
	_ = k.ws.CloseNow()
	for end := time.Now().Add(10 * time.Second); !hasAction(f.svc.Activity(id), "Terminal closed"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the shell goes on")
		}
	}
}

func TestRemovedPCEndsItsTerminals(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)
	k := f.openKept(t, id, testToken, "")
	k.run(t, "echo up", "up")
	if code, _ := f.call(t, http.MethodDelete, "/api/machines/"+id, testToken, nil); code != http.StatusNoContent {
		t.Fatalf("remove = %d", code)
	}
	if got := closeCode(t, k.ws); got != websocket.StatusNormalClosure {
		t.Errorf("close code %d", got)
	}
}

// The PC's page ends a kept terminal without opening it.
func TestEndKeptTerminal(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)
	session := f.passwordLogin(t)
	a, b := f.openKept(t, id, session, ""), f.openKept(t, id, session, "")
	path := "/api/machines/" + id + "/terminals/"
	if code, _ := f.call(t, http.MethodDelete, path+a.id, session, nil); code != http.StatusNoContent {
		t.Fatalf("end = %d", code)
	}
	if got := closeCode(t, a.ws); got != websocket.StatusNormalClosure {
		t.Errorf("close code %d", got)
	}
	list := f.terminals(t, id, func(l []termJSON) bool { return len(l) == 1 })
	if list[0].ID != b.id || !list[0].Open {
		t.Errorf("the other terminal: %+v", list)
	}
	for _, p := range []string{path + a.id, "/api/machines/nope/terminals/" + b.id} {
		if code, _ := f.call(t, http.MethodDelete, p, session, nil); code != http.StatusNotFound {
			t.Errorf("DELETE %s = %d", p, code)
		}
	}
}

// A login ends after two hours without use; the shell is still there for the
// next one. A new admin password ends it all the same.
func TestKeptTerminalOfAnExpiredLogin(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)
	old := f.passwordLogin(t)
	k := f.openKept(t, id, old, "")
	k.run(t, "echo up", "up")
	_ = k.ws.CloseNow()
	f.clock.Advance(3 * time.Hour)
	if code, _ := f.call(t, http.MethodGet, "/api/machines/"+id, old, nil); code != http.StatusUnauthorized {
		t.Fatalf("the old login = %d", code)
	}
	session := f.passwordLogin(t)
	f.terminals(t, id, left(1))
	own := f.openKept(t, id, session, "")
	if code, out := f.call(t, http.MethodPost, "/api/auth/change-password", session, map[string]any{"currentPassword": testAdminPassword, "newPassword": "another-password-1"}); code != http.StatusOK {
		t.Fatalf("change password = %d %v", code, out)
	}
	if l := f.terminals(t, id, func(l []termJSON) bool { return len(l) < 2 }); len(l) != 1 || l[0].ID != own.id {
		t.Errorf("left after the change: %+v", l)
	}
}

// Other browsers learn at once that a terminal was opened, left or ended.
func TestTerminalEvents(t *testing.T) {
	f := newTermFixture(t)
	id := f.addMachine(t)
	session := f.passwordLogin(t)
	events, stop := f.bus.Subscribe()
	defer stop()
	next := func(what string) {
		t.Helper()
		for {
			select {
			case e := <-events:
				if e.Type == proxy.EventMachineUpdated && e.MachineID == id {
					return
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("no event when the terminal was %s", what)
			}
		}
	}
	k := f.openKept(t, id, session, "")
	next("opened")
	_ = k.ws.CloseNow()
	next("left")
	k = f.openKept(t, id, session, k.id)
	next("opened again")
	if code, _ := f.call(t, http.MethodDelete, "/api/machines/"+id+"/terminals/"+k.id, session, nil); code != http.StatusNoContent {
		t.Fatalf("end = %d", code)
	}
	next("ended")
}
