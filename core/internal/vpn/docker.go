// Package vpn — Docker factory (T2): per-account isolated VPN HTTP proxies.
//
// Each enabled account gets its own container running openvpn + tinyproxy
// (image goproxy-vpn). The host is untouched — no ip netns/iptables on host.
// Containers are started with --cap-add=NET_ADMIN --device /dev/net/tun and
// published on 127.0.0.1:0 → random host port → inspect for proxy URL.
package vpn

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// dockerImage is the VPN factory image built from core/internal/vpn/Dockerfile.
const dockerImage = "goproxy-vpn"

// containerNameFor returns the deterministic container name for an account.
func containerNameFor(accountID string) string {
	s := strings.ReplaceAll(accountID, "/", "-")
	s = strings.ReplaceAll(s, " ", "-")
	return "goproxy-vpn-" + s
}

// DockerManager is the Docker-isolated VPN factory manager (T2).
// It keeps one container per active account (max 3) and exposes per-account
// HTTP proxy URLs on 127.0.0.1.
type DockerManager struct {
	mu        sync.Mutex
	dir       string // base dir for ovpn files, e.g. <dataDir>/vpn
	status    map[string]*Status
	logger    *log.Logger
	globalVPN *config.GlobalVPNConfig
	// container is set when the daemon runs in the GoProxy image
	// (GOPROXY_CONTAINER=1). The host's /data is then not visible to the
	// docker daemon, so the account files are copied in with docker cp.
	container bool
	// execFn allows tests to stub docker invocations (nil = real exec).
	execFn func(ctx context.Context, args ...string) ([]byte, error)
	// imgMu serializes the image check and build (ensureImage).
	imgMu sync.Mutex
	// syncMu serializes SyncAccounts calls (admin and the reconciler).
	syncMu sync.Mutex
	// lastRefs is the latest account snapshot given to SyncAccounts, so the
	// periodic reconciler can retry dead containers without an admin call.
	lastRefs []VPNAccountRef
	// restart tracks the per-account restart backoff of the reconciler.
	restart map[string]*restartState
}

// restartState is the reconciler's backoff for one account.
type restartState struct {
	failures int
	next     time.Time
}

// vpnReconcileInterval is how often the daemon checks its VPN containers
// without the status page being viewed.
var vpnReconcileInterval = 30 * time.Second

// vpnRestartBackoff is the first retry delay; it doubles up to max.
var (
	vpnRestartBackoff    = 30 * time.Second
	vpnRestartBackoffMax = 10 * time.Minute
)

// Overridable Nord fetchers (tests stub these).
var FetchOVPNFunc = FetchOVPN
var GetRecommendedHostsFunc = GetRecommendedHostnames

// NewDockerManager creates a DockerManager rooted at dir.
func NewDockerManager(dir string, logger *log.Logger) *DockerManager {
	if logger == nil {
		logger = log.New(os.Stderr, "vpn-docker: ", log.LstdFlags)
	}
	return &DockerManager{
		dir:       dir,
		status:    make(map[string]*Status),
		logger:    logger,
		container: os.Getenv("GOPROXY_CONTAINER") == "1",
	}
}

// startContainerLocked creates and starts the VPN container and returns the
// docker output (the container id). Outside the GoProxy image the account dir
// is bind-mounted read-only at /ovpn. Inside it the files are copied with
// docker cp before start, straight from the account dir (no temp file).
func (m *DockerManager) startContainerLocked(ctx context.Context, name, vpnDir, country string) ([]byte, error) {
	label := countryLabel + "=" + country
	if !m.container {
		return m.dockerExec(ctx, "run", "-d",
			"--name", name,
			"--restart", "on-failure:5",
			"--label", label,
			"--cap-add=NET_ADMIN",
			"--device", "/dev/net/tun",
			"-p", "127.0.0.1:0:1080",
			"-v", vpnDir+":/ovpn:ro",
			dockerImage)
	}
	out, err := m.dockerExec(ctx, "create",
		"--name", name,
		"--restart", "on-failure:5",
		"--label", label,
		"--cap-add=NET_ADMIN",
		"--device", "/dev/net/tun",
		"-p", "127.0.0.1:0:1080",
		dockerImage)
	if err != nil {
		return out, err
	}
	if cpOut, err := m.dockerExec(ctx, "cp", vpnDir+"/.", name+":/ovpn"); err != nil {
		_, _ = m.dockerExec(ctx, "rm", "-f", name)
		return cpOut, fmt.Errorf("copy vpn files into %s: %w", name, err)
	}
	if startOut, err := m.dockerExec(ctx, "start", name); err != nil {
		_, _ = m.dockerExec(ctx, "rm", "-f", name)
		return startOut, fmt.Errorf("start %s: %w", name, err)
	}
	return out, nil
}

// SetGlobalVPN updates the global VPN config (copy). Thread-safe.
func (m *DockerManager) SetGlobalVPN(cfg *config.GlobalVPNConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cfg == nil {
		m.globalVPN = nil
		return
	}
	cp := *cfg
	m.globalVPN = &cp
}

