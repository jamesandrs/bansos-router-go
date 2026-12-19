# Unit: src/upstreams/zen.ts (transform/headers)

2026-12-19: zen transform/headers were hand-ported (unexported in TS,
never bridged) and Zen 429'd on device while TS worked. Exported
wrappers in the go-anything copy, bridged, recorded 925 cases.
Diff vs existing Go logic found: (1) UA version divergence,
(2) **JSON key order lost** — Go map marshaling alphabetizes keys,
reordering fingerprint tool definitions vs TS insertion order,
(3) non-object body semantics. Transforms/headers otherwise match.
Fix in bansos-router-go: ordered JSON encoding for zen outbound,
UA restored to TS value. Remaining diffs are b3/traceparent random
values (node:crypto, not pinned by --pin-clock).
