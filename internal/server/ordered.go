package server

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strconv"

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
	return appendOrdered(make([]byte, 0, 4096), v)
}

func orderedCap(hint int) int {
	if hint < 4096 {
		return 4096
	}
	if hint > 1<<20 {
		return 1 << 20
	}
	return hint + 4096
}

// appendOrdered is writeOrdered on a byte slice: the old version built
// a json.Encoder + bytes.Buffer per key and per scalar, which was
// ~19k allocations / ~5ms on a 180KB chat history. Strings go through
// jsonv.AppendString (fuzz-diffed byte-identical to encoding/json
// with SetEscapeHTML(false)); only rare scalar types fall back to
// encoding/json so float formatting stays identical.
func appendOrdered(dst []byte, v any) []byte {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, func(a, b string) int {
			pa, oka := keyPriority[a]
			pb, okb := keyPriority[b]
			if oka && okb {
				if pa != pb {
					return pa - pb
				}
			} else if oka != okb {
				if oka {
					return -1
				}
				return 1
			}
			switch {
			case a < b:
				return -1
			case a > b:
				return 1
			}
			return 0
		})
		dst = append(dst, '{')
		for i, k := range keys {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = jsonv.AppendString(dst, k)
			dst = append(dst, ':')
			dst = appendOrdered(dst, t[k])
		}
		return append(dst, '}')
	case []any:
		dst = append(dst, '[')
		for i, item := range t {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendOrdered(dst, item)
		}
		return append(dst, ']')
	case string:
		return jsonv.AppendString(dst, t)
	case bool:
		return strconv.AppendBool(dst, t)
	case nil:
		return append(dst, "null"...)
	case json.Number:
		return append(dst, t.String()...)
	case int:
		return strconv.AppendInt(dst, int64(t), 10)
	case int64:
		return strconv.AppendInt(dst, t, 10)
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return append(dst, "null"...)
		}
		return append(dst, data...)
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
func orderedMarshalWithOrder(b map[string]any, order []string, hint int) []byte {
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

	dst := make([]byte, 0, orderedCap(hint))
	dst = append(dst, '{')
	for i, k := range keys {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = jsonv.AppendString(dst, k)
		dst = append(dst, ':')
		dst = appendOrdered(dst, b[k])
	}
	return append(dst, '}')
}
