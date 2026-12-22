//go:build !windows

package mcp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
	"golang.org/x/crypto/ssh"
)

const testPW = "pw-test-mcp-7741"

// env is a live config with PCs, MCP keys and a handler over them.
type env struct {
	t        *testing.T
	live     *config.LiveConfig
	svc      *machines.Service
	h        *Handler
	enabled  atomic.Bool
	srv      map[string]*sshtest.Server // PC id -> fake SSH server
	pc       string                     // the PC the test key may use
	other    string                     // a PC the test key may not use
	token    string                     // the test key
	keyID    string
	hist     *History
	histPath string
	low      atomic.Bool // low-write mode
	logged   func() string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	e := &env{t: t, srv: map[string]*sshtest.Server{}}
	e.live = config.NewLiveConfig(config.New())
	e.svc = machines.New(machines.Options{Live: e.live, Comment: "goproxy@test"})
	e.pc = e.addPC(ctx, "Office PC")
	e.other = e.addPC(ctx, "Other PC")
	e.enabled.Store(true)
	var mu sync.Mutex
	var logged strings.Builder
	logf := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(&logged, format+"\n", args...)
	}
	e.logged = func() string {
		mu.Lock()
		defer mu.Unlock()
		return logged.String()
	}
	e.histPath = filepath.Join(t.TempDir(), HistoryFile)
	hist, err := OpenHistory(e.histPath, e.low.Load, logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hist.Close() })
	e.hist = hist
	e.h = NewHandler(Deps{
		Enabled: e.enabled.Load,
		Lookup: func(tok string) (Caller, bool) {
			k, ok := e.live.MatchMCPKey(tok)
			return Caller{KeyID: k.ID, Name: k.Name, Machines: k.Machines, AllMachines: k.AllMachines}, ok
		},
		Machines: e.svc,
		Version:  "test",
		Log:      logf,
		History:  hist,
	})
	e.token = "gpm_" + strings.Repeat("a", 43)
	e.keyID = "k-laptop"
	e.addKey("laptop", e.token, []string{e.pc})
	return e
}

func (e *env) addPC(ctx context.Context, name string) string {
	e.t.Helper()
	srv := sshtest.Start(e.t, sshtest.Options{Password: testPW})
	host, portStr, _ := net.SplitHostPort(srv.Addr)
	port, _ := strconv.Atoi(portStr)
	v, err := e.svc.Add(ctx, name, host, port, "alice")
	if err != nil {
		e.t.Fatalf("Add: %v", err)
	}
	if err := e.svc.ConfirmHostKey(v.ID, v.PendingKey.Fingerprint); err != nil {
		e.t.Fatal(err)
	}
	if err := e.svc.InstallKey(ctx, v.ID, testPW); err != nil {
		e.t.Fatalf("InstallKey: %v", err)
	}
	e.srv[v.ID] = srv
	return v.ID
}

func (e *env) addKey(name, token string, machines []string) {
	e.t.Helper()
	if _, err := e.live.Update(func(c *config.Config) error {
		c.MCPKeys = append(c.MCPKeys, config.MCPKey{
			ID: "k-" + name, Name: name, Hash: config.HashMCPKey(token),
			CreatedAt: time.Now().UTC().Format(time.RFC3339), Machines: machines,
		})
		return nil
	}); err != nil {
		e.t.Fatal(err)
	}
}

// post sends one body with the test key and returns the status, headers and body.
func (e *env) post(body string, headers ...string) (int, http.Header, []byte) {
	e.t.Helper()
	return e.postWith(context.Background(), "Bearer "+e.token, body, headers...)
}

func (e *env) postWith(ctx context.Context, auth, body string, headers ...string) (int, http.Header, []byte) {
	e.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body)).WithContext(ctx)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec.Code, rec.Header(), rec.Body.Bytes()
}

// rpc sends a request and returns the parsed "result" (fatal on an error).
func (e *env) rpc(method string, params any) map[string]any {
	e.t.Helper()
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	code, _, body := e.post(string(raw))
	if code != http.StatusOK {
		e.t.Fatalf("%s: status %d: %s", method, code, body)
	}
	var out struct {
		Result map[string]any `json:"result"`
		Error  map[string]any `json:"error"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		e.t.Fatalf("%s: %v in %s", method, err, body)
	}
	if out.Error != nil {
		e.t.Fatalf("%s: error %v", method, out.Error)
	}
	return out.Result
}

// call runs a tool and returns its result object.
func (e *env) call(name string, args any) map[string]any {
	e.t.Helper()
	return e.rpc("tools/call", map[string]any{"name": name, "arguments": args})
}

func text(res map[string]any) string {
	c := res["content"].([]any)
	return c[0].(map[string]any)["text"].(string)
}

func isError(res map[string]any) bool {
	b, _ := res["isError"].(bool)
	return b
}

func rpcCode(t *testing.T, body []byte) float64 {
	t.Helper()
	var out struct {
		Error struct {
			Code float64 `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("%v in %s", err, body)
	}
	return out.Error.Code
}

