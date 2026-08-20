# GoProxy — Docker VPN Factory Handover (for implementing LLM)

> **Status:** NetNS direct implementation failed — switching to Docker isolated VPN factory.
> **Goal:** Each *account* (`akna` / `command.181` / `hovhannis`) gets its own egress IP via NordVPN, host untouched (`default via 192.168.5.1 dev wlan0`), max 3 tunnels, active-only, dashboard shows distinct IPs. GoProxy triggers VPNs on-demand as HTTP proxies via Docker.

---

## 1. Why Docker Factory (Post-Mortem of NetNS Attempt)

**What was tried:** `feature/per-provider-vpn-netns` — per-provider + per-account `Account.VPN *AccountVPNConfig` → `vpn.Manager` creates `ip netns add goproxy-acct-<id>` + `veth` `10.200.x.1/30` + `iptables MASQUERADE + FORWARD ACCEPT` + `ip netns exec openvpn --config client.ovpn --auth-user-pass auth.txt`. Dial via `unix.Setns(CLONE_NEWNET)` per `http.Transport.DialContext`.

**Why it failed:**
1. `ip netns add` + `veth` + `iptables` + `openvpn --mktun` require `CAP_NET_ADMIN + CAP_SYS_ADMIN`. `helper.go:privileged()` tried `pkexec ip ...` — but daemon runs as Flutter sidecar (`SidecarManager` spawns `goproxyd` detached, no `DISPLAY` inheritance) → `pkexec` hangs, health check (2s) kills core → restart storm (logs: `health check failed, killing core`, `openvpn exited`, `setting network namespace failed: Operation not permitted`).
2. `openvpn` inside NS also needs caps inside that NS → `pkexec` per `ip netns exec openvpn` doubles prompts (8 dialogs at startup).
3. Polkit rule `49-goproxy-vpn.rules` was added but still needs interactive agent; `systemd-run --user AmbientCapabilities` failed (`218/CAPABILITIES`).
4. Even after disabling `providerVpn` (enabled:false) and making `SyncAccounts` async, startup still hit permission + crash loop when any account VPN was enabled.

**Decision:** Move privileged networking into **Docker containers**. Host needs only `docker` group (already: `groups armen` includes `docker`), no `CAP_NET_ADMIN` on host process, no `pkexec`, no `ip netns` on host. Docker's `NET_ADMIN` is granted per-container via `--cap-add=NET_ADMIN --device /dev/net/tun`.

**Artifacts to clean (before Docker switch):**
```bash
sudo rm /etc/polkit-1/rules.d/49-goproxy-vpn.rules
for ns in goproxy-acct-413081 goproxy-acct-416793 goproxy-acct-677941 goproxy-acct-abc12345 goproxy-opencode goproxy-commandcode; do sudo ip netns del $ns 2>/dev/null; done
for v in veth-openco-h veth-comman-h veth-aabc1-h veth-a4130-h veth-a4167-h veth-a6779-h; do sudo ip link del $v 2>/dev/null; done
for cidr in 10.200.191.0/30 10.200.84.0/30 10.200.68.0/30; do sudo iptables -t nat -D POSTROUTING -s $cidr -j MASQUERADE 2>/dev/null; done
for v in veth-a6779-h veth-a4167-h veth-a4130-h; do sudo iptables -D FORWARD -i wlan0 -o $v -j ACCEPT 2>/dev/null; sudo iptables -D FORWARD -i $v -o wlan0 -j ACCEPT 2>/dev/null; done
rm -rf ~/.config/goproxy/vpn
# Config: keep Account.VPN entries but set enabled:false until Docker factory ready
```

---

## 2. Application Overview (What You’re Extending)

**Repo:** `/home/armen/IdeaProjects/go-proxy`, branch `feature/per-provider-vpn-netns` (+2950 lines vs master, 41 files), module `github.com/goproxy/goproxy-core` `go 1.24.5`, `golang.org/x/crypto`, `golang.org/x/sys`.

**What it does:** Loopback proxy `127.0.0.1:4880` (configurable `0.0.0.0` for LAN) that fronts `opencode.ai/zen/go` (OpenCode Go, Bearer/`x-api-key`) + `api.commandcode.ai` (Command Code, gateway `POST /alpha/generate` + `GET /alpha/billing/credits`). Opencode CLI points once `baseURL: http://127.0.0.1:4880` (via `~/.config/opencode/opencode.json` `provider.opencode-go.options.baseURL`), daemon swaps accounts behind proxy as quotas exhaust. Admin REST/SSE `127.0.0.1:4881`, keys encrypted Argon2id→AES-GCM.

