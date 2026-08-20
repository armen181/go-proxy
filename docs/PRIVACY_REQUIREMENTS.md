# Privacy & Anonymity Requirements — go-proxy with OpenCode Go & Command Code GOAT

> **Status:** Requirements document (not a how-to for bypass).
> **Goal:** Let a single properly-billed user hide network identity (IP) and prompt PII while still working legitimately. Pooling many personal accounts behind tricks to bypass per-model caps violates provider ToS and risks suspension — this doc explicitly does not help with that.

---

## 0. Non-goals & ethical boundary

This document **will not** teach you to make multiple personal accounts unlinkable to pool caps/rate-limits. The correct capacity paths are:

| Need more throughput? | Legit answer | Where go-proxy helps |
|---|---|---|
| 5-hour/weekly/monthly window exhausted | **Wait for reset** — go-proxy does `MarkCooldown` + `harvestRateLimits` + `Poller.Trigger` automatically, then `Poller` re-polls with backoff+jitter (`core/internal/quota/poller.go:157-297`) | No manual retry |
| Need sustained higher spend | **Pay-as-you-go credits** — GOAT PAYG rolls over, never expires, billed at real per-1M prices (`core/internal/upstream/command_goat.go`) | Use them, don't rotate free caps |
| One model capped / expensive | **Switch models** — GOAT monthly allowances differ: $70/$60/$47/$33/$30/$20 (`command_goat.go:29-66`). `Best Price` tab already ranks by `input+output` price then monthly allowance | App feature `PriceView` |
| Team / multiple people | **Separate billing per person/machine** or **contact Command Code for team/enterprise plan** | One account per legal billing entity |
| Burst burst | `harvestRateLimits` + `Poller.Trigger` + `forwardWithTransportRetry` (250/750 ms) already maximize one account | Don't multiply accounts |

If you need team capacity, buy team capacity. No technical anonymization fixes billing linkage (§3).

---

## 1. Threat model — what a VPN hides and what it never will

### 1.1 What OpenVPN on the host *can* hide (network layer)

* **Egress IP** toward `opencode.ai/zen/go` and `api.commandcode.ai` — the only L3 identifier the provider sees. Without VPN every poll + inference leaves your real ISP IP.
* **Rough geolocation / ASN** derived from that IP.

**How go-proxy already helps:**

* Per-provider and per-account isolated egress: the daemon never touches the host default route. Two options exist, host untouched by default:
  * **Docker factory** — `core/internal/vpn/docker.go` (`DockerManager`, `ProxyURLForAccount`, `VPNProxy` → `Transport.Proxy`) — each account gets `goproxy-vpn` container (`--cap-add=NET_ADMIN --device /dev/net/tun`) publishing `127.0.0.1:0→1080` with `tinyproxy+openvpn` inside. The host proxy uses `http.Transport.Proxy = ProxyURL` (`core/internal/proxy/route.go:870-896`).
  * **Legacy NetNS** — `core/internal/vpn/manager.go` + `netns.go` (`Manager`, `DialViaNS`/`DialViaAccountNS`) — per-provider/per-account `ip netns` + `veth` + NAT + `openvpn` in namespace, reached via `DialContext`. Used via `VPNDial` / `VPNDialAccount` / `Transport.DialContext` (`core/internal/upstream/client.go:69-77`, `command.go:82-90`, `core/cmd/goproxyd/main.go:123-164`).
* Loopback-only listeners: `core/cmd/goproxyd/main.go:345-353` binds proxy to `settings.proxyBind` (default `127.0.0.1:4880`, `config.DefaultProxyBind`) and admin always to `127.0.0.1:4881`. No LAN exposure by default.

**What remains — network pitfalls that still de-anonymize you:**

* DNS leaks: if the host resolver is used, DNS queries for the upstream can still egress via ISP before the VPN tun is up. Direct `http.ProxyFromEnvironment` is the default (`client.go:93`, `command.go:62`).
* IPv6 leaks: if host has IPv6 and VPN is v4-only, upstreams with AAAA will be reached over real IPv6.
* WebRTC / host services leaking IP via other processes.
* No kill-switch today: `doWithVPNForAccount` falls back to direct on proxy failure (`route.go:882-883` — log + fallback). `manager.go:372-378` marks `Connected=false` but does not block traffic. A real privacy deployment needs **fail-closed**.
* Per-machine isolation: one tunnel per account on the same host still shares timing, config dir, and optionally model probe bursts. Separate **machines** (or at least separate OS users) is the legitimate isolation unit.

