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
// level; error output, JSON documents and short results stay intact.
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
	if errorRE.MatchString(jsSlice(text, 0, 2_000)) {
		return text
	}
	out := ansiRE.ReplaceAllString(text, "")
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

var cavemanPrompts = map[string]string{
	"lite":  "Answer tersely: full sentences, but drop filler, hedging and pleasantries. Keep code, commands, paths and errors exact.",
	"full":  "Answer like a caveman: drop articles and filler, fragments are fine, pattern [thing] [action] [reason]. [next step]. Keep code, commands, paths, errors and URLs exact. Write security warnings and irreversible-action confirmations normally, then resume terse style.",
	"ultra": "Answer ultra-terse: abbreviate, use arrows for cause and effect, one line per idea where possible. Keep code, commands, paths, errors and URLs exact. Write security warnings and irreversible-action confirmations normally.",
}

var ponytailPrompts = map[string]string{
	"lite":  "Build what was asked, but name the lazier alternative when one exists. Prefer the smallest change that works.",
	"full":  "You are a lazy senior dev: the best code is code never written. Before adding code, climb the ladder: does it need to exist (YAGNI)? Does the codebase already do it? Does the standard library or platform do it? Does an existing dependency do it? Can it be one line? Only then write the minimal implementation. No unrequested abstractions, config, or refactoring. Never trade away validation, security, accessibility, or anything explicitly requested.",
	"ultra": "YAGNI extremist: deletion first. Ship the one-liner, reuse before writing, and challenge the rest of the requirement in the same response. No new abstractions or dependencies unless nothing existing can do it. Never trade away validation, security, or anything explicitly requested.",
}

var adhdPrompts = map[string]string{
	"lite":  "Shape output for a reader with ADHD: lead with the answer or next action, number multi-step work, cap lists at 5 items, no preamble or closing pleasantries.",
	"full":  "Shape output for a reader with ADHD: 1) first line is the next action or answer, not context; 2) number multi-step work, one bounded action per step; 3) restate state/progress each turn; 4) suppress tangents until the current issue is finished; 5) give concrete time estimates; 6) make completed work visible; 7) errors are matter-of-fact: location, cause, fix; 8) cap lists at 5 items per group; 9) end with one concrete next action; 10) no preamble, recap, or closing pleasantries.",
	"ultra": "Shape output for a reader with ADHD, strictly: first line is one doable action. Numbered steps only, max 5 per list, one idea per line. Restate progress in one line. Concrete time estimates. No tangents, preamble, recap, or closers. End with exactly one next action doable in under two minutes. Errors: location, cause, fix, no drama.",
}

var antislopPrompts = map[string]string{
	"lite":  "No AI slop: no filler phrases (delve, leverage, seamless, robust, cutting-edge, in today's fast-paced world), no generic placeholder code, no emoji in code or UI unless asked. Be specific: real names, real numbers, real examples.",
	"full":  "Antislop filter. Code: no placeholder/TODO stubs presented as done, no over-abstracted boilerplate, no comments restating the code, no defensive checks for impossible states, match the codebase's existing style and naming. UI: no purple/blue gradient hero, no glassmorphism cards, no generic SaaS landing layout, no stock icon rows; design for this product and content specifically. Copy: no delve/leverage/seamless/robust/elevate/unlock, no 'not just X, but Y', no rule-of-three padding, no em-dash chains; write plain, concrete sentences with specifics. If a choice is the default an AI would make, justify it or pick the specific one.",
	"ultra": "Antislop filter, strict. Before answering, scan your draft and delete or rewrite anything generic: filler vocabulary (delve, leverage, seamless, robust, elevate, unlock, harness, landscape, realm, pivotal), symmetrical three-item lists, 'not just X but Y', hedging stacks, and summary paragraphs that repeat the answer. Code: smallest specific implementation, no scaffolding, no TODOs, no restating comments, names from the domain not the pattern. UI: no gradient heroes, glass cards, bento grids, or icon-feature rows unless the product truly calls for it; layout, type and colour must come from this content. Copy: every sentence must carry a fact, decision, or instruction; cut the rest. Prefer the concrete, slightly opinionated choice over the safe average one, and say why in one line.",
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
