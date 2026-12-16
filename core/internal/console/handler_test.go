package console

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
	"github.com/goproxy/goproxy-core/internal/users"
)

const (
	testAdmin   = "http://admin.test:4881"
	grantDevice = "urn:ietf:params:oauth:grant-type:device_code"
	testRemote  = "203.0.113.7:50000"
)

var userCodeRe = regexp.MustCompile(`^[A-HJ-NP-Z2-9]{4}-[A-HJ-NP-Z2-9]{4}$`)

// fixture wires a real users.Registry and DeviceStore to the handler. The
// settings, models, accounts and candidates are read through closures, so a
// test can change them after the handler is built.
type fixture struct {
	t        *testing.T
	clock    *fakeClock
	users    *users.Registry
	devices  *DeviceStore
	userID   string
	settings config.OpencodeSettings
	accts    []accounts.Account
	models   []Model
	cands    map[string][]string
	h        http.Handler
	pcModels map[string][]string // user id -> the PC's own list
	machines []config.Machine    // Remote PCs, for the wait-for-first-answer value
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, clock: newFakeClock(), users: users.NewRegistry(), cands: map[string][]string{}}
	u, _, err := f.users.Create("Alice Dev", true, 0, 0, 0, nil, nil)
	must(t, err)
	f.userID = u.ID
	f.devices = NewDeviceStore(f.users.AddConsoleToken, f.clock.Now)

	base := f.clock.Now()
	f.accts = []accounts.Account{
		{
			ID: "acc-1", Name: "acc-1", Enabled: true, Provider: config.ProviderOpenCode,
			Quota: quota.Usage{
				Rolling: quota.Window{Status: "ok", Percent: 25, ResetsAt: base.Add(3 * time.Hour)},
				Weekly:  quota.Window{Status: "ok", Percent: 50, ResetsAt: base.Add(72 * time.Hour)},
				Monthly: quota.Window{Status: "ok", Percent: 10, ResetsAt: base.Add(20 * 24 * time.Hour)},
			},
		},
		{
			ID: "acc-2", Name: "acc-2", Enabled: true, Provider: config.ProviderOpenCode,
			Quota: quota.Usage{
				Rolling: quota.Window{Status: "ok", Percent: 75, ResetsAt: base.Add(2 * time.Hour)},
				Weekly:  quota.Window{Status: "ok", Percent: 0, ResetsAt: base.Add(96 * time.Hour)},
				Monthly: quota.Window{Status: "ok", Percent: 0, ResetsAt: base.Add(25 * 24 * time.Hour)},
			},
		},
	}
	f.models = []Model{
		{ID: "model-a", Name: "Model A", Context: 200000, Output: 8000, InputUSD: 0.5, OutputUSD: 2,
			CacheReadUSD: 0.1, CacheWriteUSD: 0.625, Tools: true, Efforts: []string{"low", "high"}},
		{ID: "model-b", Name: "Model B", Context: 128000, Output: 4096, InputUSD: 1, OutputUSD: 3, Vision: true},
		{ID: "model-free", Name: "Free", Context: 32000},
		{ID: "model-orphan", Name: "Orphan", Context: 32000, InputUSD: 1, OutputUSD: 1},
	}
	f.cands["model-a"] = []string{"acc-1"}
	f.cands["model-b"] = []string{"acc-1", "acc-2"}
	f.cands["model-free"] = []string{"acc-1"}

	f.h = NewHandler(Deps{
		PCModels: func(uid string) ([]string, bool) { ids, ok := f.pcModels[uid]; return ids, ok },
		HeaderTimeout: func(uid string) int {
			return config.UserHeaderTimeoutSec(f.settings.Resolved(), f.machines, uid)
		},
		Users:    f.users,
		Devices:  f.devices,
		Settings: func() config.OpencodeSettings { return f.settings.Resolved() },
		Models:   func(context.Context) []Model { return f.models },
		Accounts: func() []accounts.Account { return f.accts },
		Candidates: func(model string) []string {
			return f.cands[model]
		},
		AdminURL: func(*http.Request) string { return testAdmin },
		Now:      f.clock.Now,
	})
	return f
}