### 1.2 What a VPN *cannot* hide (and why)

These survive IP hiding completely — a VPN is necessary but not sufficient:

| Layer | Vector | Why IP hiding doesn't help |
|---|---|---|
| **Payment / billing** | Card, invoice email, tax ID, name — the `opencode.ai/zen/go` and `api.commandcode.ai` billing linkage | Providers join on payment identity. See §3. |
| **Prompt & tool content** | Your code, file paths, repo names, error messages, images, tool schemas (`convert.go:43-88`) | Same prompt across providers/accounts is a strong join key. |
| **Account keys** | `Authorization: Bearer <key>` / `x-api-key` (`upstream/client.go:167-177`, `proxy/route.go:981-993`) | Each key is itself an identity; sharing keys across endpoints links them. |
| **Behavioral** | Model distribution, timing, failover bursts, poll cadence | See §5.2, §5.6. |
| **Local forensics** | `~/.config/goproxy/config.json` (encrypted at rest), `state.json`, `requests.log`, `request_bodies.log`, `vpn/*/client.ovpn`+`auth.txt` | See §6. |

> **Reality check:** If you pay with a personal card and paste internal code/unique phrasing, IP rotation does nothing. Payment + prompts are the ultimate de-anonymizers.

---

## 2. Enumerated identity vectors — what leaks, what go-proxy already does

Read against: `proxy/proxy.go`, `proxy/route.go`, `upstream/client.go`, `upstream/command.go`, `upstream/command_goat.go`, `upstream/convert.go`, `upstream/errors.go`, `quota/poller.go`, `config/config.go`, `store/store.go`, `core/cmd/goproxyd/main.go`, `app/lib/core/models.dart`.

### 2.1 Network identifiers

| Vector | Details | go-proxy today | Remaining risk |
|---|---|---|---|
| **Egress IP** | Upstream `X-Forwarded-For` / socket IP for every `Do` and `Usage` poll | Per-account Docker proxy / per-provider NetNS (see §1.1). `client.go:87-99` / `command.go:55-75` respect `DialContext`/`Proxy` | Without per-account VPN config, traffic is direct. No kill-switch. |
| **DNS** | `api.commandcode.ai` / `opencode.ai` lookups | `http.ProxyFromEnvironment` + `ProxyURL` use host resolver in non-VPN mode; inside Docker/NetNS the container/NS resolver is used | Verify VPN-provided DNS, test with leak check |
| **IPv6** | AAAA connections bypass v4 VPN | No explicit IPv6 handling | Disable IPv6 or tunnel it |
| **TLS fingerprint (JA3/H2)** | Go's TLS (`crypto/tls`) + `ForceAttemptHTTP2:true` has a stable fingerprint across polls/inference | Not randomized; deterministic | Affects linkability only at scale; no action besides provider rotation not needed for single-account use |
| **HTTP/2 SETTINGS** | `ForceAttemptHTTP2` (`client.go:95`, `command.go:64`) | Fixed | Same as above |

### 2.2 Application-layer headers

| Vector | File | What happens | Privacy note |
|---|---|---|---|
| `copyForwardHeaders` | `proxy/route.go:963-976` | Copies incoming client headers to upstream **except** `connection, keep-alive, proxy-connection, transfer-encoding, upgrade, authorization, x-api-key, content-length, host, accept-encoding, content-encoding, te, trailer`. So `User-Agent: cli`, custom `X-*` largely pass through | `User-Agent` from `opencode`/CLI passes through for `opencode-go` paths. Not filtered. If your client sends a unique UA, keep it stable — randomizing UAs per request is fingerprintable. Legit advice: don't add identifying `X-*` headers to `opencode` config. |
| `applyAuth` | `proxy/route.go:981-993` | **Rewrites** auth: deletes both `Authorization` / `x-api-key` then sets exactly one per style. For `AuthXAPIKey` also ensures `anthropic-version: 2023-06-01`. Guarantees upstream sees only the stored account key, never the incoming `bearerToken` (`proxy.go:263-270`) | Good — incoming proxy token is stripped. Admin token never forwarded. |
| `x-command-code-version`, `x-cli-environment`, `x-session-id` | `upstream/command.go:487-504` (`NewGenerateRequest`) | Sets `User-Agent: cli`, `x-command-code-version: 1.14.1`, `x-cli-environment: prod`, and `x-session-id: threadId` when available. Missing is `upgrade_required`. | `x-session-id == threadId` is derived deterministically (see §2.3) and sent as a header **in addition** to `threadId` in the JSON envelope (`convert.go:85-86`). |
| `Content-Type`, `Content-Length`, `Host` | `route.go:963-976` | Skipped in copy, set correctly for upstream (`application/json`) | OK. |

