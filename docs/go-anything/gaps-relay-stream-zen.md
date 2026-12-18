# Gaps A: relay egress, chat stream tool-bridge, Zen identity, local catalog

Implemented locally 2026-12-19 against the TS spec in
jamesandrs/bansos-router (read-only). No push, workflow or release.

## go-anything refusals (why these were hand-written)

- `relayFetch` (src/relay/egress.ts) stayed: its `RequestInit`
  parameter is opaque to the bridge, so the relay unit gated only the
  state load/add/remove functions (see relay.md).
- `createLocalUpstream` (src/upstreams/local.ts) stayed: the returned
  `Upstream` is function-typed (see upstreams.md). Its `fetchCatalog`
  was a TS TODO returning `null`.
- The tool-bridge / Zen pure functions were already gated:
  `RestoreBridgedCalls`/`McpAlias`/`McpAliasOrigin` in
  `internal/protocols`, `CallerTools` (bridge/own-args/rename) in
  `internal/protocols/stream.go`, Zen transforms in
  `internal/upstreams`. What was missing was the wiring below.

## 1. Relay egress forwarding

`internal/relay/egress.go`: `relay.Fetch`, a port of `relayFetch`.

- Direct when disabled, no relay URL, `relayPermitted=false`, or the
  target origin is not in `AllowedTargets`
  (`https://opencode.ai`, `https://api.kilo.ai`, `https://api.llm7.io`
  only; lookalike hosts and non-https schemes go direct).
- Otherwise the request goes to the relay URL with `x-relay-target`
  (origin) and `x-relay-path` (pathname + query) headers, method,
  headers and body preserved; caller headers are not mutated.
- A relay transport error falls back to a direct request with the same
  body; an HTTP error status from the relay is returned as-is (TS
  `fetch` resolves there too).

Wired in `internal/server/chat.go` `forward`'s `send` closure, which
covers the initial send, the gate-429 retry-shape resend and the
same-model 429/5xx retries — the three TS `relayFetch` call sites.
`relayPermitted = cfg.Security.RelayAllowed() && currentUp.RelayAllowed()`:
strict security blocks the relay, and local (and OVH) upstreams keep
`relayAllowed=false`. Catalog fetches stay direct, as in TS.
Relay state is re-read per forward via the existing `loadRelayState`
in admin.go (its "not wired into forward() yet" comment is now stale;
admin.go was out of scope for this change).

## 2. Raw chat stream tool-call bridge filtering

`internal/protocols/chatfilter.go`: `ChatToolCallFilter`, a port of
`filterInjectedToolCallsTransform` (src/daemon/server.ts).

- Declared tools stream through unchanged (byte-identical frames).
- Injected `shell`/`read`, `apply_edit`, `mcp__bansos__*` aliases and
  declared reads needing the `filePath` rename are buffered until the
  arguments complete, then emitted once, translated onto the caller's
  tool via the gated `CallerTools.Bridge`/`OwnArgs`, before the finish
  frame / `[DONE]`; finish_reason is upgraded to `tool_calls`.
- Unbridgeable undeclared calls forward as-is when the caller declared
  tools, and drop when they declared none; a `tool_calls` finish with
  nothing forwarded downgrades to `stop`.

Wired into `streamChatOut` (shared across the budget-retry re-forward,
matching the TS pipeline order budget-gate → reasoning-fold → filter)
and into `streamToChatResponse` for forced-stream replies (TS
`streamToChatResponse(..., callerTools)`: declared → own-args rename,
injected → bridge, unbridgeable → drop, reasoning moves to
`reasoning_content` when calls were filtered). Non-stream JSON replies
still pass through byte-exact, as in TS. Anthropic/Responses encoders
already bridged via `CallerTools`.

## 3. Zen identity DB without the sqlite3 CLI

`internal/cli/sqlite.go` exports `SQLiteTableRows` over the existing
pure-Go SQLite reader (btree walk, overflow pages, `-wal` overlay).
`queryOpenCodeDB` in `internal/upstreams/clients.go` now reads
`session_v2` newest `time_updated` first, then `session` newest
`time_created` — the TS queries — with no `sqlite3` subprocess
(`os/exec` import dropped). Missing/corrupt DB or table falls through
to the saved identity file, then the synthetic identity, as before.
Reader limits unchanged: rowid tables only (a `WITHOUT ROWID` table
errors and falls through), no index use (full table scan; opencode
session tables are small).

## 4. Local upstream catalog

`localUpstream.FetchCatalog` implements the TS TODO: `GET {base}/models`
with the configured bearer header, 10s timeout. Accepts
`{data:[...]}`, `{models:[...]}` or a bare array; maps entries to
`ModelDef{Source:"local"}` (id from `id`/`name`/`model`, name from
`name`/`display_name`, context from
`context_length`/`context_window`/`max_model_len`/`limit.context`/…,
output from `max_completion_tokens`/`limit.output`/…, reasoning,
tools and vision from `capabilities`/`modalities`/`architecture`).
Unknown capacity defaults to 128k context / 16k output. Embedding and
rerank listings, empty ids and duplicates are skipped; unreachable,
non-2xx, malformed or empty listings report `ok=false` so last-known
models stand. The existing test asserting the TS TODO behavior was
updated.

## Tests

- `internal/relay/egress_test.go` — relay hit, direct cases
  (disabled/no-URL/not-permitted/disallowed origin/lookalike/http),
  fallback on relay error, no fallback on relay HTTP error, origin
  normalization.
- `internal/protocols/chatfilter_test.go` — injected shell bridging,
  mcp-alias + own-read rename, declared/unknown passthrough, no-tools
  drop + finish downgrade, frame passthrough.
- `internal/server/chat_gaps_test.go` — relay egress through chat
  forward, strict + local direct, raw stream bridging end to end,
  forced-stream collapse bridging/drop.
- `internal/upstreams/local_catalog_test.go`,
  `internal/upstreams/zen_identity_test.go` (real SQLite fixtures:
  session_v2 wins, legacy session fallback, missing/junk DB),
  `internal/cli/sqlite_test.go`.

## deployVercelRelay
TS src/relay/vercel.ts is itself a TODO(M4) stub throwing
"deployVercelRelay not implemented"; no relay worker source exists in
the TS repo to upload. Go keeps the identical stub for parity.
Implementing it is new feature work (worker source + Vercel API),
not a port gap.
