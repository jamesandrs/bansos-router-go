# Unit: setup for all harnesses (hand port)

go-anything was attempted first and refused the entry points:
`findAdapter` / `applyAdapter` / `undoAdapter` / `runSetup` are
function-typed (adapter objects carrying `render`/`undo` closures) and
`runSetup` prints. The pure pieces were already gated and are reused
as-is: `adapters.BuildSetupContext`, `adapters.DshMergeProviders`
(internal/adapters) and the file writers `ApplyBlockWrite`,
`ApplyTomlBlockWrite`, `ApplyYamlBlockWrite`, `ApplyMergeWrite`,
`RemoveBlock`, `RemoveTomlBlock`, `StripJcodeDefaults`,
`RemoveContinueModels`, `DshEnsureDefaultModel`, `ParseJsonc`
(internal/cli).

Hand-ported 2026-12-19 into `internal/setup` from
`src/adapters/index.ts` (render/undo/undoKeys for all 13 harnesses:
claude-code, aider, opencode, codex, hermes, goose, openclaw, jcode,
9router, continue, cline, omp, dsh — `deepseek` stays an alias) and
`src/cli/setup.ts` (apply/undo dispatch, dsh profile splicing, continue
schema header, jcode kept-default note, target-file resolution, daemon
`/models` fetch with seeded fallback). `setup.Apply(harness, opts)` /
`setup.Undo(harness, opts)` return report lines instead of printing, so
the admin endpoint can call them; `cmd/bansos-go` `runSetup` is the CLI
front end (`--model` / `--models` / `--upstream` / `--dry-run` /
`--undo`, multiple harnesses, unknown ids list the supported set).

## Known gaps / deviations

- **9Router sqlite**: `~/.9router/db/data.sqlite` is not written. The TS
  uses `node:sqlite`; the Go port is stdlib-only with no SQLite driver
  (and cgo would break the Termux/static build), so only
  `~/.9router/db.json` is merged/undone. When the sqlite file exists,
  apply/undo report an error line saying so (not a counted failure,
  matching the TS `node:sqlite`-missing path). If 9Router reads the
  sqlite store, the bansos provider must be added/removed there by hand
  until a pure-Go sqlite writer lands.
- **jcode undo** removes both marker blocks (`[provider]` and
  `[providers.bansos]`); the TS only removes the first write's block and
  leaves the provider table behind. Markerless rewrites still fall back
  to `StripJcodeDefaults` (same for continue/`RemoveContinueModels`).
- **`--undo --dry-run`** reports without touching files; the TS ignores
  `--dry-run` under `--undo` and removes for real.
- Target resolution keeps the TS quirk: an existing candidate only
  redirects the write when its extension matches the default path's, so
  an existing `opencode.jsonc` does not stop `opencode.json` being
  created (undo still cleans both).

Verified locally: `go test ./internal/setup/` — apply + re-apply +
undo in a temp HOME for every harness, existing-config preservation,
claude tier mapping, model/upstream picks and their errors, dry-run,
dsh merge into an existing llm-pi-ai entry, 9router sqlite limitation,
daemon `/models` fetch and seeded fallback.
