# bansos-router-go

[![CI](https://github.com/jamesandrs/bansos-router-go/actions/workflows/ci.yml/badge.svg)](https://github.com/jamesandrs/bansos-router-go/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/jamesandrs/bansos-router-go)](https://github.com/jamesandrs/bansos-router-go/releases)
[![Go](https://img.shields.io/github/go-mod/go-version/jamesandrs/bansos-router-go)](go.mod)
[![License](https://img.shields.io/github/license/jamesandrs/bansos-router-go)](LICENSE)

Free, keyless coding models behind one local OpenAI/Anthropic-compatible
endpoint — a Go port of [bansos-router](https://github.com/ihsan-ramadhan/bansos-router) (via the jamesandrs fork improvements),
shipping as a single binary: **`bansos-go`**. No Node runtime needed,
including on Termux (Android arm64).

> **Status: v0.1.4 released (2026-12-26), device-tested on Termux.** All bridgeable
> modules were ported with [go-anything](https://github.com/boracomet/go-anything) (record/diff/fuzz/gate against
> the TS original — see [docs/go-anything/](docs/go-anything/)).
> Releases ship GoReleaser archives + checksums and Termux
> .deb/.pkg.tar.xz with flat apt/pacman repo indices as release assets.

## What it does

`bansos-go` runs a local daemon (default `127.0.0.1:17070`) that routes
chat requests across free model providers — [OpenCode](https://github.com/anomalyco/opencode) Zen, [Kilo](https://github.com/Kilo-Org/kilocode), LLM7,
OVHcloud, and local OpenAI-compatible endpoints — with automatic retry and
fallback when a provider rate-limits or goes down. Point any
OpenAI/Anthropic-compatible harness at it:

- `POST /v1/chat/completions` (OpenAI chat, streaming SSE)
- `POST /v1/responses` (OpenAI Responses)
- `POST /v1/messages` (Anthropic)
- `GET /v1/models`, `GET /health`
- Web dashboard for models, combos, activity, playground, logs, settings

## Improvements over the original fork

Carried over from the TS fork, where these were built and device-tested
before the port:

- **Kilo rate-limit survival** — free-model request pacing, same-model retry
  honoring `Retry-After`, explicit model allowlist (`kiloModels`) for
  dropped `:free` promos, optional `KILO_API_KEY` for paid models
  (explicit-request only, never failover targets), clear paid-gate errors,
  and `unavailable_model` failing over instead of dead-ending.
- **Retry & fallback settings** — max retries before fallback and max retry
  timeout, live-applied from the dashboard.
- **Model combos** ([9router](https://github.com/decolua/9router)-style) — named, ordered fallback lists requested
  as `combo/<name>`, edited in a dedicated Combos tab with a cross-provider
  model picker (search, provider filters, reorder). Combo limits follow the
  smallest member's context/output, like upstream [9router](https://github.com/decolua/9router).
- **Token-saver plugins** ([9router](https://github.com/decolua/9router)-style) — RTK tool-result compression,
  Caveman, Ponytail, I-have-ADHD, and Antislop. Every
  plugin toggles and levels (lite/full/ultra) independently and stacks;
  per-request opt-out via `x-bansos-plugins: off`.
- **omp-first integration** — [oh-my-pi](https://github.com/can1357/oh-my-pi)
  plugin installed from the in-repo marketplace
  (`omp plugin marketplace add jamesandrs/bansos-router-go`, then
  `omp plugin install pi-bansos-router@bansos`), full thinking-effort ladder
  up to `max`, and a model catalog that never shrinks to the partial
  startup seed list.

## Stack

- **Go** (stdlib `net/http`, `encoding/json`, `go:embed`), `CGO_ENABLED=0`
  static binary for linux/darwin/windows + android/arm64.
- **Dashboard**: existing Preact UI, built with **Vite+** (`vp`) running
  under the **Bun** runtime (Bun is also the package manager — no npm)
  and embedded into the binary.
- **omp plugin**: stays TypeScript; omp loads it directly via marketplace.
- **Releases**: GoReleaser on version tags only.

## Install

### Installation script (recommended)

Desktop (linux/darwin) and Termux (Android arm64) — auto-detects the
platform. On Termux it registers the bansos-router-go repository
(flat apt/pacman repo served from GitHub Releases; installer hosted
on [GitHub Pages](https://jamesandrs.github.io/bansos-router-go))
and installs `bansos-go`:

```sh
curl -fsSL https://jamesandrs.github.io/bansos-router-go/install.sh | sh
bansos-go --version
```

### omp plugin ([oh-my-pi](https://github.com/can1357/oh-my-pi))

Installs the `pi-bansos-router` extension from this repo's omp
marketplace, so omp talks to the local daemon:

```sh
omp plugin marketplace add jamesandrs/bansos-router-go
omp plugin install pi-bansos-router@bansos
```

Update the plugin later:

```sh
omp plugin marketplace update bansos
omp plugin upgrade pi-bansos-router@bansos
```

### Manual install — apt (.deb, Termux)

Download `bansos-go_<version>_aarch64.deb` from the
[latest release](https://github.com/jamesandrs/bansos-router-go/releases/latest),
then:

```sh
apt install ./bansos-go_<version>_aarch64.deb
```

### Manual install — termux-pacman

Download `bansos-go-<version>-1-aarch64.pkg.tar.xz` from the
[latest release](https://github.com/jamesandrs/bansos-router-go/releases/latest),
then:

```sh
pacman -U ./bansos-go-<version>-1-aarch64.pkg.tar.xz
```

Verify manual downloads against `SHA256SUMS-termux.txt` (Termux
packages) or `checksums.txt` (desktop archives) on the release.
Desktop archives (`bansos-go_<version>_<os>_<arch>.tar.gz`, `.zip`
for Windows) are on the same release page.

### Direct download (no repository registered)

The installer downloads the binary tarball directly and verifies its
checksum — on Termux no apt/pacman repository is registered, so
upgrades are manual:

```sh
curl -fsSL https://jamesandrs.github.io/bansos-router-go/install.sh | sh -s -- --direct
```

### Upgrade — apt (Termux)

```sh
apt upgrade bansos-go
```

### Upgrade — termux-pacman

```sh
pacman -Syu bansos-go
```

## Usage

```sh
bansos-go start --bg     # daemon + dashboard on 127.0.0.1:17070
bansos-go doctor
bansos-go models
bansos-go stop --all
```

Config lives in `~/.bansos/config.json`, format-compatible with the TS
version. Autostart is supported on Linux (systemd user unit), macOS
(launchd), and Windows (startup folder); **Android/Termux has no autostart**
— start `bansos-go` manually in your Termux session.

## Benchmarks & differences vs the original

Measured locally 2026-12-20, released v0.1.1 vs original (2026-12-21
component pass in docs/benchmarks.md; v0.1.4 released 2026-12-26)
[bansos-router](https://github.com/ihsan-ramadhan/bansos-router)
0.6.5 (npm + Bun, fresh config, loopback, medians of 3): cold start
51ms vs 112ms, `--version` 7.7ms vs 58ms, 12.9MB single binary vs
package + ~103MB Bun runtime, idle RSS 17MB vs 66MB,
`/v1/models` 0.27ms vs 0.35ms median and 9,099 vs 6,250 rps at
50 workers. Full table, method, and the
differences list (runtime, distribution, Termux CA/DoH, Zen wire
parity, plugins off by default, known limits):
[docs/benchmarks.md](docs/benchmarks.md). Rate-limit analyses:
[docs/zen-rate-limiting.md](docs/zen-rate-limiting.md),
[docs/kilo-rate-limiting.md](docs/kilo-rate-limiting.md).

## Development

Needs Go (version in `go.mod`) and Bun (dashboard/plugin tooling;
Bun only, no npm). Full guide: `CONTRIBUTING.md`.

```sh
bun run build:ui                  # dashboard -> internal/server/ui-dist (gitignored; workflows build it on demand)
gofmt -l cmd internal             # must print nothing
go vet ./... && go test ./...
go build -o bansos-go ./cmd/bansos-go
```

Porting is done module by module with [go-anything](https://github.com/boracomet/go-anything), parity-tested against
the TS implementation. See [PORTING.md](PORTING.md).

## License

[GPL-3.0-only](LICENSE), same as the original [bansos-router](https://github.com/ihsan-ramadhan/bansos-router).
