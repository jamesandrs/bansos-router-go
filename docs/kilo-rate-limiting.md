# Kilo Gateway rate limiting — analysis

From [Kilo-Org/kilocode](https://github.com/Kilo-Org/kilocode) docs (`packages/kilo-docs/pages/gateway/`)
and observed behavior of `https://api.kilo.ai/api/openrouter/chat/completions`
(2026-12-18/19). Unlike Zen there is no client-shape/fingerprint gate:
any OpenAI-compatible client works. Limiting is identity + quota.

## Identity layers

1. **Anonymous** — no key (bansos-go sends `Authorization: Bearer anonymous`).
   Free models only (`:free` suffix / free-tagged catalog entries).
   **100 requests/hour per IP.** Shared egress (VPN/cloud) shares quota.
2. **Signed-in** — Bearer API key (`kilo_pat_…`, `kilo_bot_…`, legacy
   JWT), OAuth token (`kilo-gateway:inference` scope), or org token
   (`X-KiloCode-OrganizationId`, 15-min expiry, org allow-lists and
   per-user daily spend caps, reset midnight UTC).
   Free models rate-limited **per account** (bot keys count against
   the org bot bucket); paid models need credits or BYOK.
3. **BYOK** — own provider key configured in Kilo; billed by provider,
   no Kilo markup, upstream provider limits apply instead.

## Quota / error behavior

- Over limit → HTTP 429:
  `{"error":{"message":"Rate limit exceeded for free models. Please try again later.","code":429}}`
  Honor `Retry-After` / `retry-after-ms` and `x-should-retry: false`
  when present (OAuth doc states this retry contract explicitly).
- Paid model without auth/credits → 401 `PAID_MODEL_AUTH_REQUIRED`.
- Rotating free promos disappear from catalog: request then returns
  404 `unavailable_model` (observed `~z-ai/glm-latest:free`,
  2026-12-18) — transient, not a limit; re-check live catalog.
- Default-route requests forward to OpenRouter on a Kilo platform
  credential, so a shared upstream free-pool cap can 429 even under
  your own hourly quota (inferred from burst behavior, not documented).
- `kilo-auto/free` resolves per-session from curated free pool;
  availability shifts server-side.

## What bansos-go does

- Anonymous by default; `KILO_API_KEY` / `kiloApiKey` config for
  signed-in quota, `kiloModels` for explicit extras (paid extras are
  explicit-request only, never failover/default).
- Free-model pacing: serialize + space starts (default 3000 ms,
  `KILO_FREE_PACE_MS`) to stay under burst caps.
- 429 cooldown honors Retry-After; 404 `unavailable_model` parks the
  model 5 min and fails over; retry/fallback per retry settings.
- No IP/identity rotation to evade the hourly cap. If limited: wait,
  sign in for per-account quota, add credits/BYOK, or fail over to
  another provider in the combo.