### 2.3 Prompt body, tool schemas, images — the strongest link

* **Prompt text** is always forwarded (after conversion for Command Code). `store.RequestRecord` never contains bodies; `store.BodyRecord` does (`store.go:71-105, 184-205`). By default **bodies are not captured** (`config.Settings.CaptureBodies = false`, default `false` in `config.go:150-151`, checked in `proxy/route.go:337-342, 192-216`). This is the correct default for privacy.
* **Gateway envelope** (`convert.go:79-99`): `{config, memory, taste, skills, permissionMode, threadId, mode, params:{model,messages,tools,system,max_tokens,stream}}`. `config` is neutralized (`WorkingDir:"/"`, `Date:""`, `IsGitRepo:false`, empty git fields) intentionally so prompt-prefix cache engages — this also avoids leaking local paths. `neutralSystemPrompt` is injected when caller sends no system (`convert.go:64`). Good hygiene.
* **Tool definitions** (`convert.go:71-76`, `443-469`): every request carries `tools[].name, description, input_schema`. A custom toolset is a fingerprint — stable across accounts. Keep toolsets generic/minimal.
* **Images** (`convert.go:48-49, 322-331, 336-365`): `image_url.url` + `mimeType` forwarded as `type:"image", image:url, mimeType`. Images are identifying. Use `VisionBridge` stripping or don't send images through a privacy-sensitive account. `vision` package can strip to placeholder when disabled (`core/internal/vision/bridge.go`).
* **StableThreadID / x-session-id** (`convert.go:122-149`, `command.go:499-503`, `proxy/route.go:xxx?`):

  ```go
  // Seed = model + system prompt + first user turn (convert.go:130-140)
  // digest = SHA256(seed); UUID v4 variant bits forced
  // Header: x-session-id: <threadId>   Body: threadId: <same>
  ```

  Deterministic per conversation — enables prompt-cache hits (`prod` + `prod session-id`). Consequence: identical conversations produce **identical** `(model, threadId, x-session-id)` across retries and even across accounts if the same body is replayed. Educationally: providers that log `x-session-id`/`threadId` can correlate same conversation across keys; do not replay one conversation across multiple billing entities. Legit use: one conversation = one account; let go-proxy's failover handle retries (`forwardWithRetry` / `forwardWithTransportRetry`).

### 2.4 Model distribution

* Request's `model` (`proxy/route.go:65-67, 213?` `extractModel`) is normalized (`normalizeModel` strips `opencode-go/` + `commandcode/`, `NormalizeModelName` in `command.go:382-405` + `app/lib/core/models.dart:36-40`). Routing is by bare normalized name. The **distribution of models you call** (e.g., heavy `deepseek/deepseek-v4-flash` vs `tencent/hy3`) is a behavioral fingerprint.
* GOAT catalog is 36 models (`command_goat.go:29-66`) with per-model monthly allowances; Best Price ranking is `cheaperPerToken` then higher monthly — this is display-only, upstream `percent` is authoritative (`quota.Window.Percent`).

### 2.5 Polling cadence & failover timing bursts

* **Poller** (`quota/poller.go:122?` `Poller.Start`, `tick`, `pollAll`, `pollAccount`):
  * Normal `60s`, fast `15s` when UI `bus.Subscribers()>0` (`core/cmd/goproxyd/main.go:227`). Jitter `rand.Int63n(interval/4)` on first tick (`poller.go:204-205`). Backoff `1s *2` + `rand(0..next/4)` capped `10m` (`poller.go:268-275`). `Trigger` / `TriggerAll` on `GoUsageLimitError` + `harvestRateLimits`.
  * This creates a measurable pattern: tight `15s` bursts when dashboard open; synchronized `60s` heartbeats per account. Identical poll times across accounts start together in `loop(): pollAll()` — jitter only once per mode, not per account. A passive observer sees N simultaneous `GET /v1/usage` or `GET /alpha/billing/credits` + `GET /alpha/usage/summary` (≈1-2 polls per account per interval; Command Code polls two endpoints).
  * **Legit mitigation:** leave defaults; the jitter+backoff is good enough for single-account or segregated-machines. Don't try to "decorrelate" polls across pooled accounts — that's evasion. For legit team use, run separate daemon per person/machine so cadences are independent.
