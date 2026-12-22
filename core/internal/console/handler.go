package console

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/usagepool"
	"github.com/goproxy/goproxy-core/internal/users"
)

// OrgID is the single organization GoProxy reports to opencode.
const OrgID = "org_goproxy"

const (
	pathDeviceCode         = "/console/auth/device/code"
	pathDeviceToken        = "/console/auth/device/token"
	deviceCodeLifetimeSecs = 600
	devicePollIntervalSecs = 2
	tokenLifetimeSecs      = 315360000 // 10 years
	grantDeviceCode        = "urn:ietf:params:oauth:grant-type:device_code"
	grantRefreshToken      = "refresh_token"
	maxFormBodyBytes       = 64 << 10
	budgetFallbackWindow   = 5 * time.Hour
)

// Deps are the handler's collaborators. The func fields are read on every
// request, so the daemon can change settings and accounts at runtime.
type Deps struct {
	// PCModels is the model list chosen for the PC that signs in as a user
	// (Remote PCs → Models); set is false when it follows the general list.
	PCModels  func(userID string) (models []string, set bool) // may be nil
	CompactAt func(userID, model string) int                  // may be nil
	// HeaderTimeout is the seconds opencode waits for the first answer when it
	// signs in as userID (config.UserHeaderTimeoutSec); nil: the general value.
	HeaderTimeout func(userID string) int
	Users         *users.Registry
	Devices       *DeviceStore
	Settings      func() config.OpencodeSettings    // already Resolved()
	Models        func(ctx context.Context) []Model // full list; the handler applies the Show-in-opencode filter
	Accounts      func() []accounts.Account
	Candidates    func(model string) []string  // router.Candidates: account IDs
	AdminURL      func(r *http.Request) string // e.g. "http://192.168.1.144:4881"
	Now           func() time.Time
	Log           func(format string, args ...any) // may be nil
}

type handler struct {
	d Deps
}

// NewHandler serves the OpenCode-Console-compatible routes. The caller routes
// /console/ and /zen/go/v1/usage to it. Other paths get 404.
func NewHandler(d Deps) http.Handler {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Settings == nil {
		d.Settings = func() config.OpencodeSettings { return config.OpencodeSettings{} }
	}
	if d.Models == nil {
		d.Models = func(context.Context) []Model { return nil }
	}
	if d.Accounts == nil {
		d.Accounts = func() []accounts.Account { return nil }
	}
	if d.Candidates == nil {
		d.Candidates = func(string) []string { return nil }
	}
	if d.AdminURL == nil {
		d.AdminURL = func(r *http.Request) string { return "http://" + r.Host }
	}
	return &handler{d: d}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case p == "/zen/go/v1/usage" && r.Method == http.MethodGet:
		h.usage(w, r)
	case p == pathDeviceCode && r.Method == http.MethodPost:
		h.deviceCode(w, r)
	case p == pathDeviceToken && r.Method == http.MethodPost:
		h.deviceToken(w, r)
	case p == "/console/api/user" && r.Method == http.MethodGet:
		h.user(w, r)
	case p == "/console/api/orgs" && r.Method == http.MethodGet:
		h.orgs(w, r)
	case p == "/console/api/v2/config" && r.Method == http.MethodGet:
		h.config(w, r)
	case p == "/console/api/policies/current-budgets" && r.Method == http.MethodGet:
		h.budgets(w, r)
	case r.Method == http.MethodGet && isActivityOverview(p):
		http.Redirect(w, r, h.d.AdminURL(r)+"/#statistics", http.StatusFound)
	default:
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	}
}

// deviceCode starts a sign-in. The body (JSON or form) is not needed: its
// client_id is ignored.
func (h *handler) deviceCode(w http.ResponseWriter, r *http.Request) {
	dc, uc, err := h.d.Devices.Start(clientIP(r), r.UserAgent())
	if errors.Is(err, ErrRateLimited) {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "slow_down"})
		return
	}
	if err != nil {
		h.logf("console: device code failed: %v", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "server_error"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"device_code":               dc,
		"user_code":                 uc,
		"verification_uri_complete": h.d.AdminURL(r) + "/#opencode-approve?code=" + uc,
		"expires_in":                deviceCodeLifetimeSecs,
		"interval":                  devicePollIntervalSecs,
	})
}

