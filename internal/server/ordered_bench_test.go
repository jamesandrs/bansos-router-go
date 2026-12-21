package server

import (
	"fmt"

	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
	"strings"
	"testing"
)

func largeChatBody() map[string]any {
	messages := []any{}
	for i := 0; i < 200; i++ {
		messages = append(messages, map[string]any{
			"role":    "user",
			"content": strings.Repeat(fmt.Sprintf("message %d with some code `x := f(y)` and text. ", i), 12),
		})
		messages = append(messages, map[string]any{
			"role": "assistant", "content": nil,
			"tool_calls": []any{map[string]any{
				"id": "call_1", "type": "function",
				"function": map[string]any{"name": "read", "arguments": `{"filePath":"/tmp/x.go","offset":1}`},
			}},
		})
	}
	return map[string]any{
		"model": "big-pickle", "messages": messages, "stream": true,
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{
			"name": "read", "description": "Read a file",
			"parameters": map[string]any{"type": "object",
				"properties": map[string]any{"filePath": map[string]any{"type": "string"}},
				"required":   []any{"filePath"}},
		}}},
	}
}

func BenchmarkOrderedMarshalLargeChat(b *testing.B) {
	body := largeChatBody()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out := orderedMarshalWithOrder(body, []string{"model", "messages", "tools", "stream"}, 180000)
		if len(out) < 100000 {
			b.Fatalf("short output %d", len(out))
		}
	}
}

func BenchmarkJSONVParseLargeChat(b *testing.B) {
	raw := orderedMarshalWithOrder(largeChatBody(), []string{"model", "messages"}, 180000)
	b.ReportAllocs()
	b.SetBytes(int64(len(raw)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v, err := jsonv.Parse(raw)
		if err != nil || v.Len() == 0 {
			b.Fatal(err)
		}
	}
}
