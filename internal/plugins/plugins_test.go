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

func TestEveryPluginEveryLevel(t *testing.T) {
	styles := []struct {
		name string
		set  func(*Config, Plugin)
	}{
		{"caveman", func(c *Config, p Plugin) { c.Caveman = p }},
		{"ponytail", func(c *Config, p Plugin) { c.Ponytail = p }},
		{"adhd", func(c *Config, p Plugin) { c.ADHD = p }},
		{"antislop", func(c *Config, p Plugin) { c.Antislop = p }},
	}
	for _, st := range styles {
		for _, level := range []string{"lite", "full", "ultra"} {
			var cfg Config
			st.set(&cfg, Plugin{Enabled: true, Level: level})
			body := map[string]any{"messages": []any{
				map[string]any{"role": "system", "content": "base"},
				map[string]any{"role": "user", "content": "hi"},
			}}
			res := Apply(body, cfg)
			want := st.name + "/" + level
			if len(res.Applied) != 1 || res.Applied[0] != want {
				t.Errorf("%s applied = %v", want, res.Applied)
				continue
			}
			sys := res.Body["messages"].([]any)[0].(map[string]any)["content"].(string)
			if !strings.HasPrefix(sys, "base\n\n[bansos plugin: "+want+"] ") || len(sys) < 80 {
				t.Errorf("%s injection = %q", want, sys)
			}
		}
		// disabled: nothing
		var cfg Config
		st.set(&cfg, Plugin{Enabled: false, Level: "full"})
		res := Apply(map[string]any{"messages": []any{
			map[string]any{"role": "user", "content": "hi"}}}, cfg)
		if len(res.Applied) != 0 {
			t.Errorf("%s disabled applied %v", st.name, res.Applied)
		}
	}
	// RTK thresholds per level
	for level, min := range map[string]int{"lite": 20_000, "full": 8_000, "ultra": 3_000} {
		big := strings.Repeat("x", min+4_000)
		if got := CompressToolText(big, level); len(got) >= len(big) {
			t.Errorf("rtk/%s did not compress %d chars", level, len(big))
		}
		small := strings.Repeat("x", min-1)
		if got := CompressToolText(small, level); got != small {
			t.Errorf("rtk/%s touched below-threshold text", level)
		}
	}
	// stacking: all five at once
	cfg := Config{
		RTK: Plugin{Enabled: true, Level: "ultra"}, Caveman: Plugin{Enabled: true, Level: "lite"},
		Ponytail: Plugin{Enabled: true, Level: "full"}, ADHD: Plugin{Enabled: true, Level: "ultra"},
		Antislop: Plugin{Enabled: true, Level: "full"},
	}
	res := Apply(map[string]any{"messages": []any{
		map[string]any{"role": "tool", "content": strings.Repeat("log line\n", 900)},
		map[string]any{"role": "user", "content": "hi"},
	}}, cfg)
	if len(res.Applied) != 5 {
		t.Errorf("stacking applied = %v, want 5", res.Applied)
	}
	// config JSON shape: exactly the five keys, round-trips
	data, _ := json.Marshal(Normalize(json.RawMessage(
		`{"rtk":{"enabled":true,"level":"ultra"},"caveman":{"enabled":true,"level":"lite"}}`)))
	var keys map[string]any
	_ = json.Unmarshal(data, &keys)
	if len(keys) != 5 {
		t.Errorf("config keys = %v, want 5 plugins", keys)
	}
	if _, ok := keys["serena"]; ok {
		t.Error("serena key still emitted")
	}
	// invalid level falls back to full, enabled must be literal true
	cfg2 := Normalize(json.RawMessage(`{"adhd":{"enabled":"yes","level":"max"}}`))
	if cfg2.ADHD.Enabled || cfg2.ADHD.Level != "full" {
		t.Errorf("invalid normalize = %+v", cfg2.ADHD)
	}
}