// deviceToken answers the device-token grant and the refresh grant.
func (h *handler) deviceToken(w http.ResponseWriter, r *http.Request) {
	params, ok := readParams(w, r)
	if !ok {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	switch params["grant_type"] {
	case grantDeviceCode:
		dc := params["device_code"]
		if dc == "" {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		res := h.d.Devices.Poll(dc)
		switch res.Status {
		case PollApproved:
			writeJSON(w, http.StatusOK, tokenPayload(res.Access, res.Refresh))
		case PollSlowDown:
			writeOAuthError(w, http.StatusBadRequest, "slow_down")
		case PollDenied:
			writeOAuthError(w, http.StatusBadRequest, "access_denied")
		case PollExpired:
			writeOAuthError(w, http.StatusBadRequest, "expired_token")
		default:
			writeOAuthError(w, http.StatusBadRequest, "authorization_pending")
		}

	case grantRefreshToken:
		access, refresh, userID, err := h.d.Users.RefreshConsoleToken(params["refresh_token"])
		if errors.Is(err, users.ErrInvalidGrant) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		if err != nil {
			h.logf("console: refresh failed: %v", err)
			writeOAuthError(w, http.StatusInternalServerError, "server_error")
			return
		}
		h.logf("console: token refreshed for user %s", userID)
		writeJSON(w, http.StatusOK, tokenPayload(access, refresh))

	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type")
	}
}

func (h *handler) user(w http.ResponseWriter, r *http.Request) {
	id, ok := h.authUser(r)
	if !ok {
		writeUnauthorized(w)
		return
	}
	u, ok := h.d.Users.Get(id)
	if !ok {
		writeUnauthorized(w)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "email": emailFor(u.Name)})
}

func (h *handler) orgs(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.authUser(r); !ok {
		writeUnauthorized(w)
		return
	}
	writeJSON(w, http.StatusOK, []map[string]string{
		{"id": OrgID, "name": h.settings().WorkspaceName},
	})
}

func (h *handler) config(w http.ResponseWriter, r *http.Request) {
	uid, ok := h.authUser(r)
	if !ok {
		writeUnauthorized(w)
		return
	}
	s := h.settings()
	base := s.PublicURL
	if base == "" {
		base = "http://" + r.Host
	}
	models := h.d.ModelsFor(r.Context(), uid, s)
	var compactAt func(Model) int
	if h.d.CompactAt != nil {
		compactAt = func(m Model) int { return h.d.CompactAt(uid, m.ID) }
	}
	writeJSON(w, http.StatusOK, ConfigDocumentWithCompaction(s, base, models, h.headerTimeout(uid, s), compactAt))
}

// budgets returns one dollar limit per priced model that has candidate
// accounts with a usable window.
func (h *handler) budgets(w http.ResponseWriter, r *http.Request) {
	uid, ok := h.authUser(r)
	if !ok {
		writeUnauthorized(w)
		return
	}
	s := h.settings()
	now := h.d.Now()
	all := h.d.Accounts()

	items := []map[string]any{}
	for _, m := range h.d.ModelsFor(r.Context(), uid, s) {
		if m.InputUSD <= 0 && m.OutputUSD <= 0 {
			continue
		}
		cands := map[string]bool{}
		for _, id := range h.d.Candidates(m.ID) {
			cands[id] = true
		}
		var windows []usagepool.AccountWindows
		for _, a := range all {
			if cands[a.ID] {
				windows = append(windows, usagepool.FromAccount(a, now))
			}
		}
		b := usagepool.ForAccounts(windows, now)
		if !b.OK {
			continue
		}
		resets := b.ResetsAt
		if resets.IsZero() {
			resets = now.Add(budgetFallbackWindow)
		}
		items = append(items, map[string]any{
			"ruleID":       "goproxy:" + m.ID,
			"limitDollars": b.LimitUSD,
			"spentDollars": b.SpentUSD,
			"scope":        "combined",
			"per":          "set",
			"coverage":     "models",
			"models": []map[string]string{
				{"providerID": s.ProviderID, "modelID": m.ID, "name": m.Name},
			},
			"vendors":  []string{},
			"picked":   false,
			"shared":   true,
			"resetsAt": resets.UTC().Format(time.RFC3339),
		})
	}
	writeJSON(w, http.StatusOK, items)
}

// usage reports the pool-wide meters over all accounts.
func (h *handler) usage(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.authUser(r); !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	now := h.d.Now()
	var windows []usagepool.AccountWindows
	for _, a := range h.d.Accounts() {
		windows = append(windows, usagepool.FromAccount(a, now))
	}
	m := usagepool.Pool(windows, now)
	if !m.Any() {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "no usage windows"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"usage": map[string]any{
			"rolling": meterJSON(m.Rolling, usagepool.Rolling, now),
			"weekly":  meterJSON(m.Weekly, usagepool.Weekly, now),
			"monthly": meterJSON(m.Monthly, usagepool.Monthly, now),
		},
	})
}

