# Provider Groups & Model Pinning — Integration Requirements for GoProxy

> **Status:** historical requirements (2026). Parts are implemented; the code is the reference. Verify against the code before relying on this document.

> Feature: group accounts into **provider groups**, restrict a group to a
> **model allow-list**, assign **per-model priorities** (which group/model is
> tried first), redirect models not handled by one group to **other groups**,
> configure it all in **Routing**, and see groups in the **Dashboard**.
>
> Requirements + design derived from a deep investigation of the current
> routing system:
>
> - `core/internal/router/router.go` — `RoutingRule{Model, Chain}`, the
>   candidate chain resolution (exact pin → wildcard `*` → global order),
>   `Pick`/`Candidates`, immutable snapshot, eligibility/threshold/cooldown.
> - `core/internal/config/config.go` — `RoutingRule` (:121), `Settings` (:127).
> - `core/internal/accounts/accounts.go` — `Registry` (order, CRUD, provider).
> - `core/internal/admin/admin.go` — `GET/PUT /api/routing`, `/api/state`
>   routing block (:277).
> - `app/lib/features/routing/routing_tab.dart` — model → ordered account chain
>   table UI.
> - `app/lib/features/dashboard/dashboard_tab.dart` — per-account quota cards,
>   preferred/pinned badges.
> - `app/lib/core/models.dart` — `RouteRule` (:267), `RoutingState` (:285).
>
> Status: **requirements only — deferred/backlog (not implemented in current milestone; spec retained for future phases A-G). No code change in this commit.**
>
> **Policy decision (2026-08-19):** intra-group account selection uses the
> **reset-soonest** rule — among eligible accounts, prefer the one whose
> monthly window resets soonest, so expiring subscription quota is burned
> first (the goal is to finish quotas before each reset). See §5.2 + R10.

---

## 1. Problem statement

Today routing is flat:

- `RoutingRule{ Model, Chain }` pins a model (or `*`) to an **ordered list of
  individual accounts** (router.go:121-124).
- `Candidates(model)` resolves: exact pin chain → `*` chain → global account
  order, with a manual "preferred account" lifted to the front (router.go:138-178).
- There is **no grouping concept** — an account belongs only to the global
  order; you cannot say "these 3 accounts are my *primary* pool for
  deepseek-v4-flash and everything else falls back to these other 2".

The user wants:

1. **Provider groups** — cluster accounts into named groups (e.g. "GOAT pool",
   "Backup opencode", "Free tier").
2. **Group model allow-lists** — a group may only serve the models it's
   allowed to (e.g. the "GOAT pool" group only processes
   `deepseek-v4-flash` + `gpt-5.6-luna`).
3. **Per-group model priorities** — each group can declare an **ordered
   priority of models** it prefers to process (first choice model, fallback
   model, ...).
4. **Cross-group redirection** — a model a group doesn't handle is redirected
   to another group that does (not a hard 403 — unless all groups refuse).
5. **Configure in Routing** — the Routing tab manages groups, their members,
   their allow-lists, and their model priorities.
