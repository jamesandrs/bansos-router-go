# pi-bansos-router

Extension for [oh-my-pi (omp)](https://github.com/can1357/oh-my-pi) — and [pi](https://github.com/earendil-works/pi), whose extension format omp loads — connecting [bansos-router](https://github.com/ihsan-ramadhan/bansos-router) free, keyless coding models via the local daemon.

## Installation

oh-my-pi (omp):

```bash
# from this repo's omp marketplace (no tarball extraction):
omp plugin marketplace add jamesandrs/bansos-router-go
omp plugin install pi-bansos-router@bansos
# updates later:
omp plugin marketplace update bansos
omp plugin upgrade pi-bansos-router@bansos
# or from a local checkout / release tarball:
omp plugin install /path/to/bansos-router-go/extensions/pi
```

pi loads the same package:

```bash
pi install npm:pi-bansos-router
pi install /path/to/bansos-router-go/extensions/pi
```

## Features

- Registers the `bansosr` provider in omp/pi. The daemon address comes from
  `~/.bansos/state.json`, so an auto-bumped port (17070 -> 17071 when 17070 is
  taken) is picked up instead of assumed.
- Fetches the live free-model list from the daemon (5 s timeout, one retry
  while a fresh daemon seeds its catalog) and caches it in
  `~/.bansos/pi-models.json`. When the daemon cannot be reached it uses that
  cache, and only falls back to the bundled snapshot if no catalog was ever
  cached. Model names carry their upstream (`Big Pickle (Zen)`), and vision
  models are registered with image input.
- Spawns the daemon on demand if it is offline (`bansos start --bg`).
- On quit, stops only the daemon it started itself: a daemon you were already
  running is left alone.
- `/bansosr` reports router health, the active model count and relay state,
  says so explicitly if the daemon has moved to a different port than this
  session registered, and mentions a newer extension version on npm.
- In strict mode only models from allowlisted upstreams are registered, since
  the daemon's `/v1/models` leaves the others out.