// do sends a request to the handler from the default test address.
func (f *fixture) do(method, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	return f.doFrom(testRemote, method, target, body, headers)
}

func (f *fixture) doFrom(remote, method, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, "http://console.test"+target, strings.NewReader(body))
	req.RemoteAddr = remote
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

var jsonHeader = map[string]string{"Content-Type": "application/json"}

type codeReply struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri_complete"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

type tokenReply struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	OrgID        string `json:"org_id"`
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
}

func expectStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, want, rec.Body.String())
	}
}

func expectError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	expectStatus(t, rec, status)
	var e map[string]string
	decodeBody(t, rec, &e)
	if e["error"] != code {
		t.Fatalf("error = %q, want %q", e["error"], code)
	}
}

// startCode opens a sign-in over HTTP and returns the device and user codes.
func (f *fixture) startCode(remote string) (deviceCode, userCode string) {
	f.t.Helper()
	rec := f.doFrom(remote, "POST", pathDeviceCode, `{"client_id":"opencode-cli","supports_org_scope":true}`, jsonHeader)
	expectStatus(f.t, rec, http.StatusOK)
	var c codeReply
	decodeBody(f.t, rec, &c)
	return c.DeviceCode, c.UserCode
}

// signIn runs a whole sign-in: code, approval, then the approved poll.
func (f *fixture) signIn() (access, refresh string) {
	f.t.Helper()
	dc, uc := f.startCode(testRemote)
	must(f.t, f.devices.Approve(uc, f.userID, "test"))
	f.clock.Advance(3 * time.Second)
	rec := f.do("POST", pathDeviceToken, `{"grant_type":"`+grantDevice+`","device_code":"`+dc+`"}`, jsonHeader)
	expectStatus(f.t, rec, http.StatusOK)
	var tr tokenReply
	decodeBody(f.t, rec, &tr)
	return tr.AccessToken, tr.RefreshToken
}

type recordedRequest struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers"`
	Body    map[string]any    `json:"body"`
}