// authUser resolves the Bearer token to a user id.
func (h *handler) authUser(r *http.Request) (string, bool) {
	const prefix = "bearer "
	ah := r.Header.Get("Authorization")
	if len(ah) < len(prefix) || !strings.EqualFold(ah[:len(prefix)], prefix) {
		return "", false
	}
	id := h.d.Users.ByToken(strings.TrimSpace(ah[len(prefix):]))
	return id, id != ""
}

// ModelsFor is the list opencode gets when it signs in as userID: the PC's
// own choice when it has one, else the general list in s.
func (d Deps) ModelsFor(ctx context.Context, userID string, s config.OpencodeSettings) []Model {
	if d.PCModels != nil {
		if ids, set := d.PCModels(userID); set {
			s.Models, s.ModelsSet = ids, true
		}
	}
	return FilterModels(s, d.Models(ctx))
}

// headerTimeout is the wait in seconds for opencode signed in as uid.
func (h *handler) headerTimeout(uid string, s config.OpencodeSettings) int {
	if h.d.HeaderTimeout != nil {
		return h.d.HeaderTimeout(uid)
	}
	return s.EffectiveHeaderTimeoutSec()
}

func (h *handler) settings() config.OpencodeSettings {
	return h.d.Settings().Resolved()
}

func (h *handler) logf(format string, args ...any) {
	if h.d.Log != nil {
		h.d.Log(format, args...)
	}
}

func meterJSON(m usagepool.Meter, slot usagepool.Slot, now time.Time) map[string]any {
	status := "ok"
	if m.Limited {
		status = "rate-limited"
	}
	resets := m.ResetsAt
	if resets.IsZero() {
		resets = now.Add(slot.Duration())
	}
	return map[string]any{
		"status":   status,
		"percent":  m.Percent,
		"resetsAt": resets.UTC().Format(time.RFC3339),
	}
}

func tokenPayload(access, refresh string) map[string]any {
	return map[string]any{
		"access_token":  access,
		"refresh_token": refresh,
		"expires_in":    tokenLifetimeSecs,
		"org_id":        OrgID,
	}
}

// readParams reads a form or JSON body into string parameters. Non-string
// JSON values are dropped.
func readParams(w http.ResponseWriter, r *http.Request) (map[string]string, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBodyBytes)
	out := map[string]string{}
	if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/x-www-form-urlencoded") {
		if err := r.ParseForm(); err != nil {
			return nil, false
		}
		for k, v := range r.PostForm {
			if len(v) > 0 {
				out[k] = v[0]
			}
		}
		return out, true
	}
	var raw map[string]any
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		return nil, false
	}
	for k, v := range raw {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out, true
}

// emailFor derives opencode's display email from the user name: lowercase,
// with every character outside [a-z0-9.-] replaced by "-".
func emailFor(name string) string {
	var sb strings.Builder
	for _, c := range strings.ToLower(name) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '-' {
			sb.WriteRune(c)
		} else {
			sb.WriteByte('-')
		}
	}
	return sb.String() + "@goproxy.local"
}

// isActivityOverview matches /console/{org}/activity/overview.
func isActivityOverview(p string) bool {
	rest, ok := strings.CutPrefix(p, "/console/")
	if !ok {
		return false
	}
	parts := strings.Split(rest, "/")
	return len(parts) == 3 && parts[0] != "" && parts[0] != "api" &&
		parts[1] == "activity" && parts[2] == "overview"
}

// clientIP is the host part of RemoteAddr. X-Forwarded-For is never trusted.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func writeUnauthorized(w http.ResponseWriter) {
	writeJSON(w, http.StatusUnauthorized, map[string]string{"_tag": "Unauthorized"})
}

func writeOAuthError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// RequestHostName returns the host part of the request's Host header, without
// the port and brackets (IPv6). It is "" when the header is empty.
func RequestHostName(r *http.Request) string {
	h := r.Host
	if host, _, err := net.SplitHostPort(h); err == nil {
		return host
	}
	return strings.Trim(h, "[]")
}
