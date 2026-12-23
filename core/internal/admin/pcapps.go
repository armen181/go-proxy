package admin

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/netguard"
)

// Web apps on a PC's localhost (a dev server, for example) through GoProxy:
// each has a gateway port of its own (gateway.go) and is served there at /,
// over GoProxy's SSH connection to the PC. To the app it looks like a browser
// on the PC: Host and Origin are localhost and its port.

// Cookies do not know about ports: every page on GoProxy's host shares them.
// Names that start with gp_ are GoProxy's own and never reach an app. An app's
// HttpOnly cookies are kept under gp_<app id>_<name>, so two apps with a
// "session" cookie do not log each other out; the others keep their name,
// since the app's scripts read them.
const ownCookies = "gp_"

func appSessionCookie(app string) string { return ownCookies + "app_" + app }
func appCookiePrefix(app string) string  { return ownCookies + app + "_" }

// appJSON is an app in the API.
type appJSON struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Port        int    `json:"port"`
	GatewayPort int    `json:"gatewayPort,omitempty"`
}

type foundAppJSON struct {
	Port    int    `json:"port"`
	Process string `json:"process,omitempty"`
}

func appsJSON(apps []config.PCApp) []appJSON {
	list := make([]appJSON, len(apps))
	for i, a := range apps {
		list[i] = appJSON(a)
	}
	return list
}

// handleMachineApps implements GET /api/machines/{id}/apps (the saved apps, and
// the programs on the PC that could be one) and POST {name?, port}.
func (s *Server) handleMachineApps(w http.ResponseWriter, r *http.Request) {
	if s.machinesDisabled(w) {
		return
	}
	id := r.PathValue("id")
	switch r.Method {
	case http.MethodGet:
		m, ok := s.opts.Machines.Get(id)
		if !ok {
			machineErr(w, machines.ErrNotFound)
			return
		}
		out := map[string]any{"apps": appsJSON(m.Apps)}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		found, err := s.opts.Machines.FindApps(ctx, id)
		if err != nil {
			out["findError"] = err.Error()
		}
		list := []foundAppJSON{}
		for _, f := range found {
			if !slices.ContainsFunc(m.Apps, func(a config.PCApp) bool { return a.Port == f.Port }) {
				list = append(list, foundAppJSON(f))
			}
		}
		out["found"] = list
		writeJSON(w, http.StatusOK, out)
	case http.MethodPost:
		var body struct {
			Name string `json:"name"`
			Port int    `json:"port"`
		}
		if err := decodeJSON(r, &body); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
			return
		}
		app, err := s.opts.Machines.AddApp(id, body.Name, body.Port)
		if err != nil {
			machineErr(w, err)
			return
		}
		s.publishMachine(id)
		writeJSON(w, http.StatusOK, appJSON(app))
	default:
		methodNotAllowed(w, "GET, POST")
	}
}

// handleMachineApp implements DELETE /api/machines/{id}/apps/{app}.
func (s *Server) handleMachineApp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		methodNotAllowed(w, http.MethodDelete)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	id := r.PathValue("id")
	if err := s.opts.Machines.RemoveApp(id, r.PathValue("app")); err != nil {
		machineErr(w, err)
		return
	}
	s.closeStaleGateways()
	s.publishMachine(id)
	w.WriteHeader(http.StatusNoContent)
}

// handleMachineAppOpen implements POST /api/machines/{id}/apps/{app}/open
// {password?}: a one-time URL that opens the app.
func (s *Server) handleMachineAppOpen(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if s.machinesDisabled(w) {
		return
	}
	id := r.PathValue("id")
	if _, ok := s.opts.Machines.Get(id); !ok {
		machineErr(w, machines.ErrNotFound)
		return
	}
	app, ok := s.opts.Machines.App(id, r.PathValue("app"))
	if !ok {
		machineErr(w, machines.ErrNoApp)
		return
	}
	s.openPage(w, r, pageKey{id, app.ID}, "/")
}

// appGatewayHandler serves the port of one app.
func (s *Server) appGatewayHandler(page pageKey) http.Handler {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ownOrigin(w, r) {
			return
		}
		// A service worker would stay in the browser after the app is gone and
		// answer for the next page on this port.
		if r.Header.Get("Service-Worker") != "" {
			http.Error(w, "service workers do not work through GoProxy", http.StatusForbidden)
			return
		}
		app, ok := s.opts.Machines.App(page.machine, page.app)
		if !ok {
			http.NotFound(w, r)
			return
		}
		if tok := r.URL.Query().Get("gp_ticket"); tok != "" {
			s.startApp(w, r, page, app, tok)
			return
		}
		ps := s.pageSessionFrom(r, appSessionCookie(page.app), page)
		if ps == nil {
			s.gatewayPage(w, r, http.StatusUnauthorized, "Open "+app.Name+" from GoProxy",
				"This page needs a fresh start from GoProxy: open the PC's page there and press the app's Open button.", page.machine)
			return
		}
		s.servePage(w, r, ps, s.appProxy(ps, app))
	})
	return netguard.Guard(h, netguard.AllowLocal(s.allowedHosts))
}

