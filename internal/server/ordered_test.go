package server

import "testing"

func TestOrderedMarshalWithOrder(t *testing.T) {
	b := map[string]any{
		"model": "m", "stream": true, "max_tokens": float64(8192),
		"temperature": 0.7, "messages": []any{}, "tools": []any{},
		"stream_options": map[string]any{"include_usage": true},
	}
	order := []string{"model", "stream", "max_tokens", "temperature", "messages", "tools", "stream_options"}
	want := `{"model":"m","stream":true,"max_tokens":8192,"temperature":0.7,"messages":[],"tools":[],"stream_options":{"include_usage":true}}`
	if got := string(orderedMarshalWithOrder(b, order, 0)); got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
	// bare: stream/tools appended by transform after caller keys
	bare := map[string]any{"model": "m", "messages": []any{}, "stream": true, "tools": []any{}}
	want = `{"model":"m","messages":[],"stream":true,"tools":[]}`
	if got := string(orderedMarshalWithOrder(bare, []string{"model", "messages"}, 0)); got != want {
		t.Errorf("bare got %s want %s", got, want)
	}
	// env block not HTML-escaped
	env := map[string]any{"messages": []any{map[string]any{"role": "system", "content": "<env>\nWorking directory: /tmp\n</env>"}}}
	got := string(orderedMarshalWithOrder(env, []string{"messages"}, 0))
	want = `{"messages":[{"role":"system","content":"<env>\nWorking directory: /tmp\n</env>"}]}`
	if got != want {
		t.Errorf("env got %s want %s", got, want)
	}
}
