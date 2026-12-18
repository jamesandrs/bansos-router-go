# Unit: src/upstreams/

Ported with go-anything, 2026-12-19, on a copy; TS repo untouched.

- `bridge`: 9 catalog functions ported. Stayed: buildUpstreams,
  createKiloUpstream, createLocalUpstream (env/function-typed) — land
  with the daemon unit.
- `record`: 722 cases, 28 real inputs (Kilo free/paid GLM, LLM7 tiers,
  Zen entries/seed models).
- `diff`: **722/722**. `fuzz --seed 7`: **284/284**. `gate`: **passed**.

Landed as `internal/upstreams` over `internal/jsonv`.
