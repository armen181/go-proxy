# Per-Account VPN (NordVPN, NetNS Isolated) — Requirements

> **Status:** partly superseded: the NetNS design was replaced by per-account Docker containers (`docs/adr/0002-vpn-docker-vs-netns.md`).

> Goal: each *account* (not provider) gets its own egress IP via NordVPN. Host PC network untouched. Max 3 tunnels simultaneously, only for accounts that are actually routable (enabled, not rate-limited, has routing).

Source files:
- OVPN (4): `/home/armen/Desktop/us9155.nordvpn.com.udp_2.6.ovpn` (2.56.190.59), `us9154` (2.56.190.52), `uk812` (77.81.191.3), `uk765` (89.35.28.131) — all `proto udp`, `auth-user-pass` bare → needs service creds file.
- Nord creds: `<nord-username>` / `<redacted>` (service creds; treat as Nord service username/password, encrypted at rest).
- Accounts (3 today): `command.181` (`commandcode`), `akna` (`commandcode`), `hovhannis` (`opencode`) — from `~/.config/goproxy/config.json` `accounts[]`. Providers are `opencode` / `commandcode`, but routing is per-account.

---

## 1. Problem

Current VPN is **per-provider** (`Settings.ProviderVPN map[ProviderKind]*VPNConfig`). All `commandcode` accounts share one tunnel → same IP. User needs **per-account** isolated IPs: `akna` ≠ `command.181` ≠ `hovhannis` (when all three active).

---

## 2. Goals

1. Per-**account** VPN toggle + OVPN picker in Accounts UI. Each account can have its own `.ovpn` + distinct egress IP.
2. Host untouched: each tunnel lives in its own NetNS (`goproxy-acct-<id>`), `veth` + `MASQUERADE`, `openvpn` inside NS. Dial via `setns(2)` per-account.
3. **Max 3 simultaneous** tunnels (enforce in `Validate` + `Manager.Sync`). 4th enable → error.
4. **Active-only**: tunnel is created/kept only for accounts that are *routable*:
   - `account.Enabled == true`
   - `account.State != rate-limited / invalid / noApiAccess`
   - `router` would actually pick the account (exists in at least one `RoutingRule.Chain` or global `Order`, and `quota.MaxPercent < threshold*100` or not hard-limited)
   - If account becomes inactive (rate-limited, disabled, un-pinned and not in global order), tunnel may stay cached (NetNS kept) but `Connected` → degraded, dial falls back to direct; re-enable on next active.
5. Dashboard shows **per-account egress IP badge** (teal distinct, red duplicate). Duplicate detection across *accounts* (not providers).
6. Settings `GET` redacts `ovpn`/`authUser`/`authPass`; `PUT` preserves blanks.
7. NordVPN: `auth-user-pass` bare → manager writes `auth.txt` (0600) with `AuthUser\nAuthPass`, launches `openvpn --auth-user-pass auth.txt` inside NS.
8. Build: `go vet`, `go test ./...`, `flutter analyze`, esbuild web bundle clean.

## 3. Non-goals

- Per-model or per-request VPN.
- Host-wide VPN or WireGuard (future).
- Auto-assigning OVPN per region (user picks file per account).

## 4. Existing → Desired

| Area | Today | Desired |
|------|-------|---------|
| Config | `Settings.ProviderVPN map[ProviderKind]*VPNConfig` | **Deprecated, migrate**: `Account.VPN *AccountVPNConfig` + optional `Settings.ProviderVPN` fallback for legacy configs. New source of truth: `Account.VPN`. |
| NetNS | `goproxy-<provider>` (2 NS max) | `goproxy-acct-<shortID>` (N NS, cap 3 active) |
| Dial | `proxy.doWithVPN(req, provider)` → `upstream.Client.SetDial(provider)` | `proxy.doWithVPN(req, accountID)` → `upstream.Client.SetDialForAccount(accountID)` or `DialViaAccountNS(accountID)` |
| Manager | `Manager.Sync(map[ProviderKind])` | `Manager.SyncAccounts([]AccountRef)` with active-set ≤3 |
| UI | No per-account VPN UI | Accounts tab per-row VPN controls |

---

## 5. Config Design

```go
// Account gains:
type Account struct {
  // ...existing...
  VPN *AccountVPNConfig `json:"vpn,omitempty"`
}
type AccountVPNConfig struct {
  Enabled  bool   `json:"enabled"`
  OVPN     string `json:"ovpn,omitempty"`     // raw .ovpn ≤64KB, must contain "remote "
  AuthUser string `json:"authUser,omitempty"`
  AuthPass string `json:"authPass,omitempty"`
}
// Settings.ProviderVPN kept for migration; Normalize copies legacy per-provider VPN onto accounts that have none (one-time).
```