**Layout:**
```
go-proxy/
  core/  # Go daemon goproxyd (module goproxy-core)
    cmd/goproxyd/main.go  # wiring: clients, registry, router, poller, vision, aging, vpn, proxy, admin, listeners
    internal/
      accounts/  # Registry (CRUD, Probe, MarkCooldown, PollerSource)
      router/    # immutable snapshot, Pick/Candidates, threshold/cooldown/preferred
      quota/     # Window{Status,Percent,ResetsAt,Allowance}, Poller (60s/15s fast)
      upstream/  # Client (opencode) + CommandClient (commandcode) + convert.go + errors
      proxy/     # proxy.go (mux), route.go (serveInference→forwardWithRetry→doForwardMethod→pipeResponse)
      config/    # Config{Accounts,Users,Routing,Settings{ProviderVPN,AccountVPN...}}, LiveConfig, Save/Load
      vpn/       # NEW: netns.go, manager.go, helper.go — TO BE REPLACED by Docker
      store/     # requests.log 5MB ring + state.json
      web/       # embedded SPA (go:embed all:web) — index.html, app.js (666 lines patched), state.js, api.js, web.go (Gzip+CSP)
      admin/     # REST: /api/state, /api/accounts, /api/routing, /api/settings, /api/vpn/status, /api/auth/*
  app/   # Flutter desktop (tray clock, spawns goproxyd sidecar via SidecarManager)
    lib/core/models.dart, api_client.dart, providers.dart
    lib/features/{dashboard,accounts,routing,settings,models}/
  packaging/  # .deb, AppImage, NSIS (no systemd, autostart via ~/.config/autostart/goproxy.desktop)
  Makefile: core (go build), app (flutter build linux --release), linux-deb
```

**Proxy flow:** `opencode → 127.0.0.1:4880/v1/chat/completions → routeInference(32MB cap)→extractModel→users.ByToken→proxyToken→budget/RPM/ACL→aging.MaybeAge→vision.MaybeBridge→Router.Pick→Candidates rotate→forwardWithRetry (harvestRateLimits→pipeResponse or IsUsageLimit→MarkCooldown→failover)`. `forwardWithTransportRetry` same-account 250/750ms on dial error before burning switch. `doForwardMethod` branches on `acct.Provider == commandcode` vs opencode.

**Config:** `~/.config/goproxy/config.json` (default, 0700) + `admin-credentials.json` (`0600`, plain, re-hashed every start). `Config.Save` atomic `path.tmp+Sync+Rename` 0600, `LiveConfig` RWMutex `Get:clone / Update:clone→Normalize→Validate→swap`. Defaults: `ProxyPort 4880, AdminPort 4881, SwitchThreshold 0.98`.

**Current VPN config (already per-account, keep it):**
```go
// config.go: Account.VPN *AccountVPNConfig `json:"vpn,omitempty"`
type AccountVPNConfig struct {
  Enabled  bool   `json:"enabled"`
  OVPN     string `json:"ovpn,omitempty"` // raw .ovpn ≤64KB, must contain "remote "
  AuthUser string `json:"authUser,omitempty"`
  AuthPass string `json:"authPass,omitempty"`
}
// Legacy: Settings.ProviderVPN map[ProviderKind]*VPNConfig kept for migration (Normalize copies legacy onto Account.VPN when nil)
```
`Validate`: OVPN must contain `remote `, ≤64KB, max 3 enabled account VPNs (`at most 3 account VPNs may be enabled simultaneously`). OVPNs provided: `us9155` (2.56.190.59), `us9154` (2.56.190.52), `uk812` (77.81.191.3), `uk765` (89.35.28.131) — all `proto udp`, `auth-user-pass` bare, CA-only. Creds: `armen.181@gmail.com` / `AaRrMm$$882552` (email, Nord service username is usually NOT email — service username from `my.nordaccount.com → Manual Setup`; code handles either, but email will `AUTH_FAILED`).

**Active-only rule (VPN_PER_ACCOUNT_REQUIREMENTS.md §4):** Tunnel only for `account.Enabled && State not rate-limited/invalid/noApiAccess && routable (in RoutingRule.Chain or global Order && MaxPercent < threshold*100)`. Already computed in `vpn/manager.go:SyncAccounts` via `VPNAccountRef.State`.

