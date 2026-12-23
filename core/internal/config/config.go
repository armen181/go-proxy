// Package config implements the GoProxy core configuration model and its
// encrypted-at-rest persistence.
//
// A Config is held in memory in plaintext at runtime. When persisted with a
// password it is serialized to JSON, encrypted with AES-256-GCM using a key
// derived from the password via Argon2id, and stored as an encrypted envelope
// (salt + nonce + ciphertext). When no password is supplied the file is a
// plain JSON document — a deliberate dev/headless affordance.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/atomicfile"
)

const (
	// ConfigVersion is the current on-disk schema version.
	ConfigVersion = 1

	// DefaultProxyPort is the loopback port opencode points at.
	DefaultProxyPort = 4880
	// DefaultAdminPort is the loopback port for the admin REST/SSE API.
	DefaultAdminPort = 4881
	// DefaultProxyBind is the IP the proxy listener binds to (loopback).
	DefaultProxyBind = "127.0.0.1"
	// DefaultAdminBind is the IP the admin API / web UI listener binds to
	// (loopback). Set 0.0.0.0 or :: to expose the web UI on the LAN.
	DefaultAdminBind = "127.0.0.1"
	// DefaultSwitchThreshold is the fraction of any window at which an
	// account stops being eligible for routing (98%).
	DefaultSwitchThreshold = 0.98
	// DefaultPollIntervalSec is the quota poll period in seconds.
	DefaultPollIntervalSec = 60
	// DefaultMachineCheckSec is the Remote PC re-check period in seconds.
	DefaultMachineCheckSec = 60
	// DefaultQuotaWaitHours is how long a request may wait when every account
	// for its model is out of quota (settings.quotaWaitHours); 0 turns it off.
	DefaultQuotaWaitHours = 12
	// MaxQuotaWaitHours bounds quotaWaitHours (three days).
	MaxQuotaWaitHours = 72
	// MinProxyTokenLen is the minimum length of settings.proxyToken when set.
	// A short shared secret on a LAN-exposed listener is guessable; 16 chars
	// is the same floor as the web password.
	MinProxyTokenLen = 16
	// MinMachineCheckSec and MaxMachineCheckSec bound a non-zero re-check
	// period (15 s to one hour). 0 turns the periodic check off.
	MinMachineCheckSec = 15
	MaxMachineCheckSec = 3600

	// MinSwitchThreshold / MaxSwitchThreshold bound the configurable switch
	// threshold (50%–100%).
	MinSwitchThreshold = 0.50
	MaxSwitchThreshold = 1.00
)

// ProviderKind identifies the upstream provider an account belongs to.
type ProviderKind string

const (
	// ProviderOpenCode is the OpenCode Go Zen API (default).
	ProviderOpenCode ProviderKind = "opencode"
	// ProviderCommandCode is the Command Code gateway (api.commandcode.ai).
	ProviderCommandCode ProviderKind = "commandcode"
	// ProviderOpenDesign is the Open-Design AMR link gateway
	// (amr-link.open-design.ai; OpenAI-compatible).
	ProviderOpenDesign ProviderKind = "open-design"
)

// DefaultOpenDesignUpstream is the Open-Design AMR link API base URL. The /v1
// version segment is part of the base: inference paths are appended after it.
const DefaultOpenDesignUpstream = "https://amr-link.open-design.ai/v1"

// DefaultOpenDesignControlUpstream is the Open-Design control-plane base URL.
// It reports the Coding Plan allowance and accepts ONLY the control key
// (vela_ctrl_…); the runtime key is rejected with 401. Paths under /api/v1 are
// appended to this base.
const DefaultOpenDesignControlUpstream = "https://amr-api.open-design.ai"

// Valid reports whether p is a known provider kind. Empty (unset) is valid —
// Normalize defaults it to opencode.
func (p ProviderKind) Valid() bool {
	switch p {
	case "", ProviderOpenCode, ProviderCommandCode, ProviderOpenDesign:
		return true
	default:
		return false
	}
}

// String renders the provider kind (used for display).
func (p ProviderKind) String() string {
	if p == "" {
		return string(ProviderOpenCode)
	}
	return string(p)
}

// Account is one managed subscription (OpenCode Go, Command Code or
// Open-Design).
type Account struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Key      string            `json:"key"`
	Enabled  bool              `json:"enabled"`
	Provider ProviderKind      `json:"provider,omitempty"`
	VPN      *AccountVPNConfig `json:"vpn,omitempty"`
	// ControlKey is the Open-Design control-plane credential (vela_ctrl_…).
	// It reads the Coding Plan allowance from amr-api.open-design.ai and is
	// NEVER sent to the model plane. Optional; absent means the control-plane
	// usage is reported unsupported (there is no fallback to Key, which that
	// plane rejects with 401). Only meaningful for ProviderOpenDesign.
	ControlKey string `json:"controlKey,omitempty"`
}

// User is one managed API user. Each user holds a bearer token (stored as a
// SHA-256 hash — the plaintext is shown once at creation) that opencode or any
// client presents on the proxy port; the proxy attributes every proxied
// request to the matching user for per-user statistics.
type User struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// TokenHash is SHA-256 hex of the bearer token; the plaintext token is
	// never persisted.
	TokenHash string `json:"tokenHash"`
	Enabled   bool   `json:"enabled"`
	CreatedAt string `json:"createdAt,omitempty"`
	// MonthlyBudget is the user's monthly spend cap in USD (0 = unlimited).
	MonthlyBudget float64 `json:"monthlyBudget,omitempty"`
	// RPM is the user's requests-per-minute cap (0 = unlimited).
	RPM int `json:"rpm,omitempty"`
	// TPM is the user's tokens-per-minute cap (0 = unlimited).
	TPM int `json:"tpm,omitempty"`
	// AllowedModels restricts the user to these models (normalized match;
	// empty = all models allowed).
	AllowedModels []string `json:"allowedModels,omitempty"`
	// DeniedModels blocks these models regardless of AllowedModels
	// (normalized match; denied wins over allowed).
	DeniedModels []string `json:"deniedModels,omitempty"`
	// ConsoleTokens are the opencode sign-in credentials issued to this user
	// (hashes only, newest last).
	ConsoleTokens []ConsoleToken `json:"consoleTokens,omitempty"`
}

// RoutingRule pins a model (or "*" for the wildcard rule) to an ordered
// fallback chain of account IDs.
type RoutingRule struct {
	Model string   `json:"model"`
	Chain []string `json:"chain"`
	// UseOthers: when the chain's accounts cannot serve, the other accounts
	// help out. Without it the chain is all there is, and requests stop.
	UseOthers bool `json:"useOthers,omitempty"`
}

// ProviderGroup clusters accounts into a named pool that acts as a single
// provider: the router treats a group's member accounts as one failover chain
// (when one account nears its quota limit the next one serves), and the group
// can be selected for specific model types via its model allow-list.
type ProviderGroup struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Accounts is the ordered member account ids (trial order = account
	// priority within the group, used as the stable tie-break).
	Accounts []string `json:"accounts"`
	// Models is the allow-list: the ONLY models this group may serve. Empty =
	// all models allowed (unrestricted group).
	Models []string `json:"models,omitempty"`
	// Enabled selects the group for routing. Disabled groups are skipped.
	Enabled bool `json:"enabled"`
	// Paused suspends this group only (per-group kill-switch). The global
	// routing pause still suspends everything.
	Paused bool `json:"paused,omitempty"`
}

// PushSettings configures outbound phone notifications. URLs may point at a
// private ntfy topic (https://ntfy.sh/<topic>), a Gotify server (gotifyUrl +
// gotifyToken) or any webhook that accepts a JSON event. WaitMinutes is how
// long a session may wait for peak/quota before a "session waiting" alert
// fires (0 = default 10, negative = off).
type PushSettings struct {
	NtfyURL     string `json:"ntfyUrl,omitempty"`
	GotifyURL   string `json:"gotifyUrl,omitempty"`
	GotifyToken string `json:"gotifyToken,omitempty"`
	WebhookURL  string `json:"webhookUrl,omitempty"`
	WaitMinutes int    `json:"waitMinutes,omitempty"`
	SkipJobs    bool   `json:"skipJobs,omitempty"` // no push when a Remote PC job ends (the bell still lists it)
}

// PushEnabled reports whether any outbound push channel is configured.
func (p *PushSettings) PushEnabled() bool {
	return p != nil && (p.NtfyURL != "" || p.GotifyURL != "" || p.WebhookURL != "")
}

// EffectivePushWait is the session-wait alert delay: default 10 minutes,
// negative disables it.
func (p *PushSettings) EffectiveWait() time.Duration {
	if p == nil {
		return 10 * time.Minute
	}
	if p.WaitMinutes < 0 {
		return 0
	}
	if p.WaitMinutes == 0 {
		return 10 * time.Minute
	}
	return time.Duration(p.WaitMinutes) * time.Minute
}

