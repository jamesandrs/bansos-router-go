package logger

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestPlainSafeFieldsOnly(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithOptions(Options{Prefix: "bansosd", Out: &buf})
	log.Info("chat done", map[string]any{
		"model":      "big-pickle",
		"upstream":   "zen",
		"durationMs": 123,
		"apiKey":     "should-not-appear",
		"prompt":     "also dropped",
	})
	line := buf.String()
	if !strings.HasPrefix(line, "✓ [bansosd] chat done ") {
		t.Fatalf("line = %q", line)
	}
	for _, want := range []string{"model=big-pickle", "upstream=zen", "durationMs=123"} {
		if !strings.Contains(line, want) {
			t.Errorf("line %q missing %q", line, want)
		}
	}
	if strings.Contains(line, "should-not-appear") || strings.Contains(line, "apiKey") {
		t.Errorf("unsafe field leaked: %q", line)
	}
}

func TestSecretMessageSuppressed(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithOptions(Options{Out: &buf})
	log.Warn("key is sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789", nil)
	line := buf.String()
	if strings.Contains(line, "sk-ant") {
		t.Fatalf("secret leaked: %q", line)
	}
	if !strings.Contains(line, "sensitive log message suppressed") {
		t.Errorf("line = %q", line)
	}
	if !strings.Contains(line, "secretTypes=anthropic_api_key") {
		t.Errorf("line = %q, want secretTypes field", line)
	}
}

func TestSecretFieldValueSuppressed(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithOptions(Options{Out: &buf})
	log.Info("done", map[string]any{
		"model":         "ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		"secretType":    "github_pat",
		"secretTypes":   []string{"openai_api_key", "not_a_type"},
		"inputTokens":   10,
		"upstreamError": "plain error text",
	})
	line := buf.String()
	if strings.Contains(line, "ghp_") || strings.Contains(line, "model=") {
		t.Fatalf("secret field leaked: %q", line)
	}
	if !strings.Contains(line, "secretTypes=github_pat,openai_api_key") {
		t.Errorf("line = %q, want merged sorted secretTypes", line)
	}
	if !strings.Contains(line, "inputTokens=10") {
		t.Errorf("line = %q", line)
	}
}

func TestJSONMode(t *testing.T) {
	t.Setenv("BANSOS_LOG", "json")
	var buf bytes.Buffer
	log := New("bansosd", &buf)
	log.Error("boom", map[string]any{"status": 429, "dropped": true})
	var parsed map[string]any
	if err := json.Unmarshal(buf.Bytes(), &parsed); err != nil {
		t.Fatalf("not JSON: %q (%v)", buf.String(), err)
	}
	if parsed["level"] != "error" || parsed["msg"] != "boom" || parsed["status"] != float64(429) {
		t.Errorf("parsed = %v", parsed)
	}
	if _, ok := parsed["timestamp"]; !ok {
		t.Errorf("missing timestamp: %v", parsed)
	}
	if _, ok := parsed["dropped"]; ok {
		t.Errorf("unsafe field present: %v", parsed)
	}
	// prefix is plain-mode only, as in logger.ts
	if strings.Contains(buf.String(), "bansosd") {
		t.Errorf("prefix leaked into JSON: %q", buf.String())
	}
}

func TestLevelFilterAndChildAndNil(t *testing.T) {
	var buf bytes.Buffer
	log := NewWithOptions(Options{Level: "warn", Prefix: "a", Out: &buf})
	log.Info("hidden", nil)
	log.Debug("hidden too", nil)
	log.Child("b").Warn("shown", nil)
	line := buf.String()
	if strings.Contains(line, "hidden") {
		t.Fatalf("level filter failed: %q", line)
	}
	if !strings.HasPrefix(line, "⚠ [b] shown") {
		t.Errorf("child line = %q", line)
	}

	var nilLog *Logger
	nilLog.Info("noop", map[string]any{"model": "x"})
	nilLog.Error("noop", nil)
	if nilLog.Child("x") != nil {
		t.Error("nil Child should stay nil")
	}
}