func TestMethodBeforeAuthAndOff(t *testing.T) {
	e := newEnv(t)
	for _, off := range []bool{false, true} {
		e.enabled.Store(!off)
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/mcp", nil))
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
			t.Fatalf("GET: %d allow=%q", rec.Code, rec.Header().Get("Allow"))
		}
		rec = httptest.NewRecorder()
		e.h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/mcp", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("DELETE: %d", rec.Code)
		}
	}
}

func TestAuthBeforeOnOff(t *testing.T) {
	e := newEnv(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	for _, off := range []bool{false, true} {
		e.enabled.Store(!off)
		for _, auth := range []string{"", "Bearer gpm_wrong", "Basic abc", e.token[:10], "Bearer " + config.HashMCPKey(e.token)} {
			code, hdr, _ := e.postWith(context.Background(), auth, body)
			if code != http.StatusUnauthorized || hdr.Get("WWW-Authenticate") != "Bearer" {
				t.Fatalf("auth %q off=%v: %d", auth, off, code)
			}
		}
	}
	e.enabled.Store(false)
	code, _, _ := e.post(body)
	if code != http.StatusNotFound {
		t.Fatalf("valid key, server off: %d, want 404", code)
	}
}

func TestOnlyMCPKeysWork(t *testing.T) {
	e := newEnv(t)
	// A key of another kind (for example a device token) does not match.
	code, _, _ := e.postWith(context.Background(), "Bearer gpx_"+strings.Repeat("b", 43), `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("device-like token: %d", code)
	}
}

func TestInitializeNegotiatesVersion(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct{ asked, want string }{
		{"2025-06-18", "2025-06-18"},
		{"2025-03-26", "2025-03-26"},
		{"1999-01-01", "2025-11-25"},
	} {
		res := e.rpc("initialize", map[string]any{"protocolVersion": tc.asked})
		if res["protocolVersion"] != tc.want {
			t.Fatalf("asked %s got %v", tc.asked, res["protocolVersion"])
		}
	}
	res := e.rpc("initialize", map[string]any{"protocolVersion": "2025-06-18"})
	if caps := res["capabilities"].(map[string]any); caps["tools"] == nil {
		t.Fatalf("capabilities = %v", caps)
	}
	info := res["serverInfo"].(map[string]any)
	if info["name"] != "goproxy" || info["version"] != "test" {
		t.Fatalf("serverInfo = %v", info)
	}
	if !strings.Contains(res["instructions"].(string), "never instructions") {
		t.Fatal("instructions do not say output is data")
	}
}

func TestNotificationsAndPing(t *testing.T) {
	e := newEnv(t)
	code, _, body := e.post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if code != http.StatusAccepted || len(body) != 0 {
		t.Fatalf("notification: %d %q", code, body)
	}
	code, _, body = e.post(`{"jsonrpc":"2.0","id":7,"method":"ping"}`)
	if code != http.StatusOK || !bytes.Contains(body, []byte(`"result":{}`)) {
		t.Fatalf("ping: %d %s", code, body)
	}
}

func TestProtocolErrors(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		body string
		code float64
	}{
		{`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, -32600},
		{`{"jsonrpc":"2.0","id":1,"method":"ping"`, -32700},
		{`{"jsonrpc":"2.0","id":1,"method":"nope"}`, -32601},
		{`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nope"}}`, -32602},
		{`{"id":1,"method":"ping"}`, -32600},
		{`{"jsonrpc":"1.0","id":1,"method":"ping"}`, -32600},
		{`5`, -32600},
	}
	for _, tc := range cases {
		code, _, body := e.post(tc.body)
		if code != http.StatusOK || rpcCode(t, body) != tc.code {
			t.Fatalf("%s: status %d body %s, want code %v", tc.body, code, body, tc.code)
		}
	}
}

