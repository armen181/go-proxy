package admin

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/proxy"
	"github.com/goproxy/goproxy-core/internal/router"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/upstream/upstreamtest"
	"github.com/goproxy/goproxy-core/internal/users"
)

// signinFixture is the admin API and the proxy (with its console routes) on
// one fake clock, sharing one user registry and one device store.
type signinFixture struct {
	admin   *httptest.Server
	proxy   *httptest.Server
	users   *users.Registry
	devices *console.DeviceStore
	bus     *proxy.EventBus
	live    *config.LiveConfig
	advance func(d time.Duration)
}

func newSigninFixture(t *testing.T) *signinFixture {
	t.Helper()
	cfg := config.New()
	cfg.Settings.ProxyPort = 4880
	cfg.Settings.AdminPort = 4881
	live := config.NewLiveConfig(cfg)

	var mu sync.Mutex
	clock := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	advance := func(d time.Duration) { mu.Lock(); clock = clock.Add(d); mu.Unlock() }

	userReg := users.NewRegistry()
	userReg.ApplyConfig(cfg)
	devices := console.NewDeviceStore(userReg.AddConsoleToken, now)
	client := upstream.New(upstreamtest.NewFakeOpenCode(t).URL)
	reg := accounts.NewRegistry(client, nil)
	reg.ApplyConfig(cfg)
	rtr := router.New()
	rtr.Rebuild(reg, cfg.Routing, cfg.Settings.SwitchThreshold)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	bus := proxy.NewEventBus()

	psrv := proxy.New(proxy.Options{Client: client, Users: userReg, Live: live.Get, Bus: bus})
	psrv.SetConsole(console.NewHandler(console.Deps{
		Users:      userReg,
		Devices:    devices,
		Settings:   func() config.OpencodeSettings { return live.Get().Settings.Opencode },
		Models:     psrv.OpencodeModels,
		Accounts:   reg.List,
		Candidates: rtr.Candidates,
		Now:        now,
	}))
	pts := httptest.NewServer(psrv.Handler())
	t.Cleanup(pts.Close)

	srv := New(Options{
		Token:    testToken,
		Registry: reg,
		Router:   rtr,
		Client:   client,
		Users:    userReg,
		Devices:  devices,
		Store:    st,
		Bus:      bus,
		Live:     live,
		Version:  "test",
		Save:     func() error { return nil },
	})
	ats := httptest.NewServer(srv.Handler())
	t.Cleanup(ats.Close)
	return &signinFixture{admin: ats, proxy: pts, users: userReg, devices: devices, bus: bus, live: live, advance: advance}
}

func decodeSigninJSON(t *testing.T, resp *http.Response, v any) {
	t.Helper()
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil && err != io.EOF {
		t.Fatalf("decode: %v", err)
	}
}