// SetGlobalVPNLite is a helper for tests that use the lite type (not used in prod).
func (m *DockerManager) GlobalVPNEnabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.globalVPN != nil && m.globalVPN.Enabled
}

func (m *DockerManager) dockerExec(ctx context.Context, args ...string) ([]byte, error) {
	return m.dockerExecIn(ctx, nil, args...)
}

// dockerExecIn runs docker with stdin (nil = none).
func (m *DockerManager) dockerExecIn(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	if m.execFn != nil {
		return m.execFn(ctx, args...)
	}
	cmd := exec.CommandContext(ctx, "docker", args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.Bytes(), err
}

// isInactiveState reports whether State indicates the account shouldn't have an active tunnel.
func dockerIsInactiveState(state string) bool {
	s := strings.ToLower(strings.TrimSpace(state))
	s = strings.ReplaceAll(s, "_", "-")
	s = strings.ReplaceAll(s, " ", "-")
	return s == "rate-limited" || s == "invalid" || s == "no-api-access"
}

// SyncAccounts reconciles per-account VPN state with Docker containers.
// Two modes:
//   - Global VPN enabled: Active = Enabled && State not rate-limited/invalid (ignores per-account VPN flag),
//     capped at 3 sorted by ID, each gets a distinct Nord hostname via GetRecommendedHostnames.
//   - Legacy per-account: Active = Enabled && VPN.Enabled && State not rate-limited/invalid.
//
// At most 3 active; overflow disabled with Error="max 3 tunnels - disabled", sorted by ID.
//
// Global mode fetches Nord hosts + ovpns OUTSIDE the manager lock so the
// admin API (PUT /api/settings toggle) is not blocked during network I/O.
func (m *DockerManager) SyncAccounts(refs []VPNAccountRef) error {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	m.setLastRefs(refs)
	// Snapshot global state quickly, then release lock for network I/O.
	m.mu.Lock()
	globalEnabled := m.globalVPN != nil && m.globalVPN.Enabled
	globalUser, globalPass, globalCountry := "", "", ""
	if globalEnabled {
		globalUser = m.globalVPN.AuthUser
		globalPass = m.globalVPN.AuthPass
		globalCountry = strings.ToUpper(strings.TrimSpace(m.globalVPN.Country))
	}
	m.mu.Unlock()

	var candidates []VPNAccountRef
	if globalEnabled {
		for _, a := range refs {
			if !a.Enabled {
				continue
			}
			if dockerIsInactiveState(a.State) {
				continue
			}
			candidates = append(candidates, a)
		}
	} else {
		for _, a := range refs {
			if a.VPN == nil || !a.VPN.Enabled {
				continue
			}
			if !a.Enabled {
				continue
			}
			if dockerIsInactiveState(a.State) {
				continue
			}
			candidates = append(candidates, a)
		}
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].ID < candidates[j].ID })

	var errMax error
	var overflow []VPNAccountRef
	if len(candidates) > 3 {
		overflow = candidates[3:]
		candidates = candidates[:3]
		errMax = fmt.Errorf("at most 3 account VPNs may be active simultaneously (got %d)", len(candidates)+len(overflow))
	}

	// The image is checked, and built when it is missing or old, outside the
	// lock: a first build takes about a minute.
	var imageErr error
	if len(candidates) > 0 {
		if imageErr = m.ensureImage(context.Background()); imageErr != nil {
			m.logger.Printf("vpn-docker: %v", imageErr)
		}
	}

	// Global mode: fetch distinct hostnames + ovpns OUTSIDE lock.
	hostMap := map[string]string{}
	ovpnMap := map[string]string{} // accountID -> ovpn content
	effectiveHost := map[string]string{}
	// With a chosen country every exit comes from it: no fallback to the
	// built-in (US/UK) servers, and an error when it has none.
	var countryErr error
	retryPool := nordFallbackHosts
	if globalEnabled && len(candidates) > 0 && imageErr == nil {
		var hosts []string
		if globalCountry != "" {
			var err error
			// Two spares, for when a server's ovpn cannot be fetched.
			hosts, err = CountryHostsFunc(context.Background(), globalCountry, len(candidates)+2)
			if err == nil && len(hosts) == 0 {
				err = fmt.Errorf("NordVPN lists no servers in %s", globalCountry)
			}
			if err != nil {
				countryErr = fmt.Errorf("no NordVPN exit in %s: %v", globalCountry, err)
				m.logger.Printf("vpn-docker: %v", countryErr)
			}
			retryPool = hosts
		} else {
			var err error
			hosts, err = GetRecommendedHostsFunc(context.Background(), len(candidates))
			if err != nil {
				m.logger.Printf("vpn-docker: GetRecommendedHostnames: %v (using fallback)", err)
				if len(hosts) == 0 {
					hosts = append([]string(nil), nordFallbackHosts...)
					if len(hosts) > len(candidates) {
						hosts = hosts[:len(candidates)]
					}
				}
			}
		}
		if countryErr != nil {
			hosts = nil
		}
		sort.Strings(hosts)
		for i, c := range candidates {
			if i < len(hosts) {
				hostMap[c.ID] = hosts[i]
			} else if len(hosts) > 0 {
				hostMap[c.ID] = hosts[i%len(hosts)]
			}
		}
		// Pre-fetch ovpns without holding mu.
		for idx, c := range candidates {
			if countryErr != nil {
				break
			}
			hostname := hostMap[c.ID]
			if hostname == "" {
				hostname = nordFallbackHosts[idx%len(nordFallbackHosts)]
			}
			ovpn, err := FetchOVPNFunc(context.Background(), hostname)
			if err != nil {
				used := map[string]bool{hostname: true}
				for _, v := range hostMap {
					used[v] = true
				}
				for _, ov := range ovpnMap {
					_ = ov
				}
				retryHost := ""
				for _, h := range retryPool {
					if !used[h] {
						retryHost = h
						break
					}
				}
				if retryHost != "" && retryHost != hostname {
					m.logger.Printf("vpn-docker: fetch ovpn %s for %s failed (%v), retrying %s", hostname, c.ID, err, retryHost)
					if ovpn2, err2 := FetchOVPNFunc(context.Background(), retryHost); err2 == nil {
						hostname = retryHost
						ovpn = ovpn2
						err = nil
					} else {
						m.logger.Printf("vpn-docker: retry fetch ovpn %s for %s also failed: %v", retryHost, c.ID, err2)
					}
				}
			}
			if err != nil {
				m.logger.Printf("vpn-docker: fetch ovpn %s for %s: %v", hostname, c.ID, err)
				// Store error as empty ovpn; will be marked failed under lock.
				effectiveHost[c.ID] = hostname
				continue
			}
			ovpnMap[c.ID] = ovpn
			effectiveHost[c.ID] = hostname
		}
		_ = globalUser
		_ = globalPass
	}

	// Now acquire lock for container reconciliation.
	m.mu.Lock()
	defer m.mu.Unlock()
	// Re-read global creds under lock (in case toggle raced; snapshot already OK but re-read for injection).
	if globalEnabled {
		if m.globalVPN != nil {
			globalUser = m.globalVPN.AuthUser
			globalPass = m.globalVPN.AuthPass
		}
	}

	activeSet := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		activeSet[c.ID] = true
	}
	overflowSet := make(map[string]bool, len(overflow))
	for _, o := range overflow {
		overflowSet[o.ID] = true
	}

	// Ensure active candidates sequentially with health-gated stagger.
	// Nord rate-limits simultaneous AUTH handshakes. We wait for the
	// previous container to reach healthy (tun0 up) before starting the
	// next, with a 35s timeout (entrypoint waits up to 30s for tun0).
	// Gap is 1.5s to avoid burst AUTH.
	blockErr := imageErr
	if blockErr == nil {
		blockErr = countryErr
	}
	for idx, c := range candidates {
		if blockErr != nil {
			st := m.getOrCreateLocked(c.ID)
			st.AccountID = c.ID
			st.Provider = string(c.Provider)
			st.Enabled = true
			st.Connected = false
			st.Error = blockErr.Error()
			st.UpdatedAt = time.Now()
			continue
		}
		if globalEnabled {
			ovpn, ok := ovpnMap[c.ID]
			if !ok {
				hostname := effectiveHost[c.ID]
				if hostname == "" {
					hostname = hostMap[c.ID]
				}
				st := m.getOrCreateLocked(c.ID)
				st.AccountID = c.ID
				st.Provider = string(c.Provider)
				st.Enabled = true
				st.Connected = false
				st.Error = fmt.Sprintf("failed to fetch ovpn for %s", hostname)
				st.UpdatedAt = time.Now()
				if idx < len(candidates)-1 {
					time.Sleep(1500 * time.Millisecond)
				}
				continue
			}
			c.VPN = &config.AccountVPNConfig{Enabled: true, OVPN: ovpn, AuthUser: globalUser, AuthPass: globalPass}
			c.country = globalCountry
		}
		if err := m.ensureDockerContainerLocked(context.Background(), c); err != nil {
			m.logger.Printf("vpn-docker: ensure %s: %v", c.ID, err)
			st := m.getOrCreateLocked(c.ID)
			st.AccountID = c.ID
			st.Provider = string(c.Provider)
			st.Enabled = true
			st.Connected = false
			st.Error = err.Error()
			st.UpdatedAt = time.Now()
		}
		if idx < len(candidates)-1 {
			m.waitForHealthyLocked(context.Background(), c.ID, 35*time.Second)
			time.Sleep(1500 * time.Millisecond)
		}
	}
	// Mark overflow disabled.
	for _, o := range overflow {
		_ = m.removeContainerLocked(context.Background(), o.ID)
		st := m.getOrCreateLocked(o.ID)
		st.AccountID = o.ID
		st.Provider = string(o.Provider)
		st.Enabled = false
		st.Connected = false
		st.Error = "max 3 tunnels - disabled"
		st.UpdatedAt = time.Now()
	}
	// Remove containers for refs not in active/overflow but previously tracked.
	for _, a := range refs {
		if activeSet[a.ID] || overflowSet[a.ID] {
			continue
		}
		if _, exists := m.status[a.ID]; exists {
			_ = m.removeContainerLocked(context.Background(), a.ID)
			st := m.getOrCreateLocked(a.ID)
			st.Enabled = false
			st.Connected = false
			st.Error = ""
			st.UpdatedAt = time.Now()
		}
	}
	// Also clean orphaned statuses whose account vanished from refs.
	activeIDs := make(map[string]bool, len(refs))
	for _, a := range refs {
		activeIDs[a.ID] = true
	}
	for id := range m.status {
		if !activeIDs[id] {
			_ = m.removeContainerLocked(context.Background(), id)
			delete(m.status, id)
		}
	}
	if blockErr != nil {
		return blockErr
	}
	return errMax
}