6. **See groups in Dashboard** — quota cards aggregate per group, with group
   state (which group is active, which model it's serving).
7. **Reset-soonest account ordering inside a group** — the goal is to
   **finish quotas before they reset**: among the group's eligible accounts,
   prefer the one whose **monthly window resets soonest** (highest priority =
   least time to reset), so expiring subscription quota is burned first and
   nothing is left unused when the window rolls over.

---

## 2. Goals / non-goals

### Goals

1. Group accounts into named, ordered provider pools.
2. Restrict a group to an allow-list of models; a group never serves a model
   outside its allow-list.
3. Per-group **model priority order** (which model within the group is
   preferred), plus per-group **account order** (which account within the
   group is tried first — inherits today's ordered-chain behavior).
4. **Group-level routing chain**: when a model is requested, try group A
   (if allowed + eligible), else group B, etc. — a group-order list per model
   (or wildcard).
5. **Reset-soonest account ordering** (the primary intra-group selection
   policy): among eligible accounts in a group, prefer the one whose **monthly
   window resets soonest** — burn expiring quota first so subscription usage is
   finished before each reset. The goal is to **maximize quota utilization
   before windows roll over**, not to spread load evenly.
6. **Simulate routing** (dry-run): pick a model → preview which group/account
   would win *right now* and why (allow-list gate, eligibility, cooldown,
   threshold, reset-soonest ordering) without sending traffic.
7. **Group-level quota aggregation**: the Dashboard shows per-group **summed
   spend** (total USD across member accounts) plus the **max percent** across
   members (eligibility view) — so shared-plan windows (e.g. GOAT's
   $14/$35/$70 global caps shared by several accounts) are visible at a
   glance.
8. **Per-group pause** — suspend a single group without the global kill-switch.
9. **Per-user group access** — a user's allowed/denied *groups* (in addition to
   the existing per-user model allow-list), so e.g. user "10400" only routes
   through the GOAT pool.
10. **Per-group notifications** — "group near-limit" alerts (one per group, not
    one per member account).
11. Full backward compatibility: existing configs with `routing.rules`
    (account-level chains) keep working unchanged; groups are additive.
12. Groups visible in Dashboard (aggregate quota per group, active group, which
    model each group serves).
13. Admin API + desktop app surfaces for full CRUD of groups and priorities.

### Non-goals (v1)

- Automatic group creation / AI-based grouping.
- Per-group billing/rate limits (a per-*user* budget already exists; group
  budgets are out of scope).
- Multi-level group nesting (groups of groups).
- Per-group authentication (auth stays at user/account level).
- Load-balancing modes (round-robin / least-used) — the reset-soonest policy
  is the selection rule; other modes are out of scope.

---

## 3. Current system — what exists and what it means for this feature

### 3.1 Router (router.go)

- **`RoutingRule{ Model, Chain }`** (config.go:121-124): `Model` = exact id or
  `*`; `Chain` = ordered account ids tried in sequence.
- **`Candidates(model)`** (router.go:138): exact-pin chain → wildcard chain →
  global `order`; the `preferred` account is lifted to the front only for
  un-pinned models (`exactOrWildcardMatch`, :164, :180).
- **`Pick(model)`** (router.go:192): walks the candidates, returns the first
  `eligible` (enabled, healthy, under threshold, not in cooldown); falls back
  to `softEligible` best-effort; else a synthesized 429.
- **Immutable snapshot** (`atomic.Pointer[snapshot]`) rebuilt on registry/config
  mutation — `Pick` never locks.

**Design implication:** groups slot in naturally *above* the account chain.
A group = (name, member account ids in order, allowed models, model priority
order). The existing account-level `Chain` semantics become "the account order
within a group".

### 3.2 Config (config.go)

- `Config.Routing []RoutingRule` — the existing flat rules.
- `Config.Accounts []config.Account` — flat, no group field.

**Design implication:** add `Config.Groups []ProviderGroup` (additive), and
keep `Config.Routing` for backward compat (migrated/derived from groups when
groups exist).

### 3.3 Admin API (admin.go)

- `GET /api/routing` → `{rules, order, preferred, paused, threshold}`
  (admin.go:654-663).
- `PUT /api/routing` accepts `{rules, preferred}` (admin.go:665-695).
- `GET /api/state` routing block (admin.go:277-284).

**Design implication:** extend both `/api/routing` payloads with a `groups`
array (or a separate `/api/groups` endpoint — see §7).

### 3.4 App — Routing tab (routing_tab.dart)

- Table of model → ordered account chain rows, with a `*` default row.
- Editing uses an ordered multi-select of accounts (ReorderedListView +
  checkboxes).

**Design implication:** the Routing tab becomes two views: **Groups** (create/
rename/delete group, assign members with an ordered list, set model
allow-list, set model priority) and **Rules** (per-model group chain, keeping
the existing account-chain editing for advanced use).

### 3.5 App — Dashboard tab (dashboard_tab.dart)

- Per-account quota cards (`_AccountCard`, :131) with preferred/pinned badges.

**Design implication:** add a **group section** — one card per group with
aggregate quota (sum/representative of members) and the group's active model
label, expandable to member accounts.

---

## 4. Data model

### 4.1 New config types (config.go)

```go
// ProviderGroup clusters accounts into a named pool with a model
// allow-list and per-model priorities. Additive: absent groups = today's
// flat routing.
type ProviderGroup struct {
    ID   string `json:"id"`   // e.g. "grp-goat"
    Name string `json:"name"` // display name, e.g. "GOAT pool"
    // Accounts is the ordered member account ids (trial order = account
    // priority within the group, used as the stable tie-break).
    Accounts []string `json:"accounts"`
    // Models is the allow-list: the ONLY models this group may serve.
    // Empty = all models allowed (unrestricted group).
    Models []string `json:"models,omitempty"`
    // ModelPriority is an ordered preference of models within the group:
    // first = most preferred. When empty, group preference follows the
    // allow-list order (or any allowed model). Display + validation only;
    // the authoritative selection is reset-soonest (see 5.2).
    ModelPriority []string `json:"modelPriority,omitempty"`
    // UseResetSoonest selects the intra-group account policy:
    //   true  (default) — prefer the eligible account whose MONTHLY window
    //          resets soonest, so expiring quota is burned first.
    //   false — static g.Accounts order (today's chain semantics).
    UseResetSoonest *bool `json:"useResetSoonest,omitempty"` // nil = true
    Enabled bool `json:"enabled"`
    // Paused suspends this group only (per-group kill-switch). The global
    // routing pause still suspends everything.
    Paused bool `json:"paused,omitempty"`
}

// GroupRule pins a model (or "*") to an ordered chain of GROUP ids,
// mirroring RoutingRule but at the group level.
type GroupRule struct {
    Model string   `json:"model"`
    Chain []string `json:"chain"` // group ids, tried in order
}
```

Config gains:

```go
type Config struct {
    ...
    Groups []ProviderGroup `json:"groups,omitempty"`
    // GroupRules []GroupRule `json:"groupRules,omitempty"` — if we keep
    // per-model group chains (see §7 decision).
}
```

**Normalize/Validate** (config.go:458+): group ids unique; member account ids
exist; allow-list/model-priority entries non-empty; no duplicate names;
group rule chains reference existing groups.

### 4.2 Derived routing snapshot (router.go)

The snapshot gains a group layer:

```go
type group struct {
    enabled         bool
    paused          bool            // per-group kill-switch
    accounts        []string        // ordered member account ids
    allowed         map[string]bool // allow-list (normalized model names)
    priority        []string        // model priority order (normalized)
    useResetSoonest bool            // intra-group policy (default true)
    threshold       float64         // inherited global or per-group (see §7)
}

type snapshot struct {
    threshold float64
    order     []string
    rules     []config.RoutingRule      // account-level (backward compat)
    groups    map[string]group          // NEW
    groupRules []config.GroupRule       // NEW: per-model group chains
    ...
}
```

---

## 5. Routing resolution — the algorithm

### 5.1 `Candidates(model)` with groups (backward compatible)

```
resolveGroups(model):
  if groupRules exist and any matches model (or "*"):
     return that group chain
  return global group order (groups in config order)

Candidates(model):
  if groups configured:
     for each groupId in resolveGroups(model):
        g = groups[groupId]
        if !g.enabled: skip
        if !g.allowed(model): skip            # allow-list gate
        append g.accounts (filtered to existing, deduped)
     # NEW: if NO group allowed the model → redirect
     if result empty:
        for each groupId in global group order (any):
           if g.allowed(model): append g.accounts
  else:
     # today's behavior, unchanged
     exact pin → wildcard → global order
```

Key rules:

- **Allow-list gate first.** A group that doesn't allow the model is skipped
  entirely — it never gets a chance to serve it, and (important) the group's
  accounts aren't considered for that model.
- **Redirection = fall through to other groups.** "Redirect to another
  provider" is implemented as: a model not in group A's allow-list is simply
  not served by A; resolution continues to group B/C. This reuses the existing
  "chain + eligibility" machinery — no special error path. Only when **no
  group at all** allows the model do we synthesize the current 429/403.
- **Group account order.** Within a group, the account selected is the
  **reset-soonest eligible account** (see 5.2), falling back to the static
  `g.accounts` order when the reset-soonest toggle is off.
- **Backward compat.** With `Groups` empty, resolution is byte-for-byte
  today's code path (static order, no reset-soonest sort).

### 5.2 `Pick(model)` — reset-soonest account ordering (the intra-group policy)

**The primary intra-group selection rule is the reset-soonest policy, not
static account order.** The goal: **finish quotas before they reset** — an
account whose monthly window resets sooner is higher priority, so expiring
subscription quota is burned first and nothing is left unused at rollover.

```
pickAccountInGroup(g, model):
  # 1. Collect eligible accounts in the group (allow-list already gated).
  #    Eligible = enabled, healthy, not invalid, not in cooldown, not
  #    hard-limited (same definition as router.eligible, router.go:226).
  eligible := [a for a in g.accounts if eligible(a)]
  if eligible empty:
     return best-effort account (softEligible), else none

  # 2. Reset-soonest ordering:
  #    sort eligible by their MONTHLY window resetsAt ascending
  #    (earliest reset = highest priority = tried first).
  #    Tie-breaks, in order:
  #      a) earlier WEEKLY resetsAt
  #      b) higher monthly Percent (burn the most-consumed window first)
  #      c) the static g.accounts order (stable tie-break)
  #    An account with a zero/unknown resetsAt sorts LAST within the
  #    eligible set (we cannot burn what we cannot see expiring).
  return first(eligible sorted by reset-soonest)
```

**Why monthly-first:** the user's subscriptions reset on a monthly cadence
(GOAT $70/month window). Burning the account closest to its monthly reset
maximizes utilization of the expiring window. Weekly/rolling windows are
tie-breaks only — the monthly window is the subscription cycle that matters.

**Why this replaces static account order as the *default*:** static
`g.accounts` order remains the configuration's declared preference, but the
reset-soonest policy is the smarter default (it "wastes" nothing). A
per-group toggle `useResetSoonset` (default **on**) switches back to pure
static order when off.

**Interaction with the model priority:** `ModelPriority` remains a stored,
validated, display-level preference (which models the group is optimized
for) and drives the group's "preferred model" label — it does NOT reorder
accounts. The authoritative selection is: **group chain → (reset-soonest
eligible accounts) → eligibility**. Cross-group model preference is the
per-model `GroupRule` chain.

### 5.3 Allow-list + user allow-list interaction

The per-user model allow-list (`users.Registry.ModelAllowed`, route.go:136)
stays as-is and composes: a request must pass BOTH the user's allow-list AND
the group's allow-list (the group gate is a routing-layer gate; the user gate
is an auth-layer gate).

