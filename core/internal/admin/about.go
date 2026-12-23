package admin

import (
	"context"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/sshx"
)

// ReleaseAPI answers with GoProxy's newest release, releasePage shows it.
const (
	ReleaseAPI  = "https://api.github.com/repos/armen181/go-proxy/releases/latest"
	releasePage = "https://github.com/armen181/go-proxy/releases/latest"
)

const (
	releaseEvery = 24 * time.Hour
	releaseRetry = 10 * time.Minute // after a failed try
	releaseWait  = 4 * time.Second
	otherWait    = 3 * time.Second
)

var releaseTagRe = regexp.MustCompile(`^v?([0-9]{1,5}(?:\.[0-9]{1,5}){1,3})$`)

// release is the newest version as last asked ("" = not known).
type release struct {
	mu      sync.Mutex
	version string
	next    time.Time
}

// newestRelease asks for the newest version at most once a day, and only when
// somebody looks at the web UI.
func (s *Server) newestRelease(ctx context.Context) string {
	r := &s.release
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.opts.ReleaseAPI == "" || time.Now().Before(r.next) {
		return r.version
	}
	var out struct {
		Tag string `json:"tag_name"`
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseWait)
	defer cancel()
	if err := machines.GetSmallJSON(ctx, s.opts.ReleaseAPI, &out); err != nil {
		r.next = time.Now().Add(releaseRetry)
		return r.version
	}
	r.next = time.Now().Add(releaseEvery)
	if m := releaseTagRe.FindStringSubmatch(out.Tag); m != nil {
		r.version = m[1]
	}
	return r.version
}

// otherView is what another GoProxy says about itself.
type otherView struct {
	config.OtherGoProxy
	Online   bool   `json:"online"`
	Version  string `json:"version,omitempty"`
	Uptime   string `json:"uptime,omitempty"`
	Accounts int    `json:"accounts,omitempty"`
	Error    string `json:"error,omitempty"`
}

// handleAbout implements GET /api/about: this GoProxy's version, the newest one
// when it is newer, and the other GoProxys of the network.
func (s *Server) handleAbout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	cfg := s.opts.Live.Get()
	list := cfg.Settings.OtherGoProxies
	others := make([]otherView, len(list))
	var wg sync.WaitGroup
	for i, o := range list {
		wg.Go(func() { others[i] = askOther(r.Context(), o, cfg.Settings.AllowTailscale) })
	}
	out := map[string]any{"version": s.opts.Version}
	mine, _, _ := strings.Cut(s.opts.Version, "-") // a development build of 1.0.0 comes after 1.0.0
	if newest := s.newestRelease(r.Context()); machines.OlderVersion(mine, newest) {
		out["newest"], out["newestUrl"] = newest, releasePage
	}
	wg.Wait()
	out["others"] = others
	writeJSON(w, http.StatusOK, out)
}

var errNotGoProxy = errors.New("something answers there, but it is not a GoProxy")

// askOther reads the public health page of another GoProxy. It sends no key,
// follows no redirect and connects to the local network only.
func askOther(ctx context.Context, o config.OtherGoProxy, tailscale bool) otherView {
	v := otherView{OtherGoProxy: o}
	fail := func(err error) otherView { v.Error = err.Error(); return v }
	host, port, err := net.SplitHostPort(o.Address)
	if err != nil {
		return fail(err)
	}
	ctx, cancel := context.WithTimeout(ctx, otherWait)
	defer cancel()
	ip, err := sshx.CheckAddressOpts(ctx, host, nil, tailscale)
	if errors.Is(err, sshx.ErrAddressNotAllowed) {
		return fail(err)
	} else if err != nil {
		return fail(errors.New("the name was not found on the network"))
	}
	var h struct {
		Status   string `json:"status"`
		Version  string `json:"proxyVersion"`
		Uptime   string `json:"uptime"`
		Accounts int    `json:"activeAccounts"`
	}
	switch err := machines.GetSmallJSONFrom(ctx, ip, "http://"+net.JoinHostPort(host, port)+"/healthz", &h); {
	case errors.As(err, new(*net.OpError)) || ctx.Err() != nil:
		return fail(errors.New("does not answer"))
	case err != nil || h.Status == "" || h.Version == "":
		return fail(errNotGoProxy)
	}
	v.Online, v.Version, v.Uptime, v.Accounts = true, h.Version, h.Uptime, h.Accounts
	return v
}