// vpnIDPattern bounds account ids used as directory names.
var vpnIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// dirFor returns base/id for a per-account VPN directory and refuses any id
// that could escape base (separators, dots, empty).
func dirFor(base, id string) (string, error) {
	if !vpnIDPattern.MatchString(id) {
		return "", fmt.Errorf("vpn: invalid account id %q", id)
	}
	joined := filepath.Join(base, id)
	rel, err := filepath.Rel(base, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("vpn: account dir %q escapes %q", id, base)
	}
	return joined, nil
}

func (m *DockerManager) ensureDockerContainerLocked(ctx context.Context, ref VPNAccountRef) error {
	if ref.VPN == nil {
		return fmt.Errorf("vpn config nil for account %s", ref.ID)
	}
	vpnDir, err := dirFor(m.dir, ref.ID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(vpnDir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", vpnDir, err)
	}
	ovpnPath := filepath.Join(vpnDir, "client.ovpn")
	if err := os.WriteFile(ovpnPath, []byte(ref.VPN.OVPN), 0o600); err != nil {
		return fmt.Errorf("write ovpn %s: %w", ovpnPath, err)
	}
	authPath := filepath.Join(vpnDir, "auth.txt")
	if ref.VPN.AuthUser != "" {
		content := ref.VPN.AuthUser + "\n" + ref.VPN.AuthPass + "\n"
		if err := os.WriteFile(authPath, []byte(content), 0o600); err != nil {
			return fmt.Errorf("write auth %s: %w", authPath, err)
		}
	} else {
		_ = os.Remove(authPath)
	}

	// The secret is written into vpnDir, which is mounted at /ovpn, so the
	// container's entrypoint can enable tinyproxy Basic auth from it.
	_, hadSecret, err := ensureProxySecret(vpnDir)
	if err != nil {
		return err
	}

	name := containerNameFor(ref.ID)
	// A running container is reused only if it was created with authentication
	// (one created before the secret existed runs an open proxy) and for the
	// country asked for now; otherwise it is replaced.
	if hadSecret && m.containerRunningLocked(ctx, name) && m.containerCountryLocked(ctx, name) == ref.country {
		st := m.getOrCreateLocked(ref.ID)
		st.AccountID = ref.ID
		st.Provider = string(ref.Provider)
		st.Enabled = true
		st.Connected = true
		st.Error = ""
		st.Country = ref.country
		st.UpdatedAt = time.Now()
		if st.ProxyPort == 0 {
			if port, err := m.inspectHostPortLocked(ctx, name); err == nil && port != 0 {
				st.ProxyPort = port
				st.ProxyURL = fmt.Sprintf("http://127.0.0.1:%d", port)
			}
		}
		st.ContainerID = name
		return nil
	}
	_ = m.removeContainerLocked(ctx, ref.ID)

	out, err := m.startContainerLocked(ctx, name, vpnDir, ref.country)
	if err != nil {
		return fmt.Errorf("docker run %s: %s: %w", name, strings.TrimSpace(string(out)), err)
	}
	containerID := strings.TrimSpace(string(out))
	if containerID == "" {
		containerID = name
	}
	hostPort, err := m.inspectHostPortLocked(ctx, name)
	if err != nil {
		m.logger.Printf("vpn-docker: inspect port %s: %v", name, err)
	}
	st := m.getOrCreateLocked(ref.ID)
	st.AccountID = ref.ID
	st.Provider = string(ref.Provider)
	st.Enabled = true
	st.Connected = true
	st.ContainerID = containerID
	st.Country = ref.country
	if hostPort != 0 {
		st.ProxyPort = hostPort
		st.ProxyURL = fmt.Sprintf("http://127.0.0.1:%d", hostPort)
	}
	st.Error = ""
	st.UpdatedAt = time.Now()
	cid := containerID
	if len(cid) > 12 {
		cid = cid[:12]
	}
	m.logger.Printf("vpn-docker: started %s (%s) proxy %s", name, cid, st.ProxyURL)
	// Post-start AUTH_FAILED retry with 8s polling window. Nord AUTH takes
	// 2-5s to fail; 6s was sometimes too tight on slow auth (retry timed out
	// at 25s + 800ms gap left only 6s for the 2nd container's AUTH check).
	// We now poll 8s and on AUTH_FAILED retry after 3.5s; after retry we
	// re-enter an 8s tun0 wait so the retry container also gets a full window.
	deadline := time.Now().Add(8 * time.Second)
	var last *Status
	var alive bool
	retried := false
	for {
		time.Sleep(500 * time.Millisecond)
		tmp := &Status{Connected: true, ProxyURL: st.ProxyURL, ProxyPort: st.ProxyPort, Enabled: true}
		alive = m.refreshOneLocked(context.Background(), ref.ID, tmp)
		last = tmp
		if !alive {
			if !retried && (strings.Contains(tmp.Error, "AUTH_FAILED") || strings.Contains(tmp.Error, "auth_failed")) {
				m.logger.Printf("vpn-docker: %s AUTH_FAILED detected (%s), retrying once after 3.5s", name, tmp.Error)
				_ = m.removeContainerLocked(ctx, ref.ID)
				time.Sleep(3500 * time.Millisecond)
				retryOut, retryErr := m.startContainerLocked(ctx, name, vpnDir, ref.country)
				if retryErr == nil {
					cid2 := strings.TrimSpace(string(retryOut))
					if cid2 == "" {
						cid2 = name
					}
					hostPort2, _ := m.inspectHostPortLocked(ctx, name)
					st.ContainerID = cid2
					if hostPort2 != 0 {
						st.ProxyPort = hostPort2
						st.ProxyURL = fmt.Sprintf("http://127.0.0.1:%d", hostPort2)
					}
					st.Error = ""
					st.Connected = true
					st.EgressIP = ""
					st.UpdatedAt = time.Now()
					m.logger.Printf("vpn-docker: retry %s (%s) proxy %s", name, cid2[:min(12, len(cid2))], st.ProxyURL)
					// Reset deadline for retry container (full 8s tun0 window)
					retried = true
					deadline = time.Now().Add(8 * time.Second)
					continue
				}
				m.logger.Printf("vpn-docker: retry %s failed: %v", name, retryErr)
				st.Connected = false
				st.Error = last.Error
				st.EgressIP = ""
				st.ProxyPort = last.ProxyPort
				st.ProxyURL = last.ProxyURL
				st.UpdatedAt = time.Now()
				return fmt.Errorf("%s AUTH_FAILED and retry failed: %s", name, last.Error)
			}
			if retried && (strings.Contains(tmp.Error, "AUTH_FAILED") || strings.Contains(tmp.Error, "auth_failed")) {
				st.Connected = false
				st.Error = tmp.Error
				st.EgressIP = ""
				st.UpdatedAt = time.Now()
				return fmt.Errorf("%s AUTH_FAILED after retry: %s", name, tmp.Error)
			}
			st.Connected = false
			st.Error = tmp.Error
			st.EgressIP = ""
			st.ProxyPort = tmp.ProxyPort
			st.ProxyURL = tmp.ProxyURL
			st.UpdatedAt = time.Now()
			return fmt.Errorf("%s not healthy after start: %s", name, tmp.Error)
		}
		if out, err := m.dockerExec(context.Background(), "inspect", "--format", "{{.State.Running}}", name); err == nil && strings.TrimSpace(string(out)) == "true" {
			if _, err2 := m.dockerExec(context.Background(), "exec", name, "ip", "link", "show", "tun0"); err2 == nil {
				m.logger.Printf("vpn-docker: %s healthy (tun0 up) after start", name)
				return nil
			}
		}
		if time.Now().After(deadline) {
			m.logger.Printf("vpn-docker: %s still Running after 8s (tun0 pending), treating as started", name)
			return nil
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// containerCountryLocked is the country label of a container ("" when none).
func (m *DockerManager) containerCountryLocked(ctx context.Context, name string) string {
	out, err := m.dockerExec(ctx, "inspect", "--format", `{{index .Config.Labels "`+countryLabel+`"}}`, name)
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(out))
	if s == "<no value>" {
		return ""
	}
	return s
}

func (m *DockerManager) containerRunningLocked(ctx context.Context, name string) bool {
	out, err := m.dockerExec(ctx, "inspect", "--format", "{{.State.Running}}", name)
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

func (m *DockerManager) inspectHostPortLocked(ctx context.Context, name string) (int, error) {
	out, err := m.dockerExec(ctx, "port", name, "1080")
	if err != nil {
		out2, err2 := m.dockerExec(ctx, "inspect", "--format", `{{(index (index .NetworkSettings.Ports "1080/tcp") 0).HostPort}}`, name)
		if err2 != nil {
			return 0, err
		}
		out = out2
	}
	s := strings.TrimSpace(string(out))
	if idx := strings.LastIndex(s, ":"); idx >= 0 {
		s = s[idx+1:]
	}
	if idx := strings.Index(s, "\n"); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimSpace(s)
	if s == "" || s == "<no value>" {
		return 0, fmt.Errorf("no host port for %s", name)
	}
	var port int
	if _, err := fmt.Sscanf(s, "%d", &port); err != nil {
		return 0, fmt.Errorf("parse port %q: %w", s, err)
	}
	return port, nil
}

func (m *DockerManager) removeContainerLocked(ctx context.Context, accountID string) error {
	name := containerNameFor(accountID)
	_, _ = m.dockerExec(ctx, "rm", "-f", name)
	if st, ok := m.status[accountID]; ok {
		st.Connected = false
		st.EgressIP = ""
		st.ProxyPort = 0
		st.ProxyURL = ""
		st.ContainerID = ""
		st.UpdatedAt = time.Now()
	}
	return nil
}

// refreshOneLocked checks docker liveness for one account.
// If the container is not running it marks the status disconnected,
// clears stale proxy/egress, and records the exit reason.
// Returns true when still running.
func (m *DockerManager) refreshOneLocked(ctx context.Context, accountID string, st *Status) bool {
	if st == nil || !st.Connected {
		return st != nil && st.Connected
	}
	name := containerNameFor(accountID)
	out, err := m.dockerExec(ctx, "inspect", "--format", "{{.State.Running}}/{{.State.ExitCode}}", name)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		st.Connected = false
		st.EgressIP = ""
		st.ProxyPort = 0
		st.ProxyURL = ""
		if strings.Contains(msg, "No such") || strings.Contains(err.Error(), "No such") {
			st.Error = "container not found"
		} else if msg != "" {
			st.Error = fmt.Sprintf("container not running: %s", msg)
		} else {
			st.Error = fmt.Sprintf("container not running: %v", err)
		}
		st.UpdatedAt = time.Now()
		return false
	}
	s := strings.TrimSpace(string(out))
	parts := strings.Split(s, "/")
	runningStr := ""
	exitCode := ""
	if len(parts) >= 1 {
		runningStr = strings.TrimSpace(parts[0])
	}
	if len(parts) >= 2 {
		exitCode = strings.TrimSpace(parts[1])
	}
	// Fallback for stubs that only return "true"/"false".
	if s == "true" {
		runningStr = "true"
	}
	if s == "false" {
		runningStr = "false"
	}
	if runningStr == "true" {
		if st.ProxyPort == 0 {
			if port, err := m.inspectHostPortLocked(ctx, name); err == nil && port != 0 {
				st.ProxyPort = port
				st.ProxyURL = fmt.Sprintf("http://127.0.0.1:%d", port)
			}
		}
		return true
	}
	st.Connected = false
	st.EgressIP = ""
	st.ProxyPort = 0
	st.ProxyURL = ""
	if exitCode == "" {
		exitCode = "1"
	}
	reason := ""
	if logOut, _ := m.dockerExec(ctx, "logs", "--tail", "20", name); len(logOut) > 0 {
		ls := string(logOut)
		if strings.Contains(ls, "AUTH_FAILED") {
			reason = ": AUTH_FAILED"
		} else {
			lines := strings.Split(strings.TrimSpace(ls), "\n")
			for i := len(lines) - 1; i >= 0; i-- {
				ln := strings.TrimSpace(lines[i])
				if ln != "" {
					if len(ln) > 160 {
						ln = ln[:160]
					}
					reason = ": " + ln
					break
				}
			}
		}
	}
	st.Error = fmt.Sprintf("container not running (exit %s)%s", exitCode, reason)
	st.UpdatedAt = time.Now()
	return false
}

func (m *DockerManager) refreshAllLivenessLocked(ctx context.Context) {
	for id, st := range m.status {
		if !st.Connected {
			continue
		}
		m.refreshOneLocked(ctx, id, st)
	}
}

func (m *DockerManager) getOrCreateLocked(id string) *Status {
	if st, ok := m.status[id]; ok {
		return st
	}
	st := &Status{AccountID: id}
	m.status[id] = st
	return st
}

// proxyUser is the Basic-auth user the container's tinyproxy requires.
const proxyUser = "goproxy"

// proxySecretFile is the per-container tinyproxy secret inside the account's
// VPN dir (mode 0600, mounted read-only into the container at /ovpn).
const proxySecretFile = "proxy.secret"

// ensureProxySecret loads the container's proxy secret from vpnDir, creating a
// random one (0600) when absent. It reports whether the secret already existed.
// A container created before authentication existed has no secret, so the
// caller recreates it.
func ensureProxySecret(vpnDir string) (string, bool, error) {
	p := filepath.Join(vpnDir, proxySecretFile)
	if b, err := os.ReadFile(p); err == nil {
		if v := strings.TrimSpace(string(b)); v != "" {
			return v, true, nil
		}
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", false, fmt.Errorf("vpn proxy secret: %w", err)
	}
	secret := hex.EncodeToString(raw)
	if err := os.WriteFile(p, []byte(secret+"\n"), 0o600); err != nil {
		return "", false, fmt.Errorf("write proxy secret %s: %w", p, err)
	}
	return secret, false, nil
}

// RedactURL returns u for logs with any credentials replaced by xxxxx.
func RedactURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	c := *u
	if c.User != nil {
		c.User = url.UserPassword(c.User.Username(), "xxxxx")
	}
	return c.String()
}

// ProxyURLForAccount returns the authenticated HTTP proxy URL for an account's
// VPN container, if the cached status says it is up. It never calls docker, so
// the per-request path has no subprocess cost. A tunnel with no secret is
// reported unavailable rather than handed out unauthenticated.
func (m *DockerManager) ProxyURLForAccount(accountID string) (*url.URL, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.status[accountID]
	if !ok || !st.Enabled || !st.Connected || st.ProxyURL == "" {
		return nil, false
	}
	u, err := url.Parse(st.ProxyURL)
	if err != nil || u.Host == "" {
		return nil, false
	}
	b, err := os.ReadFile(filepath.Join(m.dir, accountID, proxySecretFile))
	if err != nil {
		return nil, false
	}
	secret := strings.TrimSpace(string(b))
	if secret == "" {
		return nil, false
	}
	u.User = url.UserPassword(proxyUser, secret)
	return u, true
}

// EgressIP returns the public egress IP seen via the container (curl api.ipify.org inside it).
// It verifies tun0 exists before caching — before OpenVPN pushes redirect-gateway the
// container would egress via the Docker bridge → host IP (87.241...), which must not be cached.
func (m *DockerManager) EgressIP(ctx context.Context, accountID string) (string, error) {
	name := containerNameFor(accountID)
	m.mu.Lock()
	st, ok := m.status[accountID]
	if !ok || !st.Enabled {
		m.mu.Unlock()
		return "", fmt.Errorf("vpn not enabled for %s", accountID)
	}
	m.refreshOneLocked(context.Background(), accountID, st)
	enabled := st.Enabled && st.Connected
	m.mu.Unlock()
	if !enabled {
		return "", fmt.Errorf("vpn not enabled for %s", accountID)
	}
	// If tun0 not yet present, don't trust any egress (would be host IP). Return error to retry.
	// Mock stubs (tests) return unrelated IP strings without "tun0"; skip tun check when output looks like IP.
	if out, err := m.dockerExec(ctx, "exec", name, "ip", "link", "show", "tun0"); err != nil || strings.Contains(string(out), "does not exist") || strings.Contains(string(out), "No such") || strings.Contains(string(out), "Cannot find device") {
		if net.ParseIP(strings.TrimSpace(string(out))) == nil {
			// Real error phrase → tun not ready. If err != nil and no IP, treat as not ready.
			if err != nil || strings.Contains(string(out), "does not exist") || strings.Contains(string(out), "No such") || strings.Contains(string(out), "Cannot find device") {
				return "", fmt.Errorf("tun0 not ready for %s", accountID)
			}
		}
		// Else output was an IP (mock) → ignore tun check in tests
	}
	m.mu.Lock()
	cached := ""
	if s, ok := m.status[accountID]; ok {
		cached = s.EgressIP
	}
	m.mu.Unlock()
	if cached != "" {
		// Validate cached wasn't host IP from before tun came up: re-check via proxy+exec agree.
		// If cached is stale host IP, clear it and re-probe (don't return host IP as VPN egress).
		if u, ok := m.ProxyURLForAccount(accountID); ok {
			if live := fetchIPViaProxy(ctx, u); live != "" && live != cached {
				// Cached stale; fall through to re-probe.
			} else {
				return cached, nil
			}
		} else {
			return cached, nil
		}
	}
	if u, ok := m.ProxyURLForAccount(accountID); ok {
		if ip := fetchIPViaProxy(ctx, u); ip != "" {
			// Cross-check via docker exec to avoid caching host IP when tun just came up
			// but proxy still briefly egressed via bridge.
			if out, err := m.dockerExec(ctx, "exec", name, "curl", "-s", "--max-time", "5", "https://api.ipify.org"); err == nil {
				if execIP := strings.TrimSpace(string(out)); execIP == ip && net.ParseIP(ip) != nil {
					m.mu.Lock()
					if s, ok := m.status[accountID]; ok && s.Connected {
						s.EgressIP = ip
					}
					m.mu.Unlock()
					return ip, nil
				}
			}
			// Fall through to exec path if mismatch.
		}
	}
	out, err := m.dockerExec(ctx, "exec", name, "curl", "-s", "--max-time", "5", "https://api.ipify.org")
	if err != nil {
		return "", fmt.Errorf("docker exec curl: %w: %s", err, strings.TrimSpace(string(out)))
	}
	ip := strings.TrimSpace(string(out))
	if net.ParseIP(ip) == nil {
		return "", fmt.Errorf("invalid egress IP %q", ip)
	}
	m.mu.Lock()
	if s, ok := m.status[accountID]; ok {
		// Only cache when still connected.
		if s.Connected {
			s.EgressIP = ip
		}
	}
	m.mu.Unlock()
	return ip, nil
}

func fetchIPViaProxy(ctx context.Context, proxyURL *url.URL) string {
	proxyFn := http.ProxyURL(proxyURL)
	tr := &http.Transport{Proxy: proxyFn}
	cli := &http.Client{Transport: tr, Timeout: 6 * time.Second}
	ctx2, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx2, http.MethodGet, "https://api.ipify.org", nil)
	resp, err := cli.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	buf := make([]byte, 64)
	n, _ := resp.Body.Read(buf)
	ip := strings.TrimSpace(string(buf[:n]))
	if net.ParseIP(ip) == nil {
		return ""
	}
	return ip
}

// List returns a snapshot of all statuses with docker liveness reflected.
func (m *DockerManager) List() map[string]Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refreshAllLivenessLocked(context.Background())
	out := make(map[string]Status, len(m.status))
	for k, v := range m.status {
		out[k] = *v
	}
	return out
}