**Per-user group access (new):** the user record gains `AllowedGroups` /
`DeniedGroups` (normalized group-id lists). A request attributed to a user is
further restricted to the user's allowed groups:

- user with `AllowedGroups` set → only those groups may serve (groups not in
  the list are skipped at the group-chain level, before the allow-list gate);
- `DeniedGroups` wins over `AllowedGroups` (same precedence as the model
  lists);
- empty both = all groups allowed (today's behavior).

This composes with the model lists: a user must pass BOTH the group gate AND
the model gate AND the per-user model gate. It gives the "redirect" story a
per-user dimension (e.g. user 10400 only routes through the GOAT pool).

---

## 6. Requirements checklist (acceptance criteria)

### R1 — Group CRUD (config + admin)
- [ ] **R1.1** `ProviderGroup` with `{ID, Name, Accounts[], Models[],
      ModelPriority[], Enabled}` persists in `config.json` (`groups` array).
- [ ] **R1.2** Admin API: `GET /api/groups` (list), `POST /api/groups`
      (create), `PUT /api/groups/{id}` (update), `DELETE /api/groups/{id}`
      (delete). Delete removes the group from all group rules and config;
      orphaned member accounts stay as accounts.
- [ ] **R1.3** Validation: unique ids/names; member account ids must exist;
      allow-list entries non-empty; priority entries must be in the allow-list
      when an allow-list is set.
- [ ] **R1.4** Changes persist (config save) and rebuild the router snapshot
      immediately (live, no restart).

### R2 — Group model allow-lists
- [ ] **R2.1** A group with `Models` set only serves models whose normalized
      name is in the allow-list (uses the existing `normalizeModelName` /
      provider-scoped matching — a bare `deepseek-v4-flash` covers
      `commandcode/deepseek/deepseek-v4-flash`).
- [ ] **R2.2** A request for a model outside the group's allow-list never
      selects that group's accounts.
- [ ] **R2.3** Empty `Models` = unrestricted group (serves any model).
- [ ] **R2.4** Allow-list changes apply immediately via snapshot rebuild.

### R3 — Model priority per group
- [ ] **R3.1** `ModelPriority` is an ordered list stored per group and shown in
      the Routing UI (reorderable).
- [ ] **R3.2** Priority entries are validated to be within the allow-list when
      one is set.
- [ ] **R3.3** Priority drives the group's "preferred model" display in
      Dashboard and the Routing editor (v1: informational + display; the
      authoritative routing decision is the group chain → account chain).
- [ ] **R3.4** (Optional, see §7 Q3) `ModelPriority` may reorder account
      selection within the group for a given model.

### R4 — Cross-group redirection (per-model group chains)
- [ ] **R4.1** `GroupRule{ Model, Chain []groupID }` pins a model (or `*`) to
      an ordered chain of groups.
- [ ] **R4.2** Resolution: for a model, walk the group chain; a group that is
      disabled or whose allow-list excludes the model is skipped; the first
      group with an eligible account wins.
- [ ] **R4.3** No group in the chain allows the model → fall through to the
      remaining groups in global order that DO allow it (redirection).
- [ ] **R4.4** No group at all allows the model → the existing synthesized
      429 `GoUsageLimitError` ("no group permits this model") is returned.
- [ ] **R4.5** Without explicit group rules, the global group order (config
      order) is the chain.

### R5 — Backward compatibility
- [ ] **R5.1** A config with no `groups` behaves exactly as today
      (byte-for-byte identical `Candidates`/`Pick`).
- [ ] **R5.2** Existing `routing.rules` (account chains) still work when
      groups are absent.
- [ ] **R5.3** Existing `preferred` account override still works; with groups,
      "preferred" can also name a group (preferred group lifted first).
- [ ] **R5.4** Export/import config (`/api/export/config`, `/api/import/config`)
      round-trips the `groups` array.

### R6 — Dashboard group visibility
- [ ] **R6.1** Dashboard shows one **group card** per group: name, member
      count, **max percent** (eligibility) + **summed spend** (per-window USD
      across members — surfaces shared-plan windows like GOAT's $70/month),
      enabled/disabled/paused, active model label.
- [ ] **R6.2** Group card expands to its member account cards (existing
      per-account quota bars).
- [ ] **R6.3** A badge shows which group is currently serving (from the last
      request's account → group mapping) and the model it's serving.
- [ ] **R6.4** Routing paused state applies at the group level too
      (kill-switch pauses all groups); per-group pause shows on the card.

### R7 — Routing UI
- [ ] **R7.1** Routing tab gains a **Groups** section: create/rename/delete
      group; reorder member accounts; set allow-list (multi-select of models);
      set model priority (reorderable).
- [ ] **R7.2** Routing tab keeps the **Rules** section, now with an option to
      pin a model to a **group chain** (select groups in order) and/or the
      existing account chain.
- [ ] **R7.3** Validation errors surface in the dialog (duplicate name, model
      not in allow-list, missing accounts).
- [ ] **R7.4** The `*` default rule works for groups (default group chain).

### R8 — Observability
- [ ] **R8.1** `RequestRecord` gains `GroupID` (the group that served the
      request) — appears in requests.log + SSE `request.done`.
- [ ] **R8.2** `/api/state` exposes groups (id, name, members, allow-list,
      priority, enabled, per-group quota snapshot, active model).
- [ ] **R8.3** Statistics can aggregate per group (per-day per-group usage).
- [ ] **R8.4** SSE events: `group.changed` on group CRUD/config change
      (alongside the existing `route.changed`).

### R9 — Tests
- [ ] **R9.1** Unit: allow-list gate (bare vs provider-scoped names),
      group chain resolution, redirection fall-through, global-order fallback,
      no-group-allows → 429.
- [ ] **R9.2** Unit: backward-compat (no groups → identical Candidates).
- [ ] **R9.3** Unit: priority ordering + validation.
- [ ] **R9.4** Integration (httptest, proxy_test.go style): model pinned to
      group A → served by A's account; group A's allow-list excludes model →
      served by group B; no group allows → 429; config round-trip.
- [ ] **R9.5** Widget tests: groups editor, dashboard group cards, badges.

### R10 — Reset-soonest intra-group ordering
- [ ] **R10.1** With `useResetSoonest` on (default), the account picked within
      a group is the eligible account whose **monthly `resetsAt` is earliest**.
- [ ] **R10.2** Tie-breaks, in order: earlier weekly `resetsAt` → higher
      monthly `Percent` → static `g.accounts` order.
- [ ] **R10.3** An eligible account with a zero/unknown monthly `resetsAt`
      sorts **last** within the eligible set (we cannot burn what we cannot
      see expiring); if ALL eligible accounts have unknown resets, fall back
      to static order.
- [ ] **R10.4** Eligibility is evaluated before sorting (hard-limited,
      cooldown, invalid, disabled accounts never win even if their reset is
      soonest).
- [ ] **R10.5** `useResetSoonest=false` → pure static `g.accounts` order
      (today's semantics).
- [ ] **R10.6** Unit tests: ordering by monthly reset, tie-breaks, unknown-reset
      sort-last, ineligible-never-wins, toggle off → static order.
- [ ] **R10.7** The Dashboard/active-model display shows *why* an account won
      ("resets in 2h" badge) so the policy is visible, not magic.

### R11 — Simulate routing (dry-run)
- [ ] **R11.1** Admin API `POST /api/routing/simulate` with `{model, userId?}`
      returns: resolved group chain, allow-list verdict per group, the picked
      account + reason (eligible / reset-soonest order / best-effort /
      cooldown / hard-limited / threshold / no-group-allows), and the
      synthesized-429 case.
- [ ] **R11.2** The Routing tab has a "Simulate" affordance (per rule row and
      in the Groups view): pick a model → show the chain that would win NOW.
- [ ] **R11.3** Simulation is read-only — never sends traffic, never mutates
      state, never touches quota polling.
- [ ] **R11.4** Simulate respects the per-user group/model gates when a userId
      is supplied.

### R12 — Per-group pause
- [ ] **R12.1** `Paused bool` on a group; a paused group is skipped in every
      resolution (equivalent to disabled for routing, but keeps config intact).
- [ ] **R12.2** The Dashboard group card has a pause/resume action; the global
      kill-switch still pauses everything (groups + accounts).
- [ ] **R12.3** Pausing the last enabled group for a model → synthesized 429
      with a clear message ("all groups for this model are paused").

### R13 — Per-user group access
- [ ] **R13.1** `users.User` gains `AllowedGroups []string` / `DeniedGroups
      []string` (normalized group ids; empty = all).
- [ ] **R13.2** The group-chain resolution skips groups the user may not use
      (denied wins over allowed; before the model allow-list gate).
- [ ] **R13.3** Admin UI: user editor shows allowed/denied group multi-selects.
- [ ] **R13.4** Export/import round-trips the new user fields.
- [ ] **R13.5** Unit tests: user-group gate composes with the model gate and
      the per-user model allow-list.

### R14 — Per-group notifications + summed spend
- [ ] **R14.1** Notification event `group.near-limit` when any group's max
      percent crosses the switch threshold (one notification per group, not
      per member); `group.all-limited` when every group for a model is
      hard-limited.
- [ ] **R14.2** Webhook + desktop notification surfaces include the group id
      and name; existing per-account events remain unchanged.
- [ ] **R14.3** `GET /api/state` group block exposes **summed spend** across
      member accounts (per-window USD) plus **max percent**; the Dashboard
      group card shows both.
- [ ] **R14.4** Statistics aggregate per group (per-day summed tokens/cost).

---

## 7. Open questions (for the implementer/owner)

1. **API shape: extend `/api/routing` vs separate `/api/groups`?**
   Recommendation: **separate `/api/groups` CRUD** + extend `/api/routing`
   with `groupRules` + `groupOrder`. Keeps the existing routing payload
   stable and groups cleanly CRUD-able.
2. **Aggregate quota for a group card** — max percent across members (shows
   the "most loaded" account, matching the switch-threshold semantics) vs
   weighted sum (represents total spend). Recommendation: **max percent**
   for the threshold/eligibility view + a separate per-window spend sum.
   **Resolved:** both (R6.1, R14.3) — max percent + summed spend.
3. **Does `ModelPriority` affect account selection or is it display-only?**
   **Resolved:** display + preference signal only (drives the group's
   "preferred model" label). The authoritative intra-group selection is the
   **reset-soonest policy** (R10), with static `g.accounts` order as the
   tie-break and the `useResetSoonest=false` fallback. Cross-group model
   preference is the per-model `GroupRule` chain.
4. **Per-group switch threshold?** Global `switchThreshold` applies today.
   Should a group carry its own threshold (e.g. group A switches at 90%, group
   B at 98%)? Recommendation: v1 inherits the global; per-group thresholds are
   a later enhancement.
5. **Group priority list name**: `ModelPriority` (models a group prefers) vs
   `AllowedModels` (what it may serve) — both are wanted; confirm the UI
   labels ("Models this group may serve" vs "Preferred order").
6. **Nested groups / group-of-groups** — out of scope v1 (confirmed non-goal).
7. **Migration**: when groups are introduced, do we auto-create a default
   group ("Default") containing all accounts, or leave groups empty until the
   user creates them? Recommendation: leave empty (additive); the Dashboard
   shows an "ungrouped" section for accounts not in any group.
8. **Reset-soonest when resets are unknown/absent** — accounts whose monthly
   `resetsAt` is zero sort last (R10.3). Confirm the fallback: if ALL
   eligible accounts have unknown resets, use static order (recommended).
9. **Reset-soonest + shared-plan accounts** — if two accounts share the same
   GOAT plan window, their `resetsAt` will be identical; the tie-breaks
   (weekly reset → monthly percent → static order) decide. Confirm the
   tie-break order is sensible for shared windows.
10. **Per-group pause vs disable semantics** — a paused group keeps its config
    intact but is skipped for routing (R12.1). Confirm the UI distinguishes
    "paused" (temporary, keeps settings) from "disabled" (also keeps config)
    clearly enough.

---

## 8. File-by-file change plan

| File | Change |
|---|---|
| `core/internal/config/config.go` | `ProviderGroup` (incl. `UseResetSoonest`, `Paused`), `GroupRule` types; `Config.Groups`; `Normalize`/`Validate`; user `AllowedGroups`/`DeniedGroups` |
| `core/internal/config/config_test.go` | round-trip + validation tests |
| `core/internal/router/router.go` | snapshot group layer; `Candidates`/`Pick` group resolution + redirection + **reset-soonest ordering**; `Snapshot` exposes groups + simulate helper |
| `core/internal/router/router_test.go` | allow-list gate, redirection, backward-compat, **reset-soonest ordering tests** |
| `core/internal/accounts/accounts.go` | (no change needed — groups reference account ids) |
| `core/internal/users/users.go` | `AllowedGroups`/`DeniedGroups` on the user record + `GroupAllowed` check |
| `core/internal/admin/admin.go` | `/api/groups` CRUD; `/api/routing` groupRules+order; **`/api/routing/simulate`**; `/api/state` group block (max percent + summed spend + active model); `group.changed` + `group.near-limit` events |
| `core/internal/admin/admin_test.go` | group CRUD + routing integration + simulate |
| `core/internal/store/store.go` | `RequestRecord.GroupID` |
| `core/internal/proxy/route.go` | thread group id into `RequestRecord` (from the pick); per-user group gate |
| `core/internal/notify/notify.go` | `group.near-limit` / `group.all-limited` notifications |
| `app/lib/core/models.dart` | `ProviderGroup`, `GroupRule`, `GroupView` (quota + summed spend + active model), `RoutingState.groups`, user group fields |
| `app/lib/core/providers.dart` | group CRUD + simulate methods on the notifier |
| `app/lib/features/routing/routing_tab.dart` | Groups section (CRUD + allow-list + priority + reset-soonest toggle + pause) + Rules section (group chains) + **Simulate** |
| `app/lib/features/dashboard/dashboard_tab.dart` | group cards (max percent + summed spend + active-model badge + pause) + ungrouped section |
| `app/lib/features/accounts/accounts_tab.dart` | user editor: allowed/denied groups |
| `app/lib/core/api_client.dart` | group + simulate endpoints |
| `app/test/*` | widget tests |

---

## 9. Sequencing

1. **Phase A (config + data model)**: `ProviderGroup`/`GroupRule`, config
   validate/normalize, backward-compat tests. (R1.1, R5.1-5.2.)
2. **Phase B (router)**: snapshot group layer, allow-list gate, group-chain
   resolution, redirection, 429 fallback. (R2, R4, R5.3.)
3. **Phase B2 (reset-soonest)**: the intra-group ordering policy — sort
   eligible accounts by monthly `resetsAt`, tie-breaks, unknown-reset
   sort-last, `useResetSoonest` toggle. (R10.)
4. **Phase C (admin API)**: `/api/groups` CRUD, routing payload extension,
   `/api/state` group block (max percent + summed spend), `group.changed`.
   (R1.2-1.4, R8.2, R8.4, R14.3.)
5. **Phase D (observability)**: `RequestRecord.GroupID`, stats per group.
   (R8.1, R8.3, R14.4.)
6. **Phase E (app — Routing UI)**: groups editor + rules with group chains +
   Simulate + reset-soonest toggle + per-group pause. (R7, R11, R12.)
7. **Phase F (app — Dashboard)**: group cards (max percent + summed spend +
   active-model badge + pause), ungrouped section. (R6.)
8. **Phase F2 (users + notifications)**: per-user allowed/denied groups
   (R13); `group.near-limit` / `group.all-limited` notifications (R14.1-2).
9. **Phase G (hardening)**: full integration + widget tests (R9), docs.

Phases A-C are the core value (routing correctness); B2 is the user's key
policy; D-F2 are the surfaces.