func TestReplayRecordedOpencodeSignIn(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/opencode-console/requests.json")
	must(t, err)
	var reqs []recordedRequest
	must(t, json.Unmarshal(raw, &reqs))

	f := newFixture(t)
	var deviceCode, userCode, access string
	fill := func(s string) string {
		return strings.NewReplacer("<device_code>", deviceCode, "<access_token>", access, "<org_id>", OrgID).Replace(s)
	}

	for _, rq := range reqs {
		// The inference call goes to the proxy listener, not to this handler.
		if !strings.HasPrefix(rq.Path, "/console/") && !strings.HasPrefix(rq.Path, "/zen/") {
			continue
		}
		headers := map[string]string{"Content-Type": "application/json"}
		for k, v := range rq.Headers {
			headers[k] = fill(v)
		}
		body := ""
		if rq.Body != nil {
			for k, v := range rq.Body {
				if s, ok := v.(string); ok {
					rq.Body[k] = fill(s)
				}
			}
			b, err := json.Marshal(rq.Body)
			must(t, err)
			body = string(b)
		}
		send := func() *httptest.ResponseRecorder {
			return f.do(rq.Method, rq.Path, body, headers)
		}

		switch rq.Path {
		case pathDeviceCode:
			rec := send()
			expectStatus(t, rec, http.StatusOK)
			var c codeReply
			decodeBody(t, rec, &c)
			if c.DeviceCode == "" || !userCodeRe.MatchString(c.UserCode) {
				t.Fatalf("bad code reply: %+v", c)
			}
			if c.ExpiresIn != 600 || c.Interval != 2 {
				t.Fatalf("expires_in/interval = %d/%d, want 600/2", c.ExpiresIn, c.Interval)
			}
			if want := testAdmin + "/#opencode-approve?code=" + c.UserCode; c.VerificationURI != want {
				t.Fatalf("verification_uri_complete = %q, want %q", c.VerificationURI, want)
			}
			deviceCode, userCode = c.DeviceCode, c.UserCode

		case pathDeviceToken:
			expectError(t, send(), http.StatusBadRequest, "authorization_pending")
			must(t, f.devices.Approve(userCode, f.userID, "replay"))
			f.clock.Advance(3 * time.Second)
			rec := send()
			expectStatus(t, rec, http.StatusOK)
			var tr tokenReply
			decodeBody(t, rec, &tr)
			if tr.AccessToken == "" || tr.RefreshToken == "" || tr.ExpiresIn != 315360000 || tr.OrgID != OrgID {
				t.Fatalf("bad token reply: %+v", tr)
			}
			access = tr.AccessToken

		case "/console/api/user":
			rec := send()
			expectStatus(t, rec, http.StatusOK)
			var u struct {
				ID    string `json:"id"`
				Email string `json:"email"`
			}
			decodeBody(t, rec, &u)
			if u.ID != f.userID || u.Email != "alice-dev@goproxy.local" {
				t.Fatalf("user = %+v", u)
			}

		case "/console/api/orgs":
			rec := send()
			expectStatus(t, rec, http.StatusOK)
			var orgs []map[string]string
			decodeBody(t, rec, &orgs)
			if len(orgs) != 1 || orgs[0]["id"] != OrgID || orgs[0]["name"] != "GoProxy" {
				t.Fatalf("orgs = %v", orgs)
			}

		case "/console/api/v2/config":
			rec := send()
			expectStatus(t, rec, http.StatusOK)
			var doc map[string]any
			decodeBody(t, rec, &doc)
			providers := doc["providers"].(map[string]any)
			gp := providers["goproxy"].(map[string]any)
			settings := gp["settings"].(map[string]any)
			if settings["baseURL"] != "http://console.test/v1" {
				t.Fatalf("baseURL = %v", settings["baseURL"])
			}
			if models := gp["models"].(map[string]any); models["model-a"] == nil {
				t.Fatalf("config models = %v", models)
			}

		case "/console/api/policies/current-budgets":
			rec := send()
			expectStatus(t, rec, http.StatusOK)
			var items []map[string]any
			decodeBody(t, rec, &items)
			if len(items) != 2 {
				t.Fatalf("budgets = %d items, want 2 (model-a, model-b)", len(items))
			}
			for _, it := range items {
				if it["scope"] != "combined" || it["shared"] != true {
					t.Fatalf("budget item shape = %v", it)
				}
			}

		case "/zen/go/v1/usage":
			rec := send()
			expectStatus(t, rec, http.StatusOK)
			var out struct {
				Usage map[string]map[string]any `json:"usage"`
			}
			decodeBody(t, rec, &out)
			for _, k := range []string{"rolling", "weekly", "monthly"} {
				if _, ok := out.Usage[k]["status"]; !ok {
					t.Fatalf("usage.%s missing: %v", k, out.Usage)
				}
			}

		default:
			t.Fatalf("unexpected recorded route %s", rq.Path)
		}
	}
}

