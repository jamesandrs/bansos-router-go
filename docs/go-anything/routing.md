# Unit: src/daemon/routing.ts

Ported with [go-anything](https://github.com/boracomet/go-anything)
(bridge → record → port → build → diff → fuzz → gate), 2026-12-19.
Original: jamesandrs/bansos-router `src/daemon/routing.ts`, worked on a
copy; the TS repo was not modified and no unit was enabled there
(see RULES.md).

- `bridge`: ported `normalizeCombos`, `comboId`. Stayed in the original:
  `defaultRouting`, `normalizeRetry`, `normalizeRouting` (class-typed
  signatures), `findCombo` (function-typed). `normalizeRetry` was carried
  into `internal/routing` alongside, verified by the config parity check;
  the rest land with their callers.
- `record`: 239 cases (generated + semantic/regex traps + 4 real inputs:
  glm-first combo, duplicate name, bad name, empty models). Coverage 50%
  of routing.ts+plugins.ts lines; uncovered lines are the stayed exports.
- `diff`: **239/239 cases match**.
- `fuzz --seed 7`: **133/133 fresh cases match**.
- `gate`: **passed** (gofmt, vet, test, unsafe, literals, recording,
  behavior 239/239, held-out 17 fresh + 50 perturbed match).
  staticcheck not installed, did not run.

Landed as `internal/routing` in this repo; `internal/config` delegates
retry/combo normalization to it.
