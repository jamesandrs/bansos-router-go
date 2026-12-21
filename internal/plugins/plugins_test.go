package plugins

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestOptedOutCanonicalHeader(t *testing.T) {
	// net/http canonicalizes keys; the old lowercase lookup never matched.
	if !OptedOut(map[string][]string{"X-Bansos-Plugins": {"off"}}) {
		t.Error("canonical X-Bansos-Plugins: off not honored")
	}
	if !OptedOut(map[string][]string{"x-9router-token-saver": {" OFF "}}) {
		t.Error("x-9router-token-saver: off not honored")
	}
	if OptedOut(map[string][]string{"X-Bansos-Plugins": {"on"}}) {
		t.Error("on treated as opt-out")
	}
}

func TestNormalizeAllOffAndSerenaIgnored(t *testing.T) {
	cfg := Normalize(nil)
	if cfg.RTK.Enabled || cfg.Caveman.Enabled || cfg.Antislop.Enabled {
		t.Errorf("defaults not all off: %+v", cfg)
	}
	cfg = Normalize(json.RawMessage(`{"serena":{"enabled":true,"level":"ultra"},"rtk":{"enabled":true,"level":"lite"}}`))
	if !cfg.RTK.Enabled || cfg.RTK.Level != "lite" {
		t.Errorf("rtk normalize = %+v", cfg.RTK)
	}
}

func TestRTKContentParts(t *testing.T) {
	big := strings.Repeat("log line with some content\n", 600)
	body := map[string]any{"messages": []any{
		map[string]any{"role": "tool", "content": []any{
			map[string]any{"type": "text", "text": big},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "x"}},
		}},
	}}
	res := Apply(body, Config{RTK: Plugin{Enabled: true, Level: "full"}})
	if len(res.Applied) == 0 || res.SavedChars <= 0 {
		t.Fatalf("rtk parts not applied: %+v", res)
	}
	parts := res.Body["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if got := parts[0].(map[string]any)["text"].(string); len(got) >= len(big) {
		t.Errorf("text part not compressed: %d >= %d", len(got), len(big))
	}
	// input untouched
	orig := body["messages"].([]any)[0].(map[string]any)["content"].([]any)
	if orig[0].(map[string]any)["text"].(string) != big {
		t.Error("input mutated")
	}
}

func TestInjectMarkerOnlySystemBlocks(t *testing.T) {
	body := map[string]any{"messages": []any{
		map[string]any{"role": "user", "content": "quote [bansos plugin: caveman/full] here"},
	}}
	res := Apply(body, Config{Caveman: Plugin{Enabled: true, Level: "full"}})
	if len(res.Applied) != 1 {
		t.Fatalf("user-quoted marker blocked injection: %+v", res.Applied)
	}
	// second apply over the injected body does not double-inject
	res2 := Apply(res.Body, Config{Caveman: Plugin{Enabled: true, Level: "full"}})
	if len(res2.Applied) != 0 {
		t.Errorf("double injection: %+v", res2.Applied)
	}
}