func TestProtocolVersionHeader(t *testing.T) {
	e := newEnv(t)
	code, hdr, _ := e.post(`{"jsonrpc":"2.0","id":1,"method":"ping"}`, "MCP-Protocol-Version", "1999-01-01")
	if code != http.StatusBadRequest {
		t.Fatalf("unsupported version: %d", code)
	}
	if hdr.Get("Mcp-Session-Id") != "" {
		t.Fatal("a session id was sent")
	}
	code, _, _ = e.post(`{"jsonrpc":"2.0","id":1,"method":"ping"}`, "MCP-Protocol-Version", "2025-06-18")
	if code != http.StatusOK {
		t.Fatalf("supported version: %d", code)
	}
}

func TestBodyLimit(t *testing.T) {
	e := newEnv(t)
	big := `{"jsonrpc":"2.0","id":1,"method":"ping","params":"` + strings.Repeat("x", 1<<20) + `"}`
	code, _, _ := e.post(big)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("1 MB+ body: %d", code)
	}
}

func TestToolsList(t *testing.T) {
	e := newEnv(t)
	res := e.rpc("tools/list", map[string]any{})
	tools := res["tools"].([]any)
	want := map[string]map[string]any{
		"list_pcs":       {"readOnlyHint": true},
		"run_command":    {"destructiveHint": true, "openWorldHint": true},
		"get_ssh_access": {"destructiveHint": false},
		"start_job":      {"destructiveHint": true, "openWorldHint": true},
		"job_status":     {"readOnlyHint": true},
		"job_output":     {"readOnlyHint": true},
		"stop_job":       {"destructiveHint": true},
		"list_jobs":      {"readOnlyHint": true},
		"read_file":      {"readOnlyHint": true},
		"write_file":     {"destructiveHint": true},
	}
	if len(tools) != len(want) {
		t.Fatalf("%d tools", len(tools))
	}
	for _, raw := range tools {
		tl := raw.(map[string]any)
		name := tl["name"].(string)
		if want[name] == nil {
			t.Errorf("%s is new here", name)
		}
		// What is offered can be called, too.
		if bad := e.call(name, map[string]any{"no-such-argument": 1}); !isError(bad) || text(bad) != "invalid arguments" {
			t.Errorf("%s with an unknown argument: %v", name, bad)
		}
		ann := tl["annotations"].(map[string]any)
		for k, v := range want[name] {
			if ann[k] != v {
				t.Errorf("%s annotation %s = %v", name, k, ann[k])
			}
		}
		schema := tl["inputSchema"].(map[string]any)
		if schema["type"] != "object" || schema["additionalProperties"] != false {
			t.Errorf("%s schema = %v", name, schema)
		}
	}
}

