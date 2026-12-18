# Gaps B: admin restart/autostart/adapters-apply + doctor/update (hand port)

go-anything was attempted first and refused these units, so they were
ported by hand against the TS spec in `jamesandrs/bansos-router`
(read-only):

- `src/daemon/admin.ts` — refused (function members on `AdminOptions`,
  e.g. `restart?: () => void`).
- `src/cli/autostart.ts` — refused (`AutostartEnv.run` is a function
  member; env-object module shape).
- `src/cli/doctor.ts` — `harnessStatuses` was already gated into
  `internal/cli` (`cli.HarnessStatuses`); `runDoctor` itself is CLI
  printing, not ported here.

## What landed

### POST /bansos/restart (`internal/server/admin.go`, `server.go`)

TS semantics: 501 `this daemon cannot restart itself` without a hook;
saved port/bind adopted unless pinned by CLI flags; moving to a taken
port/bind is 409 `port <p> on <bind> is already in use; pick another
port and save again`; otherwise 202 `{restarting, port, bind}` and the
restart runs after the response (TS `AdminResult.after`).

Hook design: `Options.Restart func()` injectable (tests never restart
the test process), `Options.NoRestart` forces 501, and with neither
set the hook defaults **on only when the process argv is `daemon` or
foreground `start`** — `cmd/bansos-go/main.go` passes no hook, so this
detection is what makes restart work in the real daemon while keeping
library/test processes at 501. `configView` now reports
`canRestart: hook != nil` and real `flags.port/bind` (inferred from
argv, or `Options.PortFlag/BindFlag/RequestedPort`).

Default hook re-execs self: `syscall.Exec` on unix (same pid, so
systemd/launchd supervision and `state.json` stay valid; Go listeners
are close-on-exec so the port frees), spawn+exit on Windows
(`restart_unix.go` / `restart_windows.go`). Re-exec argv is
`daemon [--port N] [--bind B] [--unsafe-allow-non-loopback] --bg-child`
with port/bind present only when flag-pinned, so a saved port/bind
change takes effect. Rapid double-posts are deduped while a restart
is in flight. Verified live: POST restart on a real daemon returned
202, healthz came back with uptime reset and the same pid.

Known limit: the server is not told the actual bound port after
main's busy-port increment, so `runningPort` is the requested port
(TS `requestedPort`); if main later passes `Options.RequestedPort`
plus the bound port, the 202 body can name the bound one.

### GET/POST /bansos/autostart (`internal/autostart`)

Full TS port of `autostartStatus/enableAutostart/disableAutostart/
restartManaged/renderAutostart/autostartPath` as
`GetStatus/Enable/Disable/RestartManaged/Render/Path` over an
injectable `Env{Platform, Home, AppData, UID, Command, Run}`.
Platforms: systemd (Linux), launchd (darwin), startup-folder (win32);
anything else — **Android/Termux included** — reports
`supported:false, manager:null, reason:"starting at login is not
supported on android"`, enable errors (endpoint: 409), disable still
returns status, matching TS. Endpoint POST requires `{enabled:bool}`
(400 otherwise) and enables with `startNow=false` since the daemon
already runs. The Go binary is the daemon, so `DefaultEnv().Command`
is `[exe]` where TS needed `[bun, script]`; renderers append `daemon`
(systemd/launchd) or `start --bg` (startup folder) as in TS.

Note: `cmd/bansos-go/main.go` still has its own inline autostart CLI
(sibling-owned, not edited here). It can adopt this package later;
doing so changes its unit/plist/cmd contents to the TS-exact renders
above (quoting, `RestartSec=5`, PATH env, KeepAlive, `start --bg`).

### POST /bansos/adapters/apply (`internal/server/admin.go`)

TS `applySetup` validation and response shape: `{id}` (plus a
`{harness}` alias), 400 missing id, 404 unknown harness (13 known
ids), model resolve + strict-mode servable check, `models`/`upstreams`
list validation, `adapters.BuildSetupContext` errors as 400, then
200 `{ok, lines:[{kind,text}], harness:<status>}`.

The full setup engine (`src/cli/setup.ts` applyAdapter/undoAdapter +
adapter renders) is not ported yet — `internal/adapters` exports only
`BuildSetupContext`/`DshMergeProviders`, `internal/cli` exports the
file writers. So the endpoint delegates to the package-level
`server.ApplySetupHook func(SetupRequest) ([]SetupLine, int, error)`
when set (the future `internal/setup` unit or main can wire it), and
otherwise runs a built-in minimal **omp** writer:
`cli.ApplyYamlBlockWrite` / `cli.RemoveBlock` on
`~/.omp/agent/models.yml` with the TS ompAdapter discovery block.
Other harnesses get 501 `setup for harness "<id>" is not implemented
in this build yet; supported: omp`.

### GET /bansos/doctor + /bansos/status update

Doctor now returns real `update` (`update.CheckUpdate`, version from
`Options.Version`) and `harnesses` (`cli.HarnessStatuses`) instead of
`null`/`[]`. Status spreads in `update` from `update.PeekUpdate`
(cached info only, background refresh inside PeekUpdate) when known,
omitted when null — TS `server.ts` shape; there is no separate notice
string in the payload (`update.UpdateNotice` is for CLI printing).
Both update calls and harness statuses are injectable fields on
`Server` so tests stay offline.

## Tests

`internal/autostart/autostart_test.go` (android unsupported, systemd
lifecycle/unavailable/enable-failure, launchd + startup-folder
render/parse, RestartManaged, quoting round-trip) and
`internal/server/admin_gaps_test.go` (restart 501/202/409/flag-pinned,
autostart endpoint android + systemd, doctor/status update,
adapters/apply omp apply/undo/idempotent, validation matrix, hook
delegation, strict-blocked model). `go vet` + `go test` (+ `-race`
on the new tests) green for both packages; cross-builds for
windows and android/arm64 pass.
