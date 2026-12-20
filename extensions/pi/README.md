# pi-bansos-router

Extension for [oh-my-pi (omp)](https://github.com/can1357/oh-my-pi) — and [pi](https://github.com/earendil-works/pi), whose extension format omp loads — connecting [bansos-router](https://github.com/ihsan-ramadhan/bansos-router) free, keyless coding models via the local daemon.

## Installation

### omp plugin — marketplace (recommended)

From this repo's [oh-my-pi](https://github.com/can1357/oh-my-pi)
marketplace (no tarball extraction):

```bash
omp plugin marketplace add jamesandrs/bansos-router-go
omp plugin install pi-bansos-router@bansos
```

### omp plugin — update

```bash
omp plugin marketplace update bansos
omp plugin upgrade pi-bansos-router@bansos
```

### omp plugin — local checkout

From a local checkout or an extracted release tarball:

```bash
omp plugin install /path/to/bansos-router-go/extensions/pi
```

### pi — npm

[pi](https://github.com/earendil-works/pi) loads the same package:

```bash
pi install npm:pi-bansos-router
```

### pi — local checkout

```bash
pi install /path/to/bansos-router-go/extensions/pi
```

## Features

- Registers the `bansosr` provider in omp/pi. The daemon address comes from
  `~/.bansos/state.json`, so an auto-bumped port (17070 -> 17071 when 17070 is
  taken) is picked up instead of assumed.
- Fetches the live free-model list from the daemon and caches it in
  `~/.bansos/pi-models.json`. Loading retries the daemon + catalog with
  backoff (30 s budget) instead of falling back to a predefined model list:
  a fresh daemon serves only its pinned seed until the first live refresh
  lands, so the extension polls until the catalog is ready, then keeps
  retrying in the background (up to 10 min) and re-registers the provider
  when the live list arrives. The cache covers the wait when one exists.
  Model names carry their upstream (`Big Pickle (Zen)`), and vision models
  are registered with image input.
- Spawns the daemon on demand if it is offline (`bansos-go start --bg`).
- On quit, stops only the daemon it started itself: a daemon you were already
  running is left alone.
- `/bansosr` retries starting the daemon and fetching the catalog,
  re-registers the provider with the live list/port, and reports router
  health, the active model count, relay state, and any newer
  bansos-router-go release.
- In strict mode only models from allowlisted upstreams are registered, since
  the daemon's `/v1/models` leaves the others out.