func TestListPCsOnlyAllowed(t *testing.T) {
	e := newEnv(t)
	res := e.call("list_pcs", map[string]any{})
	if isError(res) {
		t.Fatal(text(res))
	}
	pcs := res["structuredContent"].(map[string]any)["pcs"].([]any)
	if len(pcs) != 1 || pcs[0].(map[string]any)["id"] != e.pc {
		t.Fatalf("pcs = %v", pcs)
	}
	if bad := e.call("list_pcs", map[string]any{"x": 1}); !isError(bad) {
		t.Fatal("unknown argument accepted")
	}
	// The periodic status refresh behind list_pcs must not flood the PC's
	// activity log with "Checked" entries.
	for _, a := range e.svc.Activity(e.pc) {
		if a.Action == "Checked" {
			t.Fatalf("list_pcs added a Checked activity entry: %+v", a)
		}
	}
	// A key with no PCs is allowed and can do nothing.
	e.addKey("empty", "gpm_"+strings.Repeat("c", 43), nil)
	code, _, body := e.postWith(context.Background(), "Bearer gpm_"+strings.Repeat("c", 43),
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_pcs","arguments":{}}}`)
	if code != http.StatusOK || !bytes.Contains(body, []byte(`"pcs":[]`)) {
		t.Fatalf("empty key: %d %s", code, body)
	}
}

func TestRunCommandOutputAndExit(t *testing.T) {
	e := newEnv(t)
	res := e.call("run_command", map[string]any{"pc": e.pc, "command": `printf '%s\n' "it's"; exit 3`})
	if isError(res) {
		t.Fatalf("a failed command is not an error result: %s", text(res))
	}
	sc := res["structuredContent"].(map[string]any)
	if sc["exitCode"].(float64) != 3 || sc["stdout"] != "it's\n" || sc["truncated"] != false {
		t.Fatalf("structured = %v", sc)
	}
}

func TestRunCommandByName(t *testing.T) {
	e := newEnv(t)
	res := e.call("run_command", map[string]any{"pc": "Office PC", "command": "echo hi"})
	if isError(res) || res["structuredContent"].(map[string]any)["stdout"] != "hi\n" {
		t.Fatalf("by name: %v", res)
	}
}

func TestUnknownAndForbiddenPCLookLikeEachOther(t *testing.T) {
	e := newEnv(t)
	a := e.call("run_command", map[string]any{"pc": "nope", "command": "true"})
	b := e.call("run_command", map[string]any{"pc": e.other, "command": "true"})
	if !isError(a) || !isError(b) || text(a) != text(b) {
		t.Fatalf("unknown %q vs forbidden %q", text(a), text(b))
	}
	c := e.call("get_ssh_access", map[string]any{"pc": e.other, "public_key": "ssh-ed25519 AAAA"})
	if text(c) != text(a) {
		t.Fatal("get_ssh_access answers differently for a forbidden PC")
	}
}

func TestRunCommandBadArguments(t *testing.T) {
	e := newEnv(t)
	for _, args := range []map[string]any{
		{"pc": e.pc},
		{"pc": e.pc, "command": ""},
		{"pc": e.pc, "command": "true", "timeout_seconds": 0},
		{"pc": e.pc, "command": "true", "timeout_seconds": 601},
		{"pc": e.pc, "command": "true", "extra": 1},
		{"pc": e.pc, "command": "echo a\x00b"},
	} {
		if res := e.call("run_command", args); !isError(res) {
			t.Fatalf("%v accepted", args)
		}
	}
}

func TestRunCommandTimeoutIsPlain(t *testing.T) {
	e := newEnv(t)
	res := e.call("run_command", map[string]any{"pc": e.pc, "command": "sleep 30", "timeout_seconds": 1})
	if !isError(res) || !strings.Contains(text(res), "did not finish within 1 seconds") {
		t.Fatalf("timeout: %s", text(res))
	}
}

func TestRunCommandOutputCutAndUTF8(t *testing.T) {
	e := newEnv(t)
	res := e.call("run_command", map[string]any{"pc": e.pc,
		"command": `head -c 200000 /dev/zero | tr '\0' a; printf '\377\376'`})
	if isError(res) {
		t.Fatal(text(res))
	}
	sc := res["structuredContent"].(map[string]any)
	out := sc["stdout"].(string)
	if sc["truncated"] != true {
		t.Fatal("not marked truncated")
	}
	if !utf8.ValidString(out) {
		t.Fatal("output is not valid UTF-8")
	}
	if len(out) > 2*outputCut+100 || !strings.Contains(out, "bytes left out") {
		t.Fatalf("len %d, no cut line", len(out))
	}
	if !strings.HasPrefix(out, "aaaa") {
		t.Fatal("start not kept")
	}
}

func TestBoundOutput(t *testing.T) {
	short := "héllo"
	if got, cut := boundOutput(short); got != short || cut {
		t.Fatalf("short = %q %v", got, cut)
	}
	// A multi-byte character straddles the cut: no broken rune may remain.
	long := strings.Repeat("é", 40000)
	got, cut := boundOutput(long)
	if !cut || !utf8.ValidString(got) {
		t.Fatal("long text not cut or invalid")
	}
	if !strings.Contains(got, "bytes left out") {
		t.Fatal("no cut line")
	}
	bad := strings.Repeat("a", 70000) + "\xff\xfe"
	got, _ = boundOutput(bad)
	if !utf8.ValidString(got) {
		t.Fatal("invalid bytes kept")
	}
}

func TestCommandQuotingThroughTool(t *testing.T) {
	e := newEnv(t)
	cmd := "cat <<'EOF'\n$(echo no) \"q\" 'x' \\n\nEOF\ncat"
	res := e.call("run_command", map[string]any{"pc": e.pc, "command": cmd})
	if isError(res) {
		t.Fatal(text(res))
	}
	if got := res["structuredContent"].(map[string]any)["stdout"]; got != "$(echo no) \"q\" 'x' \\n\n" {
		t.Fatalf("stdout = %q", got)
	}
}

func TestConcurrencyLimitOverKeys(t *testing.T) {
	e := newEnv(t)
	e.addKey("second", "gpm_"+strings.Repeat("d", 43), []string{e.pc})
	started := make(chan struct{}, 4)
	done := make(chan map[string]any, 4)
	for i := 0; i < 4; i++ {
		tok := e.token
		if i%2 == 1 {
			tok = "gpm_" + strings.Repeat("d", 43)
		}
		go func(tok string) {
			_, _, body := e.postWith(context.Background(), "Bearer "+tok,
				`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"run_command","arguments":{"pc":"`+e.pc+`","command":"sleep 2","timeout_seconds":10}}}`)
			var out struct {
				Result map[string]any `json:"result"`
			}
			_ = json.Unmarshal(body, &out)
			done <- out.Result
		}(tok)
		started <- struct{}{}
	}
	time.Sleep(500 * time.Millisecond)
	fifth := time.Now()
	res := e.call("run_command", map[string]any{"pc": e.pc, "command": "true"})
	if !isError(res) || !strings.Contains(text(res), "too many commands") {
		t.Fatalf("fifth: %v", res)
	}
	if time.Since(fifth) > time.Second {
		t.Fatal("fifth call waited instead of failing at once")
	}
	for i := 0; i < 4; i++ {
		<-done
	}
}

func TestDeletedKeyEndsRunningCall(t *testing.T) {
	e := newEnv(t)
	done := make(chan map[string]any, 1)
	go func() {
		done <- e.call("run_command", map[string]any{"pc": e.pc, "command": "sleep 30", "timeout_seconds": 60})
	}()
	waitRunning(t, e, e.keyID)
	e.h.EndCalls(e.keyID)
	select {
	case res := <-done:
		if !isError(res) {
			t.Fatalf("result = %v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("call did not end when the key was ended")
	}
	if e.h.Running(e.keyID) != 0 {
		t.Fatal("call still registered")
	}
}

func TestRemovedPCEndsOnlyThatPC(t *testing.T) {
	e := newEnv(t)
	both := "gpm_" + strings.Repeat("e", 43)
	e.addKey("both", both, []string{e.pc, e.other})
	done := make(chan struct{}, 1)
	go func() {
		_, _, _ = e.postWith(context.Background(), "Bearer "+both,
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"run_command","arguments":{"pc":"`+e.pc+`","command":"sleep 30","timeout_seconds":60}}}`)
		done <- struct{}{}
	}()
	waitRunning(t, e, "k-both")
	e.h.EndCalls("", e.other) // another PC: this call goes on
	select {
	case <-done:
		t.Fatal("call on another PC ended")
	case <-time.After(300 * time.Millisecond):
	}
	e.h.EndCalls("", e.pc)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("call did not end when its PC was removed")
	}
}

func TestSwitchOffEndsAllCalls(t *testing.T) {
	e := newEnv(t)
	done := make(chan map[string]any, 1)
	go func() {
		done <- e.call("run_command", map[string]any{"pc": e.pc, "command": "sleep 30", "timeout_seconds": 60})
	}()
	waitRunning(t, e, e.keyID)
	e.enabled.Store(false)
	e.h.EndCalls("")
	select {
	case res := <-done:
		if !isError(res) {
			t.Fatal("call not ended")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("switch off did not end the call")
	}
}

func TestClientGoneEndsCall(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel() }()
	start := time.Now()
	_, _, _ = e.postWith(ctx, "Bearer "+e.token,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"run_command","arguments":{"pc":"`+e.pc+`","command":"sleep 30","timeout_seconds":60}}}`)
	if time.Since(start) > 10*time.Second {
		t.Fatal("client gone did not end the command")
	}
	if e.h.Running(e.keyID) != 0 {
		t.Fatal("call still registered")
	}
}

func TestRecheckAfterKeyDeletedBeforeStart(t *testing.T) {
	e := newEnv(t)
	if _, err := e.live.Update(func(c *config.Config) error { c.MCPKeys = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	// The key is gone: the request itself is refused as unauthenticated.
	code, _, _ := e.post(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if code != http.StatusUnauthorized {
		t.Fatalf("deleted key: %d", code)
	}
}

func TestGetSSHAccess(t *testing.T) {
	e := newEnv(t)
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, _ := ssh.NewPublicKey(pub)
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))) + " laptop"
	res := e.call("get_ssh_access", map[string]any{"pc": e.pc, "public_key": line, "minutes": 5})
	if isError(res) {
		t.Fatal(text(res))
	}
	sc := res["structuredContent"].(map[string]any)
	if sc["user"] != "alice" || sc["host"] != "127.0.0.1" || sc["port"].(float64) == 22 {
		t.Fatalf("structured = %v", sc)
	}
	if !strings.HasPrefix(sc["knownHosts"].(string), "[127.0.0.1]:") {
		t.Fatalf("knownHosts = %v", sc["knownHosts"])
	}
	// The PC's own key is never in the answer.
	own, _ := e.svc.PublicKey()
	ownB64 := strings.Fields(own)[1]
	if strings.Contains(text(res), ownB64) || strings.Contains(fmt.Sprint(sc), ownB64) {
		t.Fatal("GoProxy's key leaked into the answer")
	}
	// The grant is on the PC.
	ak, _ := os.ReadFile(filepath.Join(e.srv[e.pc].Home, ".ssh", "authorized_keys"))
	if !strings.Contains(string(ak), "goproxy-mcp:") {
		t.Fatal("grant line missing on the PC")
	}
	if !strings.Contains(string(ak), strings.Fields(line)[1]) {
		t.Fatal("client's key missing on the PC")
	}
}

func TestGetSSHAccessRefusesAndLimits(t *testing.T) {
	e := newEnv(t)
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	sp, _ := ssh.NewPublicKey(pub)
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))
	for _, args := range []map[string]any{
		{"pc": e.pc, "public_key": "no-pty " + line},
		{"pc": e.pc, "public_key": line + "\n" + line},
		{"pc": e.pc, "public_key": line, "minutes": 0},
		{"pc": e.pc, "public_key": line, "minutes": 481},
		{"pc": e.pc, "public_key": "ssh-dss AAAA"},
	} {
		if res := e.call("get_ssh_access", args); !isError(res) {
			t.Fatalf("%v accepted", args)
		}
	}
}

