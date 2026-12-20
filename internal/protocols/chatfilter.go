package protocols

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ChatToolCallFilter is filterInjectedToolCallsTransform (TS
// src/daemon/server.ts): the raw chat SSE stream passes through, except
// tool calls the caller never declared. A bridged call (injected
// read/shell, apply_edit, an mcp__bansos__ alias, or a declared read
// whose path field needs renaming back) is buffered until its arguments
// are complete, then emitted once translated onto the caller's tool.
// An undeclared call that cannot be bridged is dropped when the caller
// declared no tools at all, and forwarded as-is otherwise. A
// finish_reason of "tool_calls" with nothing forwarded becomes "stop".
type ChatToolCallFilter struct {
	tools     *CallerTools
	verdict   map[chatCallIndex]bool
	bridged   map[chatCallIndex]*bridgedChatCall
	order     []chatCallIndex
	forwarded bool
	envelope  map[string]any
}

type chatCallIndex struct {
	value   float64
	present bool
}

type bridgedChatCall struct {
	id        string
	hasID     bool
	name      string
	args      strings.Builder
	translate Translator
}

// NewChatToolCallFilter builds a filter for one streamed chat reply.
// tools may be nil (caller declared none): every tool call is then
// undeclared and unbridgeable, so all are dropped, as in TS where
// callerToolsFromBody returns an empty set.
func NewChatToolCallFilter(tools *CallerTools) *ChatToolCallFilter {
	return &ChatToolCallFilter{
		tools:    tools,
		verdict:  map[chatCallIndex]bool{},
		bridged:  map[chatCallIndex]*bridgedChatCall{},
		envelope: map[string]any{},
	}
}

func (f *ChatToolCallFilter) flushBridged() string {
	if len(f.order) == 0 {
		return ""
	}
	toolCalls := []any{}
	for _, index := range f.order {
		b := f.bridged[index]
		id := b.id
		if !b.hasID {
			label := "undefined"
			if index.present {
				label = strconv.FormatInt(int64(index.value), 10)
			}
			id = fmt.Sprintf("call_%s_%s", label,
				strconv.FormatInt(time.Now().UnixMilli(), 36))
		}
		args := b.args.String()
		call := b.translate(args, id)
		fn := map[string]any{"name": b.name, "arguments": args}
		if args == "" {
			fn["arguments"] = "{}"
		}
		if call != nil {
			fn = map[string]any{"name": call.Name, "arguments": call.Arguments}
		}
		entry := map[string]any{"id": id, "type": "function", "function": fn}
		if index.present {
			entry["index"] = indexValue(index.value)
		}
		toolCalls = append(toolCalls, entry)
	}
	f.bridged = map[chatCallIndex]*bridgedChatCall{}
	f.order = nil
	f.forwarded = true
	payload, _ := json.Marshal(map[string]any{
		"id":      envelopeField(f.envelope, "id", "chatcmpl-bridge"),
		"object":  "chat.completion.chunk",
		"created": envelopeField(f.envelope, "created", time.Now().Unix()),
		"model":   envelopeField(f.envelope, "model", ""),
		"choices": []any{map[string]any{
			"index": 0, "delta": map[string]any{"tool_calls": toolCalls},
			"finish_reason": nil}},
	})
	return "data: " + string(payload) + "\n\n"
}

// Flush emits any buffered bridged calls at end of stream (the TS
// transform's flush). RewriteFrame already flushes on [DONE] and on a
// finish_reason frame, so this is usually empty.
func (f *ChatToolCallFilter) Flush() string { return f.flushBridged() }

func envelopeField(envelope map[string]any, key string, fallback any) any {
	if v, ok := envelope[key]; ok && v != nil {
		return v
	}
	return fallback
}

func indexValue(v float64) any {
	if v == float64(int64(v)) {
		return int64(v)
	}
	return v
}

func jsTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case float64:
		return t != 0
	}
	return true
}

