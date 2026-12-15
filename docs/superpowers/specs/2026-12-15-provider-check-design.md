# Provider check and correct cost — design

Status: approved in conversation 2026-12-15 ("yes start").

## Why

The user wants to know when a plan's budget (5-hour / 7-day windows) is used
faster than it should be, and whether the provider or GoProxy is counting
wrong. Today GoProxy's own cost numbers are wrong, so neither question can be
answered.

## Findings

- Cost estimate (`proxy/cost.go:estimateCost`) prices by model id only.
  `deepseek-v4.1-flash` has no price row, so it falls back to $0.50/1M on
  input+output with cached tokens at full price: Open-Design traffic shows
  $364.79 where DeepSeek list prices give ~$13.74 (OpenCode Go: $316 vs ~$5).
  No per-provider prices, no Open-Design multipliers.
- Open-Design public docs (open-design.ai/pricing, /model-credits): credits =
  USD of model usage × per-model multiplier (V4.1 Flash 1214 0.5×, V4 Flash
  1×, V4 Pro 1×, V4.1 Flash Eco 0.27×); Go plan $18 / 5 h, $55 / 7 d. No
  public price or usage API.
- Their console (public JS) uses an undocumented control-plane API, reachable
  with the control token: `GET /api/v1/workspaces/{id}/billing/usage`
  (`from`, `to`, `apiKeyId`, `limit`, `cursor`, `sortBy`, `sortDir`) returning
  per-request `model_usage` records (`createdAt`, `consumedAt`, `model`,
  `inputTokens`, `outputTokens`, `cacheReadTokens`, `cacheWriteTokens`,
  `listChargedUsd`, `chargeCredits`, `billingMultiplier`, `discountPercent`,
  `usageType`, `apiKeyName`), plus `billing/usage/summary`,
  `billing/coding-plan-usage`, `billing/ledger`, `wallet/balance`.
  Undocumented: may change without notice.
- OpenCode Go exposes only a percent per window (`/v1/usage`), no records.

## Approaches

- A. Window totals only (provider used vs GoProxy sum). Cheap, cannot say
  which requests differ.
- **B. Per-request matching where the provider has records (Open-Design),
  window totals elsewhere (OpenCode Go). — chosen.**
- C. Replace GoProxy accounting with provider data entirely. Loses the
  independent second opinion the user asked for.

## Design

1. Spike (throwaway): an admin probe that fetches the last hour of Open-Design
   usage records + summary + coding-plan-usage with the account's control key,
   next to GoProxy's records for that account; shown in a dialog and saved to
   the data dir so the shapes (token semantics, time fields, units) can be
   checked before building on them.
2. Correct prices: per-provider price rows, missing models, cache-read prices,
   Open-Design multipliers.
3. Provider check view per account and window (5 h, 7 d): provider figure vs
   GoProxy's calculation for the same window; Open-Design requests matched
   one-to-one by time, model and tokens into matched (with price difference),
   charged-but-not-sent-by-GoProxy, sent-but-not-charged; a one-line verdict.
   OpenCode Go: window totals only.
4. Statistics' Est. cost uses the provider's charge for matched requests, the
   corrected estimate otherwise.

Open question (asked, unanswered): whether the Open-Design key is used outside
GoProxy — the view shows "charged but not sent by GoProxy" either way.
