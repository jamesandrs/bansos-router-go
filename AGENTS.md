# AGENTS.md

Go port of [bansos-router](https://github.com/ihsan-ramadhan/bansos-router):
single static binary `bansos-go` (`cmd/bansos-go`, `internal/`), Preact
dashboard in `web/` built with Vite+ (`vp`, Bun runtime/pm) into
`internal/server/ui-dist/`
(not committed, embedded via `go:embed`; workflows build it on demand),
omp plugin in `extensions/pi/`
(marketplace in `.omp-plugin/`). Full guide: `CONTRIBUTING.md`;
port records: `PORTING.md` + `docs/go-anything/`.

## Rules

- **Test locally before pushing**: `gofmt -l cmd internal` (empty),
  `go vet ./...`, `go test ./...`. CI (push/PR, docs-only skipped)
  confirms, it does not debug. No `actions/cache` storage (setup-go
  cache off); CI failures never open issues.
- **Bun only, no npm** for JS tooling; dashboard builds with Vite+
  (`vp`) under the Bun runtime (`bunx --bun vp build`). Dashboard:
  `bun run build:ui`
  from repo root (deps live in `web/package.json`; a bare root
  `bun install` does not install them). `internal/server/ui-dist/` is
  build output, never committed (only `.gitkeep`); CI/release workflows
  build it on demand. Run `build:ui` locally before `go test` so the
  UI compression tests exercise a real bundle.
- **Harness is oh-my-pi (`omp`), not pi.** The extension stays named
  `pi-bansos-router` because omp loads pi-format extensions, installed
  via `omp plugin install`. Verify plugin behavior against omp, not pi
  docs. Muse-ember max effort needs the plugin provider on
  `api: "openai-responses"`.
- **Port with go-anything**: record/diff/fuzz/gate against the TS
  original per unit; hand-write only bridge refusals and document
  them in `docs/go-anything/`. Never present a hand port as
  go-anything work.
- **Compatibility**: same `~/.bansos/config.json`, routes, and
  `x-bansos-*` headers as the TS version. Plugins off by default,
  each independently toggled/levelled. No autostart on
  Android/Termux.
- **Benchmarks measured locally** against the original upstream
  (npm + Bun), method stated — never estimated.
- **Releases are tag-driven** (`v<major>.<minor>.<patch>`):
  GoReleaser archives + Termux `.deb`/`.pkg.tar.xz` + flat apt/pacman
  indices as release assets via `releases/latest/download`; GitHub
  Pages hosts only the installer landing page + `install.sh`.
  Installer and docs use `apt`, not `pkg`.
- Snapshot pushes reset exec bits — check `scripts/*.sh` and
  `install.sh` stay `+x` in the pushed tree.

## Commands

```bash
bun run build:ui        # dashboard -> ui-dist (gitignored, workflows build it too)
gofmt -l cmd internal   # must print nothing
go vet ./... && go test ./...
go build -o bansos-go ./cmd/bansos-go
cd extensions/pi && bun install && bun run build && bun run typecheck
```