// RewriteFrame filters one SSE frame (with or without its trailing
// blank line). Unchanged frames come back byte-identical; a flushed
// bridged call may prefix the returned frame.
func (f *ChatToolCallFilter) RewriteFrame(frame string) string {
	line := strings.TrimLeft(frame, " \t\r\n")
	if !strings.HasPrefix(line, "data:") {
		return frame
	}
	payload := strings.TrimSpace(line[len("data:"):])
	if payload == "[DONE]" {
		return f.flushBridged() + frame
	}
	if payload == "" {
		return frame
	}
	// Fast path: a plain content/reasoning delta needs no filtering.
	// Only tool_calls frames and finish frames can change anything
	// (bridged flush, finish_reason rewrite); envelope capture only
	// matters once a bridged call exists, which requires a parsed
	// tool_calls frame first. False positives just parse as before.
	if !strings.Contains(payload, `"tool_calls"`) &&
		!strings.Contains(payload, `"finish_reason":"`) &&
		!strings.Contains(payload, `"finish_reason": "`) {
		return frame
	}
	var root map[string]any
	if json.Unmarshal([]byte(payload), &root) != nil || root == nil {
		return frame
	}
	if jsTruthy(root["id"]) || jsTruthy(root["model"]) {
		f.envelope = map[string]any{
			"id": root["id"], "model": root["model"], "created": root["created"]}
	}
	choices, _ := root["choices"].([]any)
	if len(choices) == 0 {
		return frame
	}
	choice, _ := choices[0].(map[string]any)
	if choice == nil {
		return frame
	}
	changed := false

	delta, _ := choice["delta"].(map[string]any)
	if delta != nil {
		if calls, ok := delta["tool_calls"].([]any); ok {
			kept := []any{}
			for _, raw := range calls {
				tc, _ := raw.(map[string]any)
				index := chatCallIndex{}
				var fn map[string]any
				if tc != nil {
					if n, ok := tc["index"].(float64); ok {
						index = chatCallIndex{value: n, present: true}
					}
					fn, _ = tc["function"].(map[string]any)
				}
				if fn != nil {
					if name, ok := fn["name"].(string); ok {
						if _, seen := f.verdict[index]; !seen {
							own := f.tools.Has(name)
							rename := own && f.tools.RenameOwnArgs(name)
							f.verdict[index] = own && !rename
							var translate Translator
							switch {
							case rename:
								translate = func(args, _ string) *TranslatedCall {
									return f.tools.OwnArgs(name, args)
								}
							case own:
							default:
								translate = f.tools.Bridge(name)
							}
							if translate != nil {
								b := &bridgedChatCall{name: name, translate: translate}
								if id, ok := tc["id"].(string); ok {
									b.id, b.hasID = id, true
								}
								f.bridged[index] = b
								f.order = append(f.order, index)
							} else if !own && f.tools.Any() {
								f.verdict[index] = true
							}
						}
					}
				}
				if b := f.bridged[index]; b != nil && fn != nil {
					if args, ok := fn["arguments"].(string); ok {
						b.args.WriteString(args)
					}
				}
				if keep, seen := f.verdict[index]; !seen || keep {
					kept = append(kept, raw)
				}
			}
			if len(kept) > 0 {
				f.forwarded = true
			}
			if len(kept) != len(calls) {
				changed = true
				if len(kept) == 0 {
					delete(delta, "tool_calls")
				} else {
					delta["tool_calls"] = kept
				}
			}
		}
	}

	prefix := ""
	if jsTruthy(choice["finish_reason"]) {
		prefix = f.flushBridged()
		if prefix != "" && choice["finish_reason"] != "tool_calls" {
			choice["finish_reason"] = "tool_calls"
			changed = true
		}
	}
	if choice["finish_reason"] == "tool_calls" && !f.forwarded {
		choice["finish_reason"] = "stop"
		changed = true
	}
	if !changed {
		return prefix + frame
	}
	data, _ := json.Marshal(root)
	return prefix + "data: " + string(data) + "\n\n"
}