* **Model probe burst** (`command.go:416?` `ModelsForce` → `probeModel` with `sem=10`, `20s timeout`, `GET /alpha/generate` with `{"model":slug,"messages":[{"role":"user","content":"ping"}],"max_tokens":1,"stream":true}`): probing ~36 slugs with 10 concurrency is a burst unique to onboarding/refresh. Triggered via `POST /api/actions/refresh-models` or on-demand `ModelsForce`. Each probe does `ConvertOpenAIRequest` → new `StableThreadID` (seed = slug+ping). Providers can fingerprint the catalog scan.
* **Transparent failover** (`proxy/route.go:613-745` `forwardWithRetry`):
  * On `IsUsageLimit()` (`errors.go:39`) marks `MarkCooldown` (`config?` registry) with `Retry-After` or `EarliestReset` (`quota.EarliestReset`) + `MarkCooldown(acctID, until, limitName)` and `Poller.Trigger`. Then immediately retries next `candidates` account.
  * Generic `429/5xx` retries up to `retryClassMax=2`, plus per-account transport retries `250ms, 750ms` (`forwardWithTransportRetry:781-801`).
  * **Timing side-channel:** two rapid `POST /v1/chat/completions` / `POST /alpha/generate` with different `Authorization: Bearer <key>` but same body (same `threadId`, same tool schemas, same content) spaced ~tens of ms apart signals failover. Don't orchestrate failover across billing entities for cap-multiplication.
* **Harvesting** (`route.go:754-772` `harvestRateLimits` via `upstream.ParseRateLimitHeaders`): on success, if `Exhausted && Reset.After(now)` → `MarkCooldown` with `WindowRolling`. Good — reduces 429s without extra probe.

### 2.6 Local forensic artifacts (disk)

| Path | What | Perms | Privacy controls | Cite |
|---|---|---|---|---|
| `~/.config/goproxy/config.json` | `Config{Accounts[].Key (plaintext in memory), Provider, Routing, Settings, Prices}` | Read `0o600` atomic write `config.Save` (`config.go:30-36, 776-809` `Store.Save`) | Encrypted at rest when password supplied: `Marshal(password)` → `Argon2id(1t,64MB,4p)→AES-256-GCM` envelope (`crypto.go:18-24,63-98`). With empty password: **plain JSON** (dev/headless). `core/cmd/goproxyd/main.go:72-105` `--password` flag / `LoadOrCreate(*configPath,*password)`. | Must use password. `VPN.OVPN` + `AuthPass` stored there too (`config.go:260-277`). |
| `~/.config/goproxy/vpn/<provider|accountID>/client.ovpn`, `auth.txt` | Raw OpenVPN profiles | `0o600`, dir `0o700` (`manager.go:322-338, 427-441`, `docker.go:186-202`) | Keys are secrets — encrypted config helps but on-disk copies are plain `0o600`. Need OS FDE + file perms. |
| `requests.log` | `store.RequestRecord` ring 5 MB (`store.DefaultMaxLogBytes=5<<20`) | `0o600` (`store.go:276-298`) | **Content-free by default**: `{time,model,accountId,provider,userId,error,status,latency,tokens,estimatedCost,bestEffort,cacheHit,captured,replayId,mirrored,visionReads}`. No prompt bodies or keys. Ring half-trim + 30-day pruned (`store.go:302-437`). | Safe. Admin `GET /api/requests` exposes it. |
| `request_bodies.log` | `BodyRecord{ID,time,method,path,requestJson}` | `0o600` (`store.go:140-154`) | **Off by default**. When `CaptureBodies=true` (`config.go:150`, `proxy/route.go:337-342`) raw bodies (up to 32 MB cap `MaxBodyBytes`) are written before redaction. `RedactEnabled` + `RedactPatterns` scrubs them via `config.Redactor` (`proxy.go:90-108`, `route.go:199-204`) but never touches the forwarded body. Must stay off for privacy. | `SetBodiesMax` 64 MB default (`store.go:30-36`, `main.go:171-174`). |
| `state.json` | `StateSnapshot{version,accounts[].state/quota/cooldownUntil,preferred,paused}` | `0o600` (`store.go:229-247` `SaveState`) | Non-secret persisted on every mutation + poll (`main.go:182-189, 229-234, 390`). No keys/bodies. But **cross-window quota history** survives restart — reconstructable timeline. | `RestoreState` on startup (`main.go:192-202`). |
| `retained-tool-results/` | Aged tool-result originals when `ToolResultAging.RetentionTTLDays>0` | Dir `0700`, files `0600` (`main.go:283-286`) | Off by default (`nil`→no I/O). When enabled, per `sha256` file, clamped `1..365` days. | Tool outputs can be sensitive. |
| Admin `/api/state`, SSE `/api/events` | Full `AppState` + streaming events | Bearer `adminToken` on `127.0.0.1:4881` (loopback) | Loopback-only admin but any local process can `curl` with token (`admin/admin.go`). SSE fan-out is live. | `InstanceLock` (`--` `goproxy.lock`) guards single instance. |