// GetStatus returns a snapshot of statuses (compat with Manager.GetStatus).
func (m *DockerManager) GetStatus() map[string]Status { return m.List() }

// waitForHealthyLocked waits up to timeout for the container to become healthy
// (Running && tun0 up). Called between container starts inside SyncAccounts while
// m.mu is held, so it MUST NOT acquire m.mu again (would deadlock with Health).
// It probes docker directly and peeks m.status without locking (safe because
// caller holds the lock).
func (m *DockerManager) waitForHealthyLocked(ctx context.Context, accountID string, timeout time.Duration) {
	name := containerNameFor(accountID)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		// Inline health check without locking m.mu.
		if out, err := m.dockerExec(ctx, "inspect", "--format", "{{.State.Running}}", name); err == nil && strings.TrimSpace(string(out)) == "true" {
			if _, err2 := m.dockerExec(ctx, "exec", name, "ip", "link", "show", "tun0"); err2 == nil {
				m.logger.Printf("vpn-docker: %s healthy (tun0 up), proceeding to next", name)
				return
			}
		}
		// If container already marked disconnected (AUTH_FAILED retry exhausted), stop waiting.
		if st, ok := m.status[accountID]; ok && !st.Connected {
			m.logger.Printf("vpn-docker: %s exited while waiting for healthy, proceeding to next", name)
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	m.logger.Printf("vpn-docker: %s waitForHealthy timed out after %s, proceeding to next", name, timeout)
}

// cloneRefs copies the account list (and VPN configs) for the reconciler.
func cloneRefs(refs []VPNAccountRef) []VPNAccountRef {
	out := make([]VPNAccountRef, len(refs))
	for i, r := range refs {
		out[i] = r
		if r.VPN != nil {
			cp := *r.VPN
			out[i].VPN = &cp
		}
	}
	return out
}

func (m *DockerManager) setLastRefs(refs []VPNAccountRef) {
	cp := cloneRefs(refs)
	m.mu.Lock()
	m.lastRefs = cp
	if m.restart == nil {
		m.restart = map[string]*restartState{}
	}
	m.mu.Unlock()
}

// StartReconciler checks the VPN containers every vpnReconcileInterval and
// restarts dead ones with backoff, even when the status page is not open.
// It returns when ctx ends.
func (m *DockerManager) StartReconciler(ctx context.Context) {
	go func() {
		t := time.NewTicker(vpnReconcileInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				m.ReconcileOnce(ctx)
			}
		}
	}()
}