---

## 3. Docker VPN Factory — Architecture

**Goal:** Factory of max 3 VPN HTTP proxies. GoProxy tells factory "connect account `acct-416793` with this OVPN" → factory runs isolated VPN + proxy → returns `http://127.0.0.1:10801`.

```
Host (wlan0 192.168.5.1, default route untouched)
┌─────────────────────────────────────────────────────────────┐
│ goproxyd                                                    │
│  proxy.route.go:doForwardMethod(acct)                       │
│   └─► vpnsvc.DialForAccount? No — now HTTP proxy:           │
│       req → http.ProxyURL("http://127.0.0.1:10801")         │
│         (one Transport per-account, Proxy func returns URL) │
│                                                             │
│  vpn.Manager (rewritten for Docker)                         │
│   ├─ SyncAccounts([]VPNAccountRef) → vpnsvc.Ensure(id,ovpn,auth)  │
│   └─ GET /api/vpn/status ← vpnsvc.List() {id,provider,egressIp,connected,error} │
│                                                             │
│  vpnsvc (NEW: core/internal/vpn/docker.go or separate service) │
│   Docker client (docker.sock)                               │
│   map[accountID]*VpnContainer {containerID, proxyPort, hostPort, status} │
│                                                             │
├─ Docker Engine (user in docker group, no sudo) ─────────────┤
│  goproxy-vpn-acct-413081 (image: goproxy-vpn)               │
│   openvpn --config /ovpn/client.ovpn --auth-user-pass /ovpn/auth.txt │
│   tinyproxy (or squid) listening 0.0.0.0:1080 → tun0          │
│   curl api.ipify.org → 2.56.190.52 (US)                     │
│  goproxy-vpn-acct-416793 → 77.81.191.3 (UK)                  │
│  goproxy-vpn-acct-677941 → 2.56.190.59 (US)                  │
│                                                             │
│  Host browser → wlan0 → 192.168.5.1 (unchanged)              │
└─────────────────────────────────────────────────────────────┘
```

**Why HTTP proxy, not NetNS dial:**
- HTTP `ProxyURL` is `net/http.Transport.Proxy` — no `CAP_NET_ADMIN`, no `setns`, no `pkexec`, no `iptables`. Each account gets its own `http.Transport{Proxy: http.ProxyURL(httpProxyURLForAccount(acct.ID))}`.
- OpenVPN runs *inside* container (`--cap-add=NET_ADMIN --device /dev/net/tun` granted per-container by Docker). Host never gets `tun0`.
- Connection is disposable: `docker rm -f goproxy-vpn-<id>`.

**Image: `goproxy-vpn` (Dockerfile):**
```dockerfile
FROM alpine:3.19
RUN apk add --no-cache openvpn iptables tinyproxy curl
COPY entrypoint.sh /entrypoint.sh
RUN chmod +x /entrypoint.sh
ENTRYPOINT ["/entrypoint.sh"]
```
`entrypoint.sh`:
```sh
#!/bin/sh
set -e
# openvpn in background
openvpn --config /ovpn/client.ovpn --auth-user-pass /ovpn/auth.txt &
# wait for tun0
for i in $(seq 1 30); do ip link show tun0 >/dev/null 2>&1 && break; sleep 1; done
# route only provider via tun (or use redirect-gateway already pushed) — for factory, redirect-gateway is OK inside container (container has no host traffic)
# tinyproxy listens on 0.0.0.0:1080, bound to tun via tinyproxy's Upstream? Actually tinyproxy egresses via default route which is tun after openvpn pushes it.
tinyproxy -c /etc/tinyproxy/tinyproxy.conf -d
```
Simpler: `tinyproxy` egresses via container's default route (which after openvpn is `tun0`), so no extra routing needed *inside* container.

**Alternative proxy inside container:** `microsocks -i 0.0.0.0 -p 1080` (tiny, SOCKS5) → Go uses `golang.org/x/net/proxy` DialContext via SOCKS. But HTTP proxy is simpler (stdlib `ProxyURL`). Pick **tinyproxy** (HTTP).

