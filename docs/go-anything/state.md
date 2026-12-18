# Unit: src/daemon/state.ts

Ported with go-anything, 2026-12-19. Bridge: 6 functions ported;
writeJsonAtomic/readJson stayed (env/generic). Record 87 cases
(fixture BANSOS_DIR), diff **87/87**, fuzz no fresh cases, gate **passed**.
Landed as `internal/state`.