// startDeviceSignin runs opencode's first step against the proxy.
func (f *signinFixture) startDeviceSignin(t *testing.T) (deviceCode, userCode string) {
	t.Helper()
	resp, err := http.Post(f.proxy.URL+"/console/auth/device/code", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("device code: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("device code status = %d", resp.StatusCode)
	}
	var out struct {
		DeviceCode string `json:"device_code"`
		UserCode   string `json:"user_code"`
	}
	decodeSigninJSON(t, resp, &out)
	return out.DeviceCode, out.UserCode
}

// pollToken is one device-token poll; it returns the HTTP status and body.
func (f *signinFixture) pollToken(t *testing.T, deviceCode string) (int, map[string]any) {
	t.Helper()
	form := url.Values{
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		"device_code": {deviceCode},
	}
	resp, err := http.Post(f.proxy.URL+"/console/auth/device/token", "application/x-www-form-urlencoded", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatalf("token poll: %v", err)
	}
	var out map[string]any
	decodeSigninJSON(t, resp, &out)
	return resp.StatusCode, out
}

func (f *signinFixture) bearerGet(t *testing.T, base, path, token string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, base+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// TestApproveCreatesUserAndTokenWorks: start a sign-in, approve it for a new
// user, poll and get the tokens, then the token authorizes /v1/models.
func TestApproveCreatesUserAndTokenWorks(t *testing.T) {
	f := newSigninFixture(t)
	dc, uc := f.startDeviceSignin(t)

	resp := authReq(t, http.MethodPost, f.admin.URL+"/api/opencode/signins/approve", testToken,
		map[string]any{"userCode": uc, "newUserName": "laptop"})
	var approved struct {
		UserID string `json:"userID"`
	}
	decodeSigninJSON(t, resp, &approved)
	if resp.StatusCode != http.StatusOK || approved.UserID == "" {
		t.Fatalf("approve status = %d, userID = %q", resp.StatusCode, approved.UserID)
	}

	f.advance(3 * time.Second)
	status, body := f.pollToken(t, dc)
	access, _ := body["access_token"].(string)
	if status != http.StatusOK || access == "" {
		t.Fatalf("poll after approval: status %d, body keys %v", status, body)
	}
	if code := f.bearerGet(t, f.proxy.URL, "/v1/models", access); code != http.StatusOK {
		t.Fatalf("/v1/models with the sign-in token = %d, want 200", code)
	}

	// The approved user counts one sign-in in the admin list.
	resp = authReq(t, http.MethodGet, f.admin.URL+"/api/opencode/signins", testToken, nil)
	var list struct {
		Users []struct {
			ID             string `json:"id"`
			Name           string `json:"name"`
			ConsoleSignins int    `json:"consoleSignins"`
		} `json:"users"`
	}
	decodeSigninJSON(t, resp, &list)
	found := false
	for _, u := range list.Users {
		if u.ID == approved.UserID && u.Name == "laptop" && u.ConsoleSignins == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("users = %+v, want laptop with one console sign-in", list.Users)
	}
}

// TestSigninApproveValidation: an unknown code is 404 and creates no user;
// giving both or neither of userID and newUserName is 400; deny of an unknown
// code is 404.
func TestSigninApproveValidation(t *testing.T) {
	f := newSigninFixture(t)
	_, uc := f.startDeviceSignin(t)

	resp := authReq(t, http.MethodPost, f.admin.URL+"/api/opencode/signins/approve", testToken,
		map[string]any{"userCode": "ZZZZ-ZZZZ", "newUserName": "ghost"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown code = %d, want 404", resp.StatusCode)
	}
	if _, ok := f.users.FindByName("ghost"); ok {
		t.Fatal("unknown code must not create a user")
	}

	for _, body := range []map[string]any{
		{"userCode": uc},
		{"userCode": uc, "userID": "x", "newUserName": "y"},
	} {
		resp = authReq(t, http.MethodPost, f.admin.URL+"/api/opencode/signins/approve", testToken, body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("approve %v = %d, want 400", body, resp.StatusCode)
		}
	}

	resp = authReq(t, http.MethodPost, f.admin.URL+"/api/opencode/signins/deny", testToken, map[string]any{"userCode": "ZZZZ-ZZZZ"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("deny unknown = %d, want 404", resp.StatusCode)
	}

	resp = authReq(t, http.MethodPost, f.admin.URL+"/api/opencode/signins/deny", testToken, map[string]any{"userCode": uc})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("deny = %d, want 200", resp.StatusCode)
	}
}

// TestSigninEndpointsRejectDeviceTokens: a phone (device) token gets 403 on
// every sign-in route, and no sign-in is approved or revoked by it.
func TestSigninEndpointsRejectDeviceTokens(t *testing.T) {
	f := newSigninFixture(t)
	_, uc := f.startDeviceSignin(t)
	ts := f.admin
	_, devTok := createAPIToken(t, ts.URL, "phone")

	cases := []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/api/opencode/signins", nil},
		{http.MethodPost, "/api/opencode/signins/approve", map[string]any{"userCode": uc, "newUserName": "x"}},
		{http.MethodPost, "/api/opencode/signins/deny", map[string]any{"userCode": uc}},
		{http.MethodPost, "/api/users/nobody/console-revoke", nil},
		{http.MethodGet, "/api/opencode/connect", nil},
	}
	for _, c := range cases {
		resp := authReq(t, c.method, ts.URL+c.path, devTok, c.body)
		var out map[string]string
		decodeSigninJSON(t, resp, &out)
		if resp.StatusCode != http.StatusForbidden || out["error"] != "web login required" {
			t.Fatalf("%s %s with device token = %d %v, want 403 web login required", c.method, c.path, resp.StatusCode, out)
		}
	}
	if _, ok := f.users.FindByName("x"); ok {
		t.Fatal("device token created a user")
	}
	if got := f.devices.List(); len(got) != 1 {
		t.Fatalf("pending sign-ins = %d, want 1 (untouched)", len(got))
	}
}

// TestConsoleRevokeEndpoint: revoking a user's console tokens makes the access
// token 401 at once.
func TestConsoleRevokeEndpoint(t *testing.T) {
	f := newSigninFixture(t)
	dc, uc := f.startDeviceSignin(t)
	resp := authReq(t, http.MethodPost, f.admin.URL+"/api/opencode/signins/approve", testToken,
		map[string]any{"userCode": uc, "newUserName": "tablet"})
	var approved struct {
		UserID string `json:"userID"`
	}
	decodeSigninJSON(t, resp, &approved)
	f.advance(3 * time.Second)
	_, body := f.pollToken(t, dc)
	access, _ := body["access_token"].(string)
	if code := f.bearerGet(t, f.proxy.URL, "/console/api/user", access); code != http.StatusOK {
		t.Fatalf("before revoke: /console/api/user = %d, want 200", code)
	}

	resp = authReq(t, http.MethodPost, f.admin.URL+"/api/users/"+approved.UserID+"/console-revoke", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke = %d, want 200", resp.StatusCode)
	}
	if code := f.bearerGet(t, f.proxy.URL, "/console/api/user", access); code != http.StatusUnauthorized {
		t.Fatalf("after revoke: /console/api/user = %d, want 401", code)
	}

	resp = authReq(t, http.MethodPost, f.admin.URL+"/api/users/nobody/console-revoke", testToken, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("revoke unknown user = %d, want 404", resp.StatusCode)
	}
}

// TestConnectCommand: the connect answer uses PublicURL when set, else the
// request's host name with the proxy port.
func TestConnectCommand(t *testing.T) {
	f := newSigninFixture(t)

	resp := authReq(t, http.MethodGet, f.admin.URL+"/api/opencode/connect", testToken, nil)
	var derived struct {
		Server  string `json:"server"`
		Command string `json:"command"`
	}
	decodeSigninJSON(t, resp, &derived)
	if derived.Server != "http://127.0.0.1:4880/console" {
		t.Fatalf("derived server = %q", derived.Server)
	}
	if want := "opencode auth login opencode --method device --answer server=" + derived.Server; derived.Command != want {
		t.Fatalf("derived command = %q, want %q", derived.Command, want)
	}

	if _, err := f.live.Update(func(c *config.Config) error {
		c.Settings.Opencode.PublicURL = "http://192.168.1.144:4880"
		return nil
	}); err != nil {
		t.Fatalf("set publicURL: %v", err)
	}
	resp = authReq(t, http.MethodGet, f.admin.URL+"/api/opencode/connect", testToken, nil)
	var set struct {
		Server string `json:"server"`
	}
	decodeSigninJSON(t, resp, &set)
	if set.Server != "http://192.168.1.144:4880/console" {
		t.Fatalf("publicURL server = %q", set.Server)
	}
}

// TestSettingsOpencodePatchValidated: the opencode settings go through the
// settings API and its validation (a reserved provider id is 400).
func TestSettingsOpencodePatchValidated(t *testing.T) {
	f := newSigninFixture(t)

	resp := authReq(t, http.MethodPut, f.admin.URL+"/api/settings", testToken,
		map[string]any{"opencode": map[string]any{"providerID": "opencode"}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("providerID opencode = %d, want 400", resp.StatusCode)
	}

	resp = authReq(t, http.MethodPut, f.admin.URL+"/api/settings", testToken,
		map[string]any{"opencode": map[string]any{"providerID": "my-goproxy", "workspaceName": "Home"}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid opencode patch = %d, want 200", resp.StatusCode)
	}
	if got := f.live.Get().Settings.Opencode; got.ProviderID != "my-goproxy" || got.WorkspaceName != "Home" {
		t.Fatalf("opencode settings = %+v", got)
	}
}

// TestSigninPendingEventPublished: a new sign-in is announced on the event bus
// as opencode.signin.pending with its user code and IP.
func TestSigninPendingEventPublished(t *testing.T) {
	f := newSigninFixture(t)
	ch, cancel := f.bus.Subscribe()
	defer cancel()

	_, uc := f.startDeviceSignin(t)
	select {
	case e := <-ch:
		if e.Type != proxy.EventOpencodeSigninPending || e.UserCode != uc || e.IP != "127.0.0.1" {
			t.Fatalf("event = %+v, want opencode.signin.pending for %s from 127.0.0.1", e, uc)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no opencode.signin.pending event")
	}
}

// sseEventNames opens GET /api/events with the bearer and sends each event
// name on the returned channel until the stream ends or ctx is cancelled.
func sseEventNames(ctx context.Context, t *testing.T, url, bearer string) <-chan string {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("events status = %d", resp.StatusCode)
	}
	names := make(chan string, 64)
	go func() {
		defer close(names)
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if name, ok := strings.CutPrefix(sc.Text(), "event: "); ok {
				names <- name
			}
		}
	}()
	return names
}

// readUntil reads names until marker arrives and reports whether want was seen
// before it. ok is false when the stream ends or times out first.
func readUntil(names <-chan string, want, marker string) (sawWant, ok bool) {
	deadline := time.After(3 * time.Second)
	for {
		select {
		case n, open := <-names:
			if !open {
				return sawWant, false
			}
			if n == want {
				sawWant = true
			}
			if n == marker {
				return sawWant, true
			}
		case <-deadline:
			return sawWant, false
		}
	}
}

// TestSigninPendingNotDeliveredToDeviceToken: sign-in codes go to the web UI
// session only. A phone device token gets every other event but not
// opencode.signin.pending.
func TestSigninPendingNotDeliveredToDeviceToken(t *testing.T) {
	srv, _, _, _, bus, live := buildAdmin(t)
	const device = "gpx_device-test-token"
	if _, err := live.Update(func(c *config.Config) error {
		c.APITokens = append(c.APITokens, config.APIToken{
			ID: "phone-1", Name: "phone", Hash: config.HashAPIToken(device), CreatedAt: time.Now(),
		})
		return nil
	}); err != nil {
		t.Fatalf("add device token: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	sess := sessionFromLogin(t, ts)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	web := sseEventNames(ctx, t, ts.URL+"/api/events", sess)
	phone := sseEventNames(ctx, t, ts.URL+"/api/events", device)
	if _, ok := readUntil(web, "state", "state"); !ok {
		t.Fatal("no snapshot on the web stream")
	}
	if _, ok := readUntil(phone, "state", "state"); !ok {
		t.Fatal("no snapshot on the device stream")
	}

	bus.Publish(proxy.Event{Type: proxy.EventOpencodeSigninPending, UserCode: "ABCD-EFGH", IP: "10.0.0.9"})
	bus.Publish(proxy.Event{Type: "quota.updated", AccountID: "marker"})

	webSaw, ok := readUntil(web, proxy.EventOpencodeSigninPending, "quota.updated")
	if !ok || !webSaw {
		t.Fatal("web session did not receive opencode.signin.pending")
	}
	phoneSaw, ok := readUntil(phone, proxy.EventOpencodeSigninPending, "quota.updated")
	if !ok {
		t.Fatal("device stream did not reach the marker event")
	}
	if phoneSaw {
		t.Fatal("device token received opencode.signin.pending")
	}
}

// A phone opens its event stream with a one-time ticket it minted with its
// token, so the ticket must remember it was a phone.
func TestSigninPendingNotDeliveredToDeviceTicket(t *testing.T) {
	srv, _, _, _, bus, live := buildAdmin(t)
	const device = "gpx_device-test-token"
	if _, err := live.Update(func(c *config.Config) error {
		c.APITokens = append(c.APITokens, config.APIToken{
			ID: "phone-1", Name: "phone", Hash: config.HashAPIToken(device), CreatedAt: time.Now(),
		})
		return nil
	}); err != nil {
		t.Fatalf("add device token: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp := authReq(t, http.MethodPost, ts.URL+"/api/auth/sse-ticket", device, nil)
	var tk struct {
		Ticket string `json:"ticket"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tk); err != nil || tk.Ticket == "" {
		t.Fatalf("mint ticket: %d %v", resp.StatusCode, err)
	}
	_ = resp.Body.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	phone := sseEventNames(ctx, t, ts.URL+"/api/events?ticket="+tk.Ticket, "")
	if _, ok := readUntil(phone, "state", "state"); !ok {
		t.Fatal("no snapshot on the device stream")
	}
	bus.Publish(proxy.Event{Type: proxy.EventOpencodeSigninPending, UserCode: "ABCD-EFGH", IP: "10.0.0.9"})
	bus.Publish(proxy.Event{Type: "quota.updated", AccountID: "marker"})
	saw, ok := readUntil(phone, proxy.EventOpencodeSigninPending, "quota.updated")
	if !ok {
		t.Fatal("device stream did not reach the marker event")
	}
	if saw {
		t.Fatal("device ticket received opencode.signin.pending")
	}
}