**Factory manager (`core/internal/vpn/docker.go` or rewrite `manager.go`):**
- `type DockerManager struct { mu sync.Mutex; docker *client.Client; vpnDir string; status map[string]*Status }`
- `SyncAccounts(refs []VPNAccountRef) error` — same active filtering + max-3, but instead of `EnsureForAccount` NetNS, does:
  1. For each active `ref`: `ensureDockerContainer(ref)` — write `ovpn` + `auth.txt` to `<vpnDir>/<id>/`, `docker run -d --name goproxy-vpn-<id> --cap-add=NET_ADMIN --device /dev/net/tun -p 127.0.0.1:10XXX:1080 -v <vpnDir>/<id>:/ovpn:ro goproxy-vpn`. Port allocation: deterministic `10801 + hash(accountID)%100`. Or use Docker's random host port and inspect.
  2. For inactive: `docker rm -f goproxy-vpn-<id>`.
- `ProxyURLForAccount(accountID) (*url.URL, bool)` — returns `http://127.0.0.1:<hostPort>` when container is `running` and `tun0` up.
- `EgressIP(ctx, accountID)` — `docker exec goproxy-vpn-<id> curl -s --max-time 5 https://api.ipify.org` (or Go `http.Client` via proxy URL `curl --proxy`).
- `Health(ctx, accountID)` — `docker inspect --format '{{.State.Running}}'`, `docker exec ... ip link show tun0`.
- No `pkexec`, no `iptables` on host, no `ip netns`.

**Proxy wiring:**
- `proxy.Options` currently has `VPNDialAccount func(accountID) DialContext`. **Replace** with `VPNProxy func(accountID string) *url.URL` or `VPNDialAccount` that returns a DialContext that dials *via the HTTP proxy* — but the cleanest is to make `doForwardMethod` use per-account `http.Client` with `Transport.Proxy = http.ProxyURL(vpnProxyURL)`.
- Minimal diff: keep `proxy.Options.VPNDialAccount` but change its impl in `main.go` to return a DialContext that dials the Docker proxy's host port via SOCKS? Actually HTTP proxy doesn't use DialContext — it uses `Transport.Proxy`. So change `proxy.Options` to have `VPNProxyURL func(accountID) *url.URL`, or keep DialContext but have it dial the proxy.
- **Easier:** add `proxy.Options.VPNProxy func(accountID string) *url.URL` and in `route.go:doWithVPNForAccount` do:
```go
func (s *Server) doWithVPNForAccount(req *http.Request, acct *accounts.Account) (*http.Response, error) {
  if s.opts.VPNProxy != nil {
    if u := s.opts.VPNProxy(acct.ID); u != nil {
      tr := s.clientForProvider(acct.Provider).Transport().Clone()
      tr.Proxy = http.ProxyURL(u)
      hc := &http.Client{Transport: tr}
      return hc.Do(req)
    }
  }
  // fallback direct
}
```
- `upstream.Client` needs no `SetDial` for VPN anymore; `Transport.Proxy` is the VPN path. Keep `SetDial` for legacy but not needed. Simpler: create a helper `clientForProvider(ProviderKind) *upstream.Client` (the two clients) and clone its Transport per-request with Proxy set.
- Quota poller: `poller.SetFetchers` currently uses `*upstream.Client` direct. For poller to use VPN, make poller also go via per-account proxy: either add `Poller.VPNProxy` similar, or let poller use the same proxy transport (poll via `GET /v1/usage` through VPN). For MVP, keep poller direct (quota IP not critical) — document as future.

**Config:** No change — `Account.VPN` already per-account, encrypted at rest, max 3 enforced in `Validate` and manager. Keep legacy `ProviderVPN` migration.

**Admin API:** Keep `GET /api/vpn/status` (now account-keyed `map[accountID]Status{enabled,connected,egressIp,error,containerId,proxyPort}`), `GET /api/state → vpn` (same). `PUT /api/settings` ProviderVPN merge stays, but new `PUT /api/accounts {id, vpn:{enabled,ovpn,authUser,authPass}}` is the primary path. Already implemented `AccountVPNView` redaction, `SyncAccounts` call, max-3 check.

**Flutter/Web UI:** Already shows per-account egress IP badge in `dashboard_tab.dart:176` (`state.vpn[account.id].egressIp`, duplicate red), `accounts_tab.dart` has `_AccountVpnDialog` (file picker 64KB, auth fields, `PUT /api/accounts`). Web `app.js` has `openAccountVPNConfig` modal, `vpnBadgeForAccount`, `state.js: vpnFor/vpnEgressIp`. Need to ensure `AppState.fromJson` parses `vpn` top-level `Map<String,dynamic>` account-keyed (already done). The Settings VPN section currently shows per-provider cards — migrate to per-account card list or keep both; for factory, per-account is correct: show 3 account cards with `akna`/`command.181`/`hovhannis` each with `enabled` toggle + file picker + IP badge.

