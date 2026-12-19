package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sort"

	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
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
			var kb bytes.Buffer
			kenc := json.NewEncoder(&kb)
			kenc.SetEscapeHTML(false)
			_ = kenc.Encode(k)
			buf.Write(bytes.TrimRight(kb.Bytes(), "\n"))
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
		var tmp bytes.Buffer
		enc := json.NewEncoder(&tmp)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(v)
		buf.Write(bytes.TrimRight(tmp.Bytes(), "\n"))
	}
}

// ---- caller top-level key order (TS preserves insertion order) ----

type bodyKeyOrderCtx struct{}

// withBodyKeyOrder records sanitized body's top-level key order on
// the request so forward() can emit zen bodies in caller order.
// stream_options is appended by handlers after sanitize (TS does
// the same), so it goes last when stream is on and it was absent.
func withBodyKeyOrder(r *http.Request, sanitized jsonv.Value, stream bool) {
	order := []string{}
	seen := map[string]bool{}
	for _, m := range sanitized.Members() {
		if !seen[m.Key] {
			seen[m.Key] = true
			order = append(order, m.Key)
		}
	}
	if stream && !seen["stream_options"] {
		order = append(order, "stream_options")
	}
	*r = *r.WithContext(context.WithValue(r.Context(), bodyKeyOrderCtx{}, order))
}

func bodyKeyOrder(r *http.Request) []string {
	order, _ := r.Context().Value(bodyKeyOrderCtx{}).([]string)
	return order
}

// appendedKeyOrder is the order zen transforms append absent keys:
// chat sets stream then tools; responses sets max_output_tokens,
// store, stream, tools. Combined sequence covers both (a key
// already in caller order keeps its caller position).
var appendedKeyOrder = []string{
	"max_output_tokens", "store", "stream", "tools", "stream_options",
}

// orderedMarshalWithOrder emits top-level keys in caller order,
// then transform-appended keys in append order, then any remaining
// keys alphabetically. Nested objects use writeOrdered priorities.
func orderedMarshalWithOrder(b map[string]any, order []string) []byte {
	if len(order) == 0 {
		return orderedMarshal(b)
	}
	keys := []string{}
	seen := map[string]bool{}
	for _, k := range order {
		if _, ok := b[k]; ok && !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	for _, k := range appendedKeyOrder {
		if _, ok := b[k]; ok && !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	rest := []string{}
	for k := range b {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	keys = append(keys, rest...)

	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		var kb bytes.Buffer
		kenc := json.NewEncoder(&kb)
		kenc.SetEscapeHTML(false)
		_ = kenc.Encode(k)
		buf.Write(bytes.TrimRight(kb.Bytes(), "\n"))
		buf.WriteByte(':')
		writeOrdered(&buf, b[k])
	}
	buf.WriteByte('}')
	return buf.Bytes()
}