### 2.7 Flutter app / Dart model

* `app/lib/core/models.dart:36-40, 382-405` same `normalizeModelName` / `ProviderKind` logic. `AppSettings` mirrors `config.Settings` (`proxyPort, adminPort, proxyBind, switchThreshold, pollIntervalSec, captureBodies, redactEnabled, webhookURL`). `AppState.commandCatalog` is the 36 GOAT entries. No extra network leakage from the app — it only talks to `127.0.0.1:4881` via `sidecar_manager.dart` + `api_client.dart` (`SseClient`). Single-instance lock on `goproxy.lock`.
* `windowAllowance` (`models.dart:67-76`) is `$12/$30/$60` OpenCode defaults; Command Code windows carry real `allowance` (`quota.Window.Allowance` from `command.go:138-209`) surfaced as `effectiveAllowance`. No fingerprint beyond quota display.

---

## 3. Payment & account identity — why billing linkage cannot be anonymized technically

Network hygiene is pointless if payment links accounts. Providers see:

* **Card / payment processor linkage** — same `PAN` fingerprint, same name, same email, same tax residency.
* **Admin/Billing whoami** — `upstream/command.go:263-289` `Whoami GET /alpha/whoami` verifies `Bearer` → user id; `fetchCredits GET /alpha/billing/credits` + `fetchMonthlySpend GET /alpha/usage/summary` are per-key billing views keyed to the same account. Using many personal cards with same holder still joins.
* **KYC / TOS signals** — plan entitlements `RememberNotEntitled` for `Your Go plan doesn't include API access` (`route.go:661-664`, `command_plan.go`) and `upgrade_required` (`errors.go:201-221`, `command.go:30`). Multiple GOAT `$10/mo` accounts under one natural person to multiply `$70` caps is typically disallowed personal-use pooling.

**Requirements:**

* **R-PAY-1:** One natural person → one subscription of each type, billed honestly. Document this in team onboarding.
* **R-PAY-2:** Teams use **per-person accounts, per-person payment** (or a single **team/enterprise invoice** negotiated with Command Code). Separate `dataDir`/machine per person — not per-account tunnels on one host.
* **R-PAY-3:** Don't try to make payment unlinkable with technical tricks (prepaid cards, etc.) to stack caps — it's still cap evasion and violates ToS. PAYG credits and model switching are the intended capacity levers.
* **R-PAY-4:** Rotate keys only via legitimate provider dashboard; don't share keys across machines via insecure channels (keys are bearer auth — possession == identity). Store encrypted (`config.Save(password)`).

---

## 4. Network requirements (legitimate — not a cap bypass)

### 4.1 Baseline: single VPN for single account

* **R-NET-1 (baseline):** If you need to hide ISP IP, run **one** system-wide OpenVPN (or one per-machine tunnel) that carries *all* go-proxy egress. Verify: `curl --proxy http://127.0.0.1:<proxy> https://api.ipify.org` vs `curl https://api.ipify.org` from host differ only when you intend host also hidden. Health check via `Manager.Health` / `DockerManager.Health` (`manager.go:602-611`, `docker.go:595-617`) checks `tun0` liveness.
* **R-NET-2 (DNS):** Configure pushed DNS from the VPN profile; test `systemd-resolved` / `resolv.conf` points inside tunnel. Leak test: `dig api.commandcode.ai` must resolve via VPN DNS.
* **R-NET-3 (IPv6):** Disable IPv6 on host or ensure VPN carries v6. Otherwise `AAAA` can egress on real IP.
* **R-NET-4 (kill-switch, fail-closed):** **NEW REQUIREMENT.** `route.go:870-896` currently falls back to direct on proxy failure. For privacy mode, add a setting `vpn.required=true` that makes `doWithVPNForAccount` return `502` instead of direct on `!Connected`. Track as **REQ-NET-KS**. Until shipped, mitigate by stopping `goproxyd` when `vpnStatus.Connected==false`.
* **R-NET-5 (no per-account-cap trick):** `config.go:737-739` caps to 3 simultaneous NetNS tunnels, `docker.go:111-115` same for Docker. This is an operational limit, not a model for stacking free caps. **REQ:** Do not run >1 personal account to multiply caps even if tunnels are per-account. This limit exists to avoid Nord `AUTH_FAILED` storms (`docker.go:127-142`), not to enable capacity pooling. For legitimate multi-person host, use separate hosts/VMs.