// Settings holds the tunable runtime settings.
type Settings struct {
	ProxyPort int `json:"proxyPort"`
	AdminPort int `json:"adminPort"`
	// DSHGatewayPort is where GoProxy shows the Remote PCs' DeepSeek Harness
	// web UIs (Open DSH), on the admin bind address: its own origin, so a
	// page of a PC can never read the admin UI's login. 0 = adminPort + 1.
	DSHGatewayPort int `json:"dshGatewayPort,omitempty"`
	// ProxyBind is the IP the proxy listener binds to. Default 127.0.0.1
	// (loopback); setting 0.0.0.0 or :: binds all interfaces (LAN access to
	// the proxy).
	ProxyBind string `json:"proxyBind,omitempty"`
	// AdminBind is the IP the admin API / web UI listener binds to. Default
	// 127.0.0.1 (loopback); setting 0.0.0.0 or :: binds all interfaces so
	// the web UI is reachable from the local network. The admin API still
	// requires a bearer token or a logged-in web UI session.
	AdminBind       string  `json:"adminBind,omitempty"`
	SwitchThreshold float64 `json:"switchThreshold"`
	PollIntervalSec int     `json:"pollIntervalSec"`
	// AllowTailscale lets Remote PCs live on Tailscale addresses
	// (100.64.0.0/10), which are otherwise refused as not local-network.
	AllowTailscale bool `json:"allowTailscale,omitempty"`
	// Push configures phone/push notifications (ntfy, Gotify, generic
	// webhook). Nil or empty URLs means notifications are off; the event
	// history and web bell still work.
	Push *PushSettings `json:"push,omitempty"`
	// CompactAtTokens starts client auto-compaction earlier when the session
	// context reaches this many tokens (0 = client default). Client configs
	// (opencode Setup, DSH Set up) are written from it.
	CompactAtTokens int `json:"compactAtTokens,omitempty"`
	// CompactAtTokensModels overrides CompactAtTokens per model id (bare or
	// provider-scoped); a model with no entry follows the global value.
	CompactAtTokensModels map[string]int `json:"compactAtTokensModels,omitempty"`
	// MachineCheckSec is how often the web UI re-checks Remote PCs while
	// the page is open, in seconds. 0 means never (only Check now). Nil
	// means the default (60); a pointer keeps 0 apart from "not set".
	// Allowed values: 0, or MinMachineCheckSec..MaxMachineCheckSec.
	MachineCheckSec *int `json:"machineCheckSec,omitempty"`
	// MachineAlertMinutes is how long a Remote PC may be offline before the
	// monitor raises an alert (0 = default 5; negative turns offline alerts off).
	MachineAlertMinutes *int `json:"machineAlertMinutes,omitempty"`
	// QuotaWaitHours is how long a request may wait when every account for
	// its model is out of quota or rate-limited, until the first one is back
	// (proxy/quota_wait.go). 0 means never wait: answer 429 at once. Nil
	// means the default (12). Allowed: 0 to MaxQuotaWaitHours.
	QuotaWaitHours *int `json:"quotaWaitHours,omitempty"`
	Autostart      bool `json:"autostart"`
	// Notifications enables desktop notifications for account switch /
	// all-accounts-limited events (ARCHITECTURE.md §14 Q4; default ON).
	//
	// It is a *bool so a nil (absent from JSON) means "default": old configs
	// and clients that don't send the field keep the default instead of
	// silently flipping to false.
	Notifications *bool `json:"notifications"`
	// ProxyToken, when set, is an API key the proxy accepts from opencode
	// (optional). Auth is required (no anonymous access) when it is set, when
	// at least one API user is enabled, or when the proxy binds non-loopback.
	ProxyToken string `json:"proxyToken,omitempty"`
	// AllowedHosts lists extra Host/Origin names (DNS names or IP literals)
	// that the web UI, admin API and proxy accept besides loopback, this
	// machine's own addresses and hostname. Rejected names are logged once per
	// hour so you can add them here.
	AllowedHosts []string `json:"allowedHosts,omitempty"`
	// PinnedModels are the models the Models page always shows first, by their
	// ModelKey.
	PinnedModels []string `json:"pinnedModels,omitempty"`
	// OtherGoProxies are GoProxys on other computers of the network. Settings
	// shows their health and version, nothing else.
	OtherGoProxies []OtherGoProxy `json:"otherGoProxies,omitempty"`
	// ExactAccountOrder: the first account in the account order that can serve
	// does. Without it (default) the order counts between providers, and within
	// one the account whose quota resets first leads.
	ExactAccountOrder bool `json:"exactAccountOrder,omitempty"`
	// CrossProviderFailover lets a provider-pinned request (/open-design/v1,
	// /opencode-go/v1, /commandcode/v1) fall back to the SAME model on the
	// other providers' accounts when every account of the pinned provider is
	// out of quota or rate-limited. nil = on (default); false = stay pinned.
	CrossProviderFailover *bool `json:"crossProviderFailover,omitempty"`
	// CacheGuard blocks a session whose prompt cache keeps missing (nil =
	// on with defaults; see internal/cachewatch).
	CacheGuard *CacheGuardSettings `json:"cacheGuard,omitempty"`
	// PeakHours overrides the peak-hour schedule used by "Pause in peak
	// hours" (nil = DeepSeek: Mon–Fri 01:00–04:00 and 06:00–10:00 UTC).
	PeakHours *PeakHoursSettings `json:"peakHours,omitempty"`
	// Opencode tunes how opencode sees GoProxy (sign-in address, provider
	// name, workspace name, models shown in opencode).
	Opencode OpencodeSettings `json:"opencode"`
	// CaptureBodies enables capturing proxied request bodies to the bodies
	// log (request_bodies.log) so they can be replayed (M2). Default OFF —
	// off keeps today's privacy behavior (requests.log stays content-free).
	CaptureBodies bool `json:"captureBodies,omitempty"`
	// CaptureResponses enables capturing the last N proxied responses in
	// memory for the dashboard Inspect view (request + response content).
	// Default OFF — opt-in like CaptureBodies. Bodies are capped per response
	// and the ring holds only the most recent entries; nothing touches disk.
	CaptureResponses bool `json:"captureResponses,omitempty"`
	// ReplayMaxBodiesMB caps the bodies log ring in MB (default 64; 0 →
	// default).
	ReplayMaxBodiesMB int `json:"replayMaxBodiesMB,omitempty"`
	// BodiesRetentionHours is how long captured request bodies are kept (the
	// bodies ring only; requests.log keeps its 30-day window). Default 24, max
	// 720. Zero means default.
	BodiesRetentionHours int `json:"bodiesRetentionHours,omitempty"`
	// RedactEnabled is the master toggle for the PII redaction layer (M4).
	// When on, captured request bodies and stored error strings are scrubbed
	// with the built-in + user-supplied RedactPatterns before persistence.
	// The proxy ignores this field and always redacts (proxy.redactor); it
	// stays so that older config files and API clients keep working.
	// Redaction never touches what is sent upstream.
	RedactEnabled bool `json:"redactEnabled,omitempty"`
	// RedactPatterns are extra RE2 patterns (one per entry) applied on top of
	// the built-in defaults when RedactEnabled. Empty = built-ins only.
	RedactPatterns []string `json:"redactPatterns,omitempty"`
	// RedactReplacement is the substitution text for redaction matches
	// (default "[REDACTED]").
	RedactReplacement string `json:"redactReplacement,omitempty"`
	// VisionBridge enables reading images for text-only models (default OFF —
	// opt-in, VISION_BRIDGE_REQUIREMENTS.md). It is a *VisionBridgeSettings so
	// a nil (absent from JSON) means "never configured" (three-case semantics:
	// never configured / configured off / configured on — absent ≠ off). When
	// the bridge is enabled but no engine is configured, image parts are
	// stripped into a readable placeholder instead of a raw upstream 400.
	VisionBridge *VisionBridgeSettings `json:"visionBridge,omitempty"`
	// ToolResultAging enables compacting old, large tool results in the
	// forwarded body after the model has acted on them (default OFF — opt-in,
	// TOOL_RESULT_AGING_REQUIREMENTS.md). Pointer + omitempty (three-case:
	// never configured / off / on).
	ToolResultAging *ToolResultAgingSettings `json:"toolResultAging,omitempty"`
	// ShrinkImages shrinks the screenshots (base64 images) in forwarded
	// requests before they are sent: "" (off, the default), "medium" (longest
	// side 1024 px) or "small" (768 px). Every retry sends the same smaller
	// body; the captured body keeps the original. See internal/imageshrink.
	ShrinkImages string `json:"shrinkImages,omitempty"`
	// TrayEnabled is no longer used: the tray is a separate program
	// (goproxy-tray) that the daemon never starts. The key is still read and
	// written so old configs load and save unchanged; nothing reads it.
	TrayEnabled *bool `json:"trayEnabled,omitempty"`

	// GlobalVPN is the master VPN toggle (one Nord service credential pair
	// applied to all enabled accounts with distinct egress). Nil/absent =
	// never configured → OFF. Enabled requires AuthUser/AuthPass.
	GlobalVPN *GlobalVPNConfig `json:"globalVpn,omitempty"`
	// LowWrite is the low-write mode for SD cards: writes to
	// disk are batched and most data is kept in memory. Nil (absent) = off
	// with the default memory size. See LowWriteSettings.
	LowWrite *LowWriteSettings `json:"lowWrite,omitempty"`
	// MCP is the MCP server switch for Remote PCs (/mcp). Nil (absent) = off.
	MCP *MCPSettings `json:"mcp,omitempty"`
	// NightlyBackup is the automatic backup. Nil (absent) = off. Its
	// passphrase is in a file of the data folder, never here.
	NightlyBackup *NightlyBackup `json:"nightlyBackup,omitempty"`
}

// NightlyBackup configures the automatic backup.
type NightlyBackup struct {
	Enabled bool `json:"enabled"`
	Keep    int  `json:"keep,omitempty"` // files to keep; 0 = DefaultNightlyKeep
	// Folder is where the files go; "" = backups in the data folder.
	Folder string `json:"folder,omitempty"`
}

const (
	DefaultNightlyKeep = 7
	MaxNightlyKeep     = 365
)

// Nightly resolves the automatic backup's settings.
func (s Settings) Nightly() NightlyBackup {
	var n NightlyBackup
	if s.NightlyBackup != nil {
		n = *s.NightlyBackup
	}
	if n.Keep == 0 {
		n.Keep = DefaultNightlyKeep
	}
	return n
}

// LowWriteSettings configures low-write mode. MemoryMB is the total of
// everything kept in memory while the mode is on (32 to 200 MB; 0 means the
// default, 200).
type LowWriteSettings struct {
	Enabled  bool `json:"enabled"`
	MemoryMB int  `json:"memoryMB,omitempty"`
}

const (
	// DefaultLowWriteMemoryMB is the memory total when none is set.
	DefaultLowWriteMemoryMB = 200
	// MinLowWriteMemoryMB and MaxLowWriteMemoryMB bound lowWrite.memoryMB.
	MinLowWriteMemoryMB = 32
	MaxLowWriteMemoryMB = 200
)

// LowWriteOn reports whether low-write mode is switched on.
func (s Settings) LowWriteOn() bool {
	return s.LowWrite != nil && s.LowWrite.Enabled
}

// LowWriteMemoryMB resolves the memory total (the default when unset).
func (s Settings) LowWriteMemoryMB() int {
	if s.LowWrite == nil || s.LowWrite.MemoryMB == 0 {
		return DefaultLowWriteMemoryMB
	}
	return s.LowWrite.MemoryMB
}

// LowWriteBudget is how the memory total is shared between the parts that
// keep data in memory, in bytes.
type LowWriteBudget struct {
	Requests    int64 // request list (at most 8 MB: every state read scans it)
	ToolResults int64 // retained tool results (aging)
	Log         int64 // daemon log (at most 2 MB)
	Bodies      int64 // captured request bodies: the rest
}

