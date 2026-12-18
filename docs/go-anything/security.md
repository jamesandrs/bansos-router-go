# Unit: src/security/ (policy.ts + secret-guard.ts)

Ported with go-anything, 2026-12-19, on a copy; TS repo untouched.

- `bridge`: 10 exports ported; `assertBindAllowed` stayed (void return),
  implemented in internal/security from the same source.
- `record`: 1056 cases, 93% coverage, 40 real inputs (loopback/sensitive
  hosts, strict config, secret scan/redact).
- `diff`: **1056/1056** after fixing ::ffff: loopback and
  cross-provider-failover returning undefined when absent.
- `fuzz --seed 7`: **678/678**. `gate`: **passed**.
- RE2 lacks lookahead/backreferences: OpenAI-key negative lookahead,
  bare-assignment lookahead and private-key block backreference are
  emulated manually in the port.

Landed as `internal/security` with typed Config/Scan/Redact wrappers;
`internal/config` delegates security normalization to it.
