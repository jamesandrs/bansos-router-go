# Unit: src/daemon/rate-limit.ts

Ported with go-anything, 2026-12-19. Record 3946 class scenarios,
diff **3946/3946**, fuzz --seed 7 **1202/1202**, held-out 1203 match.
Gate behavior/held-out/size pass; recording+coverage checks fail on a
go-anything bug (class-only units: gate looks for "class" in Case.Extra,
parser puts it in Case.Class) — not a behavior failure. Landed as
`internal/ratelimit`.
