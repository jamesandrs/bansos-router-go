# Changelog

## Unreleased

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