func TestTokenRefreshAndRevoke(t *testing.T) {
	f := newFixture(t)
	access, refresh := f.signIn()

	rec := f.do("POST", pathDeviceToken, `{"grant_type":"refresh_token","refresh_token":"`+refresh+`"}`, jsonHeader)
	expectStatus(t, rec, http.StatusOK)
	var tr tokenReply
	decodeBody(t, rec, &tr)
	if tr.AccessToken == "" || tr.RefreshToken == "" || tr.RefreshToken == refresh {
		t.Fatalf("refresh reply = %+v", tr)
	}
	// Older pairs stay valid after a refresh.
	expectStatus(t, f.do("GET", "/console/api/user", "", bearer(access)), http.StatusOK)

	must(t, f.users.ClearConsoleTokens(f.userID))

	for _, rt := range []string{refresh, tr.RefreshToken} {
		rec = f.do("POST", pathDeviceToken, `{"grant_type":"refresh_token","refresh_token":"`+rt+`"}`, jsonHeader)
		expectError(t, rec, http.StatusBadRequest, "invalid_grant")
	}
	for _, at := range []string{access, tr.AccessToken} {
		rec = f.do("GET", "/console/api/user", "", bearer(at))
		expectStatus(t, rec, http.StatusUnauthorized)
		if !strings.Contains(rec.Body.String(), `"_tag":"Unauthorized"`) {
			t.Fatalf("401 body = %s", rec.Body.String())
		}
	}
}

func TestDeviceCodeRateLimitedIs429(t *testing.T) {
	f := newFixture(t)
	for i := 0; i < 10; i++ {
		rec := f.do("POST", pathDeviceCode, `{}`, jsonHeader)
		expectStatus(t, rec, http.StatusOK)
	}
	expectError(t, f.do("POST", pathDeviceCode, `{}`, jsonHeader), http.StatusTooManyRequests, "slow_down")

	// Another IP is not limited.
	expectStatus(t, f.doFrom("198.51.100.9:1234", "POST", pathDeviceCode, `{}`, jsonHeader), http.StatusOK)
}

func TestDeviceTokenErrorMapping(t *testing.T) {
	f := newFixture(t)
	dc, uc := f.startCode(testRemote)
	body := `{"grant_type":"` + grantDevice + `","device_code":"` + dc + `"}`
	expectError(t, f.do("POST", pathDeviceToken, body, jsonHeader), http.StatusBadRequest, "authorization_pending")

	must(t, f.devices.Deny(uc))
	f.clock.Advance(3 * time.Second)
	expectError(t, f.do("POST", pathDeviceToken, body, jsonHeader), http.StatusBadRequest, "access_denied")

	expectError(t, f.do("POST", pathDeviceToken, `{"grant_type":"`+grantDevice+`","device_code":"nope"}`, jsonHeader),
		http.StatusBadRequest, "expired_token")
}

func TestFormBodiesAccepted(t *testing.T) {
	f := newFixture(t)
	form := map[string]string{"Content-Type": "application/x-www-form-urlencoded"}
	rec := f.do("POST", pathDeviceCode, "client_id=opencode-cli", form)
	expectStatus(t, rec, http.StatusOK)
	var c codeReply
	decodeBody(t, rec, &c)
	must(t, f.devices.Approve(c.UserCode, f.userID, "form"))
	f.clock.Advance(3 * time.Second)

	rec = f.do("POST", pathDeviceToken, "grant_type="+grantDevice+"&device_code="+c.DeviceCode, form)
	expectStatus(t, rec, http.StatusOK)
	var tr tokenReply
	decodeBody(t, rec, &tr)
	if tr.AccessToken == "" {
		t.Fatalf("no access token in %s", rec.Body.String())
	}
}

func TestUsage403WithoutWindows(t *testing.T) {
	f := newFixture(t)
	access, _ := f.signIn()
	f.accts = []accounts.Account{{ID: "bare", Enabled: true, Provider: config.ProviderOpenCode}}
	expectError(t, f.do("GET", "/zen/go/v1/usage", "", bearer(access)), http.StatusForbidden, "no usage windows")
}

func TestUsageUnauthorized(t *testing.T) {
	f := newFixture(t)
	expectError(t, f.do("GET", "/zen/go/v1/usage", "", bearer("nope")), http.StatusUnauthorized, "unauthorized")
}