- `Normalize`: if `Account.VPN == nil` and `Settings.ProviderVPN[account.Provider]` has enabled VPN, copy it (migration).
- `Validate`: per-account: if `vpn.Enabled && ovpn==""` → error; `ovpn` must contain `remote ` and ≤64KB; `len(activeEnabled) ≤3` else error. Keep provider-level validation for legacy.
- `cloneConfig`: deep-copy `Account.VPN`.
- Encryption: `Config.Save` already Argon2id→AES-GCM, so `ovpn`/`authPass` encrypted at rest.

## 6. NetNS / Manager

- `vpn/netns.go`: `nsNameForAccount(id)` → `goproxy-acct-<hex8>` (stable, no collision with provider NS names). Keep `nsName(provider)` for legacy but prefer account variant. `DialViaAccountNS(accountID)`.
- `vpn/manager.go`:
  - `Manager` holds `status map[accountID]*Status` (`Status.AccountID`, `EgressIP`, etc.) + `procs map[accountID]*exec.Cmd`.
  - `SyncAccounts(accounts []AccountRef, routing RoutingSnapshot)` → compute `activeSet = {a | enabled && !hardLimited && isRoutable}` → `activeEnabled = activeSet ∩ {a.VPN.Enabled}` → if `len(activeEnabled) >3` → return error (or keep first 3, mark rest `Error="max 3 tunnels"`). For each `a in activeEnabled`: `EnsureAccountNS`, `SetupVethAccount`, write `ovpn`/`auth.txt`, spawn `openvpn` inside NS. For `a` not in activeEnabled but `Enabled==true` and inactive → keep NetNS but mark `Connected=false`.
  - `DialContextForAccount(accountID)` → `DialViaAccountNS` when enabled, else nil (direct).
  - `EgressIP(ctx, accountID)` via `ip netns exec goproxy-acct-<id> curl -s https://api.ipify.org` (cached).
  - `Close()` kills all.

- Host isolation: same veth `10.200.x.1/30` ↔ `10.200.x.2/30` per account (deterministic by account ID hash → 10.200.10-200), NAT MASQUERADE per /30, `ip_forward=1`. Host `default via 192.168.5.1 dev wlan0` untouched.

## 7. Proxy Wiring

- `core/internal/proxy/route.go:doForwardMethod` currently calls `doWithVPN(req, provider)`. Change to `doWithVPNForAccount(req, acct.ID)`.
- `doWithVPNForAccount` checks `vpnMgr != nil && vpnMgr.DialContextForAccount(acctID) != nil` → clone transport with `DialContext = that`, else direct.
- Simpler: keep `proxy.Options.VPNDial func(provider string)` but add `VPNDialAccount func(accountID string)`; or make `proxy.Server` hold `*vpn.Manager` directly and call `DialContextForAccount` inside `doWithVPN`.
- Quota polling (`quota.Poller`) also dials via account's VPN: `accounts.Registry` already has `SetClients` that `main.go` updates after VPN sync — poller's fetchers go through same `upstream.Client` which already has `SetDial` per-account? But poller is per-account, so dial must be per-account at request time, not per-client. Hence poller must also use `doWithVPN`-style per-account dial. Easiest: poller calls `registry.UsageViaVPN(ctx, accountID)` that internally picks the correct dial, or manager's dial is applied at `http.Client` level per-account via `ClientForAccount(accountID)` factory. Chosen: proxy path is P0, poller VPN is P1 (can stay direct initially — quota polling IP doesn't need isolation for MVP; document as known limitation).

## 8. Admin API

- `GET /api/state`: keep top-level `vpn` map but key by **account ID** (not provider) → `map[accountID]Status{egressIp, connected, error}`. Keep legacy provider-keyed entries for compat until migration complete (dual-write both).
- `GET /api/vpn/status`: same account-keyed map.
- `PUT /api/settings` and `PUT /api/accounts` / `POST /api/accounts`: when `account.vpn` changes, `vpnMgr.SyncAccounts(...)` + `client.SetDialForAccount` (or `SetDial` per account) — no restart.
- `POST /api/vpn/test` (optional): test one account's OVPN by spawning ephemeral openvpn and checking tun, return `egressIp`.
- `redactSecretSettings` must blank `Account.VPN.OVPN/AuthUser/AuthPass` on GET; PUT merge preserves blanks.

## 9. UI