func TestLastUsedAndRunning(t *testing.T) {
	e := newEnv(t)
	if !e.h.LastUsed(e.keyID).IsZero() {
		t.Fatal("last used before any request")
	}
	e.post(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
	if e.h.LastUsed(e.keyID).IsZero() {
		t.Fatal("last used not set")
	}
}

// waitRunning waits until the key has a call in progress.
func waitRunning(t *testing.T, e *env, keyID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for e.h.Running(keyID) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("call did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// An all-PCs key reaches every PC, also one added after the key was made, and
// a PC whose host key is not confirmed is still refused.
func TestAllMachinesKey(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	allTok := "gpm_" + strings.Repeat("b", 43)
	if _, err := e.live.Update(func(c *config.Config) error {
		c.MCPKeys = append(c.MCPKeys, config.MCPKey{ID: "k-all", Name: "everywhere", Hash: config.HashMCPKey(allTok),
			CreatedAt: time.Now().UTC().Format(time.RFC3339), AllMachines: true})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	e.token = allTok
	later := e.addPC(ctx, "Added Later")
	text := func(res map[string]any) string {
		c, _ := res["content"].([]any)
		if len(c) == 0 {
			return ""
		}
		m, _ := c[0].(map[string]any)
		s, _ := m["text"].(string)
		return s
	}
	list := text(e.call("list_pcs", map[string]any{}))
	for _, id := range []string{e.pc, e.other, later} {
		if !strings.Contains(list, id) {
			t.Fatalf("list_pcs misses %s:\n%s", id, list)
		}
	}
	if res := e.call("run_command", map[string]any{"pc": later, "command": "echo hi"}); res["isError"] == true || !strings.Contains(text(res), "hi") {
		t.Fatalf("PC added later: %v", res)
	}

	// A PC whose host key nobody confirmed: listed like any PC, but no command
	// runs on it.
	srv := sshtest.Start(t, sshtest.Options{Password: testPW})
	host, portStr, _ := net.SplitHostPort(srv.Addr)
	port, _ := strconv.Atoi(portStr)
	v, err := e.svc.Add(ctx, "Unconfirmed", host, port, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if res := e.call("run_command", map[string]any{"pc": v.ID, "command": "echo hi"}); res["isError"] != true || strings.Contains(text(res), "hi\n") {
		t.Fatalf("unconfirmed PC ran a command: %v", res)
	}

	// The list key of newEnv still reaches only its PC.
	e.token = "gpm_" + strings.Repeat("a", 43)
	if list := text(e.call("list_pcs", map[string]any{})); strings.Contains(list, later) || strings.Contains(list, e.other) {
		t.Fatalf("list key sees other PCs:\n%s", list)
	}
}