---

## 4. How to Build & Deploy (Everything the Next LLM Needs)

**Prereqs:** `go ≥1.24.5` (`/tmp/opencode/go/bin/go`), `Flutter ≥3.24`, `Docker ≥29` (user `armen` in `docker` group, `/dev/net/tun` `crw-rw-rw`), `openvpn` not needed on host anymore (inside container).

**Clean previous NetNS attempt (one-time):**
```bash
sudo rm /etc/polkit-1/rules.d/49-goproxy-vpn.rules 2>/dev/null
for ns in goproxy-acct-413081 goproxy-acct-416793 goproxy-acct-677941 goproxy-acct-abc12345 goproxy-opencode goproxy-commandcode; do sudo ip netns del $ns 2>/dev/null; done
for v in veth-openco-h veth-comman-h veth-aabc1-h veth-a4130-h veth-a4167-h veth-a6779-h; do sudo ip link del $v 2>/dev/null; done
for cidr in 10.200.191.0/30 10.200.84.0/30 10.200.68.0/30 10.200.1.0/30 10.200.2.0/30 10.200.95.0/30; do sudo iptables -t nat -D POSTROUTING -s $cidr -j MASQUERADE 2>/dev/null; done
for v in veth-a6779-h veth-a4167-h veth-a4130-h; do sudo iptables -D FORWARD -i wlan0 -o $v -j ACCEPT 2>/dev/null; sudo iptables -D FORWARD -i $v -o wlan0 -j ACCEPT 2>/dev/null; done
rm -rf ~/.config/goproxy/vpn
# Config: disable stray providerVpn that triggers Sync (already disabled, but ensure):
python3 -c "import json,pathlib; p=pathlib.Path.home()/'.config/goproxy/config.json'; d=json.loads(p.read_text()); d['settings']['providerVpn']={k:{**v,'enabled':False} for k,v in d['settings'].get('providerVpn',{}).items()}; p.write_text(json.dumps(d,indent=2))"
```

**Build:**
```bash
# Branch is feature/per-provider-vpn-netns — stay on it or merge to master after approval
make -C /home/armen/IdeaProjects/go-proxy core GO=/tmp/opencode/go/bin/go  # → core/goproxyd
/home/armen/Documents/flutter/bin/flutter build linux --release  # in app/ → build/linux/x64/release/bundle/goproxy_app
# Docker VPN image (NEW):
docker build -t goproxy-vpn -f core/internal/vpn/Dockerfile core/internal/vpn/
# Tests:
make -C /home/armen/IdeaProjects/go-proxy core-test GO=/tmp/opencode/go/bin/go  # go test ./... + vet
/home/armen/Documents/flutter/bin/flutter analyze && flutter test
/tmp/opencode/package/bin/esbuild core/internal/web/web/app.js --bundle --outfile=/dev/null
```

**Run (dev):**
```bash
# Host untouched: default route stays wlan0
ip route show | head -1  # must stay default via 192.168.5.1 dev wlan0

# Daemon (sidecar-managed by Flutter app, or headless):
./app/build/linux/x64/release/bundle/goproxy_app  # spawns goproxyd sidecar
# or headless:
./core/goproxyd --config ~/.config/goproxy/config.json --data-dir ~/.config/goproxy --admin-token mytoken

# Admin: http://127.0.0.1:4881 (login admin / AaRrMm882552 after resetting admin-credentials.json to admin/admin)
# Proxy: http://127.0.0.1:4880
```

