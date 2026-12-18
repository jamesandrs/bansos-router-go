# Unit: src/protocols/

Ported with go-anything, 2026-12-19, on a copy; TS repo untouched.

- `bridge`: 17 functions ported. Stayed: AnthropicStreamEncoder,
  ResponsesStreamEncoder, parseResponsesTurn, toChatResponse,
  responsesToChatStream, readSseStream, callerToolsFromBody
  (class/function-typed) — land with the server unit.
- `record`: 2217 cases, 24 real inputs, `--pin-clock` for Date.now/
  Math.random ids.
- `diff`: **2217/2217**. `fuzz --seed 7`: **1176/1176**. `gate`: **passed**
  (one boundaries warn, staticcheck not installed).

Landed as `internal/protocols` over `internal/jsonv` (insertion-ordered
JSON value preserving key order/number literals); pinned clock/random
replaced with real time/rand.
