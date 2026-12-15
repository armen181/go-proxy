// Package netguard rejects requests whose Host or Origin names a host this
// machine does not answer for. It defends the loopback and LAN listeners
// against DNS rebinding and cross-site browser requests, while keeping LAN
// access working without configuration: every address currently assigned to
// this machine is allowed too.
package netguard

import (
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Guard rejects a request with 421 when its Host (port stripped) is not
// allowed, and with 403 when its Origin host is not allowed or its
// Sec-Fetch-Site is cross-site. Requests without Origin (native apps, curl,
// opencode) pass the Origin rule.
func Guard(next http.Handler, allow func(host string) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := hostOnly(r.Host)
		if !allow(host) {
			logRejected("Host", host)
			http.Error(w, "misdirected request: host not allowed", http.StatusMisdirectedRequest)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" {
			oh := ""
			if u, err := url.Parse(origin); err == nil {
				oh = strings.ToLower(u.Hostname())
			}
			if oh == "" || !allow(oh) {
				logRejected("Origin", oh)
				http.Error(w, "forbidden: origin not allowed", http.StatusForbidden)
				return
			}
		}
		if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "forbidden: cross-site request", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// AllowLoopbackAnd allows localhost, 127.0.0.0/8, ::1 and the extra entries
// (exact hostnames or IP literals, case-insensitive).
func AllowLoopbackAnd(extra []string) func(string) bool {
	return func(host string) bool { return allowedStatic(host, extra) }
}

// AllowLocal is AllowLoopbackAnd plus: the dynamic extra list (read on every
// check, so settings edits apply without a restart), every IP address
// currently assigned to this machine (refreshed at most every 60 s, so DHCP
// changes are picked up), and this machine's hostname with and without a
// ".local" or ".lan" suffix.
func AllowLocal(extra func() []string) func(string) bool {
	return func(host string) bool {
		var list []string
		if extra != nil {
			list = extra()
		}
		if allowedStatic(host, list) {
			return true
		}
		if ip := net.ParseIP(host); ip != nil {
			for _, own := range localIPs() {
				if own.Equal(ip) {
					return true
				}
			}
			return false
		}
		for _, name := range localNames() {
			if host == name {
				return true
			}
		}
		return false
	}
}

func allowedStatic(host string, extra []string) bool {
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	if ip != nil && ip.IsLoopback() {
		return true
	}
	for _, e := range extra {
		e = hostOnly(e)
		if e == "" {
			continue
		}
		if eq := net.ParseIP(e); eq != nil {
			if ip != nil && eq.Equal(ip) {
				return true
			}
			continue
		}
		if e == host {
			return true
		}
	}
	return false
}

// hostOnly strips the port (and IPv6 brackets) from a Host value and
// lowercases it.
func hostOnly(hostport string) string {
	h := strings.TrimSpace(hostport)
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	} else {
		h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

const refreshEvery = 60 * time.Second

var local struct {
	mu      sync.Mutex
	at      time.Time
	ips     []net.IP
	names   []string
	hasData bool
}

// refreshLocal reloads the interface addresses and hostname names when the
// cache is older than refreshEvery.
func refreshLocal() {
	local.mu.Lock()
	defer local.mu.Unlock()
	if local.hasData && time.Since(local.at) < refreshEvery {
		return
	}
	var ips []net.IP
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP != nil {
				ips = append(ips, ipn.IP)
			}
		}
	}
	var names []string
	if h, err := os.Hostname(); err == nil {
		if h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), ".")); h != "" {
			names = append(names, h)
			if !strings.Contains(h, ".") {
				names = append(names, h+".local", h+".lan")
			}
		}
	}
	local.ips, local.names, local.at, local.hasData = ips, names, time.Now(), true
}

func localIPs() []net.IP {
	refreshLocal()
	local.mu.Lock()
	defer local.mu.Unlock()
	return local.ips
}

func localNames() []string {
	refreshLocal()
	local.mu.Lock()
	defer local.mu.Unlock()
	return local.names
}

// rejectLog de-duplicates rejection log lines: one per host (per kind) per
// hour, so a scanner cannot flood the log.
var rejectLog struct {
	mu   sync.Mutex
	last map[string]time.Time
}

const logEvery = time.Hour

func logRejected(kind, host string) {
	key := kind + " " + host
	now := time.Now()
	rejectLog.mu.Lock()
	if rejectLog.last == nil || len(rejectLog.last) > 4096 {
		rejectLog.last = map[string]time.Time{}
	}
	if t, ok := rejectLog.last[key]; ok && now.Sub(t) < logEvery {
		rejectLog.mu.Unlock()
		return
	}
	rejectLog.last[key] = now
	rejectLog.mu.Unlock()
	log.Printf("netguard: rejected %s %q; add the name to settings.allowedHosts to allow it", kind, host)
}
