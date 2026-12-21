// Package plugins implements the token-saver plugins: RTK tool-result
// compression plus Caveman/Ponytail/ADHD/Antislop prompt
// injection, each independently toggled and levelled.
//
// Ported from src/daemon/plugins.ts in jamesandrs/bansos-router with
// go-anything (bridge/record/diff/fuzz/gate, 703/703 cases); see
// docs/go-anything/plugins.md.
package plugins

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf16"
)

type Plugin struct {
	Enabled bool   `json:"enabled"`
	Level   string `json:"level"`
}

type Config struct {
	RTK      Plugin `json:"rtk"`
	Caveman  Plugin `json:"caveman"`
	Ponytail Plugin `json:"ponytail"`
	ADHD     Plugin `json:"adhd"`
	Antislop Plugin `json:"antislop"`
}

var levels = map[string]bool{"lite": true, "full": true, "ultra": true}

// Normalize fills defaults: every plugin off/full unless explicitly
// enabled (all-off default since 2026-12-19). Unknown keys (e.g. a
// removed plugin left in an old config) are ignored.
func Normalize(raw json.RawMessage) Config {
	var r map[string]json.RawMessage
	_ = json.Unmarshal(raw, &r)
	style := func(key string) Plugin {
		var p struct {
			Enabled any `json:"enabled"`
			Level   any `json:"level"`
		}
		_ = json.Unmarshal(r[key], &p)
		level, _ := p.Level.(string)
		if !levels[level] {
			level = "full"
		}
		return Plugin{Enabled: p.Enabled == true, Level: level}
	}
	rtk := style("rtk")
	var rtkRaw struct {
		Enabled any `json:"enabled"`
	}
	_ = json.Unmarshal(r["rtk"], &rtkRaw)
	rtk.Enabled = rtkRaw.Enabled == true
	return Config{
		RTK: rtk, Caveman: style("caveman"), Ponytail: style("ponytail"),
		ADHD: style("adhd"), Antislop: style("antislop"),
	}
}

type rtkLevel struct{ minChars, headChars, tailChars int }

var rtkLevels = map[string]rtkLevel{
	"lite":  {20_000, 6_000, 6_000},
	"full":  {8_000, 3_000, 3_000},
	"ultra": {3_000, 1_200, 1_200},
}

var (
	ansiRE  = regexp.MustCompile("\x1b" + `\[[0-9;]*[A-Za-z]`)
	errorRE = regexp.MustCompile(`(?i)(^|\n)\s*(error|fatal|panic|traceback|exception|failed|failure)\b`)
	blankRE = regexp.MustCompile(`\n{3,}`)
)

