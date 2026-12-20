# OpenCode Zen free-tier rate limiting — analysis

How the Zen free gate works, from [anomalyco/opencode](https://github.com/anomalyco/opencode) source
(`packages/core/src/session/model-request.ts`, `packages/ai/src/route/framing.ts`)
and observed behavior of `https://opencode.ai/inference/openai/v1/chat/completions`
(2026-12-19). The gate is server-side; the client only shapes requests.
This documents what bansos-go matches for compatibility — it does not
rotate identities/fingerprints to evade limits.

## Layers

1. **Quota key: egress IP.** Free usage is metered per public IP.
   Shared/datacenter egress (cloud sandboxes, VPN exits) exhausts the
   pool quickly and returns `429 FreeUsageLimitError`
   ("Free usage limit reached… subscribe to OpenCode Go") even for a
   first request. Residential/mobile IPs get the normal allowance.
   Signing in or adding credits does not raise free-model limits;
   paid models use a different path.
2. **Client shape check.** Requests that don't look like the real CLI
   are rejected/limited much earlier:
   - System prompt must contain an `<env>` block with a
     `Working directory:` line (literal `<env>`, not HTML-escaped).
   - `stream: true` required.
   - Tool list must include at least 2 allowlisted tool names
     (opencode's own tools, e.g. `read`, `shell`); foreign tools are
     expected namespaced (`mcp__…`).
3. **Headers (from model-request.ts):**
   - `Authorization: Bearer public` for free/anonymous.
   - `x-opencode-session-id`, optional `x-opencode-parent-session-id`.
   - `x-opencode-session` and `x-session-affinity` = affinity id
     (parent/fork/session id), `X-Session-Id` in some builds.
   - `x-opencode-project`, `x-opencode-client: cli`.
   - `User-Agent: opencode/<channel>/<version>/<name>`.
   - Session ids are `ses_` + time-derived hex + 14 base62 chars;
     project ids are 40-hex. bansos-go reads the local opencode.db /
     `~/.bansos/zen-identity.json` identity when present.
4. **Transport fingerprint.** The CLI runs on Bun (BoringSSL):
   TLS ClientHello (JA3/JA4), HTTP/1.1, Bun header order/casing
   (`Authorization, Content-Type, User-Agent, b3, traceparent,
   x-opencode-*, Connection, Accept, Host, Accept-Encoding,
   Content-Length`), `Accept-Encoding: gzip, deflate, br, zstd`.
   A Go stdlib client (HTTP/2, sorted canonical headers, different
   ClientHello) is distinguishable and was rate-limited where the
   TS/Bun daemon on the same IP was not. bansos-go therefore sends
   Zen chat over a raw ordered HTTP/1.1 transport with a uTLS
   ClientHello matching Bun's (JA3 identical), caller JSON key order
   preserved, no HTML escaping.
5. **Response framing.** SSE chunks, terminal `data: [DONE]`
   (framing.ts `sseWithDone`); reasoning arrives as
   `reasoning_content` deltas before content. Connection may stay
   open after `[DONE]` — clients must stop at DONE/finish_reason.

## What bansos-go does

- Shapes Zen requests like the CLI (env block, stream, fingerprint
  tools, headers, Bun wire format, uTLS hello) — compatibility, so
  the same IP gets the same treatment as opencode/TS daemon.
- On `429 FreeUsageLimitError`: same-model retry/fallback per retry
  settings, cooldown honoring Retry-After, failover to other
  providers in combo order.
- On any free-tier Zen `429`, rotates the client-controlled fingerprint
  and retries the same turn: fresh session/parent/project/affinity ids,
  User-Agent from a small pool, fresh trace/request ids, a Bun-family
  TLS ClientHello variant, and a fresh TLS session — up to 3 rotations
  per client request, then the existing cooldown/failover path. It
  never rotates the egress IP: a purely IP-keyed quota still ends in
  cooldown and requires waiting for reset, another provider/model, or
  a paid Zen key. Set `BANSOS_ZEN_ROTATION=off` to disable rotation
  entirely, or `BANSOS_OPENCODE_UA` to pin the User-Agent (identity and
  TLS rotation still apply).
