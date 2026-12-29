# Changelog

## v0.1.5 — 2026-12-29

### Fixed
- omp plugin no longer blocks startup on a cold daemon/catalog (was up
  to 30s pre-TUI): registers the cached catalog immediately and loads
  live models in the background, re-registering when ready. A
  cache-less first run waits at most 1.5s.

## v0.1.4 — 2026-12-26

### Added
- Combo models appear in model listing, admin setup pool, and adapter default selection

### Changed
- Daemon now cleans up logs at startup and reports log open errors

### Fixed
- Chat records requested model id for combo resolutions
- Android/Termux: cgo release builds resolve DNS through Bionic/netd,
  falling back to public resolvers only after a system-dial failure;
  Android archives are built with the pinned NDK (cgo, arm64).

## v0.1.3 — 2026-12-21

- Zen tool aliasing/429 rotation: history and forced `tool_choice`
  retargeted to aliased names (`edit` -> `apply_edit`, foreign ->
  `mcp__` alias, read history args -> `filePath`), Responses-wire
  `prompt_cache_key=<session>` refreshed per rotation, and
  `RetryShape` now strips caller tools only on the final (3rd)
  rotation instead of every rotation.
- Performance: Zen transform 6.2 -> 1.0 ms on a 180 KB / 400-message
  history (direct jsonv converters, tools-only bridge, lazy history
  arg parse), ordered marshal 5.3 ms/18,728 allocs -> 0.41 ms/404
  allocs (byte-append writer), `jsonv.Parse` 0.95 -> 0.61 ms
  (native parser, encoding/json fallback, fuzz-diffed).
- Retryable client error schema: provider deactivation (401/403
  refusal, 404 unavailable) now returns 503 `server_error` /
  `provider_unavailable` instead of a fatal auth error that kicked
  clients like omp out; 429 keeps `rate_limit_error` /
  `rate_limit_exceeded`. All retryable errors carry `Retry-After`
  (capped 60 s), `x-should-retry` / `x-bansos-retryable`, and
  `error{message,type,param:null,code,retryable,retry_after_ms}`;
  Anthropic surface maps the same way. Genuine config/auth errors
  keep their status.
- Plugins: Serena removed (five remain: RTK, Caveman, Ponytail,
  ADHD, Antislop; old config key ignored). Fixed `x-bansos-plugins`
  opt-out header case bug, RTK default-on-at-load vs off-at-save
  (now all-off consistently), RTK compression of content-parts tool
  results, and system-only injection-marker scan. Category RTK
  filters ported from 9router-go tokensaver (git status/log/diff,
  build/test/package signal-keeping with failures verbatim,
  container/listing caps, base64, read-gutter; JSON and
  uncategorized errors protected). Prompts updated to latest
  upstream doctrine (Caveman v5.1.0, Ponytail v5.4.0,
  i-have-adhd v0.5.0; Antislop has no upstream, compact kept).

- omp plugin 0.1.2: auto-configures sub-agents by writing a
  marker-delimited managed `bansosr` provider block into
  `~/.omp/agent/models.yml` (default key, no manual env), backing
  off if you define `bansosr` yourself.
## v0.1.1 — 2026-12-20

- Release compile optimization: `-trimpath -buildvcs=false`, PGO
  (`cmd/bansos-go/default.pgo.b64`, decoded by a GoReleaser before-hook;
  refresh via `BANSOS_CPUPROFILE=<path>` under real load), harness SVG
  icons optimized (metadata stripped, ~15 KB smaller embedded payload),
  extension bundle minified and built with Bun (esbuild/npm dropped,
  `bun check` for types), Go toolchain 1.27.5.

