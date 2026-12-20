# Contributing / development guide

This repo is the Go port of
[bansos-router](https://github.com/ihsan-ramadhan/bansos-router): a
single static binary (`bansos-go`, `cmd/bansos-go`), the existing
Preact dashboard built with Vite+ (`vp`, Bun runtime/pm) and embedded
via `go:embed`, and the
omp plugin in `extensions/pi/` (TypeScript, shipped through the omp
marketplace in `.omp-plugin/`). Unlike the Termux overlay repos, the
source being developed lives here.

## Prerequisites

- **Go** at the version in `go.mod` (currently 1.25).
- **Bun** (1.4.4 in CI) for the dashboard and plugin tooling. Bun only
  — no npm anywhere in this repo.

## Development loop

```bash
# Dashboard first if you touched web/ (output is gitignored, see below):
bun run build:ui        # cd web && bun install && bun run build

gofmt -l cmd internal   # must print nothing
go vet ./...
go test ./...
go build -o bansos-go ./cmd/bansos-go
./bansos-go --version
```

`bun run build` does dashboard + Go binary in one step; `bun run test`
and `bun run vet` mirror the Go commands.

Layout: `cmd/bansos-go` (entry point), `internal/` (daemon: routing,
relay, protocols, plugins, server, config, …), `web/` (dashboard
source), `internal/server/ui-dist/` (dashboard build output, embedded,
not committed),
`extensions/pi/` (omp plugin), `scripts/` (Termux packaging + repo
indices), `docs/go-anything/` (port records).

## Dashboard (web/)

- Build with `bun run build:ui` from the repo root (it installs and
  builds inside `web/`). Do not run a bare `bun install` at the root
  expecting the dashboard deps — they live in `web/package.json`.
- The build output `internal/server/ui-dist/` is **not committed**
  (only `.gitkeep`, so the `go:embed` compiles). CI and release
  workflows build the dashboard on demand before vet/test/GoReleaser.
  Locally, run `bun run build:ui` before `go build`/`go test` for a
  working dashboard; plain `go build` still compiles and serves a
  placeholder page. Never commit `ui-dist/` output.

## omp plugin (extensions/pi/)

```bash
cd extensions/pi
bun install
bun run build       # bun build bundle to dist/index.js
bun run typecheck   # tsc --noEmit
```

The harness is oh-my-pi (`omp`), not pi; the extension keeps the
`pi-bansos-router` name because omp loads pi-format extensions.

## Ground rules

- **Test locally first**: `gofmt`, `go vet ./...`, and `go test ./...`
  before pushing. CI (push/PR, docs-only changes skipped) confirms; it
  does not debug. No `actions/cache` storage (setup-go cache is off);
  CI failures never open issues.
- **Compatibility with the TS version**: keep config, routes, and
  headers compatible (`~/.bansos/config.json`, `x-bansos-*`), plugins
  off by default and independently toggled/levelled, no autostart on
  Android/Termux.
- **Ported units** follow
  [go-anything](https://github.com/boracomet/go-anything)
  record/diff/fuzz/gate against the TS original; see
  `docs/go-anything/` and `PORTING.md`. Hand-write only bridge
  refusals, and document them there.
- **Benchmarks are measured, not estimated**: any number in README or
  `docs/benchmarks.md` comes from a local run against the original
  upstream (npm + Bun), with the method stated.
- Snapshot pushes reset exec bits — check `scripts/*.sh` and
  `install.sh` stay `+x` in the tree after pushing.

## Releases

Releases are tag-driven: push `v<major>.<minor>.<patch>` and
`release.yml` runs vet/test, GoReleaser (`.goreleaser.yml`, desktop
archives + checksums), then `scripts/package-termux.sh` +
`scripts/make-repos.sh` for the Termux `.deb`/`.pkg.tar.xz` and the
flat apt/pacman indices, all published as release assets together
(`releases/latest/download`). GitHub Pages hosts only the installer
landing page + `install.sh` (`pages.yml`). The workflow can also be
dispatched manually with an existing tag's version to re-publish.
Installer and docs use `apt`, not `pkg`. Before tagging, bump the
plugin version to match (`EXTENSION_VERSION` in
`extensions/pi/src/index.ts` + `extensions/pi/package.json`) —
the update notice compares it against the latest release, and
`omp plugin upgrade` installs whatever version the marketplace
tree declares.
