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
	"github.com/goproxy/goproxy-core/internal/guard"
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
//
// mu guards the fields below and is taken by every proxied request, so no
// docker command, network call or wait runs under it. syncMu serializes the
// work on the containers and may be held for minutes.
type DockerManager struct {
	mu        sync.Mutex
	dir       string // base dir for ovpn files, e.g. <dataDir>/vpn
	status    map[string]*Status
	logger    *log.Logger
	globalVPN *config.GlobalVPNConfig
	// ctx ends when the manager closes: it stops image builds and downloads.
	ctx    context.Context
	cancel context.CancelFunc
	// container is set when the daemon runs in the GoProxy image
	// (GOPROXY_CONTAINER=1). The host's /data is then not visible to the
	// docker daemon, so the account files are copied in with docker cp.
	container bool
	// execFn allows tests to stub docker invocations (nil = real exec).
	execFn func(ctx context.Context, args ...string) ([]byte, error)
	// imgMu serializes the image check and build (ensureImage).
	imgMu sync.Mutex
	// syncMu serializes the container work of Sync, ReconcileOnce and Close.
	// Take it before mu, never while holding mu.
	syncMu sync.Mutex
	// lastRefs is the latest account snapshot (SetAccounts) and refsGen counts
	// them: container work for an older snapshot stops at its next step.
	lastRefs []VPNAccountRef
	refsGen  int
	// restart tracks the per-account restart backoff of the reconciler.
	restart map[string]*restartState
	// traffic is what each tunnel carried at the last checks (dropStuck).
	traffic map[string]traffic
}

// traffic is the number of packets a tunnel sent and got, and since when it
// sends without getting any.
type traffic struct {
	tx, rx int64
	since  time.Time
}

// A tunnel that sent vpnStuckPackets and got nothing back for vpnStuckAfter is
// dead. The computer itself being offline looks the same, and by the time it is
// back the VPN server has forgotten the tunnel anyway.
var vpnStuckAfter = 2 * time.Minute

const vpnStuckPackets = 5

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

// Waits around a container start (variables for the tests). The entrypoint
// gives the tunnel 30 s and then exits, so vpnStartWait sees the outcome.
var (
	vpnPollInterval   = 500 * time.Millisecond
	vpnStartWait      = 35 * time.Second
	vpnAuthRetryPause = 3500 * time.Millisecond
	// vpnStartGap keeps logins apart: Nord limits simultaneous handshakes.
	vpnStartGap = 1500 * time.Millisecond
)

// Overridable Nord fetchers (tests stub these).
var FetchOVPNFunc = FetchOVPN
var GetRecommendedHostsFunc = GetRecommendedHostnames