**Configure per-account VPN (two paths, both work):**
- **UI:** Accounts tab → per-row shield icon → VPN button → modal: Enabled toggle, Pick .ovpn file, AuthUser/AuthPass, Save → `PUT /api/accounts {id, vpn:{enabled,ovpn,authUser,authPass}}`. Also Settings → Per-Provider VPN (legacy, keep for compat) but new source of truth is per-account.
- **API (for your 3 accounts with distinct egress):**
```bash
# Login
CREDS=$(cat ~/.config/goproxy/admin-credentials.json)
SESS=$(curl -s -X POST http://127.0.0.1:4881/api/auth/login -H "Content-Type: application/json" -d "{\"username\":\"admin\",\"password\":\"$(jq -r .password ~/.config/goproxy/admin-credentials.json)\"}" | jq -r .session)
# Upload per-account (use us9155→hovhannis, uk812→akna, us9154→command.181)
for pair in "hovhannis:us9155" "akna:uk812" "command.181:us9154"; do
  name=${pair%%:*} ovpn=${pair##*:}
  id=$(curl -s http://127.0.0.1:4881/api/state -H "Authorization: Bearer $SESS" | jq -r ".accounts[] | select(.name==\"$name\") | .id")
  jq -n --arg ovpn "$(cat ~/Desktop/${ovpn}.nordvpn.com.udp_2.6.ovpn)" --arg user "armen.181@gmail.com" --arg pass "AaRrMm\$\$882552" \
    '{id:$id, vpn:{enabled:true, ovpn:$ovpn, authUser:$user, authPass:$pass}}' | \
  curl -s -X PUT http://127.0.0.1:4881/api/accounts -H "Authorization: Bearer $SESS" -H "Content-Type: application/json" -d @- | jq .
done
# Verify
curl -s http://127.0.0.1:4881/api/vpn/status -H "Authorization: Bearer $SESS" | jq .
# Each should be connected:true + egressIp distinct, host still 87.241.137.47
curl -s https://api.ipify.org; echo " (host)"
for id in $(curl -s http://127.0.0.1:4881/api/vpn/status -H "Authorization: Bearer $SESS" | jq -r 'keys[]'); do echo -n "$id: "; docker exec goproxy-vpn-$id curl -s --max-time 5 https://api.ipify.org 2>&1 | head -1; done
```

**NordVPN creds caveat:** Your `armen.181@gmail.com` is likely NOT the service username — Nord service username is a random string from `my.nordaccount.com → Services → NordVPN → Manual Setup`. Using email will `AUTH_FAILED` (see `~/.config/goproxy/vpn/<id>/openvpn.log`). Replace `authUser` with the service username from that page; `AaRrMm$$882552` is the password for whichever username you use.

**Packaging:** `packaging/linux/build-deb.sh` already bundles `goproxyd` sidecar; add `goproxy-vpn` image to `out/` or document `docker pull` step. No systemd unit — autostart via `~/.config/autostart/goproxy.desktop` (Flutter writes it).

---

## 5. Tasks for Implementing LLM (Ordered, Small, Testable)

| # | Task | Files | Verify |
|---|------|-------|--------|
| T1 | **Docker VPN image** — `Dockerfile` + `entrypoint.sh` (openvpn + tinyproxy, wait tun0, expose 1080, healthcheck `curl api.ipify.org`). Add to `core/internal/vpn/Dockerfile` + `entrypoint.sh`. | `core/internal/vpn/Dockerfile`, `entrypoint.sh` | `docker build -t goproxy-vpn . && docker run --rm --cap-add=NET_ADMIN --device /dev/net/tun -v /tmp/ovpn:/ovpn goproxy-vpn openvpn --version && echo ok` |
| T2 | **Manager Docker rewrite** — Replace NetNS `SyncAccounts` + `DialViaNS` with Docker `SyncAccounts` that `docker run -d --name goproxy-vpn-<id> --cap-add=NET_ADMIN --device /dev/net/tun -p 127.0.0.1:0:1080 -v <vpnDir>/<id>:/ovpn:ro goproxy-vpn` (port `0` → random host port via `docker port` inspect, cache as `proxyPort`). `ProxyURLForAccount(id) *url.URL` returns `http://127.0.0.1:<port>`. Keep `EgressIP` via `docker exec curl api.ipify.org`. Max 3, same active-only filter, sorted by ID. | `core/internal/vpn/manager.go`, `docker.go` (new) | `go test ./internal/vpn -run TestSyncAccounts` (mock docker client), `go vet` |
| T3 | **Proxy wiring** — Change `proxy.Options.VPNDialAccount` to `VPNProxyURL func(accountID string) *url.URL` (or keep Dial but make it dial via HTTP proxy). In `route.go:doWithVPNForAccount`, clone Transport and set `Proxy = http.ProxyURL(vpnProxyURL)` instead of `DialContext`. Keep fallback to direct. | `core/internal/proxy/proxy.go`, `route.go`, `core/cmd/goproxyd/main.go` | `go vet ./internal/proxy`, `go test ./internal/proxy -run Test` |
| T4 | **Redact/merge** — Already done for per-account VPN in `admin.go` + `config.go`; keep. No change. | — | `go test ./internal/admin -run TestAccountVPN` |
| T5 | **Web UI** — `app.js` already has `openAccountVPNConfig` modal and `vpnBadgeForAccount` reading `state.vpn[account.id].egressIp`. Verify it sends `PUT /api/accounts {vpn:{...}}` with file content (FileReader) and auth fields to the new per-account path (not `providerVpn`). Already done. Add `GET /api/vpn/status` polling to refresh egressIp badges. | `core/internal/web/web/app.js`, `state.js` | `esbuild --bundle` clean |
| T6 | **Flutter** — `models.dart` already parses top-level `vpn` account-keyed, `dashboard_tab.dart` reads `state.vpn[account.id]`. Add same `Settings → Accounts → VPN` picker mirroring web. Already done for dashboard; add `accounts_tab.dart` shield dialog polish. | `app/lib/...` | `flutter analyze` (1 pre-existing warning) |
| T7 | **E2E real-system** — Upload 3 distinct OVPNs, assert `GET /api/vpn/status` 3× `connected:true` + `egressIp` distinct (`2.56.190.59`/`77.81.191.3`/`2.56.190.52` vs host `87.241.137.47`), host `ip route` untouched, dashboard teal distinct badges, `PUT` 4th → `400 max 3`. Requires `docker` group, `AaRrMm$$882552` is weak but accepted; use service username for Nord. | manual | `vision` + `tester` agents |

