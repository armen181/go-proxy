package admin

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/vpn"
)

// vpnStatus returns the VPN status map for /api/state. Docker factory entries
// (account-keyed, with proxyUrl/proxyPort/containerId) take precedence; legacy
// NetNS provider entries are merged underneath. GetStatus() already reflects
// docker liveness (exited → connected:false), so no extra inspect here.
// Egress IPs are probed async only when container is actually running.
func (s *Server) vpnStatus() map[string]any {
	hasDocker := s.opts.DockerVPN != nil
	hasNetNS := s.opts.VPN != nil
	if !hasDocker && !hasNetNS {
		return nil
	}
	out := make(map[string]any)
	if hasNetNS {
		for k, v := range s.opts.VPN.GetStatus() {
			if v.Connected && v.EgressIP == "" {
				key := k
				s.refresh.start("vpn-egress:"+key, func() {
					ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
					defer cancel()
					_ = s.opts.VPN.EgressIPForAccount(ctx, key)
				})
			}
			out[k] = v
		}
	}
	if hasDocker {
		for k, v := range s.opts.DockerVPN.GetStatus() {
			// Docker liveness is already reflected in GetStatus(). Only probe
			// egress when actually Connected and tun0 up; otherwise we'd cache
			// host IP on a half-ready container.
			// Fix stale host-IP cache: when egress equals host IP (tun not yet up at cache time), re-probe.
			if v.Connected && (v.EgressIP == "" || v.EgressIP == hostEgressForFix()) {
				key := k
				need := v.EgressIP == ""
				if v.EgressIP == hostEgressForFix() && v.EgressIP != "" {
					need = true
				}
				if need {
					if _, ok := s.opts.DockerVPN.ProxyURLForAccount(key); ok {
						s.refresh.start("vpn-egress-docker:"+key, func() {
							ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
							defer cancel()
							// Retry a few times until tun0 ready; ignore "tun0 not ready" errors.
							for i := 0; i < 4; i++ {
								if _, err := s.opts.DockerVPN.EgressIP(ctx, key); err == nil {
									break
								}
								select {
								case <-ctx.Done():
									return
								case <-time.After(2 * time.Second):
								}
							}
						})
					}
				}
			}
			out[k] = v
		}
	}
	return out
}

// handleVPNStatus implements GET /api/vpn/status (per-provider NetNS VPN).
func (s *Server) handleVPNStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"vpn": s.vpnStatus()})
}

// handleVPNCountries implements GET /api/vpn/countries: the countries
// NordVPN has servers in, for the Global VPN's exit country.
func (s *Server) handleVPNCountries(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	list, err := vpn.NordCountriesFunc(r.Context())
	if err != nil {
		s.log.Printf("admin: NordVPN country list: %v", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": "could not load NordVPN's country list"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"countries": list})
}

// hostEgressForFix returns the cached host egress IP for stale-cache detection.
// The lookup runs once per process in the background, so a status read never
// waits on it; until it lands (or if it fails) the result is "", which means
// no filtering.
var hostEgressOnce sync.Once

var hostEgressMu sync.Mutex

var hostEgressIP string

func hostEgressForFix() string {
	hostEgressOnce.Do(func() { go fetchHostEgress() })
	hostEgressMu.Lock()
	defer hostEgressMu.Unlock()
	return hostEgressIP
}

func fetchHostEgress() {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.ipify.org", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()
	buf := make([]byte, 64)
	n, _ := resp.Body.Read(buf)
	if ip := strings.TrimSpace(string(buf[:n])); ip != "" {
		hostEgressMu.Lock()
		hostEgressIP = ip
		hostEgressMu.Unlock()
	}
}