func (s *Server) startApp(w http.ResponseWriter, r *http.Request, page pageKey, app config.PCApp, tok string) {
	webSession, ok := s.redeemPageTicket(tok, page)
	if !ok {
		s.gatewayPage(w, r, http.StatusUnauthorized, "This link was already used or is too old",
			"Press the app's Open button in GoProxy again.", page.machine)
		return
	}
	ps := s.newPageSession(page, webSession)
	ps.transport = &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return s.opts.Machines.AppDial(ctx, page.machine, app.Port)
		},
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     90 * time.Second,
		DisableCompression:  true, // the browser says what it understands
	}
	s.opts.Machines.RecordActivity(page.machine, "App opened: "+app.Name, "ok", "")
	// Lax: a login page elsewhere may send the browser back to the app.
	s.startPage(w, r, ps, appSessionCookie(page.app), "/", http.SameSiteLaxMode)
}

// appProxy forwards a request to the app on the PC.
func (s *Server) appProxy(ps *pageSession, app config.PCApp) http.Handler {
	local := net.JoinHostPort("localhost", strconv.Itoa(app.Port))
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = "http", local, local
			h := pr.Out.Header
			if h.Get("Origin") != "" {
				h.Set("Origin", "http://"+local)
			}
			h.Del("Referer")
			cookies := appCookieHeader(h.Values("Cookie"), app.ID)
			h.Del("Cookie")
			if cookies != "" {
				h.Set("Cookie", cookies)
			}
		},
		Transport:     ps.transport,
		FlushInterval: -1,
		ErrorLog:      s.log,
		ModifyResponse: func(resp *http.Response) error {
			h := resp.Header
			set := h.Values("Set-Cookie")
			h.Del("Set-Cookie")
			for _, line := range set {
				if line = appSetCookie(line, app.ID, ps.https); line != "" {
					h.Add("Set-Cookie", line)
				}
			}
			// These would count for all of GoProxy's host, not for this port.
			for _, name := range []string{"Clear-Site-Data", "Strict-Transport-Security", "Service-Worker-Allowed", "Alt-Svc"} {
				h.Del(name)
			}
			if loc := h.Get("Location"); loc != "" {
				h.Set("Location", appLocation(loc, app.Port))
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			if wantsPage(r) {
				w.Header().Set("Refresh", "5")
			}
			title, text := app.Name+" is not reachable", "GoProxy got no usable answer from port "+strconv.Itoa(app.Port)+" on the PC: "+err.Error()+"."
			if errors.Is(err, machines.ErrAppDown) {
				title, text = app.Name+" is not running", fmt.Sprintf("Nothing on the PC answers on port %d. Start the app there.", app.Port)
			}
			s.gatewayPage(w, r, http.StatusBadGateway, title, text+" This page tries again every 5 seconds.", ps.page.machine)
		},
	}
}

// appCookieHeader is the Cookie header for an app: its own cookies under their
// own names, and those that belong to nobody.
func appCookieHeader(lines []string, app string) string {
	var out []string
	for _, line := range lines {
		for c := range strings.SplitSeq(line, ";") {
			c = strings.TrimSpace(c)
			if own, ok := strings.CutPrefix(c, appCookiePrefix(app)); ok {
				c = own
			} else if strings.HasPrefix(c, ownCookies) {
				continue
			}
			if c != "" {
				out = append(out, c)
			}
		}
	}
	return strings.Join(out, "; ")
}

// appSetCookie makes a Set-Cookie line of an app work on GoProxy's host; ""
// drops it. The value stays as it is.
func appSetCookie(line, app string, https bool) string {
	parts := strings.Split(line, ";")
	name, _, ok := strings.Cut(strings.TrimSpace(parts[0]), "=")
	name = strings.TrimSpace(name)
	if !ok || strings.HasPrefix(name, ownCookies) {
		return ""
	}
	// A browser takes a __Host- or __Secure- cookie only over https.
	apart := strings.HasPrefix(name, "__Host-") || strings.HasPrefix(name, "__Secure-")
	out := []string{strings.TrimSpace(parts[0])}
	for _, p := range parts[1:] {
		p = strings.TrimSpace(p)
		key, value, _ := strings.Cut(p, "=")
		switch key = strings.ToLower(strings.TrimSpace(key)); {
		case key == "domain":
			continue
		case !https && (key == "secure" || key == "partitioned"):
			continue
		case !https && key == "samesite" && strings.EqualFold(strings.TrimSpace(value), "none"):
			p = "SameSite=Lax"
		case key == "httponly":
			apart = true
		}
		out = append(out, p)
	}
	if apart {
		out[0] = appCookiePrefix(app) + out[0]
	}
	return strings.Join(out, "; ")
}

// appLocation maps a redirect to the app's own address on the PC to the page's.
func appLocation(loc string, port int) string {
	u, err := url.Parse(loc)
	if err != nil || u.Host == "" || u.Scheme == "https" {
		return loc
	}
	if h := u.Hostname(); h != "localhost" && h != "127.0.0.1" && h != "::1" {
		return loc
	}
	if p := u.Port(); p != strconv.Itoa(port) && (p != "" || port != 80) {
		return loc
	}
	u.Scheme, u.Host, u.User = "", "", nil
	u.Path = "/" + strings.TrimLeft(u.Path, "/")
	if u.RawPath != "" {
		u.RawPath = "/" + strings.TrimLeft(u.RawPath, "/")
	}
	return u.String()
}
