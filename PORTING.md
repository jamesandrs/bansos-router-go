# [bansos-router](https://github.com/ihsan-ramadhan/bansos-router) → Go port plan

Goal: single static binary (`bansos-go`), no Node runtime on device, same config
(`~/.bansos/config.json`), same HTTP surface, same dashboard, same omp plugin.
Source of truth for behavior: the jamesandrs fork of [bansos-router](https://github.com/ihsan-ramadhan/bansos-router) @ v0.6.6 (TS, ~23k LOC
incl. UI; ~13k LOC backend; fork since deleted, this repo is the line now). Port method: [go-anything](https://github.com/boracomet/go-anything), module by module,
parity-tested against the TS implementation before each module is accepted.

## Stack

| Concern | Choice | Why |
| --- | --- | --- |
| Language | Go 1.24+, `CGO_ENABLED=0` | static binary, `GOOS=android GOARCH=arm64` for Termux |
| HTTP server | stdlib `net/http` (1.22+ routing) | no framework; full control of streaming/retries |
| HTTP client | stdlib `net/http` + tuned `Transport` | connection pooling per upstream, context cancellation |
| JSON | `encoding/json`, `json.RawMessage`, `map[string]any` | dynamic body munging maps 1:1 from TS |
| SSE | `bufio.Scanner`/`Reader` + `http.Flusher` | chat/responses/anthropic stream transforms |
| CLI | stdlib `flag` + subcommand dispatch (cobra only if help parity gets painful) | fewer deps |
| Config/state | JSON files in `~/.bansos/` (unchanged format) | drop-in upgrade from TS version |
| Storage | JSON/append-log first; `modernc.org/sqlite` (pure Go) only if activity store needs it | no cgo, android-safe |
| Dashboard | existing Preact/Vite UI, **not ported**; built with Bun, embedded via `go:embed` | UI is 10k LOC that already works |
| JS tooling | **Bun** as package manager + script runner for UI build and the omp extension (no npm anywhere) | `bun install`, `bun run build:ui`, `bunx tsc` |
| omp plugin | stays TypeScript in `extensions/pi`, installed via in-repo marketplace (`.omp-plugin/marketplace.json`) | omp loads TS directly; nothing to port |
| Tests | stdlib `testing` + `httptest` mock providers | TS test suite (377 tests) is the parity spec |
| Release | GoReleaser, tag-triggered only | matrix below, checksums, GitHub Release |
| Lint | `gofmt`, `go vet`, `staticcheck` | CI gate, seconds to run |

Release matrix: linux/amd64, linux/arm64, darwin/amd64, darwin/arm64,
windows/amd64, **android/arm64** (Termux). All from one Ubuntu runner.

## Repo layout (new repo)

```
bansos-router-go/
  go.mod
  cmd/bansos-go/main.go         CLI entry: start/stop/restart/doctor/setup/models/autostart
  internal/
    config/                  ~/.bansos/config.json load/normalize (retry, combos, plugins, kilo)
    catalog/                 model catalog, seed + live refresh, cooldowns, catalog_ready
    upstreams/               zen, kilo, llm7, ovh, local; pacing, paid gate, allowlist
    routing/                 retry policy, combos, failover queue
    plugins/                 RTK, caveman, ponytail, adhd, serena, antislop (prompt inject + RTK compress)
    protocols/               openai-chat, responses, anthropic, stream transforms, tool bridge
    server/                  HTTP handlers: /v1/chat/completions, /v1/responses,
                             /v1/messages, /v1/models, /healthz, admin API, static UI
    security/                strict mode, DLP, upstream allowlist
    relay/                   relay proxy
    adapters/                harness setup writers (omp models.yml, cline, dsh, 9router sqlite)
    activity/                usage/activity store
    autostart/               systemd user unit / launchd / windows startup folder (Android/Termux: unsupported, start manually)
  web/                       dashboard source (copied from TS repo src/ui)
    package.json             bun-managed; build output -> web/dist
  web/embed.go               //go:embed dist
  extensions/pi/             omp plugin (unchanged TS) + marketplace catalog at repo root
  .omp-plugin/marketplace.json
  install.sh                   checksum-verified installer (desktop + Termux)
  packaging/termux/            .deb + flat apt/pacman repo generation (omp-termux pattern)
  .goreleaser.yaml
  .github/workflows/         ci.yml (push/PR: vet+test+build), release.yml (tag/manual only)
```

## Module mapping (TS → Go)

| TS | LOC | Go package | Notes |
| --- | ---: | --- | --- |
| `src/daemon/server.ts` + admin | ~3.5k | `internal/server` | biggest; split handlers by route |
| `src/daemon/{catalog,state,routing,plugins,rate-limit,activity}.ts` | ~1.8k | `catalog`, `config`, `routing`, `plugins`, `activity` | pure logic, port first |
| `src/protocols/*` | 1.8k | `internal/protocols` | stream transforms are the fiddly part |
| `src/upstreams/*` | 1.4k | `internal/upstreams` | kilo pacing = mutex + ticker; cooldown map |
| `src/cli/*` | 2.6k | `cmd/bansos` + `internal/autostart` | daemonize: re-exec self with `--bg`, pid/state file |
| `src/adapters/*` | 0.8k | `internal/adapters` | YAML block writing by hand, same as TS |
| `src/security/*`, `src/relay/*` | 0.5k | `internal/security`, `internal/relay` | |
| `src/ui/*` | 10.4k | `web/` (unchanged, Bun build, go:embed) | no port |
| `extensions/pi/*` | — | unchanged | marketplace install |

## Migration order (each step parity-tested, shippable)

1. **Skeleton + config**: repo, go.mod, CLI dispatch, config load/normalize
   with golden-file tests from real `~/.bansos/config.json` shapes.
2. **Catalog + upstreams**: seed models, live refresh, cooldowns, kilo
   pacing/allowlist/paid-gate. Mock-provider tests ported from
   `kilo-catalog.test.ts`, `failover.test.ts` (partial).
3. **Chat path**: `/v1/chat/completions` non-streaming → streaming (SSE
   passthrough, reasoning fold, budget-exhausted frame). Retry + combo
   failover queue. This is the core; TS daemon runs side-by-side on another
   port as oracle — same request to both, diff responses (modulo ids/timing).
4. **Plugins**: RTK compression + prompt injection, opt-out header.
   `plugins.test.ts` ports almost verbatim (pure functions).
5. **Protocols**: responses + anthropic translation, tool bridge.
6. **Admin API + dashboard embed**: settings/combos/activity endpoints the
   UI calls; embed Bun-built UI; verify every tab against Go daemon.
7. **CLI completeness**: doctor, setup adapters, autostart, update check,
   stop --all scan.
8. **Release + distribution** (all three channels, like [omp-termux](https://github.com/jamesandrs/omp-termux)):
   - GoReleaser matrix incl. android/arm64, tag-triggered only.
   - **Installer**: `install.sh` one-liner (curl from GitHub Release,
     checksum-verified, installs `bansos-go` to `~/.local/bin` or Termux
     `$PREFIX/bin`); detects Termux vs desktop.
   - **Termux repository**: flat apt repo (and termux-pacman package) hosted
     as release assets, same pattern as [omp-termux](https://github.com/jamesandrs/omp-termux) — `.deb` with exact-size
     metadata, `Packages`/`Release` indices in the release, installer adds
     the source pointing at `releases/latest/download`. No gh-pages
     (100 MB git file limit).
   - **omp marketplace**: `.omp-plugin/marketplace.json` in this repo
     (name `bansos`), plugin source `./extensions/pi`, so
     `omp plugin marketplace add jamesandrs/bansos-router-go` +
     `omp plugin install pi-bansos-router@bansos` replaces the TS repo's
     catalog at cutover.
   - Termux device test before announcing.

## Parity rules

- Config file, state file, ports, routes, headers (`x-bansos-*`), log lines
  stay byte-compatible where users/scripts see them.
- `/v1/models` shape unchanged: combos first, min context/min output,
  `catalog_ready`, `combo_models`.
- Every TS test either ports to Go or is explicitly dropped with a reason
  (UI-only tests stay with the UI, run via Bun).
- No behavior "improvements" during the port; file them as issues for after.

## Risks / watch-outs

- **Streaming edge cases** (reasoning fold, partial frames, client
  disconnect): highest-risk area; oracle-diff against TS daemon.
- **Daemonize on Termux/Android**: no systemd; re-exec + state file must
  survive `bansos-go stop --all` process scan (match by exe path, not node).
- **Bun on CI**: setup-bun action for UI build only; Go build itself needs
  no JS. Keep UI build cached so Go-only changes skip it.
- **Windows autostart/stop scan**: keep the Ubuntu-only CI; smoke-test
  windows binary via GoReleaser snapshot build, not a windows runner.

## Decisions for Jayden

- Repo: `bansos-router-go`, binary/command: `bansos-go` (decided 2026-12-19).
- Versioning: fresh start at 0.1.0 for the Go rewrite (Jayden, 2026-12-19). TS line stays at 0.6.x.
- Keep npm tarball releases during transition, or cut over at parity?

## Status update (2026-12-19)

Steps 1–8 landed locally: gated go-anything units (routing, plugins,
security, protocols, upstreams, state, rate-limit, adapters, relay,
update, cli writers), hand-built daemon/CLI/stream encoders, Bun-built
dashboard embedded via go:embed (`web/` → `internal/server/ui-dist`),
`install.sh`, Termux packaging + flat repo scripts (`scripts/`), omp
marketplace + `extensions/pi`, `.goreleaser.yml`. Workflow files are
drafted in `docs/workflows-draft/` for Jayden to commit (App lacks
Workflows write). Known gaps: relay egress forwarding, some admin
501s, setup for non-omp harnesses, Termux device test, first tag.
