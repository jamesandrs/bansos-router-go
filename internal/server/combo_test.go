package server

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jamesandrs/bansos-router-go/internal/config"
	"github.com/jamesandrs/bansos-router-go/internal/routing"
	"github.com/jamesandrs/bansos-router-go/internal/upstreams"
)

func TestSourceOfCombo(t *testing.T) {
	cfg := config.Default()
	cfg.Combos = []routing.Combo{
		{Name: "fast", Models: []string{"m-a", "m-b"}},
		{Name: "combotest", Models: []string{"m-a"}},
	}
	ups := []upstreams.Upstream{
		&fakeUpstream{id: "a", chatURL: "http://127.0.0.1:1/chat",
			models: []upstreams.ModelDef{model("m-a", "a", 200_000, 8192)}},
		&fakeUpstream{id: "b", chatURL: "http://127.0.0.1:2/chat",
			models: []upstreams.ModelDef{model("m-b", "b", 100_000, 4096)}},
	}
	s, _ := newTestServer(t, cfg, ups, nil)

	cases := map[string]string{
		"combo/fast": "combo",
		"combotest":  "combo", // bare combo name when no real model collides
		"fast":       "llm7",  // seeded real model id wins over bare combo name
		"m-a":        "a",
		"nope":       "unknown",
	}
	for in, want := range cases {
		if got := s.sourceOf(in); got != want {
			t.Errorf("sourceOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAnthropicComboAccepted(t *testing.T) {
	srv := httptest.NewServer(chatOK("from-a"))
	defer srv.Close()
	cfg := config.Default()
	cfg.Combos = []routing.Combo{
		{Name: "fast", Models: []string{"m-a", "m-b"}},
		{Name: "broken", Models: []string{"missing-1", "missing-2"}},
	}
	ups := []upstreams.Upstream{
		&fakeUpstream{id: "a", chatURL: srv.URL,
			models: []upstreams.ModelDef{model("m-a", "a", 200_000, 8192)}},
	}
	s, _ := newTestServer(t, cfg, ups, nil)

	code, body, raw := do(t, s, "POST", "/v1/messages",
		`{"model":"combo/fast","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`, nil)
	if code != 200 || body["type"] != "message" || !strings.Contains(raw, "from-a") {
		t.Fatalf("anthropic combo: %d %s", code, raw)
	}
	code, body, _ = do(t, s, "GET", "/bansos-go/events", "", nil)
	if code != 200 {
		t.Fatalf("events: %d %v", code, body)
	}
	events := body["events"].([]any)
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1: %v", len(events), events)
	}
	ev := events[0].(map[string]any)
	if ev["upstream"] != "a" || ev["model"] != "m-a" || ev["requestedModel"] != "combo/fast" {
		t.Fatalf("event = %v", ev)
	}

	code, body, _ = do(t, s, "POST", "/v1/messages",
		`{"model":"combo/missing","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`, nil)
	if code != 400 || !strings.Contains(errorMessage(body), "unknown model: combo/missing") {
		t.Fatalf("unknown combo: %d %v", code, body)
	}
	code, body, _ = do(t, s, "POST", "/v1/messages",
		`{"model":"combo/broken","messages":[{"role":"user","content":"hi"}],"max_tokens":16}`, nil)
	want := `combo "broken" has no available models (tried: missing-1, missing-2)`
	if code != 400 || errorMessage(body) != want {
		t.Fatalf("empty combo: %d %v", code, body)
	}
}

func errorMessage(body map[string]any) string {
	inner, _ := body["error"].(map[string]any)
	msg, _ := inner["message"].(string)
	return msg
}

func TestAdapterRenderApplyCombo(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := config.Default()
	cfg.Combos = []routing.Combo{{Name: "fast", Models: []string{"m-a", "m-b"}}}
	ups := []upstreams.Upstream{
		&fakeUpstream{id: "a", chatURL: "http://127.0.0.1:1/chat",
			models: []upstreams.ModelDef{model("m-a", "a", 200_000, 8192)}},
		&fakeUpstream{id: "b", chatURL: "http://127.0.0.1:2/chat",
			models: []upstreams.ModelDef{model("m-b", "b", 100_000, 4096)}},
	}
	s, _ := newTestServer(t, cfg, ups, nil)

	var got SetupRequest
	ApplySetupHook = func(req SetupRequest) ([]SetupLine, int, error) {
		got = req
		return []SetupLine{{Kind: "ok", Text: "ok"}}, 0, nil
	}
	defer func() { ApplySetupHook = nil }()

	code, body, raw := do(t, s, "POST", "/bansos-go/adapters/apply",
		`{"id":"codex","model":"combo/fast"}`, nil)
	if code != 200 || body["ok"] != true {
		t.Fatalf("apply combo: %d %s", code, raw)
	}
	if got.Model != "combo/fast" {
		t.Fatalf("got.Model = %q, want combo/fast", got.Model)
	}
	var comboDef *upstreams.ModelDef
	for i := range got.Servable {
		if got.Servable[i].ID == "combo/fast" {
			comboDef = &got.Servable[i]
			break
		}
	}
	if comboDef == nil {
		t.Fatalf("combo/fast missing from Servable: %+v", got.Servable)
	}
	if comboDef.Source != "combo" || comboDef.ContextWindow != 100_000 || comboDef.MaxTokens != 4096 {
		t.Fatalf("combo def = %+v", *comboDef)
	}

	code, body, raw = do(t, s, "GET", "/bansos-go/adapters/render?id=omp&model=combo/fast", "", nil)
	if code != 200 || body["id"] != "omp" {
		t.Fatalf("render combo: %d %s", code, raw)
	}

	got = SetupRequest{}
	code, body, raw = do(t, s, "POST", "/bansos-go/adapters/apply",
		`{"id":"codex","models":["combo/fast","m-a"]}`, nil)
	if code != 200 || body["ok"] != true || strings.Join(got.Models, ",") != "combo/fast,m-a" {
		t.Fatalf("apply combo list: %d %s req=%+v", code, raw, got)
	}

	// A combo-only model list must not make the combo the smart default.
	got = SetupRequest{}
	code, body, raw = do(t, s, "POST", "/bansos-go/adapters/apply",
		`{"id":"codex","models":["combo/fast"]}`, nil)
	if code != 200 || body["ok"] != true {
		t.Fatalf("apply combo-only list: %d %s", code, raw)
	}
	defV, ok := got.Context.Get("defaultModel")
	if !ok || defV.String() != `"big-pickle"` {
		t.Fatalf("defaultModel = %v, want big-pickle (combo excluded)", defV)
	}

	code, body, raw = do(t, s, "POST", "/bansos-go/adapters/apply",
		`{"id":"codex","model":"combo/nope"}`, nil)
	if code != 400 || !strings.Contains(errorMessage(body), "unknown model: combo/nope") {
		t.Fatalf("unknown combo apply: %d %s", code, raw)
	}
}
