# Changelog

## Unreleased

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
