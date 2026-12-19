# Contributing

- Test locally first: `go vet ./... && go test ./...` before pushing.
  CI confirms, it does not debug.
- Dashboard: Bun only (no npm). `bun install && bun run build:ui`.
- Ported units follow [go-anything](https://github.com/boracomet/go-anything) record/diff/fuzz/gate against the
  TS original ([bansos-router](https://github.com/ihsan-ramadhan/bansos-router)); see `docs/go-anything/` and `PORTING.md`.
- Releases are tag-only (`v*`): GoReleaser archives + Termux packages.
  Snapshot pushes reset exec bits — check `scripts/*.sh` stay +x.
- Keep config/routes/headers compatible with the TS version
  (`~/.bansos/config.json`, `x-bansos-*`).
