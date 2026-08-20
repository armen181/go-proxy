// Package vpn manages per-provider isolated Network Namespaces.
// Each enabled provider gets its own NetNS + veth pair + NAT + openvpn tun.
// Host default route is never touched — browser/ssh stay on wlan0/eth0.
package vpn

import (
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// Status describes the VPN state for one provider or per-account entry.
// Docker fields (ContainerID/ProxyPort/ProxyURL) are populated by DockerManager.
type Status struct {
	Provider    string    `json:"provider"`
	AccountID   string    `json:"accountId,omitempty"`
	Enabled     bool      `json:"enabled"`
	Connected   bool      `json:"connected"`
	NetNS       string    `json:"netns"`
	VethHost    string    `json:"vethHost,omitempty"`
	TunIP       string    `json:"tunIP,omitempty"`
	EgressIP    string    `json:"egressIp,omitempty"`
	Error       string    `json:"error,omitempty"`
	ContainerID string    `json:"containerId,omitempty"`
	ProxyPort   int       `json:"proxyPort,omitempty"`
	ProxyURL    string    `json:"proxyUrl,omitempty"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// VPNAccountRef is the per-account VPN descriptor passed to SyncAccounts.
// Caller typically provides all accounts; Manager filters to the active set.
type VPNAccountRef struct {
	ID       string
	Name     string
	Provider config.ProviderKind
	VPN      *config.AccountVPNConfig
	Enabled  bool   // account enabled
	State    string // account state e.g. "rate-limited", "invalid", "ok"
}

// EgressIPForAccount returns the public egress IP seen from inside the
// account's NetNS. Empty when VPN disabled or tun not connected.
func (m *Manager) EgressIPForAccount(ctx context.Context, accountID string) string {
	m.mu.Lock()
	st, ok := m.status[accountID]
	enabled := ok && st.Enabled && st.Connected
	m.mu.Unlock()
	if !enabled || !ExistsForAccount(accountID) {
		return ""
	}
	m.mu.Lock()
	cached := ""
	if s, ok := m.status[accountID]; ok {
		cached = s.EgressIP
	}
	m.mu.Unlock()
	if cached != "" {
		return cached
	}
	cmd := exec.CommandContext(ctx, "ip", "netns", "exec", nsNameForAccount(accountID),
		"curl", "-s", "--max-time", "5", "https://api.ipify.org")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	ip := strings.TrimSpace(string(out))
	if net.ParseIP(ip) == nil {
		return ""
	}
	m.mu.Lock()
	if s, ok := m.status[accountID]; ok {
		s.EgressIP = ip
	}
	m.mu.Unlock()
	return ip
}

// Manager reconciles desired VPN state with actual NetNS/openvpn processes.
type Manager struct {
	mu     sync.Mutex
	dir    string // base dir for ovpn files, e.g. <dataDir>/vpn
	status map[string]*Status
	procs  map[string]*exec.Cmd
	logger *log.Logger
}

// NewManager creates a Manager rooted at dir (e.g. <dataDir>/vpn).
func NewManager(dir string, logger *log.Logger) *Manager {
	if logger == nil {
		logger = log.New(os.Stderr, "vpn: ", log.LstdFlags)
	}
	return &Manager{
		dir:    dir,
		status: make(map[string]*Status),
		procs:  make(map[string]*exec.Cmd),
		logger: logger,
	}
}

// cidrAllocForAccount assigns deterministic /30 per account ID.
// Uses hash of accountID to pick 10.200.10-199 range, avoiding provider
// ranges 1 and 2.
func cidrAllocForAccount(accountID string) (hostCIDR, nsCIDR string) {
	h := 0
	for _, c := range accountID {
		h = (h*31 + int(c)) % 1000
	}
	h = h%190 + 10 // 10..199
	// Ensure no collision with provider ranges 1 and 2 (already avoided by +10, but keep check).
	if h == 1 || h == 2 {
		h += 10
	}
	return fmt.Sprintf("10.200.%d.1/30", h), fmt.Sprintf("10.200.%d.2/30", h)
}

// isAccountInactiveState reports whether State indicates the account should
// not have an active tunnel (rate-limited or invalid).
func isAccountInactiveState(state string) bool {
	s := strings.ToLower(strings.TrimSpace(state))
	// Normalize underscores/spaces to hyphen for comparison.
	s = strings.ReplaceAll(s, "_", "-")
	s = strings.ReplaceAll(s, " ", "-")
	return s == "rate-limited" || s == "invalid"
}

// SyncAccounts reconciles per-account VPN state with actual NetNS/openvpn
// processes. Active set = accounts where VPN != nil && VPN.Enabled &&
// Enabled && State not rate-limited/invalid. At most 3 may be active
// simultaneously; if more than 3 candidates, only first 3 (sorted by ID)
// are connected and the rest are marked with Error="max 3 tunnels - disabled".
// The method is idempotent and safe to call on every config change / poll.
func (m *Manager) SyncAccounts(accounts []VPNAccountRef) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Filter to candidates.
	var candidates []VPNAccountRef
	for _, a := range accounts {
		if a.VPN == nil || !a.VPN.Enabled {
			continue
		}
		if !a.Enabled {
			continue
		}
		if isAccountInactiveState(a.State) {
			continue
		}
		candidates = append(candidates, a)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].ID < candidates[j].ID })

	var errMax error
	var overflow []VPNAccountRef
	if len(candidates) > 3 {
		overflow = candidates[3:]
		candidates = candidates[:3]
		errMax = fmt.Errorf("at most 3 account VPNs may be active simultaneously (got %d)", len(candidates)+len(overflow))
	}

	activeSet := make(map[string]VPNAccountRef, len(candidates))
	for _, c := range candidates {
		activeSet[c.ID] = c
	}
	overflowSet := make(map[string]bool, len(overflow))
	for _, o := range overflow {
		overflowSet[o.ID] = true
	}

	// Ensure active candidates.
	for _, c := range candidates {
		if err := m.ensureAccountLocked(c); err != nil {
			m.logger.Printf("vpn: ensure account %s: %v", c.ID, err)
			st := m.getOrCreateStatusLocked(c.ID)
			st.AccountID = c.ID
			st.Provider = string(c.Provider)
			st.Enabled = true
			st.Connected = false
			st.Error = err.Error()
			st.UpdatedAt = time.Now()
		}
	}

	// Mark overflow as disabled with specific error.
	for _, o := range overflow {
		_ = m.disableAccountLocked(o.ID)
		st := m.getOrCreateStatusLocked(o.ID)
		st.AccountID = o.ID
		st.Provider = string(o.Provider)
		st.Enabled = false
		st.Connected = false
		st.Error = "max 3 tunnels - disabled"
		st.UpdatedAt = time.Now()
	}

	// Disable accounts not in active set but previously tracked.
	// Covers: account VPN disabled, account disabled, rate-limited/invalid,
	// or unlisted. Overflow already handled above.
	for _, a := range accounts {
		if _, ok := activeSet[a.ID]; ok {
			continue
		}
		if overflowSet[a.ID] {
			continue
		}
		if _, exists := m.status[a.ID]; exists {
			_ = m.disableAccountLocked(a.ID)
		}
	}

	return errMax
}

// ensureAccountLocked sets up per-account NetNS + veth + ovpn file + openvpn inside NS.
// Caller must hold m.mu.
func (m *Manager) ensureAccountLocked(acct VPNAccountRef) error {
	if acct.VPN == nil {
		return fmt.Errorf("vpn config nil for account %s", acct.ID)
	}
	hostCIDR, nsCIDR := cidrAllocForAccount(acct.ID)

	// 1. NetNS
	if err := EnsureForAccount(acct.ID); err != nil {
		return fmt.Errorf("netns: %w", err)
	}
	// 2. veth pair + NAT
	if err := SetupVethForAccount(acct.ID, hostCIDR, nsCIDR); err != nil {
		m.logger.Printf("vpn: veth account %s: %v (degraded)", acct.ID, err)
	}

	// 3. Write ovpn file
	vpnDir := filepath.Join(m.dir, acct.ID)
	if err := os.MkdirAll(vpnDir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", vpnDir, err)
	}
	ovpnPath := filepath.Join(vpnDir, "client.ovpn")
	if err := os.WriteFile(ovpnPath, []byte(acct.VPN.OVPN), 0o600); err != nil {
		return fmt.Errorf("write ovpn %s: %w", ovpnPath, err)
	}
	if acct.VPN.AuthUser != "" {
		authPath := filepath.Join(vpnDir, "auth.txt")
		authContent := acct.VPN.AuthUser + "\n" + acct.VPN.AuthPass + "\n"
		if err := os.WriteFile(authPath, []byte(authContent), 0o600); err != nil {
			return fmt.Errorf("write auth %s: %w", authPath, err)
		}
	}

	// 4. If openvpn already running for this account, keep it.
	if _, ok := m.procs[acct.ID]; ok {
		st := m.getOrCreateStatusLocked(acct.ID)
		st.AccountID = acct.ID
		st.Provider = string(acct.Provider)
		st.Enabled = true
		st.Connected = true
		st.NetNS = nsNameForAccount(acct.ID)
		st.VethHost = "veth-a" + shortAccountID4(acct.ID) + "-h"
		st.Error = ""
		st.UpdatedAt = time.Now()
		return nil
	}

	// 5. Spawn openvpn inside account NetNS (via pkexec when needed — see privilegedCommand).
	authPath := filepath.Join(vpnDir, "auth.txt")
	openvpnArgs := []string{"netns", "exec", nsNameForAccount(acct.ID), "openvpn", "--config", ovpnPath, "--verb", "3"}
	if acct.VPN.AuthUser != "" {
		openvpnArgs = append(openvpnArgs, "--auth-user-pass", authPath)
	}
	args2 := append([]string{"ip"}, openvpnArgs...)
	cmd := privilegedCommand(args2...)
	logPath := filepath.Join(vpnDir, "openvpn.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err == nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	if err := cmd.Start(); err != nil {
		m.logger.Printf("vpn: openvpn start account %s: %v (degraded — direct egress)", acct.ID, err)
		st := m.getOrCreateStatusLocked(acct.ID)
		st.AccountID = acct.ID
		st.Provider = string(acct.Provider)
		st.Enabled = true
		st.Connected = false
		st.NetNS = nsNameForAccount(acct.ID)
		st.Error = fmt.Sprintf("openvpn not started (need CAP_NET_ADMIN): %v", err)
		st.UpdatedAt = time.Now()
		return nil
	}
	m.procs[acct.ID] = cmd
	go func(p string, c *exec.Cmd, lf *os.File) {
		_ = c.Wait()
		if lf != nil {
			lf.Close()
		}
		m.mu.Lock()
		delete(m.procs, p)
		if st, ok := m.status[p]; ok {
			st.Connected = false
			st.Error = "openvpn exited"
			st.UpdatedAt = time.Now()
		}
		m.mu.Unlock()
		m.logger.Printf("vpn: openvpn account %s exited", p)
	}(acct.ID, cmd, logFile)

	st := m.getOrCreateStatusLocked(acct.ID)
	st.AccountID = acct.ID
	st.Provider = string(acct.Provider)
	st.Enabled = true
	st.Connected = true
	st.NetNS = nsNameForAccount(acct.ID)
	st.VethHost = "veth-a" + shortAccountID4(acct.ID) + "-h"
	st.Error = ""
	st.UpdatedAt = time.Now()
	m.logger.Printf("vpn: account %s NetNS %s veth %s ovpn %s → openvpn pid %d", acct.ID, st.NetNS, st.VethHost, ovpnPath, cmd.Process.Pid)
	return nil
}

// disableAccountLocked tears down per-account openvpn proc and marks status disabled.
// Caller must hold m.mu.
func (m *Manager) disableAccountLocked(accountID string) error {
	if cmd, ok := m.procs[accountID]; ok {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(os.Interrupt)
			go func(c *exec.Cmd) {
				time.Sleep(2 * time.Second)
				_ = c.Process.Kill()
			}(cmd)
		}
		delete(m.procs, accountID)
	}
	if st, ok := m.status[accountID]; ok {
		st.Enabled = false
		st.Connected = false
		st.Error = ""
		st.UpdatedAt = time.Now()
	}
	return nil
}

func (m *Manager) getOrCreateStatusLocked(provider string) *Status {
	if st, ok := m.status[provider]; ok {
		return st
	}
	st := &Status{Provider: provider}
	m.status[provider] = st
	return st
}

// GetStatus returns a snapshot of all provider/account VPN statuses.
func (m *Manager) GetStatus() map[string]Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]Status, len(m.status))
	for k, v := range m.status {
		out[k] = *v
	}
	return out
}

// GetStatusForAccount returns status for one accountID.
func (m *Manager) GetStatusForAccount(accountID string) (Status, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.status[accountID]
	if !ok {
		return Status{AccountID: accountID}, false
	}
	return *st, true
}

// Close shuts down all openvpn processes. Called on daemon shutdown.
func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for p, cmd := range m.procs {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(os.Interrupt)
		}
		_ = RemoveForAccount(p)
	}
	m.procs = make(map[string]*exec.Cmd)
}

// DialContextForAccount returns a DialContext that dials inside the
// account's NetNS when its VPN is enabled. Falls back to direct dial when
// VPN unavailable.
func (m *Manager) DialContextForAccount(accountID string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	m.mu.Lock()
	st, ok := m.status[accountID]
	enabled := ok && st.Enabled
	m.mu.Unlock()
	if !enabled {
		return nil
	}
	return DialViaAccountNS(accountID)
}
