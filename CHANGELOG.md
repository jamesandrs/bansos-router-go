# Changelog

## Unreleased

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