### 4.2 Per-machine isolation (legit team)

* **R-NET-6:** Each person runs their own `goproxyd` with their own `--data-dir` / `config.json` / `--password` / VPN creds. No shared `~/.config/goproxy`. `NewPoller` + `Proxy` + `Store` are per-process; cross-contamination of `threadId`/`x-session-id` is then impossible.

---

## 5. Application-layer hygiene

### 5.1 Prompt & content sanitization

* **R-APP-1 (redact on disk):** Keep `CaptureBodies=false` (default). If you must capture for replay debugging, enable `RedactEnabled=true` with `RedactPatterns` RE2 regexes and non-empty `RedactReplacement` (default `[REDACTED]`) (`config.go:168-179`, `proxy.go:90-108`). Redaction only affects `request_bodies.log`, not upstream send. `Validate` compiles every pattern (`config.go:627-630`).
* **R-APP-2 (never paste secrets):** Prompts are logged upstream by providers (for abuse/billing/quality). Sanitize: strip repo paths, internal hostnames, customer data before sending. `convert.go` already neutralizes `config` but not your message text.
* **R-APP-3 (tool hygiene):** Minimize `tools[]` on privacy turns. Filter out proprietary schemas, location tools, etc. Every tool definition is a fingerprint + information leak.
* **R-APP-4 (images):** Treat images as identifiers (EXIF, faces). When `VisionBridge.enabled=false` images are stripped to a placeholder (safe). When enabled, they're sent to the cheapest vision model and cached (`vision/cache.go`). Disable bridge for anonymous turns.
* **R-APP-5 (no cross-account replay):** Don't replay a captured `BodyRecord` (`proxy/route.go:344-376` `ReplayRequest`) across billing identities. Replay inherits `UserID`/`ReplayID` and reuses `threadId`. Use replay only on the same account for debugging, with `RedactEnabled`.

### 5.2 Correlation vectors to be aware of (educational, not instructions)

This section exists so you understand **why** single-account hygiene matters — it does **not** tell you to randomize or decorrelate pooled accounts (out of scope).

* **x-session-id / threadId stability** — deterministic SHA256→UUIDv4 from `model+system+first user turn` (`convert.go:122-149`). Same conversation → same header+JSON id → providers that keep session logs can join same thread across keys/time.
* **Polling cadence** — uniform `60s`/`15s` heartbeats per account, plus `Trigger` bursts on failures. Simultaneous polls across accounts on one host are visibly correlated (`loop()` calls `pollAll()` synchronously). Per-machine separation removes this.
* **Failover timing** — two immediate writes with same body but different bearer keys, spaced by transport retries and header harvesting, form a characteristic doublet. Legit single-account with one key has none.
* **Model probe burst** — `ModelsForce` with `10` concurrent `POST /alpha/generate ping; max_tokens:1` is distinctive. Don't probe repeatedly to avoid detection; rely on cached `CommandCatalog` and `Models TTL 4h` (`command.go:33`).
* **Tool-schema fingerprint** — identical `tools[]` JSON across sessions is a higher-entropy identifier than IP.

*No further evasion steps are provided. If you need more capacity, see §0.*

---

## 6. Local OpSec

### 6.1 File permissions & encryption