### Web (`core/internal/web/web/app.js` + `state.js`)
- Accounts tab: per-row VPN toggle + file picker + egress IP badge already exists in dashboard (per-provider). Extend to **per-account**: each `account-row` gets a VPN section (Enabled switch, OVPN file input → base64/raw, AuthUser/AuthPass fields, status chip `connected/failed — egressIp`, "distinct IP" duplicate check across accounts). Save via `PUT /api/accounts {id, vpn:{enabled,ovpn,authUser,authPass}}`.
- Dashboard (`app.js:594` `accountCard`): badge reads `state.vpn[account.id].egressIp` (account-keyed, fallback to provider-keyed legacy). Duplicate detection across **accounts** (`allIps = Object.values(state.vpn).map(v=>v.egressIp)`). Show `connecting…` when `enabled && !connected`.

### Flutter (`app/lib/features/accounts/accounts_tab.dart` + `app/lib/core/models.dart`)
- `AccountView` already has `provider`/`state`/`quota`; add `vpn` field (`Map<String,dynamic>? vpn` from `/api/state` accounts? Or top-level `vpn` map). Simpler: parse top-level `state.vpn` in `AppState.vpn` (already `Map<String,dynamic> vpn` account-keyed after fix) and look up by `account.id` in dashboard card, same as web.
- Accounts tab: add VPN section per account row or in account wizard (like vision bridge pattern `VisionBridgeSettings`).

## 10. Privilege / UX

- `helper.go:privileged()` currently wraps *every* `ip` call with `pkexec` → 8+ prompts at startup. Keep **opt-in**: only when at least one account has `vpn.enabled==true` *and* account is active. Batch `ip`/`iptables` into ONE `pkexec` script per `SyncAccounts` call (not per-command) to get **single prompt**, not storm. Without caps, status = `connected:false, error:"need CAP_NET_ADMIN"` and dial falls back to direct — never crash.
- `main.go`: `hasEnabledAccountVPN := any account.VPN.Enabled` guard before `vpnMgr.SyncAccounts(...)`; no sync when all disabled.

## 11. Verification

1. `go vet ./...` + `go test ./...` + `flutter analyze` + `esbuild app.js --bundle` clean.
2. Manual: upload `us9155` to `akna`, `uk812` to `command.181`, `us9154` to `hovhannis`; `PUT` each; `GET /api/vpn/status` shows 3 entries `connected:true` with distinct `egressIp` (`2.56.190.59` vs `77.81.191.3` vs `2.56.190.52`); host `curl https://api.ipify.org` stays `87.241.137.47` (or original host IP, not Nord). Dashboard badges show teal distinct IPs, red when duplicate.
3. Limit: enable 4th account VPN → `PUT` returns 400 `max 3 tunnels`.
4. Active-only: disable routing for one account or rate-limit it → its VPN `connected` stays but egress dial falls back; re-enable routing → reconnects.
5. `vision` subagent validates screenshots: Settings VPN section visible, Dashboard egress IP badges distinct.

## 12. Task Breakdown (small, ordered)

| # | Task | Files | Verify |
|---|------|-------|--------|
| T1 | Config per-account VPN types + Validate/Normalize/Clone + migration from ProviderVPN | `core/internal/config/config.go` | `go test ./internal/config -run Test.*VPN` |
| T2 | NetNS per-account (ns name, veth, DialViaAccountNS) + helper batching | `core/internal/vpn/netns.go`, `helper.go` | `go vet ./internal/vpn` |
| T3 | Manager per-account lifecycle (SyncAccounts, EgressIP per account, DialContextForAccount, max 3) | `core/internal/vpn/manager.go` | `go test ./internal/vpn -run TestSync` (mock) |
| T4 | Admin: fix redact/PUT merge for Account.VPN + expose account-keyed vpnStatus in /api/state | `core/internal/admin/admin.go` | `go test ./internal/admin -run TestVPN` |
| T5 | Proxy: per-account doWithVPNForAccount + wiring in main.go (opt-in sync) | `core/internal/proxy/route.go`, `proxy.go`, `core/cmd/goproxyd/main.go` | `go test ./internal/proxy -run TestVPN` |
| T6 | Web: Accounts VPN UI (per-row toggle + file picker + auth fields) | `core/internal/web/web/app.js`, `state.js` | esbuild + manual |
| T7 | Flutter: Models + Dashboard per-account egress badge (distinct check) | `app/lib/core/models.dart`, `app/lib/features/dashboard/dashboard_tab.dart`, `app/lib/features/accounts/accounts_tab.dart` | `flutter analyze` |
| T8 | E2E: upload provided ovpn + creds, assert 3 distinct egress IPs, host untouched | manual + vision | `GET /api/vpn/status` + Dashboard screenshot via vision subagent |

> Provide creds once via UI (stored encrypted); OVPN files are ≤64KB each, 4 provided map to 3 accounts (pick any 3; 4th as spare).
