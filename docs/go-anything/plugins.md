# Unit: src/daemon/plugins.ts

Ported with go-anything (bridge → record → port → build → diff → fuzz →
gate), 2026-12-19, on a copy of jamesandrs/bansos-router; TS repo
untouched, nothing enabled there (see RULES.md).

- `bridge`: all five exports ported — `normalizePlugins`,
  `compressToolText`, `stylePrompts`, `pluginsOptedOut`, `applyPlugins`.
- `record`: 703 cases (123 threw: invalid RTK level, null body/headers),
  97% line coverage; 16 real inputs (all-plugins config, big/dup/error/
  JSON tool texts, opt-out headers, apply with system/tool/user messages).
- `diff`: **703/703 match** after fixing null body/headers to throw
  TypeError like the original.
- `fuzz --seed 7`: **585/585 fresh cases match**.
- `gate`: **passed** (behavior 703/703, held-out fresh+perturbed match;
  staticcheck not installed).

Landed as `internal/plugins`; `internal/config` delegates plugin
normalization to it. Prompt texts extracted verbatim from the TS source.