// LowWriteBudget splits LowWriteMemoryMB: requests 15% (at most 8 MB), tool
// results 20%, log 5% (at most 2 MB), captured bodies the rest.
func (s Settings) LowWriteBudget() LowWriteBudget {
	total := int64(s.LowWriteMemoryMB()) << 20
	b := LowWriteBudget{
		Requests:    min(total*15/100, 8<<20),
		ToolResults: total * 20 / 100,
		Log:         min(total*5/100, 2<<20),
	}
	b.Bodies = total - b.Requests - b.ToolResults - b.Log
	return b
}

// ToolResultAgingSettings configures tool-result aging. Enabled=false (with
// the block present) is the operator's explicit "off"; nil (block absent)
// means never configured (default applies: OFF).
type ToolResultAgingSettings struct {
	Enabled bool `json:"enabled"`
	// MinBytes is the size floor for aging (0 → the aging package default,
	// 32 KiB).
	MinBytes int `json:"minBytes,omitempty"`
	// Frontier is the number of newest tool results always left intact
	// (0 → the aging package default, 4).
	Frontier int `json:"frontier,omitempty"`
	// RetentionTTLDays is how long original bytes are kept in the private
	// retention store (0 = receipts only, no originals persisted; else
	// clamped to [MinRetentionTTLDays, 365]).
	RetentionTTLDays int `json:"retentionTTLDays,omitempty"`
}

// VisionBridgeSettings configures the vision bridge (reading images for
// text-only models). Enabled=false (with the block present) is the operator's
// explicit "off" and is never re-enabled by a default change; nil (block
// absent) means never configured.
type VisionBridgeSettings struct {
	Enabled bool `json:"enabled"`
	// Engine is an account id or model id used to read images. Empty =
	// automatic (cheapest vision-capable enabled model) in Phase B; Phase A
	// performs no resolution and no engine calls. Kept for backward compat
	// (Engine pin still supported).
	Engine string `json:"engine,omitempty"`
	// Effort maps to the vision model's reasoning effort when supported.
	// Valid values: "" | "low" | "medium" | "high".
	Effort string `json:"effort,omitempty"`
	// Local points at an operator-owned vision endpoint (Ollama/LM Studio).
	Local *LocalVision `json:"local,omitempty"`
	// Provider selects the preferred provider for vision reads.
	// "" = auto across providers (legacy), "opencode" | "commandcode".
	Provider ProviderKind `json:"provider,omitempty"`
	// VisionModel is the model id that supports images in that provider
	// (e.g. "gpt-5.6-luna", normalized bare or slug). Empty = auto cheapest.
	VisionModel string `json:"visionModel,omitempty"`
}

// LocalVision is an operator-owned vision endpoint (Ollama/LM Studio). It is
// never auto-selected; when set it is the only engine used.
type LocalVision struct {
	// BaseURL is the local endpoint base URL (http(s) literal with host).
	BaseURL string `json:"baseUrl,omitempty"`
	// Model is the local vision model id (e.g. "qwen2.5vl:3b"). Required
	// when BaseURL is set.
	Model string `json:"model,omitempty"`
}

// AccountVPNConfig holds per-account isolated VPN egress (Docker, host
// untouched).
type AccountVPNConfig struct {
	Enabled  bool   `json:"enabled"`
	OVPN     string `json:"ovpn,omitempty"`
	AuthUser string `json:"authUser,omitempty"`
	AuthPass string `json:"authPass,omitempty"`
}

// GlobalVPNConfig holds the master VPN toggle — one Nord service credential
// pair applied to all enabled accounts with distinct egress IPs (Docker
// factory auto-downloads ovpn files). Kept in Settings as "globalVpn".
type GlobalVPNConfig struct {
	Enabled  bool   `json:"enabled"`
	AuthUser string `json:"authUser,omitempty"`
	AuthPass string `json:"authPass,omitempty"`
	// Country is the NordVPN country of the exits, as a two-letter code (DE,
	// US); "" lets NordVPN recommend servers.
	Country string `json:"country,omitempty"`
}

// ValidVisionEfforts is the fixed allow-list of effort values ("" = default).
var ValidVisionEfforts = map[string]bool{
	"":       true,
	"low":    true,
	"medium": true,
	"high":   true,
}

// machineCheckPtr returns a pointer to v (for Settings.MachineCheckSec).
func machineCheckPtr(v int) *int { return &v }

// QuotaWait is how long a request may wait for quota (0: not at all).
func (s Settings) QuotaWait() time.Duration {
	h := DefaultQuotaWaitHours
	if s.QuotaWaitHours != nil {
		h = *s.QuotaWaitHours
	}
	return time.Duration(h) * time.Hour
}

// MachineCheckInterval returns the Remote PC re-check period in seconds:
// the configured value, or DefaultMachineCheckSec when it is not set. 0
// means the periodic check is off.
func (s Settings) MachineCheckInterval() int {
	if s.MachineCheckSec == nil {
		return DefaultMachineCheckSec
	}
	return *s.MachineCheckSec
}

// MachineAlertDelay is how long a Remote PC may be offline before an alert.
// Default 5 minutes; a negative value disables offline alerts.
func (s Settings) MachineAlertDelay() time.Duration {
	if s.MachineAlertMinutes == nil {
		return 5 * time.Minute
	}
	if *s.MachineAlertMinutes < 0 {
		return 0
	}
	if *s.MachineAlertMinutes == 0 {
		return 5 * time.Minute
	}
	return time.Duration(*s.MachineAlertMinutes) * time.Minute
}

// MachineDiskAlertPercent is the disk-use threshold (default 90%).
func (s Settings) MachineDiskAlertPercent() int {
	return 90
}

// MaxPollIntervalSec bounds the quota poll period (one day).
const MaxPollIntervalSec = 86400

// MaxSizeMB bounds every *MB setting (0 keeps the default).
const MaxSizeMB = 4096

// DefaultReplayMaxBodiesMB is the default bodies log ring cap in MB.
const DefaultReplayMaxBodiesMB = 64

// DefaultBodiesRetentionHours is how long captured request bodies are kept.
const DefaultBodiesRetentionHours = 24

// MaxBodiesRetentionHours is the upper bound for bodiesRetentionHours (30 days).
const MaxBodiesRetentionHours = 720

// DefaultRedactReplacement is the substitution text for redaction matches.
const DefaultRedactReplacement = "[REDACTED]"

// Tool-result aging clamp bounds (TOOL_RESULT_AGING_REQUIREMENTS.md §3.5):
// MinBytes below 1 KiB is rejected/clamped up; RetentionTTLDays lives in
// {0} ∪ [1,365] (0 = receipts only — no originals persisted).
const (
	// MinToolResultAgingBytes is the floor for a configured MinBytes
	// (1 KiB; 0 always means "use the aging package default", 32 KiB).
	MinToolResultAgingBytes = 1 << 10
	// MinRetentionTTLDays is the smallest nonzero RetentionTTLDays: the valid
	// range is {0} ∪ [1, 365] — 0 = receipts only (no originals persisted),
	// any positive value is at least 1 day (doc §3.5, R3.4).
	MinRetentionTTLDays = 1
	// MaxToolResultAgingTTLDays is the ceiling for RetentionTTLDays.
	MaxToolResultAgingTTLDays = 365
)

// NotificationsEnabled resolves the notifications toggle with the default.
func (s Settings) NotificationsEnabled() bool {
	return s.Notifications == nil || *s.Notifications
}