**Do T1 first** — without the image, `SyncAccounts` has nothing to run.

---

## 6. Security & Ops Notes

* **Secrets never logged:** `ovpn`/`authPass` blanked in `redactSecretSettings` + `AccountView.VPN`, stored `0600` + `auth.txt` `0600` inside container volume (`<dataDir>/vpn/<id>/`). `config.json` is plaintext unless `--password` is set — advise `AaRrMm$$882552` rotation if reused elsewhere (it’s now admin + Nord password — should differ).
* **Host untouched:** No `ip netns`, no `iptables`, no `ip_forward` when using Docker (unless you keep NetNS path as fallback — recommend removing it entirely and using Docker only).
* **Privileges:** Only Docker containers get `NET_ADMIN`/`/dev/net/tun`; host daemon stays unprivileged (no `pkexec`). User must be in `docker` group (already: `groups armen` includes `docker`).
* **Kill-switch:** `docker rm -f` on disable; `EgressIP` probe every `GET /api/state` (background `curl api.ipify.org` inside container). Failure → `connected:false, error:"openvpn exited"`, dial falls back to direct — never crashes proxy.
* **DNS leak:** Container’s `resolv.conf` goes via tun after `redirect-gateway` pushed; optional `block-ipv6`.
* **Port allocation:** Random `127.0.0.1:0` → inspect `docker port goproxy-vpn-<id> 1080` → cache `proxyPort` in `Status` → `ProxyURLForAccount` returns `http://127.0.0.1:<port>`.
* **Cleanup:** `docker rm -f` on disable, `Manager.Close()` kills all on daemon shutdown. Previous NetNS artifacts: run cleanup snippet in §4 once.

---

## 7. Current Branch State (for handoff)

* Branch `feature/per-provider-vpn-netns` is **ahead of master** with ~41 files, VPN per-account types + NetNS code (to be replaced by Docker). Tests green (`go test ./internal/...` 13 packages `ok`, `flutter analyze` 1 warning, `esbuild` 166.5kb). Previous NetNS attempt left `AaRrMm$$882552` in `~/.config/goproxy/config.json` `providerVpn[].authPass` — rotate after switching to per-account.
* Provided OVPNs: `us9155`/`us9154`/`uk812`/`uk765` (4, all `udp 53`, `auth-user-pass` bare, `CA` only). Map `hovhannis→us9155`, `akna→uk812`, `command.181→us9154` for 3 distinct egress (recommended distinct US/UK split).
* No `goproxy-vpn` image exists yet — that’s T1.

Provide this file + `VPN_PER_ACCOUNT_REQUIREMENTS.md` + branch diff (`git -C go-proxy diff HEAD --stat`) to the next LLM; it has everything to implement Docker factory without re-investigating.
