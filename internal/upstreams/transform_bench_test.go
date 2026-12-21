package upstreams

import (
	"fmt"
	"strings"
	"testing"
)

func BenchmarkZenTransformLarge(b *testing.B) {
	u := newZenUpstream(nil)
	mk := func() map[string]any {
		messages := []any{}
		for i := 0; i < 200; i++ {
			messages = append(messages, map[string]any{"role": "user",
				"content": strings.Repeat(fmt.Sprintf("message %d text ", i), 30)})
			messages = append(messages, map[string]any{"role": "assistant", "content": nil,
				"tool_calls": []any{map[string]any{"id": "1", "type": "function",
					"function": map[string]any{"name": "edit", "arguments": `{"file_path":"a.go"}`}}}})
		}
		return map[string]any{"model": "big-pickle", "messages": messages,
			"tools": []any{
				map[string]any{"type": "function", "function": map[string]any{"name": "edit",
					"parameters": map[string]any{"type": "object", "properties": map[string]any{"file_path": map[string]any{"type": "string"}}}}},
				map[string]any{"type": "function", "function": map[string]any{"name": "my_tool",
					"parameters": map[string]any{"type": "object"}}},
			}}
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		body := mk()
		b.StartTimer()
		out := u.TransformRequestBody(body, ModelDef{ID: "big-pickle", Source: "zen"})
		if out == nil {
			b.Fatal("nil")
		}
	}
}