- Go performance pass: native rate limiter (was quadratic under load:
  367 -> 9,309 rps on `/v1/models` at 50 workers), direct
  jsonv<->map converters + tools-only caller-tool extraction (chat
  TTFT vs local mock 14.0 -> 5.5 ms on a 179 KB history), hand-rolled
  JSON string encoder, stream delta fast paths, Builder accumulators,
  activity ring/fd fixes, models.dev envelope decode, CA dedupe +
  lazy install, upstream idle-pool tuning. Benchmarks re-measured
  against the original (npm + Bun) in `docs/benchmarks.md`.

- omp extension fixed: it still spawned the TypeScript original's `bansos`
  binary, so the daemon never auto-started. It now spawns `bansos-go`,
  retries daemon + catalog loading with backoff (30 s at load, then
  background rounds up to 10 min that re-register the provider) instead of
  falling back to a predefined model list, and `/bansosr` retries manually.
- Remaining `bansos` program/command references renamed to `bansos-go`
  (dashboard, CLI messages, docs). Compat identifiers unchanged:
  `~/.bansos/`, `BANSOS_*` env, `x-bansos-*` headers, harness provider id,
  marketplace/plugin names.
- Routes moved: `GET /healthz` -> `GET /health`, admin API
  `/bansos/*` -> `/bansos-go/*`. Restart the daemon after upgrading;
  older daemons/extensions do not answer the new routes.
- Dashboard bundle rebuilt; five stale hashed bundles removed from the
  embedded UI.
- Dashboard build optimized: tab views lazy-load as separate chunks
  (initial JS 260 kB -> 88 kB), oxc/lightningcss minify pinned, no
  modulepreload polyfill, `emptyOutDir` so stale chunks cannot
  accumulate. The daemon serves precompressed brotli/gzip UI assets
  (initial JS+CSS ~338 kB raw -> ~38 kB brotli on the wire) with ETag
  revalidation for index.html.
- `internal/server/ui-dist/` is no longer committed: CI and release
  workflows already build the dashboard on demand before
  vet/test/GoReleaser. Plain `go build` serves a placeholder page.
- Dashboard toolchain switched from Vite to Vite+ (`vp build`/`vp dev`,
  `vite` aliased to `@voidzero-dev/vite-plus-core`) running under the
  Bun runtime (`bunx --bun vp ...`); Bun remains the package manager.

- CI/release workflow overhaul: least-privilege permissions,
  concurrency control, actions pinned to commit SHAs with Dependabot
  updates (actions + Go modules), Go/Bun versions pinned from
  `go.mod`/lockfile, categorized GoReleaser release notes
  (Added/Fixed/Changed/Documentation/Maintenance), validated manual
  release dispatch, and idempotent re-runs. CI failures never open
  issues.
- Installer hosted on GitHub Pages
  (https://jamesandrs.github.io/bansos-router-go/install.sh, landing
  page + install.sh only, deployed by pages.yml). The Termux package
  repository stays on GitHub Releases (`releases/latest/download`).
  Installer uses `apt`, not `pkg`.

## v0.1.0 — 2026-12-19

First release. Go port of [bansos-router](https://github.com/ihsan-ramadhan/bansos-router) (original:
[ihsan-ramadhan/bansos-router](https://github.com/ihsan-ramadhan/bansos-router), via jamesandrs fork improvements),
binary `bansos-go`, single static binary, no Node/Bun runtime.

- Providers: OpenCode Zen (native Bun wire parity, no Bun needed),
  Kilo, LLM7, OVHcloud, local OpenAI-compatible endpoints.
- Retry/fallback settings, [9router](https://github.com/decolua/9router)-style model combos with
  cross-provider picker, six independently toggled/levelled
  token-saver plugins (off by default).
- Dashboard embedded via go:embed (Preact, built with Bun).
- Termux/Android arm64: CA bundle loading, DNS-over-HTTPS fallback,
  .deb/.pkg.tar.xz + flat apt/pacman repo as release assets.
- omp marketplace plugin with max thinking effort.
- Perf: /v1/models response cache, FreeOSMemory after catalog
  refresh (idle RSS 27MB vs original 53MB locally).