// PriceRow is the per-1M-token USD price entry for one model (Section 12 of
// ARCHITECTURE.md). It is estimator-only data: the upstream /usage percent is
// always authoritative for routing.
type PriceRow struct {
	Model      string  `json:"model"`
	In         float64 `json:"in"`
	Out        float64 `json:"out"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	// U is the monthly usage allowance (USD) embedded per model.
	U float64 `json:"u"`
}

// PriceTable maps model ID → price row. It ships with the config so it can be
// updated without a release.
type PriceTable map[string]PriceRow

// AdminAuth is the web UI login (username + Argon2id-hashed password).
type AdminAuth struct {
	Username     string `json:"username"`
	PasswordHash []byte `json:"passwordHash"` // Argon2id
	Salt         []byte `json:"salt"`
	// MustChange is set on every start while the web UI password is still
	// the first-run or default one (see EnsureAdminAuth). It is recomputed
	// from the credentials file each start, so it never goes stale.
	MustChange bool `json:"mustChange,omitempty"`
}

// AdminAuthUsername returns the web UI login username ("" when no admin auth
// is configured). Safe on nil AdminAuth.
func (c *Config) AdminAuthUsername() string {
	if c == nil || c.AdminAuth == nil {
		return ""
	}
	return c.AdminAuth.Username
}

// Machine is a remote PC managed over SSH (Remote PCs menu). HostKey is the
// pinned host key in authorized_keys form; it stays empty until confirmed.
// The password of an install is never stored.
type Machine struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
	User    string `json:"user"`
	HostKey string `json:"hostKey,omitempty"`
	// PendingHostKey is the host key an unconfirmed PC presented, or a new key
	// offered after the pinned one changed, kept until the user confirms it.
	// PendingHostKeyChanged marks the latter case.
	PendingHostKey        string `json:"pendingHostKey,omitempty"`
	PendingHostKeyChanged bool   `json:"pendingHostKeyChanged,omitempty"`
	AddedAt               string `json:"addedAt"`
	// ConsoleUserID is the GoProxy user that opencode on this PC signs in as.
	ConsoleUserID string `json:"consoleUserID,omitempty"`
	// WebUIPassword is the opencode web UI password last set by GoProxy. It
	// is never sent to the UI.
	WebUIPassword string `json:"webUIPassword,omitempty"`
	// WebUILAN is true when GoProxy set the web UI to listen on the LAN.
	WebUILAN bool `json:"webUILAN,omitempty"`
	// WebUIPort is the port GoProxy last set for the web UI (0 = opencode's
	// default).
	WebUIPort int `json:"webUIPort,omitempty"`
	// Models are the models opencode on this PC lists while ModelsSet is true
	// (otherwise the general "Show in opencode" list applies). DefaultModel is
	// the one it starts with.
	Models       []string `json:"models,omitempty"`
	ModelsSet    bool     `json:"modelsSet,omitempty"`
	DefaultModel string   `json:"defaultModel,omitempty"`
	// HeaderTimeoutSec is how long opencode on this PC waits for the first
	// answer; 0 follows the general setting (see PCHeaderTimeoutSec).
	HeaderTimeoutSec int `json:"headerTimeoutSec,omitempty"`
	// CompactAtTokens overrides the global early-compaction threshold for
	// every model on this PC; 0 follows the global/model settings.
	CompactAtTokens int `json:"compactAtTokens,omitempty"`
	// DSHUserID is the GoProxy user that DeepSeek Harness (dsh) on this PC
	// uses; its key is written to the PC's ~/.dsh/.env.
	DSHUserID string `json:"dshUserID,omitempty"`
	// DSHPort is the port of dsh's web UI (0 = 3080). DSHLocalOnly binds it to
	// 127.0.0.1 instead of the PC's local-network address. New PCs start with
	// it on; a PC stored without it stays on the network until the owner
	// changes it (the phone app opens dsh there).
	DSHPort      int  `json:"dshPort,omitempty"`
	DSHLocalOnly bool `json:"dshLocalOnly,omitempty"`
	// DSHGatewayPort is GoProxy's own port for this PC's dsh pages (Open DSH),
	// kept so links survive a restart. 0 = none given out yet.
	DSHGatewayPort int `json:"dshGatewayPort,omitempty"`
	// Apps are web apps on the PC's localhost that GoProxy can open.
	Apps []PCApp `json:"apps,omitempty"`
	// DSHMCPKeyID is the MCP key Set up DSH made for dsh on this PC (AI
	// access to the Remote PCs); "" when it has none.
	DSHMCPKeyID string `json:"dshMCPKeyID,omitempty"`
	// DSHSkipVersion is the dsh version this PC went back from. "Update
	// everything" leaves it alone; the PC's own Update DSH does not.
	DSHSkipVersion string `json:"dshSkipVersion,omitempty"`
	// MCPKeyID is the MCP key Setup made for opencode on this PC (AI access
	// to the Remote PCs); "" when it has none.
	MCPKeyID string `json:"mcpKeyID,omitempty"`
}

// PCApp is a web app on a PC's localhost, a dev server for example. Port is the
// app's on the PC; GatewayPort is GoProxy's own port that shows it (0 = none
// given out yet).
type PCApp struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Port        int    `json:"port"`
	GatewayPort int    `json:"gatewayPort,omitempty"`
}

// SSHIdentity is GoProxy's own SSH key, used to log in to remote PCs.
// PublicKey is an authorized_keys line.
type SSHIdentity struct {
	PrivateKeyPEM string `json:"privateKeyPEM"`
	PublicKey     string `json:"publicKey"`
}

// Config is the full on-disk configuration.
type Config struct {
	Version int `json:"version"`
	// WrittenBy is the GoProxy version that last wrote this file. An older
	// binary warns when it loads a newer file (its save can drop fields the
	// newer binary knew about).
	WrittenBy string    `json:"writtenBy,omitempty"`
	Accounts  []Account `json:"accounts"`
	Users     []User    `json:"users,omitempty"`
	// APITokens are the per-device admin API credentials (phone app). Stored
	// as SHA-256 hashes only; kept on Config (not Settings) so the settings
	// PUT round-trip can never wipe them.
	APITokens []APIToken    `json:"apiTokens,omitempty"`
	Routing   []RoutingRule `json:"routing"`
	// Groups clusters accounts into named provider pools (additive: an empty
	// list keeps today's flat account routing). Each group acts as a single
	// provider with internal failover; see ProviderGroup.
	Groups   []ProviderGroup `json:"groups,omitempty"`
	Settings Settings        `json:"settings"`
	Prices   PriceTable      `json:"prices"`
	// PricesVersion is the shipped-price revision the stored Prices were
	// normalized to (see CurrentPricesVersion). Additive: 0 on older configs.
	PricesVersion int `json:"pricesVersion,omitempty"`
	// AdminAuth is the web UI login (username + Argon2id-hashed password).
	// It is seeded with the default login on first run / legacy configs.
	AdminAuth *AdminAuth `json:"adminAuth,omitempty"`
	// OpenDesignUpstream is the Open-Design AMR link API base URL. Runtime
	// wiring populated from the --open-design-upstream flag (default
	// DefaultOpenDesignUpstream); never persisted (json:"-").
	OpenDesignUpstream string `json:"-"`
	// OpenDesignAPIKey is the Open-Design API token. Runtime wiring populated
	// from the --open-design-api-key flag / the OD_API_TOKEN env; never
	// persisted (json:"-"). It is the fallback credential for open-design
	// requests that carry no per-account key.
	OpenDesignAPIKey string `json:"-"`
	// OpenDesignControlUpstream is the Open-Design control-plane base URL.
	// Runtime wiring populated from the --open-design-control-upstream flag
	// (default DefaultOpenDesignControlUpstream); never persisted (json:"-").
	OpenDesignControlUpstream string `json:"-"`
	// OpenDesignControlKey is the operator-provided control-plane credential
	// (vela_ctrl_…). Runtime wiring from --open-design-control-api-key / the
	// OD_CONTROL_TOKEN env; never persisted (json:"-"). Per-account
	// Account.ControlKey wins over this fallback.
	OpenDesignControlKey string `json:"-"`
	// Machines are the remote PCs (Remote PCs menu). Additive: absent in
	// older configs.
	Machines []Machine `json:"machines,omitempty"`
	// SSHIdentity is GoProxy's SSH key for remote PCs, generated on first use.
	SSHIdentity *SSHIdentity `json:"sshIdentity,omitempty"`
	// MCPKeys are the credentials of the MCP server. Kept on Config (not
	// Settings) so a settings PUT cannot change them; never exported.
	MCPKeys []MCPKey `json:"mcpKeys,omitempty"`
}

// New returns a Config with defaults applied.
func New() *Config {
	return &Config{
		Version:  ConfigVersion,
		Settings: DefaultSettings(),
		Prices:   DefaultPriceTable(),
	}
}

// DefaultSettings returns the documented defaults.
func DefaultSettings() Settings {
	t := true
	return Settings{
		ProxyPort:         DefaultProxyPort,
		AdminPort:         DefaultAdminPort,
		ProxyBind:         DefaultProxyBind,
		AdminBind:         DefaultAdminBind,
		SwitchThreshold:   DefaultSwitchThreshold,
		PollIntervalSec:   DefaultPollIntervalSec,
		MachineCheckSec:   machineCheckPtr(DefaultMachineCheckSec),
		Notifications:     &t,
		ReplayMaxBodiesMB: DefaultReplayMaxBodiesMB,
		RedactReplacement: DefaultRedactReplacement,
	}
}

// Normalize fills in defaults for zero-valued settings and clamps the switch
// threshold into [MinSwitchThreshold, MaxSwitchThreshold]. It returns the
// receiver for chaining.
func (c *Config) Normalize() *Config {
	c.dropUnknownMCPMachines()
	if c.Version == 0 {
		c.Version = ConfigVersion
	}
	if c.Settings.ProxyPort == 0 {
		c.Settings.ProxyPort = DefaultProxyPort
	}
	if c.Settings.AdminPort == 0 {
		c.Settings.AdminPort = DefaultAdminPort
	}
	if c.Settings.ProxyBind == "" {
		c.Settings.ProxyBind = DefaultProxyBind
	}
	if c.Settings.AdminBind == "" {
		c.Settings.AdminBind = DefaultAdminBind
	}
	if c.Settings.SwitchThreshold == 0 {
		c.Settings.SwitchThreshold = DefaultSwitchThreshold
	}
	if c.Settings.SwitchThreshold < MinSwitchThreshold {
		c.Settings.SwitchThreshold = MinSwitchThreshold
	}
	if c.Settings.SwitchThreshold > MaxSwitchThreshold {
		c.Settings.SwitchThreshold = MaxSwitchThreshold
	}
	if c.Settings.PollIntervalSec == 0 {
		c.Settings.PollIntervalSec = DefaultPollIntervalSec
	}
	if c.Settings.MachineCheckSec == nil {
		c.Settings.MachineCheckSec = machineCheckPtr(DefaultMachineCheckSec)
	}
	if c.Settings.Notifications == nil {
		t := true
		c.Settings.Notifications = &t
	}
	if c.Settings.ReplayMaxBodiesMB == 0 {
		c.Settings.ReplayMaxBodiesMB = DefaultReplayMaxBodiesMB
	}
	if c.Settings.BodiesRetentionHours == 0 {
		c.Settings.BodiesRetentionHours = DefaultBodiesRetentionHours
	}
	if c.Settings.RedactReplacement == "" {
		c.Settings.RedactReplacement = DefaultRedactReplacement
	}
	// Vision bridge: three-case semantics — a nil block stays nil (never
	// configured), an explicit block is the operator's answer taken verbatim.
	// No default engine and no default effort are injected (opt-in).
	if vb := c.Settings.VisionBridge; vb != nil {
		vb.Provider = ProviderKind(strings.TrimSpace(string(vb.Provider)))
		vb.VisionModel = strings.TrimSpace(vb.VisionModel)
		vb.Engine = strings.TrimSpace(vb.Engine)
		vb.Effort = strings.TrimSpace(vb.Effort)
		// Normalize "off" → empty engine/local (a disabled bridge carries no
		// stale engine config; an enabled one keeps whatever was set so an
		// operator's explicit choice survives).
		if !vb.Enabled {
			vb.Engine = ""
			vb.Effort = ""
			vb.Local = nil
			vb.Provider = ""
			vb.VisionModel = ""
		}
		if vb.Local != nil {
			vb.Local.BaseURL = strings.TrimSpace(vb.Local.BaseURL)
			vb.Local.Model = strings.TrimSpace(vb.Local.Model)
		}
	}
	// Tool-result aging: three-case semantics — a nil block stays nil (never
	// configured → default OFF), an explicit block is clamped. 0 values are
	// kept as "use the aging package default"; out-of-range values are
	// clamped to the sane ranges.
	if tr := c.Settings.ToolResultAging; tr != nil {
		if tr.MinBytes != 0 && tr.MinBytes < MinToolResultAgingBytes {
			tr.MinBytes = MinToolResultAgingBytes
		}
		if tr.Frontier < 1 {
			tr.Frontier = 0 // 0 → aging package default (4)
		}
		if tr.RetentionTTLDays < 0 {
			tr.RetentionTTLDays = 0
		}
		if tr.RetentionTTLDays > MaxToolResultAgingTTLDays {
			tr.RetentionTTLDays = MaxToolResultAgingTTLDays
		}
	}
	if c.Prices == nil {
		c.Prices = DefaultPriceTable()
	}
	if c.PricesVersion < CurrentPricesVersion {
		dropShippedPriceRows(c.Prices)
		c.PricesVersion = CurrentPricesVersion
	}
	// Account ids. An empty or invalid id is replaced by an id derived from
	// the account itself (stable across loads, so it survives a restart) and
	// references to the old id (routing chains, group members) are remapped.
	// Only a true duplicate id drops the account.
	idRemap := map[string]string{}
	seen := map[string]bool{}
	keptAccounts := make([]Account, 0, len(c.Accounts))
	for _, a := range c.Accounts {
		a.ControlKey = strings.TrimSpace(a.ControlKey)
		// Default the provider to opencode (backward-compatible).
		if a.Provider == "" {
			a.Provider = ProviderOpenCode
		}
		oldID := a.ID
		if oldID == "" || !accountIDPattern.MatchString(oldID) {
			a.ID = derivedAccountID(a, oldID)
		}
		if oldID != "" && oldID != a.ID {
			if _, ok := idRemap[oldID]; !ok {
				idRemap[oldID] = a.ID
			}
		}
		if seen[a.ID] {
			log.Printf("config: dropped duplicate account id %s", a.ID)
			continue
		}
		seen[a.ID] = true
		keptAccounts = append(keptAccounts, a)
	}
	c.Accounts = keptAccounts
	// Per-account VPN: truncate OVPN >64KB.
	for i := range c.Accounts {
		if c.Accounts[i].VPN != nil && len(c.Accounts[i].VPN.OVPN) > 64*1024 {
			c.Accounts[i].VPN.OVPN = c.Accounts[i].VPN.OVPN[:64*1024]
		}
	}
	// Global VPN: trim whitespace
	if c.Settings.GlobalVPN != nil {
		c.Settings.GlobalVPN.AuthUser = strings.TrimSpace(c.Settings.GlobalVPN.AuthUser)
		c.Settings.GlobalVPN.AuthPass = strings.TrimSpace(c.Settings.GlobalVPN.AuthPass)
		c.Settings.GlobalVPN.Country = strings.ToUpper(strings.TrimSpace(c.Settings.GlobalVPN.Country))
		// Credentials are kept even when the global VPN is disabled; no validation.
	}
	// Users: an id-less user gets a stable id derived from its token hash.
	// Only a true duplicate id drops the user; users without a token hash
	// cannot authenticate and are dropped (sanitized exports).
	seenUsers := map[string]bool{}
	keptUsers := make([]User, 0, len(c.Users))
	for _, u := range c.Users {
		if u.TokenHash == "" {
			continue
		}
		if u.ID == "" {
			u.ID = "user-" + hashID("user-id|"+u.TokenHash)
		}
		if seenUsers[u.ID] {
			log.Printf("config: dropped duplicate user id %s", u.ID)
			continue
		}
		seenUsers[u.ID] = true
		keptUsers = append(keptUsers, u)
	}
	c.Users = keptUsers
	// Provider groups: an id-less group gets a stable id derived from its name;
	// member ids follow the account id remap; unknown members are dropped.
	seenGroups := map[string]bool{}
	keptGroups := make([]ProviderGroup, 0, len(c.Groups))
	for _, g := range c.Groups {
		g.Name = strings.TrimSpace(g.Name)
		if g.ID == "" {
			g.ID = "grp-" + hashID("group-id|"+g.Name)
		}
		if seenGroups[g.ID] {
			log.Printf("config: dropped duplicate group id %s", g.ID)
			continue
		}
		members := make([]string, 0, len(g.Accounts))
		for _, id := range g.Accounts {
			if mapped, ok := idRemap[id]; ok {
				id = mapped
			}
			if seen[id] && !containsString(members, id) {
				members = append(members, id)
			}
		}
		g.Accounts = members
		keptGroups = append(keptGroups, g)
		seenGroups[g.ID] = true
	}
	c.Groups = keptGroups
	// Routing: remap account ids, drop unknown ids from chains and drop empty
	// chains. This prevents a deleted account from permanently blocking every
	// Live.Update (Validate would reject the ghost).
	keptRules := make([]RoutingRule, 0, len(c.Routing))
	for _, r := range c.Routing {
		chain := make([]string, 0, len(r.Chain))
		for _, id := range r.Chain {
			if mapped, ok := idRemap[id]; ok {
				id = mapped
			}
			if seen[id] && !containsString(chain, id) {
				chain = append(chain, id)
			}
		}
		if len(chain) == 0 {
			continue
		}
		r.Chain = chain
		keptRules = append(keptRules, r)
	}
	c.Routing = keptRules
	c.WrittenBy = ""
	return c
}

// Validate performs structural validation and returns a descriptive error.
// CacheGuardSettings tunes the prompt-cache guard; zero fields take the
// defaults (block after 10 unexpected misses among the session's last 20
// evaluated turns of at least 50000 tokens, a miss being < 50% cached).
type CacheGuardSettings struct {
	Enabled        *bool   `json:"enabled,omitempty"`
	Threshold      int     `json:"threshold,omitempty"`
	Window         int     `json:"window,omitempty"`
	MinInputTokens int     `json:"minInputTokens,omitempty"`
	MissRatio      float64 `json:"missRatio,omitempty"`
}

// PeakHoursSettings is the peak schedule: UTC windows and the model-name
// patterns they apply to.
type PeakHoursSettings struct {
	Windows []PeakWindow `json:"windows,omitempty"`
	Models  []string     `json:"models,omitempty"`
	// PauseNewSessions starts every new root opencode session with "Pause in
	// peak hours" on (existing sessions are unchanged).
	PauseNewSessions bool `json:"pauseNewSessions,omitempty"`
}

// PeakWindow is one weekly window: days (mon…sun or "*"), "HH:MM"–"HH:MM" UTC.
type PeakWindow struct {
	Days []string `json:"days"`
	From string   `json:"from"`
	To   string   `json:"to"`
}

// CacheGuardOn reports whether the prompt-cache guard is enabled (default on).
func (s Settings) CacheGuardOn() bool {
	return s.CacheGuard == nil || s.CacheGuard.Enabled == nil || *s.CacheGuard.Enabled
}

// CrossProviderFailoverOn reports whether pinned requests may fall back to
// other providers (default on).
func (s Settings) CrossProviderFailoverOn() bool {
	return s.CrossProviderFailover == nil || *s.CrossProviderFailover
}

// accountIDPattern is the charset for account ids. Ids end up in filesystem
// paths (VPN directories), so they must never contain separators or dots.
var accountIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ovpnBlockedDirectives are OpenVPN directives that run commands or load code
// in the VPN container (root in a NET_ADMIN container). They are never
// accepted from an admin-supplied config.
var ovpnBlockedDirectives = map[string]bool{
	"up": true, "down": true, "route-up": true, "route-pre-down": true,
	"ipchange": true, "tls-verify": true, "auth-user-pass-verify": true,
	"learn-address": true, "client-connect": true, "client-disconnect": true,
	"plugin": true,
}

// ValidateOVPN rejects script/plugin directives. script-security is allowed
// only at level 1 (no external scripts).
func ValidateOVPN(cfg string) error {
	for _, line := range strings.Split(cfg, "\n") {
		fields := strings.Fields(strings.ToLower(line))
		if len(fields) == 0 {
			continue
		}
		name := strings.TrimPrefix(fields[0], "--")
		if ovpnBlockedDirectives[name] {
			return fmt.Errorf("ovpn directive %q is not allowed", name)
		}
		if name == "script-security" {
			if len(fields) < 2 {
				continue
			}
			level, err := strconv.Atoi(fields[1])
			if err != nil || level > 1 {
				return fmt.Errorf("ovpn directive script-security %q is not allowed (max 1)", fields[1])
			}
		}
	}
	return nil
}

// CompactAtTokensFor resolves the earlier auto-compaction threshold for one
// model on one PC: a positive per-PC setting wins, then a per-model override
// (bare or scoped id), then the global setting. 0 means the client default.
func CompactAtTokensFor(s Settings, m *Machine, model string) int {
	if m != nil && m.CompactAtTokens > 0 {
		return m.CompactAtTokens
	}
	if len(s.CompactAtTokensModels) > 0 {
		if v := s.CompactAtTokensModels[model]; v > 0 {
			return v
		}
		bare := model
		if i := strings.LastIndex(bare, "/"); i >= 0 {
			bare = bare[i+1:]
		}
		if v := s.CompactAtTokensModels[bare]; v > 0 {
			return v
		}
	}
	if s.CompactAtTokens > 0 {
		return s.CompactAtTokens
	}
	return 0
}

// ShortProxyToken reports whether a proxy token is set but shorter than
// MinProxyTokenLen. One from before that rule keeps working: refusing it would
// block every save. Only a changed token is checked (LiveConfig.Update).
func (s Settings) ShortProxyToken() bool {
	return s.ProxyToken != "" && len(s.ProxyToken) < MinProxyTokenLen
}

func (c *Config) Validate() error {
	if c.Settings.CompactAtTokens < 0 {
		return fmt.Errorf("compactAtTokens must not be negative")
	}
	for model, v := range c.Settings.CompactAtTokensModels {
		if v < 0 {
			return fmt.Errorf("compactAtTokensModels[%q] must not be negative", model)
		}
	}
	for _, m := range c.Machines {
		if m.CompactAtTokens < 0 {
			return fmt.Errorf("machine %s compactAtTokens must not be negative", m.ID)
		}
		apps := map[string]bool{"": true}
		for _, a := range m.Apps {
			if apps[a.ID] || a.Port < 1 || a.Port > 65535 {
				return fmt.Errorf("machine %s: app %q needs an id of its own and a port from 1 to 65535", m.ID, a.ID)
			}
			apps[a.ID] = true
		}
	}
	if lw := c.Settings.LowWrite; lw != nil && lw.MemoryMB != 0 && (lw.MemoryMB < MinLowWriteMemoryMB || lw.MemoryMB > MaxLowWriteMemoryMB) {
		return fmt.Errorf("lowWrite.memoryMB %d out of range [%d, %d]", lw.MemoryMB, MinLowWriteMemoryMB, MaxLowWriteMemoryMB)
	}
	if n := c.Settings.NightlyBackup; n != nil {
		if n.Keep < 0 || n.Keep > MaxNightlyKeep {
			return fmt.Errorf("nightlyBackup.keep %d must be 1 to %d", n.Keep, MaxNightlyKeep)
		}
		if n.Folder != "" && !filepath.IsAbs(n.Folder) {
			return fmt.Errorf("nightlyBackup.folder must be a full path that starts with /")
		}
	}
	if c.Settings.SwitchThreshold < MinSwitchThreshold || c.Settings.SwitchThreshold > MaxSwitchThreshold {
		return fmt.Errorf("switchThreshold %v out of range [%v, %v]", c.Settings.SwitchThreshold, MinSwitchThreshold, MaxSwitchThreshold)
	}
	if c.Settings.BodiesRetentionHours < 0 || c.Settings.BodiesRetentionHours > MaxBodiesRetentionHours {
		return fmt.Errorf("bodiesRetentionHours %d out of range [0, %d]", c.Settings.BodiesRetentionHours, MaxBodiesRetentionHours)
	}
	if err := c.validateMCPKeys(); err != nil {
		return err
	}
	if c.Settings.ProxyPort < 1 || c.Settings.ProxyPort > 65535 {
		return fmt.Errorf("proxyPort %d out of range", c.Settings.ProxyPort)
	}
	if c.Settings.AdminPort < 1 || c.Settings.AdminPort > 65535 {
		return fmt.Errorf("adminPort %d out of range", c.Settings.AdminPort)
	}
	if p := c.Settings.DSHGatewayPort; p != 0 && (p < 1 || p > 65535 || p == c.Settings.AdminPort || p == c.Settings.ProxyPort) {
		return fmt.Errorf("dshGatewayPort %d must be 1 to 65535 and differ from the proxy and admin ports", p)
	}
	// ProxyBind must be an IP literal (hostnames and IPv6-with-zone are
	// rejected for simplicity). Normalize has already defaulted the empty
	// case to 127.0.0.1, so a non-empty value here must parse.
	if c.Settings.ProxyBind != "" && net.ParseIP(c.Settings.ProxyBind) == nil {
		return fmt.Errorf("proxyBind %q is not a valid IP literal", c.Settings.ProxyBind)
	}
	// AdminBind follows the same rule: IP literal only.
	if c.Settings.AdminBind != "" && net.ParseIP(c.Settings.AdminBind) == nil {
		return fmt.Errorf("adminBind %q is not a valid IP literal", c.Settings.AdminBind)
	}
	if c.Settings.PollIntervalSec < 5 {
		return fmt.Errorf("pollIntervalSec %d too small (min 5)", c.Settings.PollIntervalSec)
	}
	if c.Settings.PollIntervalSec > MaxPollIntervalSec {
		return fmt.Errorf("pollIntervalSec %d too large (max %d)", c.Settings.PollIntervalSec, MaxPollIntervalSec)
	}
	if qw := c.Settings.QuotaWaitHours; qw != nil && (*qw < 0 || *qw > MaxQuotaWaitHours) {
		return fmt.Errorf("quotaWaitHours %d must be 0 (never wait) to %d", *qw, MaxQuotaWaitHours)
	}
	if mc := c.Settings.MachineCheckSec; mc != nil && *mc != 0 && (*mc < MinMachineCheckSec || *mc > MaxMachineCheckSec) {
		return fmt.Errorf("machineCheckSec %d must be 0 (never) or %d to %d", *mc, MinMachineCheckSec, MaxMachineCheckSec)
	}
	if n := len(c.Settings.OtherGoProxies); n > maxOtherGoProxies {
		return fmt.Errorf("at most %d other GoProxys", maxOtherGoProxies)
	}
	for _, o := range c.Settings.OtherGoProxies {
		if err := o.validate(); err != nil {
			return err
		}
	}
	// Every size cap in MB is bounded so a typo cannot ask for an unbounded
	// in-memory or on-disk ring.
	for _, mb := range []struct {
		name  string
		value int
	}{
		{"replayMaxBodiesMB", c.Settings.ReplayMaxBodiesMB},
	} {
		if mb.value < 0 || mb.value > MaxSizeMB {
			return fmt.Errorf("%s %d out of range [0, %d]", mb.name, mb.value, MaxSizeMB)
		}
	}
	// Web UI login: when configured, the username must be non-empty and the
	// Argon2id hash+salt must have the expected lengths.
	if c.AdminAuth != nil {
		if strings.TrimSpace(c.AdminAuth.Username) == "" {
			return fmt.Errorf("adminAuth has empty username")
		}
		if len(c.AdminAuth.PasswordHash) != argonKeyLen {
			return fmt.Errorf("adminAuth passwordHash has length %d, want %d", len(c.AdminAuth.PasswordHash), argonKeyLen)
		}
		if len(c.AdminAuth.Salt) != 16 {
			return fmt.Errorf("adminAuth salt has length %d, want 16", len(c.AdminAuth.Salt))
		}
	}
	// M4: every user-supplied redaction pattern must compile as RE2.
	for i, p := range c.Settings.RedactPatterns {
		if _, err := regexp.Compile(p); err != nil {
			return fmt.Errorf("redactPatterns[%d] %q: %v", i, p, err)
		}
	}
	// Vision bridge validation: only enforced when the block is present AND
	// enabled (a nil or explicitly-disabled bridge is never validated).
	if vb := c.Settings.VisionBridge; vb != nil && vb.Enabled {
		if vb.Engine != "" && strings.TrimSpace(vb.Engine) == "" {
			return fmt.Errorf("visionBridge engine must be non-empty when set")
		}
		if vb.Provider != "" && !vb.Provider.Valid() {
			return fmt.Errorf("visionBridge provider %q must be a known provider (opencode, commandcode, open-design)", vb.Provider)
		}
		// VisionModel is allowed to be any non-empty string; vision
		// capability is checked at ranking time and surfaces as PinError.
		if !ValidVisionEfforts[vb.Effort] {
			return fmt.Errorf("visionBridge effort %q not in allow-list {low, medium, high}", vb.Effort)
		}
		if vb.Local != nil {
			if vb.Local.BaseURL == "" {
				return fmt.Errorf("visionBridge local requires a baseUrl")
			}
			if vb.Local.Model == "" {
				return fmt.Errorf("visionBridge local requires a model when baseUrl is set")
			}
			u, err := url.Parse(vb.Local.BaseURL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("visionBridge local baseUrl %q must be a valid http(s) URL", vb.Local.BaseURL)
			}
		}
	}
	// Tool-result aging: enforced when the block is present (an absent block
	// is never validated). Values that Normalize would clamp are rejected.
	// RetentionTTLDays lives in {0} ∪ [1, 365] (MinRetentionTTLDays — 0 =
	// receipts only, no originals persisted).
	if tr := c.Settings.ToolResultAging; tr != nil {
		if tr.MinBytes != 0 && tr.MinBytes < MinToolResultAgingBytes {
			return fmt.Errorf("toolResultAging.minBytes %d too small (min %d)", tr.MinBytes, MinToolResultAgingBytes)
		}
		// Frontier 0 means "use the aging package default (4)" — valid. Only
		// negative values are rejected.
		if tr.Frontier < 0 {
			return fmt.Errorf("toolResultAging.frontier %d must be >= 0 (0 = default)", tr.Frontier)
		}
		if tr.RetentionTTLDays < 0 || tr.RetentionTTLDays > MaxToolResultAgingTTLDays {
			return fmt.Errorf("toolResultAging.retentionTTLDays %d out of range [%d, %d]", tr.RetentionTTLDays, 0, MaxToolResultAgingTTLDays)
		}
	}
	switch c.Settings.ShrinkImages {
	case "", "medium", "small":
	default:
		return fmt.Errorf("shrinkImages %q not in {\"\", medium, small}", c.Settings.ShrinkImages)
	}
	// Global VPN: when enabled, service credentials required
	if gv := c.Settings.GlobalVPN; gv != nil && gv.Enabled {
		if strings.TrimSpace(gv.AuthUser) == "" {
			return fmt.Errorf("globalVpn enabled but authUser is empty")
		}
		if strings.TrimSpace(gv.AuthPass) == "" {
			return fmt.Errorf("globalVpn enabled but authPass is empty")
		}
	}
	if gv := c.Settings.GlobalVPN; gv != nil && gv.Country != "" && !isCountryCode(gv.Country) {
		return fmt.Errorf("globalVpn.country must be a two-letter country code such as DE")
	}
	ids := map[string]bool{}
	enabledAccountVPNs := 0
	for _, a := range c.Accounts {
		if ids[a.ID] {
			return fmt.Errorf("duplicate account id %q", a.ID)
		}
		ids[a.ID] = true
		if !accountIDPattern.MatchString(a.ID) {
			return fmt.Errorf("account id %q must match %s", a.ID, accountIDPattern.String())
		}
		if strings.TrimSpace(a.Name) == "" {
			return fmt.Errorf("account %q has empty name", a.ID)
		}
		if a.Key == "" {
			return fmt.Errorf("account %q has empty key", a.ID)
		}
		if !a.Provider.Valid() {
			return fmt.Errorf("account %q has invalid provider %q", a.ID, a.Provider)
		}
		if a.ControlKey != "" && a.Provider != ProviderOpenDesign {
			return fmt.Errorf("account %q has a control key but provider %q is not open-design", a.ID, a.Provider)
		}
		if a.VPN != nil && a.VPN.Enabled {
			if strings.TrimSpace(a.VPN.OVPN) == "" {
				return fmt.Errorf("account %q vpn enabled but ovpn is empty", a.ID)
			}
			if len(a.VPN.OVPN) > 64*1024 {
				return fmt.Errorf("account %q vpn ovpn too large (%d > 65536)", a.ID, len(a.VPN.OVPN))
			}
			lower := strings.ToLower(a.VPN.OVPN)
			if !strings.Contains(lower, "remote ") && !strings.Contains(lower, "remote\t") {
				return fmt.Errorf("account %q vpn ovpn missing 'remote' directive", a.ID)
			}
			if err := ValidateOVPN(a.VPN.OVPN); err != nil {
				return fmt.Errorf("account %q vpn: %v", a.ID, err)
			}
			enabledAccountVPNs++
		}
	}
	if enabledAccountVPNs > 3 {
		return fmt.Errorf("at most 3 account VPNs may be enabled simultaneously (got %d)", enabledAccountVPNs)
	}
	for _, rule := range c.Routing {
		if len(rule.Chain) == 0 {
			return fmt.Errorf("routing rule for %q has empty chain", rule.Model)
		}
		for _, id := range rule.Chain {
			if !ids[id] {
				return fmt.Errorf("routing rule for %q references unknown account %q", rule.Model, id)
			}
		}
	}
	// Provider groups: unique ids, unique names, non-empty account members,
	// every member must exist.
	groupIDs := map[string]bool{}
	groupNames := map[string]bool{}
	for _, g := range c.Groups {
		if g.ID == "" {
			return fmt.Errorf("provider group has empty id")
		}
		if groupIDs[g.ID] {
			return fmt.Errorf("duplicate provider group id %q", g.ID)
		}
		groupIDs[g.ID] = true
		if strings.TrimSpace(g.Name) == "" {
			return fmt.Errorf("provider group %q has empty name", g.ID)
		}
		if groupNames[strings.ToLower(g.Name)] {
			return fmt.Errorf("duplicate provider group name %q", g.Name)
		}
		groupNames[strings.ToLower(g.Name)] = true
		if len(g.Accounts) == 0 {
			return fmt.Errorf("provider group %q has no member accounts", g.Name)
		}
		seenAcct := map[string]bool{}
		for _, id := range g.Accounts {
			if !ids[id] {
				return fmt.Errorf("provider group %q references unknown account %q", g.Name, id)
			}
			if seenAcct[id] {
				return fmt.Errorf("provider group %q has duplicate account %q", g.Name, id)
			}
			seenAcct[id] = true
		}
	}
	userIDs := map[string]bool{}
	for _, u := range c.Users {
		if userIDs[u.ID] {
			return fmt.Errorf("duplicate user id %q", u.ID)
		}
		userIDs[u.ID] = true
		if strings.TrimSpace(u.Name) == "" {
			return fmt.Errorf("user %q has empty name", u.ID)
		}
		if u.TokenHash == "" {
			return fmt.Errorf("user %q has empty token hash", u.ID)
		}
	}
	if err := c.Settings.Opencode.validate(); err != nil {
		return err
	}
	for _, m := range c.Machines {
		if err := validHeaderTimeout(m.HeaderTimeoutSec); err != nil {
			return fmt.Errorf("machine %q: %w", m.ID, err)
		}
	}
	return nil
}

// AccountByID returns a copy of the account with the given id.
func (c *Config) AccountByID(id string) (Account, bool) {
	for _, a := range c.Accounts {
		if a.ID == id {
			return a, true
		}
	}
	return Account{}, false
}

// GroupByID returns the provider group with the given id.
func (c *Config) GroupByID(id string) (ProviderGroup, bool) {
	for _, g := range c.Groups {
		if g.ID == id {
			return g, true
		}
	}
	return ProviderGroup{}, false
}

// containsString reports whether s is present in xs.
func containsString(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// BuildVersion is the running GoProxy version, set by main so Save can stamp
// WrittenBy and Load can warn about a config from a newer build.
var BuildVersion = "dev"

// VersionNewer reports whether a is a newer release than b (numeric parts
// compared; any unparsable or missing version counts as not newer).
func VersionNewer(a, b string) bool {
	if a == "" || b == "" || b == "dev" || a == b {
		return false
	}
	pa, pb := strings.Split(strings.TrimPrefix(a, "v"), "."), strings.Split(strings.TrimPrefix(b, "v"), ".")
	for i := 0; i < 3; i++ {
		na, nb := 0, 0
		if i < len(pa) {
			_, _ = fmt.Sscanf(pa[i], "%d", &na)
		}
		if i < len(pb) {
			_, _ = fmt.Sscanf(pb[i], "%d", &nb)
		}
		if na != nb {
			return na > nb
		}
	}
	return false
}

// Save writes the config to path. If password is non-empty the payload is
// encrypted with AES-256-GCM (key = Argon2id(password, random salt));
// otherwise it is stored as plain JSON. A save that would change nothing on
// disk writes nothing.
func (c *Config) Save(path, password string) error {
	// Saves are serialized process-wide: concurrent callers (admin API, poller,
	// daemon startup) must never interleave their temp files or renames.
	saveMu.Lock()
	defer saveMu.Unlock()
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	snap := *c
	snap.WrittenBy = BuildVersion
	next, err := contentOf(&snap, password)
	if err != nil {
		return err
	}
	prev, prevErr := os.ReadFile(path)
	onDisk, known := lastSaved[path]
	known = known && prevErr == nil && onDisk.file == sha256.Sum256(prev)
	if known && onDisk.all == next.all && ownerOnly(path) {
		return nil
	}
	data, err := Marshal(&snap, password)
	if err != nil {
		return err
	}
	// Atomic write: unique temp file (0600) + fsync + rename, then fsync the
	// directory. A crash or power loss mid-write must never leave a torn
	// config.json (the only copy of the account keys).
	f, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	// Keep the previous file as .bak and as a timestamped snapshot (last 5),
	// so a wrong save or an older binary cannot destroy the only good copy. A
	// save that only notes the last use of a device token is no history: every
	// ten minutes of phone use would push a useful snapshot out.
	if prevErr == nil && (!known || onDisk.history != next.history) {
		_ = atomicfile.WriteFile(path+".bak", prev, 0o600)
		stamp := time.Now().UTC().Format("20060102-150405.000000000")
		_ = atomicfile.WriteFile(path+".bak-"+stamp, prev, 0o600)
		pruneConfigBackups(path)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	next.file = sha256.Sum256(data)
	lastSaved[path] = next
	return nil
}

// pruneConfigBackups keeps the five newest timestamped config snapshots.
func pruneConfigBackups(path string) {
	matches, _ := filepath.Glob(path + ".bak-*")
	if len(matches) <= 5 {
		return
	}
	sort.Strings(matches)
	for _, old := range matches[:len(matches)-5] {
		_ = os.Remove(old)
	}
}

// saveMu serializes Config.Save for the whole process and guards lastSaved.
var saveMu sync.Mutex

// lastSaved is what each config file holds, as last written or loaded. The
// files of two saves of one config differ when it is encrypted (new salt), so
// the comparison needs the content.
var lastSaved = map[string]savedContent{}

type savedContent struct {
	// all covers the whole config and its password, history the same without
	// the last use of the device tokens, file the bytes on disk.
	all, history, file [sha256.Size]byte
}

func contentOf(c *Config, password string) (savedContent, error) {
	sum := func(c *Config) ([sha256.Size]byte, error) {
		plain, err := json.Marshal(c)
		if err != nil {
			return [sha256.Size]byte{}, err
		}
		return sha256.Sum256(append(append(plain, 0), password...)), nil
	}
	var out savedContent
	var err error
	if out.all, err = sum(c); err != nil {
		return out, err
	}
	h := *c
	h.APITokens = append([]APIToken(nil), c.APITokens...)
	for i := range h.APITokens {
		h.APITokens[i].LastUsedAt = time.Time{}
	}
	out.history, err = sum(&h)
	return out, err
}

// ownerOnly reports whether group and others have no access to path.
func ownerOnly(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().Perm()&0o077 == 0
}

// Load reads the config at path. See Save for the plaintext/encrypted modes.
// A damaged file is replaced with the last good .bak and kept aside; a wrong
// or missing password is reported without touching the file.
func Load(path, password string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg := new(Config)
	if err := Unmarshal(data, password, cfg); err != nil {
		if errors.Is(err, errNoPassword) || errors.Is(err, errNotEncrypted) || errors.Is(err, errDecrypt) {
			return nil, err
		}
		return restoreBackup(path, password, data, err)
	}
	if on, err := contentOf(cfg, password); err == nil {
		on.file = sha256.Sum256(data)
		saveMu.Lock()
		lastSaved[path] = on
		saveMu.Unlock()
	}
	if VersionNewer(cfg.WrittenBy, BuildVersion) {
		log.Printf("WARN config was written by newer GoProxy %s (this is %s); saving with this build may drop fields it does not know",
			cfg.WrittenBy, BuildVersion)
	}
	return cfg.Normalize(), nil
}

// restoreBackup puts path+".bak" in the place of a damaged config and returns
// it. The damaged file is kept next to it. When .bak cannot be used nothing
// changes, and the error says what the owner can do.
func restoreBackup(path, password string, damaged []byte, cause error) (*Config, error) {
	cfg, bak, err := openCopy(path+".bak", password)
	if err != nil {
		return nil, fmt.Errorf("%s is damaged (%w) and its backup cannot be used (%v). %s", path, cause, err, copiesHint(path, password))
	}
	aside := fmt.Sprintf("%s.corrupt-%d", path, time.Now().Unix())
	saveMu.Lock()
	defer saveMu.Unlock()
	if err := atomicfile.WriteFile(aside, damaged, 0o600); err != nil {
		return nil, fmt.Errorf("%s is damaged (%w); could not keep a copy of it: %v", path, cause, err)
	}
	if err := atomicfile.WriteFile(path, bak, 0o600); err != nil {
		return nil, fmt.Errorf("%s is damaged (%w); could not restore %s.bak: %v", path, cause, path, err)
	}
	log.Printf("WARN config: %s was damaged (%v); restored it from %s.bak and kept the damaged file as %s", path, cause, path, aside)
	return cfg.Normalize(), nil
}

// openCopy reads a config copy. A copy from before "Encrypt config" is
// plaintext and opens without the password.
func openCopy(path, password string) (*Config, []byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	cfg := new(Config)
	err = Unmarshal(data, password, cfg)
	if errors.Is(err, errNotEncrypted) {
		err = Unmarshal(data, "", cfg)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, data, nil
}

// configCopies lists the backups and damaged copies of path that exist: .bak
// first, then the snapshots, newest first, then the damaged ones.
func configCopies(path string) []string {
	var out []string
	if _, err := os.Stat(path + ".bak"); err == nil {
		out = append(out, path+".bak")
	}
	for _, pattern := range []string{path + ".bak-*", path + ".corrupt-*"} {
		found, _ := filepath.Glob(pattern)
		sort.Sort(sort.Reverse(sort.StringSlice(found)))
		out = append(out, found...)
	}
	return out
}

// copiesHint tells the owner how to get back to a working config.
func copiesHint(path, password string) string {
	hint := "None of the copies next to it opens"
	for _, c := range configCopies(path) {
		if _, _, err := openCopy(c, password); err == nil {
			hint = fmt.Sprintf("To use the newest copy that opens, run: cp -p '%s' '%s'", c, path)
			break
		}
	}
	return hint + ". To start with an empty config instead, move " + filepath.Base(path) + " and its .bak and .corrupt copies to another folder"
}

// LoadOrCreate reads the config, creating a default config file at path when
// it does not exist yet. It never creates one while a backup or a damaged copy
// exists: the next saves would push the owner's accounts out of the backups.
func LoadOrCreate(path, password string) (*Config, bool, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		if len(configCopies(path)) > 0 {
			return nil, false, fmt.Errorf("%s is missing, but copies of it exist, so no empty config is created. %s", path, copiesHint(path, password))
		}
		cfg := New()
		if err := cfg.Save(path, password); err != nil {
			return nil, false, err
		}
		return cfg, true, nil
	}
	cfg, err := Load(path, password)
	if password != "" && errors.Is(err, errNotEncrypted) {
		// Turning encryption on over an existing plaintext config: load the
		// plaintext, keep a backup of it (Save does .bak + timestamped
		// snapshots), and replace it with the encrypted file.
		plain, perr := Load(path, "")
		if perr != nil {
			return nil, false, perr
		}
		if serr := plain.Save(path, password); serr != nil {
			return nil, false, serr
		}
		log.Printf("config: encrypted the plaintext config with the supplied password (plaintext backup kept as %s.bak)", path)
		return plain, false, nil
	}
	return cfg, false, err
}

// LiveConfig is a concurrency-safe holder for the plaintext runtime config.
// The proxy reads settings from it; the admin API mutates it and persists via
// the save callback. It intentionally keeps the config in memory only — keys
// are never written back out after decrypt except into the same encrypted file.
type LiveConfig struct {
	mu  sync.RWMutex
	cfg *Config
	// tokenPersisted is the last persist time per device API token
	// (in-memory only; see TouchAPIToken).
	tokenPersisted map[string]time.Time
}

// NewLiveConfig wraps an initial config.
func NewLiveConfig(cfg *Config) *LiveConfig {
	return &LiveConfig{cfg: cfg.Normalize()}
}

// Get returns a copy of the current config (safe to mutate).
func (l *LiveConfig) Get() *Config {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return cloneConfig(l.cfg)
}

// Update applies fn to the current config under the lock. fn may return an
// error to abort the mutation. The updated (normalized) config is returned.
func (l *LiveConfig) Update(fn func(*Config) error) (*Config, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cp := cloneConfig(l.cfg)
	if err := fn(cp); err != nil {
		return nil, err
	}
	cp.Normalize()
	if err := cp.Validate(); err != nil {
		return nil, err
	}
	if cp.Settings.ShortProxyToken() && cp.Settings.ProxyToken != l.cfg.Settings.ProxyToken {
		return nil, fmt.Errorf("proxyToken must be at least %d characters when set", MinProxyTokenLen)
	}
	l.cfg = cp
	return cloneConfig(cp), nil
}

func cloneConfig(c *Config) *Config {
	cp := *c
	cp.Accounts = append([]Account(nil), c.Accounts...)
	cp.Users = append([]User(nil), c.Users...)
	cp.Routing = make([]RoutingRule, len(c.Routing))
	for i, r := range c.Routing {
		cp.Routing[i] = r
		cp.Routing[i].Chain = append([]string(nil), r.Chain...)
	}
	cp.APITokens = append([]APIToken(nil), c.APITokens...)
	cp.Machines = append([]Machine(nil), c.Machines...)
	for i := range cp.Machines {
		cp.Machines[i].Models = append([]string(nil), c.Machines[i].Models...)
		cp.Machines[i].Apps = append([]PCApp(nil), c.Machines[i].Apps...)
	}
	if c.SSHIdentity != nil {
		id := *c.SSHIdentity
		cp.SSHIdentity = &id
	}
	cp.MCPKeys = make([]MCPKey, len(c.MCPKeys))
	for i, k := range c.MCPKeys {
		cp.MCPKeys[i] = k
		cp.MCPKeys[i].Machines = append([]string(nil), k.Machines...)
	}
	if c.Settings.MCP != nil {
		m := *c.Settings.MCP
		cp.Settings.MCP = &m
	}
	if c.Settings.Push != nil {
		p := *c.Settings.Push
		cp.Settings.Push = &p
	}
	if c.Settings.NightlyBackup != nil {
		n := *c.Settings.NightlyBackup
		cp.Settings.NightlyBackup = &n
	}
	if len(c.Settings.CompactAtTokensModels) > 0 {
		cp.Settings.CompactAtTokensModels = make(map[string]int, len(c.Settings.CompactAtTokensModels))
		for k, v := range c.Settings.CompactAtTokensModels {
			cp.Settings.CompactAtTokensModels[k] = v
		}
	}
	if c.Settings.MachineCheckSec != nil {
		v := *c.Settings.MachineCheckSec
		cp.Settings.MachineCheckSec = &v
	}
	if c.Settings.MachineAlertMinutes != nil {
		v := *c.Settings.MachineAlertMinutes
		cp.Settings.MachineAlertMinutes = &v
	}
	if c.Settings.LowWrite != nil {
		v := *c.Settings.LowWrite
		cp.Settings.LowWrite = &v
	}
	if c.Settings.QuotaWaitHours != nil {
		v := *c.Settings.QuotaWaitHours
		cp.Settings.QuotaWaitHours = &v
	}
	cp.Groups = make([]ProviderGroup, len(c.Groups))
	for i, g := range c.Groups {
		cp.Groups[i] = g
		cp.Groups[i].Accounts = append([]string(nil), g.Accounts...)
		cp.Groups[i].Models = append([]string(nil), g.Models...)
	}
	if c.AdminAuth != nil {
		aa := *c.AdminAuth
		aa.PasswordHash = append([]byte(nil), c.AdminAuth.PasswordHash...)
		aa.Salt = append([]byte(nil), c.AdminAuth.Salt...)
		cp.AdminAuth = &aa
	}
	if c.Settings.VisionBridge != nil {
		vb := *c.Settings.VisionBridge
		if vb.Local != nil {
			lv := *vb.Local
			vb.Local = &lv
		}
		cp.Settings.VisionBridge = &vb
	}
	if c.Settings.ToolResultAging != nil {
		tr := *c.Settings.ToolResultAging
		cp.Settings.ToolResultAging = &tr
	}
	if c.Settings.GlobalVPN != nil {
		gv := *c.Settings.GlobalVPN
		cp.Settings.GlobalVPN = &gv
	}
	if c.Settings.TrayEnabled != nil {
		t := *c.Settings.TrayEnabled
		cp.Settings.TrayEnabled = &t
	}
	for i := range cp.Accounts {
		if c.Accounts[i].VPN != nil {
			nv := *c.Accounts[i].VPN
			cp.Accounts[i].VPN = &nv
		}
	}
	for i := range cp.Users {
		cp.Users[i].AllowedModels = append([]string(nil), c.Users[i].AllowedModels...)
		cp.Users[i].DeniedModels = append([]string(nil), c.Users[i].DeniedModels...)
		cp.Users[i].ConsoleTokens = append([]ConsoleToken(nil), c.Users[i].ConsoleTokens...)
	}
	cp.Settings.Opencode.Models = append([]string(nil), c.Settings.Opencode.Models...)
	cp.Settings.AllowedHosts = append([]string(nil), c.Settings.AllowedHosts...)
	cp.Settings.PinnedModels = append([]string(nil), c.Settings.PinnedModels...)
	cp.Settings.OtherGoProxies = append([]OtherGoProxy(nil), c.Settings.OtherGoProxies...)
	cp.Settings.RedactPatterns = append([]string(nil), c.Settings.RedactPatterns...)
	if c.Settings.Notifications != nil {
		v := *c.Settings.Notifications
		cp.Settings.Notifications = &v
	}
	if c.Settings.CrossProviderFailover != nil {
		v := *c.Settings.CrossProviderFailover
		cp.Settings.CrossProviderFailover = &v
	}
	if c.Settings.CacheGuard != nil {
		cg := *c.Settings.CacheGuard
		if cg.Enabled != nil {
			v := *cg.Enabled
			cg.Enabled = &v
		}
		cp.Settings.CacheGuard = &cg
	}
	if c.Settings.PeakHours != nil {
		ph := *c.Settings.PeakHours
		ph.Models = append([]string(nil), c.Settings.PeakHours.Models...)
		ph.Windows = make([]PeakWindow, len(c.Settings.PeakHours.Windows))
		for i, w := range c.Settings.PeakHours.Windows {
			w.Days = append([]string(nil), w.Days...)
			ph.Windows[i] = w
		}
		cp.Settings.PeakHours = &ph
	}
	prices := make(PriceTable, len(c.Prices))
	for k, v := range c.Prices {
		prices[k] = v
	}
	cp.Prices = prices
	return &cp
}

// hashID returns 16 hex chars derived from seed. Used for ids that must be
// the same on every load of the same content (unlike randHexID).
func hashID(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:8])
}

// derivedAccountID is the stable replacement for an empty or invalid account
// id: empty ids derive from the account's identity (provider, name, key),
// invalid ids from the old id itself.
func derivedAccountID(a Account, oldID string) string {
	if oldID != "" {
		return "acct-" + hashID("account-id|"+oldID)
	}
	return "acct-" + hashID("account|"+string(a.Provider)+"|"+a.Name+"|"+a.Key)
}

// EffectiveDSHGatewayPort is DSHGatewayPort, or the admin port + 1 (0 when
// that is not a port).
func (s Settings) EffectiveDSHGatewayPort() int {
	if s.DSHGatewayPort != 0 {
		return s.DSHGatewayPort
	}
	if p := s.AdminPort + 1; p > 1 && p <= 65535 && p != s.ProxyPort {
		return p
	}
	return 0
}

// isCountryCode reports whether s is two capital letters (ISO 3166-1 alpha-2).
func isCountryCode(s string) bool {
	return len(s) == 2 && s[0] >= 'A' && s[0] <= 'Z' && s[1] >= 'A' && s[1] <= 'Z'
}