func TestUsagePoolMeters(t *testing.T) {
	f := newFixture(t)
	access, _ := f.signIn()
	rec := f.do("GET", "/zen/go/v1/usage", "", bearer(access))
	expectStatus(t, rec, http.StatusOK)
	var out struct {
		Usage map[string]struct {
			Status   string  `json:"status"`
			Percent  float64 `json:"percent"`
			ResetsAt string  `json:"resetsAt"`
		} `json:"usage"`
	}
	decodeBody(t, rec, &out)
	// Rolling: (25% of $12 + 75% of $12) / $24 = 50%.
	if r := out.Usage["rolling"]; r.Status != "ok" || r.Percent != 50 {
		t.Fatalf("rolling = %+v", r)
	}
	if _, err := time.Parse(time.RFC3339, out.Usage["weekly"].ResetsAt); err != nil {
		t.Fatalf("weekly resetsAt %q: %v", out.Usage["weekly"].ResetsAt, err)
	}
}

func TestUsageLimitedMeter(t *testing.T) {
	f := newFixture(t)
	access, _ := f.signIn()
	limited := quota.Window{Status: "rate-limited", Percent: 100, ResetsAt: f.clock.Now().Add(time.Hour)}
	f.accts[0].Quota.Rolling = limited
	f.accts[1].Quota.Rolling = limited

	rec := f.do("GET", "/zen/go/v1/usage", "", bearer(access))
	expectStatus(t, rec, http.StatusOK)
	var out struct {
		Usage map[string]map[string]any `json:"usage"`
	}
	decodeBody(t, rec, &out)
	if out.Usage["rolling"]["status"] != "rate-limited" {
		t.Fatalf("rolling = %v", out.Usage["rolling"])
	}
}

func TestBudgetsUseModelCandidatesOnly(t *testing.T) {
	f := newFixture(t)
	access, _ := f.signIn()
	rec := f.do("GET", "/console/api/policies/current-budgets", "", bearer(access))
	expectStatus(t, rec, http.StatusOK)
	var items []struct {
		RuleID       string  `json:"ruleID"`
		LimitDollars float64 `json:"limitDollars"`
		SpentDollars float64 `json:"spentDollars"`
	}
	decodeBody(t, rec, &items)

	byRule := map[string]float64{}
	for _, it := range items {
		byRule[it.RuleID] = it.LimitDollars
	}
	// model-a is served by acc-1 only: 12 USD rolling, not the pool's 24.
	if got := byRule["goproxy:model-a"]; got != 12 {
		t.Fatalf("model-a limit = %v, want 12", got)
	}
	if got := byRule["goproxy:model-b"]; got != 24 {
		t.Fatalf("model-b limit = %v, want 24", got)
	}
}

func TestBudgetsSkipFreeModels(t *testing.T) {
	f := newFixture(t)
	access, _ := f.signIn()
	rec := f.do("GET", "/console/api/policies/current-budgets", "", bearer(access))
	expectStatus(t, rec, http.StatusOK)
	var items []map[string]any
	decodeBody(t, rec, &items)
	for _, it := range items {
		if it["ruleID"] == "goproxy:model-free" || it["ruleID"] == "goproxy:model-orphan" {
			t.Fatalf("unexpected budget %v", it)
		}
	}
}

func TestConfigBaseURLFromHostOrPublicURL(t *testing.T) {
	f := newFixture(t)
	access, _ := f.signIn()

	base := func() string {
		rec := f.do("GET", "/console/api/v2/config", "", bearer(access))
		expectStatus(t, rec, http.StatusOK)
		var doc struct {
			Providers map[string]struct {
				Settings struct {
					BaseURL string `json:"baseURL"`
				} `json:"settings"`
			} `json:"providers"`
		}
		decodeBody(t, rec, &doc)
		return doc.Providers["goproxy"].Settings.BaseURL
	}

	if got := base(); got != "http://console.test/v1" {
		t.Fatalf("host baseURL = %q", got)
	}
	f.settings.PublicURL = "https://gp.example.com/"
	if got := base(); got != "https://gp.example.com/v1" {
		t.Fatalf("publicURL baseURL = %q", got)
	}
}