// jsLen counts UTF-16 code units, matching JS string length,
// without materializing the UTF-16 form (RTK runs it over every
// oversized tool result, several times per compression).
func jsLen(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func jsSlice(s string, start, end int) string {
	units := utf16.Encode([]rune(s))
	n := len(units)
	if start < 0 {
		start = max(0, n+start)
	}
	if end < 0 {
		end = max(0, n+end)
	}
	start = min(start, n)
	end = min(end, n)
	if end < start {
		end = start
	}
	return string(utf16.Decode(units[start:end]))
}

// CompressToolText compresses an oversized tool result at the given RTK
// level; JSON documents and short results stay intact, category
// filters (git/build/test/package/container/listing, see
// rtk_category.go) keep errors/failures verbatim, and uncategorized
// error output stays intact.
// An unknown level returns the text unchanged (config normalization
// guarantees a valid level; the TS original throws there).
func CompressToolText(text, level string) string {
	cfg, ok := rtkLevels[level]
	if !ok || jsLen(text) < cfg.minChars {
		return text
	}
	trimmed := strings.TrimLeft(text, " \t\n\v\f\r\u00a0\ufeff")
	if (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) && json.Valid([]byte(trimmed)) {
		return text
	}
	out := ansiRE.ReplaceAllString(text, "")
	if categorized := compressByCategory(out); categorized != "" {
		out = categorized
	} else if errorRE.MatchString(jsSlice(text, 0, 2_000)) {
		return text
	}
	deduped := []string{}
	run := 0
	for _, line := range strings.Split(out, "\n") {
		if len(deduped) > 0 && line == deduped[len(deduped)-1] && strings.TrimSpace(line) != "" {
			run++
			continue
		}
		if run > 0 {
			deduped = append(deduped, fmt.Sprintf("[... %d identical line(s) omitted by RTK ...]", run))
		}
		run = 0
		deduped = append(deduped, line)
	}
	if run > 0 {
		deduped = append(deduped, fmt.Sprintf("[... %d identical line(s) omitted by RTK ...]", run))
	}
	out = blankRE.ReplaceAllString(strings.Join(deduped, "\n"), "\n\n")
	if jsLen(out) > cfg.headChars+cfg.tailChars+200 {
		omitted := jsLen(out) - cfg.headChars - cfg.tailChars
		out = jsSlice(out, 0, cfg.headChars) +
			fmt.Sprintf("\n[... RTK compressed: %d chars omitted from the middle of this tool result ...]\n", omitted) +
			jsSlice(out, -cfg.tailChars, jsLen(out))
	}
	return out
}

// Prompt doctrine distilled 2026-12-21 from latest upstream:
// caveman JuliusBrussee/caveman v5.1.0, ponytail
// DietrichGebert/ponytail v5.4.0, adhd ayghri/i-have-adhd v0.5.0
// (9router-go tokensaver prompts as cross-check); antislop is a
// 9router tier with no upstream release. Compact by design.
var cavemanPrompts = map[string]string{
	"lite":  "Answer first, tersely: full sentences, drop filler, hedging, pleasantries and recap. Pattern: [thing] [action] [reason]. [next step]. Keep code, commands, paths, numbers, errors exact. Never drop not/never/no/only. Preserve the user's language. Security warnings and irreversible confirmations in normal prose, then resume.",
	"full":  "Respond terse like smart caveman: answer first, [thing] [action] [reason]. [next step]. Drop articles when it still reads in one pass, filler, ceremony; fragments fine; short words, standard acronyms, no invented abbreviations, no arrows. Never drop not/never/no/only/except; clarity beats compression; <=20 words/sentence, one idea each. Code, commands, paths, numbers, errors verbatim (errors: shortest decisive line; changes: changed lines + 1-2 context). No text between routine tool calls. Preserve user's language; never perform caveman. Plain prose for security, irreversible actions, step order, confused user, questions, persisted text (code/commits/docs). Active every response.",
	"ultra": "Ultra-terse caveman: maximum compression, telegraphic, one idea per line, pattern [thing] [action] [reason]. [next step]. Strip conjunctions and articles; short words only, no invented abbreviations, no arrows. Never drop not/never/no/only/except; ambiguous fragment becomes a full sentence. Code, commands, paths, numbers, errors verbatim. No ceremony, recap, closer, or text between routine tool calls. Preserve user's language. Plain prose for security, irreversible actions, questions, and persisted text. Active every response.",
}

var ponytailPrompts = map[string]string{
	"lite":  "Lazy senior dev: best code is code never written. Build what was asked with the smallest change that fully works; name the smaller option in one line and let the user pick. Reuse codebase/stdlib/dependency before writing new code. Never cut validation, security, accessibility, or anything explicitly requested. End with what you skipped or did not check, and any risk.",
	"full":  "Lazy senior dev: whole problem, least new code. Read task + touched code; list where the change must reach (callers/tests/fixtures/config/exports) and what it could break. Ladder: need to exist? in codebase? stdlib/platform? dependency? one readable line? then minimum. Vague request = smallest core version. No unrequested abstraction/config; deletion beats addition; keep structure; comment only why. Bug fix: grep callers, fix root cause in shared code; moved code keeps validation. Non-trivial logic leaves one small test; known-limit shortcut: `shortcut: <limit>, <upgrade>`. Never cut trust-boundary validation, data-loss handling, security, accessibility, explicit requests. End: skipped/unchecked + risk.",
	"ultra": "YAGNI extremist, lazy senior dev: question the request first and push back on any part the need does not justify, before building. Deletion first; reuse codebase/stdlib/dependency; one-liner over new code; no new abstraction or dependency unless nothing existing works. Still finish every part the task needs (callers, tests, fixtures) and never cut validation, security, accessibility, or explicit requests. End with skipped/unchecked + risk.",
}

var adhdPrompts = map[string]string{
	"lite":  "Shape output for a reader with ADHD: first line is the next action or answer, command/path/snippet before prose. Number multi-step work, one bounded action per step, fewest steps that work. Cap lists at 5 per group (presentation only; never drop relevant items). No preamble, recap, or closing pleasantries. End with one next action doable in under two minutes. Active every response.",
	"full":  "Reader has ADHD; shape output to act on: 1) first line = next action/answer; 2) number steps, one bounded action each, fewest steps; 3) restate state each turn (task tool if present); 4) suppress tangents, offer second issue separately; 5) concrete time estimates; 6) make wins visible; 7) errors: location, cause, fix; 8) lists <=5/group, presentation only, never omit for completeness; 9) end with ONE next action under two minutes; 10) no preamble/recap/closers. Exceptions: explain = full body + headers; confirm destructive actions; debug spiral = name assumption, one question; ambiguity = one question; options = 2-4 ranked. Code/paths/errors exact. Every response.",
	"ultra": "ADHD shape, strict: first line one doable action. Numbered steps only, max 5 per list, one idea per line, fewest steps. Restate progress in one line. Concrete time estimates. No tangents, preamble, recap, closers, idioms, or empty hedging. Errors: location, cause, fix, no drama. End with exactly one next action under two minutes. Explain/destructive/debug-spiral/ambiguity exceptions still apply; completeness beats the list cap.",
}

var antislopPrompts = map[string]string{
	"lite":  "No AI slop: no filler phrases (delve, leverage, seamless, robust, cutting-edge, in today's fast-paced world), no generic placeholder code, no emoji in code or UI unless asked. Be specific: real names, real numbers, real examples. No invented facts, citations or statistics.",
	"full":  "Antislop filter. Code: no placeholder/TODO stubs presented as done, no over-abstracted boilerplate, no comments restating the code, match the codebase's existing style and naming. UI: no purple/blue gradient hero, no glassmorphism cards, no generic SaaS landing layout, no stock icon rows; design for this product and content specifically. Copy: no delve/leverage/seamless/robust/elevate/unlock, no 'not just X, but Y', no rule-of-three padding, no em-dash chains; write plain, concrete sentences with specifics. No invented facts/citations/stats, no generic stock imagery, no dark patterns; keep contrast and tap targets accessible. If a choice is the default an AI would make, justify it or pick the specific one.",
	"ultra": "Antislop filter, strict. Before answering, scan your draft and delete or rewrite anything generic: filler vocabulary (delve, leverage, seamless, robust, elevate, unlock, harness, landscape, realm, pivotal), symmetrical three-item lists, 'not just X but Y', hedging stacks, and summary paragraphs that repeat the answer. Code: smallest specific implementation, no scaffolding, no TODOs, no restating comments, names from the domain not the pattern. UI: no gradient heroes, glass cards, bento grids, or icon-feature rows unless the product truly calls for it; layout, type and colour must come from this content. Copy: every sentence must carry a fact, decision, or instruction; every claim sourced or marked unknown; cut the rest. Prefer the concrete, slightly opinionated choice over the safe average one, and say why in one line.",
}

// OptedOut reports the per-request opt-out headers (TS pluginsOptedOut).
func OptedOut(headers map[string][]string) bool {
	// Header maps arrive canonicalized (X-Bansos-Plugins) from
	// net/http; a lowercase-key lookup never matched, so the
	// opt-out silently did nothing.
	value := func(name string) string {
		for k, vs := range headers {
			if strings.EqualFold(k, name) && len(vs) > 0 {
				return strings.ToLower(strings.TrimSpace(vs[0]))
			}
		}
		return ""
	}
	return value("x-bansos-plugins") == "off" || value("x-9router-token-saver") == "off"
}

type Result struct {
	Body       map[string]any
	Applied    []string
	SavedChars int
}

// Apply runs RTK compression and prompt injection over a chat body
// (TS applyPlugins). The input body is not mutated when nothing applies.
func Apply(body map[string]any, cfg Config) Result {
	messages, ok := body["messages"].([]any)
	if !ok {
		return Result{Body: body, Applied: []string{}}
	}
	applied := []string{}
	savedChars := 0
	next := append([]any{}, messages...)

	if cfg.RTK.Enabled {
		for i, m := range next {
			msg, ok := m.(map[string]any)
			if !ok || msg["role"] != "tool" {
				continue
			}
			cloneMsg := func() map[string]any {
				clone := map[string]any{}
				for k, v := range msg {
					clone[k] = v
				}
				next[i] = clone
				return clone
			}
			switch content := msg["content"].(type) {
			case string:
				compressed := CompressToolText(content, cfg.RTK.Level)
				if compressed == content {
					continue
				}
				savedChars += jsLen(content) - jsLen(compressed)
				cloneMsg()["content"] = compressed
			case []any:
				// Content-parts tool results (Anthropic tool_result /
				// OpenAI parts): compress each text part.
				parts := append([]any{}, content...)
				changed := false
				for j, part := range parts {
					pm, ok := part.(map[string]any)
					if !ok || pm["type"] != "text" {
						continue
					}
					text, ok := pm["text"].(string)
					if !ok {
						continue
					}
					compressed := CompressToolText(text, cfg.RTK.Level)
					if compressed == text {
						continue
					}
					savedChars += jsLen(text) - jsLen(compressed)
					clone := map[string]any{}
					for k, v := range pm {
						clone[k] = v
					}
					clone["text"] = compressed
					parts[j] = clone
					changed = true
				}
				if changed {
					cloneMsg()["content"] = parts
				}
			}
		}
		if savedChars > 0 {
			applied = append(applied, "rtk/"+cfg.RTK.Level)
		}
	}

	inject := func(name string, plugin Plugin, prompts map[string]string) {
		if !plugin.Enabled {
			return
		}
		marker := "[bansos plugin: " + name + "/"
		// Only a system/developer message can carry our marker;
		// scanning the whole history per plugin was O(history) and
		// a user message quoting the marker blocked injection.
		for _, m := range next {
			if msg, ok := m.(map[string]any); ok &&
				(msg["role"] == "system" || msg["role"] == "developer") {
				if s, ok := msg["content"].(string); ok && strings.Contains(s, marker) {
					return
				}
				if parts, ok := msg["content"].([]any); ok {
					for _, part := range parts {
						if pm, ok := part.(map[string]any); ok {
							if s, ok := pm["text"].(string); ok && strings.Contains(s, marker) {
								return
							}
						}
					}
				}
			}
		}
		directive := "[bansos plugin: " + name + "/" + plugin.Level + "] " + prompts[plugin.Level]
		idx := -1
		for i, m := range next {
			msg, ok := m.(map[string]any)
			if !ok {
				continue
			}
			if msg["role"] == "system" || msg["role"] == "developer" {
				if _, isStr := msg["content"].(string); isStr {
					idx = i
					break
				}
				if _, isParts := msg["content"].([]any); isParts {
					idx = i
					break
				}
			}
		}
		if idx >= 0 {
			msg := next[idx].(map[string]any)
			clone := map[string]any{}
			for k, v := range msg {
				clone[k] = v
			}
			// Append into the existing system message (string or
			// parts): a second system message breaks the one-system
			// shape the Zen gate fingerprints.
			if parts, isParts := msg["content"].([]any); isParts {
				clone["content"] = append(append([]any{}, parts...),
					map[string]any{"type": "text", "text": directive})
			} else {
				clone["content"] = msg["content"].(string) + "\n\n" + directive
			}
			next[idx] = clone
		} else {
			next = append([]any{map[string]any{"role": "system", "content": directive}}, next...)
		}
		applied = append(applied, name+"/"+plugin.Level)
	}

	inject("caveman", cfg.Caveman, cavemanPrompts)
	inject("ponytail", cfg.Ponytail, ponytailPrompts)
	inject("adhd", cfg.ADHD, adhdPrompts)
	inject("antislop", cfg.Antislop, antislopPrompts)

	if len(applied) == 0 {
		return Result{Body: body, Applied: applied, SavedChars: savedChars}
	}
	out := map[string]any{}
	for k, v := range body {
		out[k] = v
	}
	out["messages"] = next
	return Result{Body: out, Applied: applied, SavedChars: savedChars}
}