// ReconcileOnce refreshes liveness of enabled containers and retries the ones
// that are not running, with exponential backoff per account.
func (m *DockerManager) ReconcileOnce(ctx context.Context) {
	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	m.mu.Lock()
	refs := cloneRefs(m.lastRefs)
	m.refreshAllLivenessLocked(rctx)
	now := time.Now()
	need := map[string]bool{}
	for _, ref := range refs {
		st, ok := m.status[ref.ID]
		if !ok || !st.Enabled || st.Connected {
			continue
		}
		if st.Error == "max 3 tunnels - disabled" {
			continue
		}
		rs := m.restart[ref.ID]
		if rs != nil && now.Before(rs.next) {
			continue
		}
		need[ref.ID] = true
		m.logger.Printf("vpn-docker: %s is not running (%s); restarting", ref.ID, st.Error)
	}
	m.mu.Unlock()
	if len(need) == 0 {
		return
	}
	_ = m.SyncAccounts(refs)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.restart == nil {
		m.restart = map[string]*restartState{}
	}
	for _, ref := range refs {
		st, ok := m.status[ref.ID]
		if !ok || !st.Enabled {
			continue
		}
		if st.Connected {
			delete(m.restart, ref.ID)
			continue
		}
		if st.Error == "max 3 tunnels - disabled" {
			continue
		}
		if !need[ref.ID] {
			// Failed by another sync; start its backoff window too so the
			// reconciler does not hammer it.
			if _, seen := m.restart[ref.ID]; !seen {
				m.restart[ref.ID] = &restartState{failures: 1, next: time.Now().Add(vpnRestartBackoff)}
			}
			continue
		}
		rs := m.restart[ref.ID]
		if rs == nil {
			rs = &restartState{}
			m.restart[ref.ID] = rs
		}
		rs.failures++
		delay := vpnRestartBackoff
		for i := 1; i < rs.failures && delay < vpnRestartBackoffMax; i++ {
			delay *= 2
		}
		if delay > vpnRestartBackoffMax {
			delay = vpnRestartBackoffMax
		}
		rs.next = time.Now().Add(delay)
	}
}

// Close kills all VPN containers.
func (m *DockerManager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range m.status {
		name := containerNameFor(id)
		_, _ = m.dockerExec(context.Background(), "rm", "-f", name)
	}
	m.status = make(map[string]*Status)
	m.restart = map[string]*restartState{}
}
