package server

import (
	"bytes"
	"encoding/json"
	"sort"
)

// orderedMarshal encodes JSON with JS insertion-order-like key order
// for the shapes the Zen gate fingerprints. Go maps marshal
// alphabetically, which reorders fingerprint tool definitions
// (type/function/name/description/parameters) and top-level body
// keys vs the TS daemon; the gate 429s that as FreeUsageLimitError.
var keyPriority = map[string]int{
	"model": 0, "messages": 1, "input": 1, "instructions": 2,
	"tools": 3, "tool_choice": 4, "stream": 5, "store": 6,
	"max_tokens": 7, "max_completion_tokens": 7, "max_output_tokens": 7,
	"temperature": 8, "top_p": 9, "reasoning_effort": 10, "reasoning": 10,
	"type": 0, "function": 1, "name": 2, "description": 3,
	"parameters": 4, "input_schema": 4, "properties": 5, "required": 6,
	"role": 0, "content": 1, "tool_calls": 2, "tool_call_id": 2,
	"id": 0, "path": 0, "offset": 1, "limit": 2,
	"command": 0, "workdir": 1, "timeout": 2, "background": 3,
}

func orderedMarshal(v any) []byte {
	var buf bytes.Buffer
	writeOrdered(&buf, v)
	return buf.Bytes()
}

func writeOrdered(buf *bytes.Buffer, v any) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.SliceStable(keys, func(i, j int) bool {
			pi, oki := keyPriority[keys[i]]
			pj, okj := keyPriority[keys[j]]
			if oki && okj {
				return pi < pj
			}
			if oki != okj {
				return oki
			}
			return keys[i] < keys[j]
		})
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			buf.Write(kb)
			buf.WriteByte(':')
			writeOrdered(buf, t[k])
		}
		buf.WriteByte('}')
	case []any:
		buf.WriteByte('[')
		for i, item := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeOrdered(buf, item)
		}
		buf.WriteByte(']')
	default:
		b, _ := json.Marshal(v)
		buf.Write(b)
	}
}