* **R-OS-1:** Always run with a config password: `goproxyd --password-env GOPROXY_PASSWORD` or prompt; empty password = plaintext (`crypto.go:105-133`). `Marshal` uses Argon2id 1t/64MiB/4p + random 16B salt + random 12B nonce + AES-256-GCM (`crypto.go:64-98`). Verify `config.json` on disk contains `"kdf":"argon2id"` not plain `accounts`.
* **R-OS-2:** Directories `0o700`, files `0o600` already enforced (`config.go:780-781 Save`, `store.go:141-145 New`, `manager.go:322,427`, `docker.go:186`). Also ensure OS FDE is on (FileVault/LUKS) — `0o600` doesn't survive disk theft.
* **R-OS-3:** Limit admin token lifetime. Token is via `--admin-token` or stdin first line (`main.go:108-117`), used only on `127.0.0.1:4881`. Don't log it; don't pass via CLI args in shared shell history (use stdin/env).
* **R-OS-4:** Treat `vpn/*/auth.txt` as secrets (Nord creds). Same perms as above but still plaintext copies — rotate them if host compromised.

### 6.2 Retention & logging

* **R-OS-5:** Keep `CaptureBodies=false` in privacy mode. `ReplayMaxBodiesMB` default 64 MB is only relevant when capture is on (`store.go:27`, `config.go:167`, `main.go:171-174`).
* **R-OS-6:** `requests.log` cap is 5 MB with half-trim (`store.go:22,405-437`); `state.json` is `SaveState` on every mutation (`main.go:182-189, 229-234`). Both are truncated/rewritten atomically (`WriteFile .tmp→Rename`). Retention: 30 days pruned (`DefaultRetentionDays` + `pruneLocked`). For stronger privacy, reduce `DefaultRetentionDays` or add `Settings.LogRetentionDays` (proposed **REQ-OS-RET** — ship a UI knob to set 1–7 days in strict mode) and expose a `POST /api/actions/purge` to wipe `requests.log`+`state.json` history.
* **R-OS-7:** Webhook/error strings: `Redactor` scrubs stored error `Error.Raw` when `RedactEnabled` (`config/redact.go`). Enable to avoid exfiltrating tokens via `Error.Raw` (4096 cap `errors.go:16`) to `webhookURL` (`config.go:182-191, 600-644` URL validation blocks link-local/unspec hosts).

---

## 7. What go-proxy should NOT do (negative requirements)

To stay within ToS and be review-friendly, the proxy **must not**:

* **N-1 —** Randomize/rotate `x-session-id` / `threadId` / `StableThreadID` per retry or per account to make pooled accounts unlinkable. The stable thread id is a cache-correctness feature (`convert.go:117-121` comment). Per-account randomization to hide pooling is evasion — forbidden.
* **N-2 —** Fake `User-Agent`, H2 fingerprint, or TLS JA3 per request to hide correlated polling. The proxy's static Go TLS is fine for single-account use.
* **N-3 —** Stagger `pollAll` or poller jitter *per-account* for the purpose of hiding many personal accounts behind one host. Current uniform poll is correct for legitimate use; decorrelation tricks belong to evasion.
* **N-4 —** Offer a built-in "pool many personal keys to multiply $70 caps" mode. Routing `Router.Pick`/`Candidates` and `forwardWithRetry` are for **failover/reliability** of one logical entitlement, not for quota multiplication.
* **N-5 —** Provide UI copy that encourages TOS-violating pooling. UI must reinforce §0 capacity paths (wait, PAYG, switch models, separate billing, enterprise).

Any `vpn` feature must be marketed as **privacy (hide ISP IP)**, not as "make many accounts look like many people." Per-account tunnels remain useful for **real team hosts** where each account is a different legal person — but the default should stay **one system VPN for one account**.

---

## 8. Checklist — still work anonymously with ONE properly billed account

This is the legitimate "how to stay private and keep working" path:

- [ ] **Billing:** Use one billing identity you own. Top up with **PAYG credits** when you need burst (they roll over at real prices). Contact Command Code for team/enterprise if a team shares capacity — don't multiply personal plans.
- [ ] **Config encryption:** Create config with a strong password: `goproxyd --config ~/.config/goproxy/config.json` interactively or via `GOPROXY_PASSWORD` env. Confirm `config.json` has `"kdf":"argon2id"`. Keep `goproxy.lock` (single instance).
- [ ] **Listeners:** Leave `proxyBind=127.0.0.1` (default `config.go:35`). Don't set `0.0.0.0`/`::` unless LAN use is intentional. Admin stays loopback-only (`main.go:349-353`).
- [ ] **VPN baseline:** Bring up **one** host VPN that covers go-proxy egress. Verify egress IP inside tunnel ≠ ISP IP. Verify DNS via VPN. Disable IPv6 or tunnel it. If requirement **REQ-NET-KS** ships, set `vpn.required=true` for fail-closed.
- [ ] **No swarm on one host:** Don't create multiple personal accounts on the same `dataDir` to multiply caps. One account = one person = one machine (or one VM per person).
- [ ] **Logs:** Leave `CaptureBodies=false`, `RedactEnabled=true` for stored errors if you want hygiene, `ToolResultAging` off unless you need it. Don't paste secrets/customer PII into prompts. Minimize tool sets and images on sensitive turns.
- [ ] **Workflow hygiene:** Keep conversations self-contained — don't replay the same thread across billing identities. Use new thread for unrelated tasks. For vision, rely on placeholder stripping when bridge is off.
- [ ] **When limited:** Trust `MarkCooldown` + `EarliestReset` + `RateLimit harvest` + `Poller.Trigger` to pause routing. Switch to a cheaper/different model with higher GOAT allowance (see `command_goat.go`) or wait. Check `state.json` `cooldownUntil` and `quota.resetsAt` before retrying.
- [ ] **Local hygiene:** FDE, screen lock, `~/.config/goproxy` perms `0700`, rotate VPN creds if host exposed. Purge `requests.log` / `state.json` after sensitive work if you need to (manual `rm` or future `PURGE` API).
- [ ] **Updates:** Keep `x-command-code-version: 1.14.1` as required (`command.go:30-31`); don't downgrade.

Follow this and the upstream sees: one consistent bearer key, one consistent billing id, generic prompts, one stable but legitimate egress IP (or one VPN IP), correct timing. That's the privacy offered — IP from ISP hidden, local secrets encrypted, prompts minimized — without entering evasion.

---

## 9. Proposed code requirements to close residual gaps

| ID | Requirement | Files | Priority |
|---|---|---|---|
| REQ-NET-KS | `Settings.VPNRequired bool` — when true, `doWithVPNForAccount` fails closed (502) instead of falling back to direct on `!Connected`. | `config/config.go`, `proxy/route.go:870-896`, `vpn/*.go`, `admin/admin.go` | P1 |
| REQ-OS-RET | Configurable `LogRetentionDays` (1–30, default 30) + `POST /api/actions/purge` to wipe ring + state snapshot. | `config/config.go`, `store/store.go:29,302-403`, `admin/routes.go` | P1 |
| REQ-NET-DNS | Document & test VPN DNS propagation (pushed DNS vs host `resolv.conf`). Include leak-test command in `AGENTS.md` / web Help. | `vpn/manager.go`, `vpn/netns.go`, `vpn/docker.go` | P2 |
| REQ-APP-HINT | UI banner when `CaptureBodies=true` (replay debug mode leaks prompts) + confirm dialog to disable after debugging. | `app/lib/core/models.dart:450-506`, `admin/admin.go` | P2 |
| REQ-DOC | In-app `Help → Privacy` page summarizing §0 + §8 checklist, with links to `commandcode.ai/docs/plans/goat` and team-plan contact. | `app/lib/features/settings`, `core/internal/web` | P2 |
| REQ-OBS | Add per-request header allowlist audit log (which client headers were forwarded) gated by `RedactEnabled` and not persisted — for debugging without logging values. | `proxy/route.go:963-976` | P3 |

---

## 10. References

* `core/internal/proxy/proxy.go:263-286`, `proxy/route.go:963-993, 870-944, 613-801, 754-772, 963-993, 995-107?`
* `core/internal/upstream/client.go:69-107, 167-177`, `command.go:50-77, 138-261, 382-405, 453-505`, `command_goat.go:1-66`, `convert.go:27-253, 122-149`, `errors.go:18-30, 138-221`
* `core/internal/quota/poller.go:70-297`, `quota.go:11-22, 44-60`
* `core/internal/config/config.go:26-46, 121-184, 260-277, 709-739, 776-809`, `crypto.go:18-24, 63-98, 105-133`, `redact.go`
* `core/internal/store/store.go:22-42, 52-120, 129-182, 184-247, 276-437`
* `core/internal/vpn/manager.go:40-50, 185-654`, `docker.go:29-628`, `netns.go`, `helper.go`
* `core/cmd/goproxyd/main.go:72-117, 122-174, 182-244, 283-306, 345-353, 390-394, 420-439`
* `app/lib/core/models.dart:36-40, 67-76, 80-118, 135-143, 450-506`

*This doc is the requirement. Implement P1 before claiming privacy mode.*