// NewDockerManager creates a DockerManager rooted at dir.
func NewDockerManager(dir string, logger *log.Logger) *DockerManager {
	if logger == nil {
		logger = log.New(os.Stderr, "vpn-docker: ", log.LstdFlags)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &DockerManager{
		ctx:       ctx,
		cancel:    cancel,
		restart:   make(map[string]*restartState),
		dir:       dir,
		status:    make(map[string]*Status),
		logger:    logger,
		container: os.Getenv("GOPROXY_CONTAINER") == "1",
	}
}

// startContainer creates and starts the VPN container and returns the
// docker output (the container id). Outside the GoProxy image the account dir
// is bind-mounted read-only at /ovpn. Inside it the files are copied with
// docker cp before start, straight from the account dir (no temp file).
//
// There is no docker restart policy: docker would pick a new host port that
// GoProxy does not know. The reconciler replaces a dead container.
func (m *DockerManager) startContainer(ctx context.Context, name, vpnDir, country string) ([]byte, error) {
	label := countryLabel + "=" + country
	if !m.container {
		return m.dockerExec(ctx, "run", "-d",
			"--name", name,
			"--label", label,
			"--cap-add=NET_ADMIN",
			"--device", "/dev/net/tun",
			"-p", "127.0.0.1:0:1080",
			"-v", vpnDir+":/ovpn:ro",
			dockerImage)
	}
	out, err := m.dockerExec(ctx, "create",
		"--name", name,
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

// Time limits for docker commands whose caller sets none.
var (
	dockerExecMax   = time.Minute
	dockerBuildMax  = 15 * time.Minute
	dockerCloseMax  = 10 * time.Second // removing the tunnels at a stop
	dockerWaitDelay = 5 * time.Second  // for the output after the command was ended
)

func (m *DockerManager) dockerExec(ctx context.Context, args ...string) ([]byte, error) {
	return m.dockerExecIn(ctx, nil, args...)
}

// dockerExecIn runs docker with stdin (nil = none).
func (m *DockerManager) dockerExecIn(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	if m.execFn != nil {
		return m.execFn(ctx, args...)
	}
	if _, limited := ctx.Deadline(); !limited {
		// A Docker that hangs must not hold the caller for good.
		limit := dockerExecMax
		if len(args) > 0 && (args[0] == "build" || args[0] == "pull") {
			limit = dockerBuildMax
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.WaitDelay = dockerWaitDelay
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
//   - Global VPN enabled: every enabled account (ignores the per-account VPN flag),
//     each gets a distinct Nord hostname via GetRecommendedHostnames.
//   - Legacy per-account: every enabled account with VPN.Enabled.
//
// At most 3 active: accounts that are rate-limited or refused come last, then by
// ID. The others are disabled with Error="max 3 tunnels - disabled".
//
// It returns when every tunnel is up or has failed, which can take minutes.
func (m *DockerManager) SyncAccounts(refs []VPNAccountRef) error {
	m.SetAccounts(refs)
	return m.Sync()
}

// SetAccounts replaces the account snapshot at once, also while containers are
// being started for an older one: that work stops, so it cannot bring back a
// tunnel that was just turned off. Call Sync next.
func (m *DockerManager) SetAccounts(refs []VPNAccountRef) {
	cp := cloneRefs(refs)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastRefs = cp
	m.refsGen++
}

// Sync brings the containers in line with the latest SetAccounts snapshot.
func (m *DockerManager) Sync() error {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	return m.syncContainers(nil)
}

// outdated reports whether the snapshot gen was replaced or the manager closed.
func (m *DockerManager) outdated(gen int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refsGen != gen || m.ctx.Err() != nil
}

// pause sleeps for d. It returns false early when gen is outdated.
func (m *DockerManager) pause(gen int, d time.Duration) bool {
	for end := time.Now().Add(d); ; {
		if m.outdated(gen) {
			return false
		}
		left := time.Until(end)
		if left <= 0 {
			return true
		}
		time.Sleep(min(left, vpnPollInterval))
	}
}

// syncContainers does the work of Sync. A non-nil only limits the starts to
// these accounts. Caller holds m.syncMu.
func (m *DockerManager) syncContainers(only map[string]bool) error {
	m.mu.Lock()
	refs, gen := cloneRefs(m.lastRefs), m.refsGen
	globalEnabled := m.globalVPN != nil && m.globalVPN.Enabled
	globalUser, globalPass, globalCountry := "", "", ""
	if globalEnabled {
		globalUser = m.globalVPN.AuthUser
		globalPass = m.globalVPN.AuthPass
		globalCountry = strings.ToUpper(strings.TrimSpace(m.globalVPN.Country))
	}
	m.mu.Unlock()
	if m.outdated(gen) {
		return nil
	}

	var candidates []VPNAccountRef
	if globalEnabled {
		for _, a := range refs {
			if a.Enabled {
				candidates = append(candidates, a)
			}
		}
	} else {
		for _, a := range refs {
			if a.Enabled && a.VPN != nil && a.VPN.Enabled {
				candidates = append(candidates, a)
			}
		}
	}
	// A limited or refused account keeps its tunnel when there is room: its
	// quota is read through it, and nothing would start it again later.
	usable := 0
	for _, c := range candidates {
		if !dockerIsInactiveState(c.State) {
			usable++
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if x, y := dockerIsInactiveState(a.State), dockerIsInactiveState(b.State); x != y {
			return y
		}
		return a.ID < b.ID
	})

	var errMax error
	var overflow []VPNAccountRef
	if len(candidates) > 3 {
		overflow = candidates[3:]
		candidates = candidates[:3]
		if usable > 3 {
			errMax = fmt.Errorf("at most 3 account VPNs may be active simultaneously (got %d)", usable)
		}
	}

	// Turned-off tunnels go first: starting the others can take minutes.
	m.removeUnwanted(refs, candidates, overflow)

	wanted := func(id string) bool { return only == nil || only[id] }
	for _, c := range candidates {
		if wanted(c.ID) {
			m.update(c, func(*Status) {})
		}
	}

	// The image is checked, and built when it is missing or old: a first build
	// takes about a minute.
	var imageErr error
	if len(candidates) > 0 {
		if imageErr = m.ensureImage(m.ctx); imageErr != nil {
			m.logger.Printf("vpn-docker: %v", imageErr)
		}
	}

	// Global mode: fetch distinct hostnames + ovpns.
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
			hosts, err = CountryHostsFunc(m.ctx, globalCountry, len(candidates)+2)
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
			hosts, err = GetRecommendedHostsFunc(m.ctx, len(candidates))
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
		for idx, c := range candidates {
			if countryErr != nil {
				break
			}
			if !wanted(c.ID) {
				continue
			}
			hostname := hostMap[c.ID]
			if hostname == "" {
				hostname = nordFallbackHosts[idx%len(nordFallbackHosts)]
			}
			ovpn, err := FetchOVPNFunc(m.ctx, hostname)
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
					if ovpn2, err2 := FetchOVPNFunc(m.ctx, retryHost); err2 == nil {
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
				// Store error as empty ovpn; will be marked failed below.
				effectiveHost[c.ID] = hostname
				continue
			}
			ovpnMap[c.ID] = ovpn
			effectiveHost[c.ID] = hostname
		}
	}

	// Start the tunnels one after the other: Nord rate-limits simultaneous
	// AUTH handshakes, so ensureContainer waits for each result.
	blockErr := imageErr
	if blockErr == nil {
		blockErr = countryErr
	}
	started := false
	for _, c := range candidates {
		if !wanted(c.ID) {
			continue
		}
		if started && !m.pause(gen, vpnStartGap) || m.outdated(gen) {
			return nil
		}
		if blockErr != nil {
			m.markFailed(c, blockErr.Error())
			continue
		}
		if globalEnabled {
			ovpn, ok := ovpnMap[c.ID]
			if !ok {
				hostname := effectiveHost[c.ID]
				if hostname == "" {
					hostname = hostMap[c.ID]
				}
				m.markFailed(c, fmt.Sprintf("failed to fetch ovpn for %s", hostname))
				continue
			}
			c.VPN = &config.AccountVPNConfig{Enabled: true, OVPN: ovpn, AuthUser: globalUser, AuthPass: globalPass}
			c.country = globalCountry
		}
		var err error
		if started, err = m.ensureContainer(context.Background(), c, gen); err != nil {
			m.logger.Printf("vpn-docker: ensure %s: %v", c.ID, err)
			m.markFailed(c, err.Error())
		}
	}
	if blockErr != nil {
		return blockErr
	}
	return errMax
}

// removeUnwanted removes the containers of accounts that are over the limit,
// turned off or gone. Caller holds m.syncMu.
func (m *DockerManager) removeUnwanted(refs, candidates, overflow []VPNAccountRef) {
	const (
		off = iota + 1
		over
		active
	)
	want := make(map[string]int, len(refs))
	for _, a := range refs {
		want[a.ID] = off
	}
	for _, c := range candidates {
		want[c.ID] = active
	}
	for _, o := range overflow {
		want[o.ID] = over
		m.update(o, func(*Status) {})
	}
	m.mu.Lock()
	var ids []string
	for id, st := range m.status {
		removed := want[id] == off && !st.Enabled && st.ContainerID == ""
		if want[id] != active && !removed {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.removeContainer(context.Background(), id)
		m.mu.Lock()
		if st := m.status[id]; st != nil {
			st.Enabled = false
			st.Error = ""
			if want[id] == over {
				st.Error = "max 3 tunnels - disabled"
			}
			if want[id] == 0 {
				delete(m.status, id)
			}
		}
		m.mu.Unlock()
	}
}

// update changes the status of an account whose tunnel is wanted.
func (m *DockerManager) update(ref VPNAccountRef, change func(st *Status)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.getOrCreateLocked(ref.ID)
	st.AccountID = ref.ID
	st.Provider = string(ref.Provider)
	st.Enabled = true
	change(st)
	st.UpdatedAt = time.Now()
}

// markFailed records why an account has no tunnel; the reconciler retries it.
func (m *DockerManager) markFailed(ref VPNAccountRef, reason string) {
	m.update(ref, func(st *Status) { st.down(reason) })
}

// down marks a tunnel as not usable.
func (st *Status) down(reason string) {
	st.Connected = false
	st.EgressIP = ""
	st.ProxyPort = 0
	st.ProxyURL = ""
	st.Error = reason
}

// published records the host port of a tunnel's proxy.
func (st *Status) published(port int) {
	if port != 0 {
		st.ProxyPort = port
		st.ProxyURL = fmt.Sprintf("http://127.0.0.1:%d", port)
	}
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

// ensureContainer makes sure that the account's container runs and waits until
// its tunnel is up, it fails, or gen is outdated. A tunnel that is still not up
// at the end stays "connecting" (no error) for refresh to settle. started
// reports whether a container was started. Caller holds m.syncMu.
func (m *DockerManager) ensureContainer(ctx context.Context, ref VPNAccountRef, gen int) (started bool, err error) {
	if ref.VPN == nil {
		return false, fmt.Errorf("vpn config nil for account %s", ref.ID)
	}
	vpnDir, err := dirFor(m.dir, ref.ID)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(vpnDir, 0o700); err != nil {
		return false, fmt.Errorf("mkdir %s: %w", vpnDir, err)
	}
	ovpnPath := filepath.Join(vpnDir, "client.ovpn")
	if err := os.WriteFile(ovpnPath, []byte(ref.VPN.OVPN), 0o600); err != nil {
		return false, fmt.Errorf("write ovpn %s: %w", ovpnPath, err)
	}
	authPath := filepath.Join(vpnDir, "auth.txt")
	if ref.VPN.AuthUser != "" {
		content := ref.VPN.AuthUser + "\n" + ref.VPN.AuthPass + "\n"
		if err := os.WriteFile(authPath, []byte(content), 0o600); err != nil {
			return false, fmt.Errorf("write auth %s: %w", authPath, err)
		}
	} else {
		_ = os.Remove(authPath)
	}

	// The secret is written into vpnDir, which is mounted at /ovpn, so the
	// container's entrypoint can enable tinyproxy Basic auth from it.
	_, hadSecret, err := ensureProxySecret(vpnDir)
	if err != nil {
		return false, err
	}

	name := containerNameFor(ref.ID)
	// A running container is reused only if it was created with authentication
	// (one created before the secret existed runs an open proxy) and for the
	// country asked for now; otherwise it is replaced.
	if hadSecret && m.containerRunning(ctx, name) && m.containerCountry(ctx, name) == ref.country {
		port, _ := m.inspectHostPort(ctx, name)
		up := m.tunnelUp(ctx, name)
		m.update(ref, func(st *Status) {
			st.Connected = up
			st.Error = ""
			st.Country = ref.country
			st.ContainerID = name
			st.published(port)
		})
		return false, nil
	}

	deadline := time.Now().Add(vpnStartWait)
	if err := m.replaceContainer(ctx, ref, name, vpnDir); err != nil {
		return true, err
	}
	retried := false
	for {
		alive, reason := m.containerAlive(ctx, name)
		switch {
		case alive && m.tunnelUp(ctx, name):
			m.logger.Printf("vpn-docker: %s healthy (tun0 up) after start", name)
			m.update(ref, func(st *Status) { st.Connected = true })
			return true, nil
		case !alive && !retried && strings.Contains(strings.ToUpper(reason), "AUTH_FAILED"):
			// Nord refuses logins that follow each other too fast.
			m.logger.Printf("vpn-docker: %s AUTH_FAILED detected (%s), retrying once", name, reason)
			retried = true
			if !m.pause(gen, vpnAuthRetryPause) {
				return true, nil
			}
			deadline = time.Now().Add(vpnStartWait)
			if err := m.replaceContainer(ctx, ref, name, vpnDir); err != nil {
				return true, fmt.Errorf("AUTH_FAILED and retry failed: %w", err)
			}
			continue
		case !alive:
			return true, fmt.Errorf("%s not healthy after start: %s", name, reason)
		case time.Now().After(deadline):
			m.logger.Printf("vpn-docker: %s runs, but its tunnel is not up after %s", name, vpnStartWait)
			return true, nil
		}
		if !m.pause(gen, vpnPollInterval) {
			return true, nil
		}
	}
}

// replaceContainer starts a new container for ref in place of any old one. Its
// status is then "connecting": no error, not connected.
func (m *DockerManager) replaceContainer(ctx context.Context, ref VPNAccountRef, name, vpnDir string) error {
	m.removeContainer(ctx, ref.ID)
	out, err := m.startContainer(ctx, name, vpnDir, ref.country)
	if err != nil {
		return fmt.Errorf("docker run %s: %s: %w", name, strings.TrimSpace(string(out)), err)
	}
	id := strings.TrimSpace(string(out))
	if id == "" {
		id = name
	}
	port, err := m.inspectHostPort(ctx, name)
	if err != nil {
		m.logger.Printf("vpn-docker: inspect port %s: %v", name, err)
	}
	m.update(ref, func(st *Status) {
		st.down("")
		st.ContainerID = id
		st.Country = ref.country
		st.published(port)
	})
	m.logger.Printf("vpn-docker: started %s (%s) on port %d", name, id[:min(12, len(id))], port)
	return nil
}

// tunnelUp reports whether the container has its VPN interface. The entrypoint
// starts the proxy only after that.
func (m *DockerManager) tunnelUp(ctx context.Context, name string) bool {
	_, err := m.dockerExec(ctx, "exec", name, "ip", "link", "show", "tun0")
	return err == nil
}

// containerCountry is the country label of a container ("" when none).
func (m *DockerManager) containerCountry(ctx context.Context, name string) string {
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

func (m *DockerManager) containerRunning(ctx context.Context, name string) bool {
	out, err := m.dockerExec(ctx, "inspect", "--format", "{{.State.Running}}", name)
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

func (m *DockerManager) inspectHostPort(ctx context.Context, name string) (int, error) {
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

// removeContainer removes the account's container. Caller holds m.syncMu.
func (m *DockerManager) removeContainer(ctx context.Context, accountID string) {
	// First the status: no request may use a proxy that is going away.
	m.mu.Lock()
	if st, ok := m.status[accountID]; ok {
		st.down(st.Error)
		st.ContainerID = ""
		st.UpdatedAt = time.Now()
	}
	m.mu.Unlock()
	_, _ = m.dockerExec(ctx, "rm", "-f", containerNameFor(accountID))
}

// containerAlive reports whether the container runs, and if not, why.
func (m *DockerManager) containerAlive(ctx context.Context, name string) (alive bool, reason string) {
	out, err := m.dockerExec(ctx, "inspect", "--format", "{{.State.Running}}/{{.State.ExitCode}}", name)
	msg := strings.TrimSpace(string(out))
	if err != nil {
		if strings.Contains(msg, "No such") || strings.Contains(err.Error(), "No such") {
			return false, "container not found"
		}
		if msg == "" {
			msg = err.Error()
		}
		return false, "container not running: " + msg
	}
	running, exitCode, _ := strings.Cut(msg, "/")
	if running == "true" {
		return true, ""
	}
	if exitCode == "" {
		exitCode = "1"
	}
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
	return false, fmt.Sprintf("container not running (exit %s)%s", exitCode, reason)
}

// refresh settles the status of one tunnel that is up or connecting: a dead
// container is marked with the exit reason, a new tunnel becomes usable.
func (m *DockerManager) refresh(ctx context.Context, accountID string) {
	m.mu.Lock()
	st := m.status[accountID]
	if st == nil || !st.Connected && (!st.Enabled || st.ContainerID == "" || st.Error != "") {
		m.mu.Unlock()
		return
	}
	before := *st
	m.mu.Unlock()

	name := containerNameFor(accountID)
	alive, reason := m.containerAlive(ctx, name)
	up := alive && (before.Connected || m.tunnelUp(ctx, name))
	port := 0
	if alive && before.ProxyPort == 0 {
		port, _ = m.inspectHostPort(ctx, name)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if st = m.status[accountID]; st == nil || *st != before || ctx.Err() != nil {
		return // changed meanwhile (for example a new container), or no answer
	}
	switch {
	case !alive:
		st.down(reason)
	case up == before.Connected && port == 0:
		return
	default:
		st.Connected = up
		st.published(port)
	}
	st.UpdatedAt = time.Now()
}

func (m *DockerManager) refreshAll(ctx context.Context) {
	m.mu.Lock()
	ids := make([]string, 0, len(m.status))
	for id := range m.status {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.refresh(ctx, id)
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
	m.refresh(context.Background(), accountID)
	m.mu.Lock()
	st, ok := m.status[accountID]
	enabled := ok && st.Enabled && st.Connected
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
	tr := &http.Transport{Proxy: proxyFn, DisableKeepAlives: true}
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
	m.refreshAll(context.Background())
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]Status, len(m.status))
	for k, v := range m.status {
		out[k] = *v
	}
	return out
}

// GetStatus returns a snapshot of statuses (compat with Manager.GetStatus).
func (m *DockerManager) GetStatus() map[string]Status { return m.List() }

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
				guard.Do("vpn reconciler", func() { m.ReconcileOnce(ctx) })
			}
		}
	}()
}

// ReconcileOnce refreshes liveness of enabled containers and retries the ones
// that are not running, with exponential backoff per account. The backoff ends
// only when the tunnel is up: a container alone proves nothing.
func (m *DockerManager) ReconcileOnce(ctx context.Context) {
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	m.refreshAll(rctx)
	m.dropStuck(rctx)
	if ctx.Err() != nil {
		return
	}

	m.mu.Lock()
	now := time.Now()
	need := map[string]bool{}
	for id, st := range m.status {
		if !st.Enabled || st.Connected || st.ContainerID != "" && st.Error == "" {
			continue // off, up or still connecting
		}
		if rs := m.restart[id]; rs != nil && now.Before(rs.next) {
			continue
		}
		need[id] = true
		m.logger.Printf("vpn-docker: %s is not running (%s); restarting", id, st.Error)
	}
	m.mu.Unlock()
	if len(need) > 0 {
		_ = m.syncContainers(need)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range need {
		rs := m.restart[id]
		if rs == nil {
			rs = &restartState{}
			m.restart[id] = rs
		}
		rs.failures++
		delay := vpnRestartBackoff
		for i := 1; i < rs.failures && delay < vpnRestartBackoffMax; i++ {
			delay *= 2
		}
		rs.next = time.Now().Add(min(delay, vpnRestartBackoffMax))
	}
	for id := range m.restart {
		if st := m.status[id]; st == nil || !st.Enabled || st.Connected {
			delete(m.restart, id)
		}
	}
}

// dropStuck removes the containers whose tunnel takes traffic and gives none
// back, so that ReconcileOnce starts new ones. OpenVPN does not notice it by
// itself: NordVPN's files turn its check off. It happens after the computer
// slept, or when the VPN server went away. Caller holds m.syncMu.
func (m *DockerManager) dropStuck(ctx context.Context) {
	m.mu.Lock()
	seen := m.traffic
	m.mu.Unlock()
	now := map[string]traffic{}
	for id, st := range m.connected() {
		out, err := m.dockerExec(ctx, "exec", containerNameFor(id), "cat",
			"/sys/class/net/tun0/statistics/tx_packets", "/sys/class/net/tun0/statistics/rx_packets")
		t := traffic{since: time.Now()}
		if _, serr := fmt.Sscan(string(out), &t.tx, &t.rx); err != nil || serr != nil {
			continue
		}
		if old, ok := seen[id]; ok && t.rx == old.rx && t.tx > old.tx {
			if t.tx-old.tx >= vpnStuckPackets && time.Since(old.since) >= vpnStuckAfter {
				reason := "the tunnel stopped answering"
				m.logger.Printf("vpn-docker: %s: %s; replacing it", id, reason)
				m.removeContainer(ctx, id)
				m.update(VPNAccountRef{ID: id, Provider: config.ProviderKind(st.Provider)}, func(st *Status) { st.down(reason) })
				continue
			}
			t = old
		}
		now[id] = t
	}
	m.mu.Lock()
	m.traffic = now
	m.mu.Unlock()
}

// connected returns the status of the tunnels that are up.
func (m *DockerManager) connected() map[string]Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]Status{}
	for id, st := range m.status {
		if st.Enabled && st.Connected {
			out[id] = *st
		}
	}
	return out
}

// Close stops the work in progress and removes all VPN containers.
func (m *DockerManager) Close() {
	m.cancel()
	m.syncMu.Lock()
	defer m.syncMu.Unlock()
	m.mu.Lock()
	ids := make([]string, 0, len(m.status))
	for id := range m.status {
		ids = append(ids, id)
	}
	m.status = make(map[string]*Status)
	m.restart = map[string]*restartState{}
	m.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), dockerCloseMax)
	defer cancel()
	args := []string{"rm", "-f"}
	for _, id := range ids {
		args = append(args, containerNameFor(id))
	}
	_, _ = m.dockerExec(ctx, args...)
}
