# Benchmarks — bansos-router-go vs bansos-router (TS fork)

Measured 2026-12-19 on Muse's local machine (x86_64, 4 vCPU), Go binary
built from `9a0ec10` (`GOEXPERIMENT=nogreenteagc CGO_ENABLED=0 -trimpath
-ldflags "-s -w"`), TS daemon from `dist/cli/index.js` under Bun 1.4.4
(Node v24.22.1 where noted). Fresh `BANSOS_DIR` per run, loopback only.
Upstream egress was unavailable during the run, so both daemons served
their seeded catalog — these numbers cover local daemon overhead, not
provider latency.

| Metric | bansos-go (Go) | bansos-router (TS/Bun) |
|---|---|---|
| Install footprint | **12.5 MB single static binary**, no runtime | 0.96 MB `dist/` + Bun (~103 MB) or Node (~122 MB) runtime |
| Cold start to `/healthz` (median of 3) | **33 ms** (52/24/33) | 81 ms (110/81/77) |
| `--version` (median of 20) | **21.6 ms** | 50.0 ms Bun, 156.5 ms Node |
| Idle RSS (after catalog refresh) | 79–82 MB | **40–42 MB** |
| `GET /healthz` median / p95 (200 req) | **0.38 / 0.60 ms** (~2,442 req/s sequential) | 0.42 / 0.98 ms (~1,913 req/s) |
| `GET /v1/models` median / p95 (200 req) | 0.72 / 1.18 ms (~1,262 req/s) | **0.33 / 0.59 ms** (~2,720 req/s) |

Honest read: Go wins on footprint, startup, and health-check latency;
the TS/Bun daemon currently uses about half the idle memory and serves
the cached model list faster. Go heap trace shows live heap growing to
~52 MB during the initial catalog refresh and staying there — worth a
look (models.dev index / catalog parsing retention) before claiming a
memory win.

## Differences vs the original upstream (ihsan-ramadhan/bansos-router)

The Go port also carries the jamesandrs fork improvements that
upstream does not have: Kilo rate-limit survival (pacing, explicit
`kiloModels`, optional `KILO_API_KEY`), retry/fallback settings,
9router-style model combos with Combos-tab picker (min/min limits),
six independently toggled/levelled token-saver plugins (RTK,
Caveman, Ponytail, ADHD, Serena, Antislop), omp marketplace +
max thinking effort. On top of that, Go-specific differences:

Same config (`~/.bansos/config.json`), same routes, same dashboard,
same omp plugin. Differences:

- **Runtime**: single static `bansos-go` binary (linux/darwin/windows +
  android/arm64), no Node/Bun needed at runtime — the point on Termux.
  Dashboard is still Preact, built with Bun and embedded via `go:embed`.
- **Versioning**: fresh 0.1.0 line; update check reads
  bansos-router-go GitHub releases, not the TS npm package.
- **Distribution**: GoReleaser archives + checksums, `install.sh`,
  flat apt/termux-pacman Termux repo as release assets, omp marketplace
  from this repo.
- **Android/Termux**: no autostart (unsupported, manual `start --bg`);
  built-in CA bundle loading + DNS-over-HTTPS fallback for Termux's
  broken resolver.
- **Zen wire parity**: ordered JSON (no HTML escaping of the `<env>`
  block), Bun header order/casing, exact Bun TLS ClientHello (uTLS,
  JA3/JA4 match), br/zstd/gzip/deflate decoding — byte-identical
  capture-diff vs the TS daemon.
- **Plugins**: all six (RTK, Caveman, Ponytail, ADHD, Serena, Antislop)
  off by default, each with its own Lite/Full/Ultra selector beside
  its toggle.
- **Docs**: `docs/zen-rate-limiting.md`, `docs/kilo-rate-limiting.md`,
  `docs/go-anything/` port evidence (record/diff/fuzz/gate per unit).
- **Known limits**: 9router sqlite write unsupported, relay deploy
  stub kept for TS parity, raw Zen transport ignores HTTPS_PROXY.

## Provider model test (2026-12-19, sandbox egress)

One non-streaming `pong` request per provider through bansos-go
v0.1.0, no-failover, fresh config. Catalog: 48 models
(zen 10, kilo 15, llm7 5, ovh 18).

| Provider | Model | Result | Latency |
|---|---|---|---|
| Kilo | `kilo-auto/free` | 200 `pong` | 1.34s |
| Zen | `big-pickle` | 502 (sandbox egress blocked/limited) | 0.05s |
| LLM7 | `fast` | 429 free token allowance (shared IP) | 0.27s |
| OVH | `ovh/gpt-oss-20b` | 429 API rate limit (shared IP) | 0.14s |

Sandbox egress is shared/datacenter, so zen/llm7/ovh limits here say
nothing about a residential/mobile IP — on-device Termux tests the
same day completed multiple Zen chats (deepseek-v4.1-flash-free,
1–9s, tokens recorded). Re-run on your own network for provider
latency; daemon overhead is the table above.

## Install & run: Go vs original repo

Original repo ihsan-ramadhan/bansos-router (its own docs): `npm i -g bansos-router` (Node >= 22.5),
`bansos start --bg`, `bansos setup <harness>`. Zen free gate checks
the client shape — the original daemon passes when run under **Bun**
(Bun TLS/header fingerprint); under plain Node it can be
rate-limited where Bun is not, so **Bun is required for Zen on the original repo** (install by npm per its docs, run with Bun).

Go version: no Node/Bun/npm at runtime — Zen wire parity (Bun
headers + uTLS ClientHello) is built into the binary.

```sh
curl -fsSL https://raw.githubusercontent.com/jamesandrs/bansos-router-go/main/install.sh | sh
bansos-go start --bg
bansos-go setup omp   # or: omp plugin marketplace add jamesandrs/bansos-router-go
                      #     omp plugin install pi-bansos-router@bansos
```