func TestActivityOverviewRedirects(t *testing.T) {
	f := newFixture(t)
	rec := f.do("GET", "/console/org_1/activity/overview", "", nil)
	expectStatus(t, rec, http.StatusFound)
	if loc := rec.Header().Get("Location"); loc != testAdmin+"/#statistics" {
		t.Fatalf("Location = %q", loc)
	}
}

func TestUnknownConsolePath404(t *testing.T) {
	f := newFixture(t)
	expectError(t, f.do("GET", "/console/nope", "", nil), http.StatusNotFound, "not found")
	expectError(t, f.do("POST", "/console/api/user", "", nil), http.StatusNotFound, "not found")
}

// A PC with its own model list gets that list, in the config and in the
// per-model limits; other PCs follow the general one.
func TestPCModelListWinsOverGeneralList(t *testing.T) {
	f := newFixture(t)
	f.models[1].Aliases = []string{"commandcode/v/model-b"}
	f.settings.Models, f.settings.ModelsSet = []string{"model-a"}, true
	access, _ := f.signIn()
	listed := func() []string {
		rec := f.do("GET", "/console/api/v2/config", "", bearer(access))
		expectStatus(t, rec, http.StatusOK)
		var doc struct {
			Providers map[string]struct {
				Models map[string]any `json:"models"`
			} `json:"providers"`
		}
		decodeBody(t, rec, &doc)
		var ids []string
		for id := range doc.Providers["goproxy"].Models {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		return ids
	}
	if got := listed(); !slices.Equal(got, []string{"model-a"}) {
		t.Fatalf("general list = %v", got)
	}
	f.pcModels = map[string][]string{f.userID: {"commandcode/v/model-b", "model-free"}}
	if got := listed(); !slices.Equal(got, []string{"model-b", "model-free"}) {
		t.Fatalf("PC list = %v", got)
	}
	rec := f.do("GET", "/console/api/policies/current-budgets", "", bearer(access))
	expectStatus(t, rec, http.StatusOK)
	var items []struct {
		RuleID string `json:"ruleID"`
	}
	decodeBody(t, rec, &items)
	if len(items) != 1 || items[0].RuleID != "goproxy:model-b" {
		t.Fatalf("budgets = %+v", items)
	}
}

func TestConfigHeaderTimeoutFollowsPCAndGeneral(t *testing.T) {
	f := newFixture(t)
	f.settings.HeaderTimeoutSec = 300
	f.machines = []config.Machine{{ID: "m1", ConsoleUserID: f.userID, HeaderTimeoutSec: 1200}}

	timeoutFor := func(token string) float64 {
		t.Helper()
		rec := f.do("GET", "/console/api/v2/config", "", bearer(token))
		expectStatus(t, rec, http.StatusOK)
		var doc struct {
			Providers map[string]struct {
				Settings struct {
					HeaderTimeout float64 `json:"headerTimeout"`
				} `json:"settings"`
			} `json:"providers"`
		}
		decodeBody(t, rec, &doc)
		return doc.Providers["goproxy"].Settings.HeaderTimeout
	}

	access, _ := f.signIn()
	if got := timeoutFor(access); got != 1200000 {
		t.Fatalf("PC with its own value: headerTimeout = %v, want 1200000", got)
	}

	// A user that belongs to no PC gets the general value.
	other, _, err := f.users.Create("Bob Laptop", true, 0, 0, 0, nil, nil)
	must(t, err)
	otherTok, _, err := f.users.AddConsoleToken(other.ID, "laptop")
	must(t, err)
	if got := timeoutFor(otherTok); got != 300000 {
		t.Fatalf("user of no PC: headerTimeout = %v, want the general 300000", got)
	}

	// The PC without its own value follows the general value too.
	f.machines[0].HeaderTimeoutSec = 0
	if got := timeoutFor(access); got != 300000 {
		t.Fatalf("PC without its own value: headerTimeout = %v, want 300000", got)
	}
}