func TestInjectIntoPartsSystem(t *testing.T) {
	body := map[string]any{"messages": []any{
		map[string]any{"role": "system", "content": []any{
			map[string]any{"type": "text", "text": "base"},
		}},
		map[string]any{"role": "user", "content": "hi"},
	}}
	res := Apply(body, Config{Caveman: Plugin{Enabled: true, Level: "lite"}})
	messages := res.Body["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("second system message created: %d messages", len(messages))
	}
	parts := messages[0].(map[string]any)["content"].([]any)
	if len(parts) != 2 || !strings.Contains(parts[1].(map[string]any)["text"].(string), "[bansos plugin: caveman/lite]") {
		t.Errorf("parts = %+v", parts)
	}
	res2 := Apply(res.Body, Config{Caveman: Plugin{Enabled: true, Level: "lite"}})
	if len(res2.Applied) != 0 {
		t.Errorf("double injection into parts: %v", res2.Applied)
	}
}

func TestRTKCategories(t *testing.T) {
	pad := func(line string, n int) string { return strings.Repeat(line+"\n", n) }
	cases := []struct {
		name, text string
		keep       []string
		drop       []string
	}{
		{"git-status",
			"On branch main\nChanges not staged for commit:\n  (use \"git add <file>...\" to update what will be committed)\n" + pad("\tmodified:   file.go", 300),
			[]string{"On branch main", "modified:"}, []string{"use \"git add"}},
		{"git-diff",
			"diff --git a/x.go b/x.go\n--- a/x.go\n+++ b/x.go\n@@ -1,9 +1,9 @@\n" + pad(" context line here", 300) + "-old\n+new\n",
			[]string{"diff --git", "-old", "+new", "context lines omitted"}, nil},
		{"test",
			"=== RUN   TestA\n" + pad("    log noise line", 400) + "--- FAIL: TestA (0.01s)\n    want 1 got 2\nFAIL\n",
			[]string{"--- FAIL: TestA", "want 1 got 2"}, []string{"log noise line\n    log noise"}},
		{"build",
			pad("   Compiling crate-foo v1.0.0", 300) + "error[E0308]: mismatched types\n  --> src/main.rs:4:5\nerror: could not compile\n",
			[]string{"error[E0308]", "could not compile"}, nil},
		{"package",
			pad("npm WARN deprecated foo@1.0.0: use bar", 300) + "added 42 packages in 3s\n",
			[]string{"added 42 packages"}, nil},
		{"listing",
			"total 999\n" + pad("-rw-r--r-- 1 user user 123 Jan 1 00:00 file.txt", 400),
			[]string{"total 999", "lines omitted"}, nil},
		{"base64",
			pad("some log output line here", 200) + strings.Repeat("QUJD", 100) + "\n",
			[]string{"base64 blob"}, nil},
		{"read-gutter",
			func() string {
				var b strings.Builder
				for i := 1; i <= 400; i++ {
					b.WriteString(strings.Repeat(" ", 3) + itoa(i) + "→code line content here\n")
				}
				return b.String()
			}(),
			[]string{"code line content"}, []string{"→code"}},
	}
	for _, c := range cases {
		out := CompressToolText(c.text, "ultra")
		if len(out) >= len(c.text) {
			t.Errorf("%s: not compressed (%d >= %d)", c.name, len(out), len(c.text))
		}
		for _, k := range c.keep {
			if !strings.Contains(out, k) {
				t.Errorf("%s: lost %q", c.name, k)
			}
		}
		for _, d := range c.drop {
			if strings.Contains(out, d) {
				t.Errorf("%s: kept noise %q", c.name, d)
			}
		}
	}
	// JSON and uncategorized errors stay intact
	jsonText := `{"error": "` + strings.Repeat("x", 5000) + `"}`
	if got := CompressToolText(jsonText, "ultra"); got != jsonText {
		t.Error("JSON compressed")
	}
	errText := "panic: boom\n" + strings.Repeat("stack frame line\n", 400)
	if got := CompressToolText(errText, "ultra"); got != errText {
		t.Error("uncategorized error output compressed")
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	s := ""
	for n > 0 {
		s = string(rune('0'+n%10)) + s
		n /= 10
	}
	return s
}
