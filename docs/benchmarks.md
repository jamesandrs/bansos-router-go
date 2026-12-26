# Benchmarks — bansos-router-go vs original [bansos-router](https://github.com/ihsan-ramadhan/bansos-router) (npm + Bun)

Measured 2026-12-20 on Muse's local machine (1.5 shared CPUs, so
absolute numbers are pessimistic and vary run to run; ratios are the
point). Go: released **v0.1.1** linux/amd64 tarball from GitHub
(v0.1.4 released 2026-12-26; table below is the v0.1.1 measurement,
2026-12-21 component pass at the end)
Releases (Go 1.27.5, PGO + trimpath). Original: `npm i bansos-router`
(0.6.5, per its docs) run under Bun 1.4.4 (Bun required for Zen).
Fresh `BANSOS_DIR`, loopback, 32-model catalog in this sandbox.
Medians of 3 runs unless noted.

| Metric | bansos-go (Go) | bansos-router (TS/Bun) |
|---|---|---|
| Install footprint | **12.9 MB single static binary**, no runtime | 1.1 MB package + Bun (~103 MB) or Node (~122 MB) runtime |
| Cold start to `/health` (median of 3, incl. spawn) | **51 ms** | 112 ms |
| `--version` (median of 20) | **7.7 ms** | 58 ms (Bun) |
| Idle RSS (live catalog) | **17 MB** | 66 MB |
| `GET /health` median / p95 (200 req) | **0.27 / 0.46 ms** | 0.40 / 0.76 ms |
| `GET /v1/models` median / p95 (200 req) | **0.27 / 0.46 ms** | 0.35 / 0.61 ms |
| `GET /v1/models` throughput, 50 workers, rate limit raised (Go loadgen, 10k req) | **9,099 rps** | 6,250 rps |
| Chat overhead, 179 KB history, streaming 100 deltas vs local mock upstream (median of 15, measured on main = v0.1.1 code) | **TTFT 5.5 ms, total 8.3 ms** | not measured: original has no `localUpstreams` mock route |

The 2026-12-20 Go performance pass behind these numbers: native
sliding-window rate limiter (the JS-ported one copied its whole hits
slice per request under a mutex and collapsed to 367 rps / 122 ms
median under the loadgen above), direct jsonv<->map converters
instead of marshal+parse round trips of the whole chat history
(chat TTFT 14.0 -> 5.5 ms on the mock), hand-rolled JSON string
encoder (fuzz-diffed against encoding/json), stream fast paths for
plain content deltas, `strings.Builder` accumulators, activity ring
amortized trim + cached append handle, models.dev envelope decode
(only `opencode.models`, no full-index DOM), CA bundle dedupe +
lazy install (`--version` 34 -> 7.9 ms), upstream idle-pool tuning.

Honest read: Go now wins every measured row, including concurrent
throughput and idle memory. Remaining known costs, not yet done:
Zen requests still do a fresh TCP+TLS handshake per attempt (no
connection pooling — needs on-device 429-rate A/B before changing).

2026-12-21 component pass (same sandbox, 180KB / 400-message chat
history, `go test -bench` medians): Zen request transform
6.2 ms -> 1.0 ms (bridge to RestoreBridgedCalls now uses direct
jsonv converters on the tools subtree only, was four marshal/parse
passes over the whole history; history arg parsing is lazy),
ordered Zen body marshal 5.3 ms / 18,728 allocs -> 0.41 ms / 404
allocs (byte-append encoder instead of json.Encoder per scalar),
jsonv.Parse 0.95 ms -> 0.61 ms (native parser, encoding/json
fallback, fuzz-diffed). Benchmarks live in
`internal/server/ordered_bench_test.go` and
`internal/upstreams/transform_bench_test.go`.

## Differences vs the original upstream ([ihsan-ramadhan/bansos-router](https://github.com/ihsan-ramadhan/bansos-router))

The Go port also carries the jamesandrs fork improvements that
upstream does not have: Kilo rate-limit survival (pacing, explicit
`kiloModels`, optional `KILO_API_KEY`), retry/fallback settings,
[9router](https://github.com/decolua/9router)-style model combos with Combos-tab picker (min/min limits),
six independently toggled/levelled token-saver plugins (RTK,
Caveman, Ponytail, ADHD, Antislop), omp marketplace +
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
- **Plugins**: all six (RTK, Caveman, Ponytail, ADHD, Antislop)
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

Original repo [ihsan-ramadhan/bansos-router](https://github.com/ihsan-ramadhan/bansos-router) (its own docs): `npm i -g bansos-router` (Node >= 22.5),
`bansos start --bg`, `bansos setup <harness>`. Zen free gate checks
the client shape — the original daemon passes when run under **Bun**
(Bun TLS/header fingerprint); under plain Node it can be
rate-limited where Bun is not, so **Bun is required for Zen on the original repo** (install by npm per its docs, run with Bun).

Go version: no Node/Bun/npm at runtime — Zen wire parity (Bun
headers + uTLS ClientHello) is built into the binary.

```sh
curl -fsSL https://jamesandrs.github.io/bansos-router-go/install.sh | sh
bansos-go start --bg
bansos-go setup omp   # or: omp plugin marketplace add jamesandrs/bansos-router-go
                      #     omp plugin install pi-bansos-router@bansos
```
