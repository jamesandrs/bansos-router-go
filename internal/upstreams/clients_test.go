package upstreams

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jamesandrs/bansos-router-go/internal/config"
)

func TestModelDefJSONRoundTrip(t *testing.T) {
	tools := false
	m := ModelDef{
		ID: "x:free", Name: "X", Source: "kilo", Reasoning: true,
		ContextWindow: 200_000, MaxTokens: 32_768, Input: []string{"text", "image"},
		SupportsTools: &tools, Paid: true,
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	cost, _ := raw["cost"].(map[string]any)
	if cost["input"] != float64(0) || cost["cacheWrite"] != float64(0) {
		t.Errorf("cost = %v", cost)
	}
	if raw["contextWindow"] != float64(200_000) || raw["paid"] != true || raw["supportsTools"] != false {
		t.Errorf("raw = %v", raw)
	}
	if _, ok := raw["wireApi"]; ok {
		t.Errorf("wireApi should be omitted: %v", raw)
	}

	back := ModelDefFromJSONV(m.ToJSONV())
	if back.ID != m.ID || back.ContextWindow != m.ContextWindow || !back.Paid ||
		back.SupportsTools == nil || *back.SupportsTools != false ||
		len(back.Input) != 2 || back.Input[1] != "image" {
		t.Errorf("round trip = %+v", back)
	}
	// cost first, modelDef spread order
	if s := m.ToJSONV().String(); !strings.HasPrefix(s, `{"cost":`) {
		t.Errorf("ToJSONV order = %s", s)
	}
}

func TestSeededAndSmartDefault(t *testing.T) {
	seeded := SeededModels()
	// 10 zen + 5 llm7 + 17 ovh
	if len(seeded) != 32 {
		t.Fatalf("seeded = %d, want 32", len(seeded))
	}
	sources := map[string]int{}
	for _, m := range seeded {
		sources[m.Source]++
		if m.ID == "" || len(m.Input) == 0 {
			t.Errorf("bad seed %+v", m)
		}
	}
	if sources["zen"] != 10 || sources["llm7"] != 5 || sources["ovh"] != 17 {
		t.Errorf("sources = %v", sources)
	}
	if got := PickSmartDefault(seeded); got != "deepseek-v4.1-flash-free" {
		t.Errorf("smart default = %q", got)
	}
	if got := PickSmartDefault(nil); got != "big-pickle" {
		t.Errorf("empty smart default = %q", got)
	}
	paidOnly := []ModelDef{{ID: "paid", Source: "kilo", Paid: true, ContextWindow: 999}}
	if got := PickSmartDefault(paidOnly); got != "big-pickle" {
		t.Errorf("paid-only smart default = %q (paid gate)", got)
	}
}

func TestBuildUpstreamsOrder(t *testing.T) {
	cfg := config.Default()
	cfg.KiloAPIKey = "secret-key"
	cfg.KiloModels = []string{"~z-ai/glm-latest"}
	cfg.LocalUpstreams = []config.LocalUpstream{
		{Name: "freebuff", BaseURL: "http://127.0.0.1:3457/v1/", APIKey: "tok"},
	}
	ups := BuildUpstreams(cfg, nil)
	ids := []string{}
	for _, u := range ups {
		ids = append(ids, u.ID())
	}
	want := []string{"zen", "kilo", "llm7", "ovh", "local:freebuff"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	if ups[0].ChatURL() != "https://opencode.ai/inference/openai/v1/chat/completions" ||
		ups[0].ResponsesURL() != "https://opencode.ai/inference/openai/v1/responses" {
		t.Errorf("zen urls = %q %q", ups[0].ChatURL(), ups[0].ResponsesURL())
	}
	if !ups[0].RelayAllowed() || !ups[1].RelayAllowed() || !ups[2].RelayAllowed() ||
		ups[3].RelayAllowed() || ups[4].RelayAllowed() {
		t.Error("relay flags wrong")
	}
	if ups[1].RequestHeaders(nil, nil)["Authorization"] != "Bearer secret-key" {
		t.Error("kilo key header wrong")
	}
	if ups[2].RequestHeaders(nil, nil)["Authorization"] != "Bearer unused" {
		t.Error("llm7 header wrong")
	}
	if ups[4].Kind() != "local-openai" || ups[4].ChatURL() != "http://127.0.0.1:3457/v1/chat/completions" {
		t.Errorf("local = %q %q", ups[4].Kind(), ups[4].ChatURL())
	}
	if ups[4].RequestHeaders(nil, nil)["Authorization"] != "Bearer tok" {
		t.Error("local header wrong")
	}
	if _, ok := ups[4].FetchCatalog(context.Background()); ok {
		t.Error("unreachable local catalog should report ok=false")
	}
	if got := ups[3].TransformRequestBody(map[string]any{"model": "ovh/x"}, ModelDef{ID: "ovh/x"})["model"]; got != "x" {
		t.Errorf("ovh transform model = %v", got)
	}
}

func TestKiloCatalogAndPace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer anonymous" {
			t.Errorf("auth = %q", r.Header.Get("Authorization"))
		}
		_, _ = w.Write([]byte(`{"data":[
			{"id":"a/model:free","name":"A Free","context_length":1000,
			 "architecture":{"input_modalities":["text","image"],"output_modalities":["text"]},
			 "supported_parameters":["reasoning","tools"],
			 "pricing":{"prompt":"0","completion":"0"}},
			{"id":"a/model","pricing":{"prompt":"0","completion":"0"}},
			{"id":"b/paid","pricing":{"prompt":"0.1","completion":"0.2"}},
			{"id":"c/embed","pricing":{"prompt":"0","completion":"0"},
			 "architecture":{"output_modalities":["embedding"]}}
		]}`))
	}))
	defer srv.Close()

	u := newKiloUpstream(srv.Client(), "", []string{"b/paid", "d/promo:free", "e/gone"})
	u.catalogURL = srv.URL
	models, ok := u.FetchCatalog(context.Background())
	if !ok {
		t.Fatal("catalog unreachable")
	}
	byID := map[string]ModelDef{}
	for _, m := range models {
		byID[m.ID] = m
	}
	// twin dedupe: a/model dropped, embed dropped, paid extra gated,
	// dropped promo offered, unknown non-free extra skipped
	if len(models) != 3 {
		t.Fatalf("models = %+v", models)
	}
	if _, ok := byID["a/model"]; ok {
		t.Error("paid twin offered")
	}
	if m := byID["a/model:free"]; !m.Reasoning || m.ContextWindow != 1000 ||
		len(m.Input) != 2 || m.SupportsTools == nil || !*m.SupportsTools || m.Paid {
		t.Errorf("free model = %+v", m)
	}
	if m := byID["b/paid"]; !m.Paid {
		t.Errorf("extra paid model not gated: %+v", m)
	}
	if _, ok := byID["d/promo:free"]; !ok {
		t.Error("dropped promo not offered")
	}

	// pacing: second free start waits, paid does not
	u.paceMs = 120
	free := ModelDef{ID: "a/model:free", Source: "kilo"}
	start := time.Now()
	if err := u.Pace(context.Background(), free); err != nil {
		t.Fatal(err)
	}
	if err := u.Pace(context.Background(), free); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 110*time.Millisecond {
		t.Errorf("pace elapsed = %v, want >= ~120ms", elapsed)
	}
	start = time.Now()
	if err := u.Pace(context.Background(), ModelDef{ID: "b/paid", Source: "kilo", Paid: true}); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Errorf("paid pace elapsed = %v, want no wait", elapsed)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := u.Pace(ctx, free); err == nil {
		t.Error("cancelled pace should error")
	}
}

func TestLLM7Catalog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[
			{"id":"gemma4:31b","usage_based_only":false,
			 "context_window":{"tokens":999},"modalities":{"input":["text","image"]},
			 "capabilities":{"tools":true}},
			{"id":"pro-model","tier":"pro","usage_based_only":false},
			{"id":"turbo-model","tier":"turbo"}
		]}`))
	}))
	defer srv.Close()
	u := newLLM7Upstream(srv.Client())
	u.catalogURL = srv.URL
	models, ok := u.FetchCatalog(context.Background())
	if !ok {
		t.Fatal("catalog unreachable")
	}
	byID := map[string]ModelDef{}
	for _, m := range models {
		byID[m.ID] = m
	}
	if _, ok := byID["pro-model"]; ok {
		t.Error("pro tier offered")
	}
	if m := byID["gemma4:31b"]; m.ContextWindow != 999 || m.Name != "Gemma 4 31B" ||
		m.SupportsTools == nil || !*m.SupportsTools {
		t.Errorf("gemma = %+v", m)
	}
	if _, ok := byID["default"]; !ok {
		t.Error("default alias missing")
	}
	if _, ok := byID["fast"]; !ok {
		t.Error("fast alias missing")
	}
}

func TestOVHCatalogProbe(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/models", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[
			{"id":"gpt-oss-120b","context_length":555},
			{"id":"new-model","context_length":1000,"max_completion_tokens":42},
			{"id":"dead-model","context_length":1000},
			{"id":"bge-embed","context_length":1000},
			{"id":"no-context"}
		]}`))
	})
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["model"] == "new-model" {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hi"}}]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	u := newOVHUpstream(srv.Client())
	u.baseURL = srv.URL
	u.catalogURL = srv.URL + "/models"
	models, ok := u.FetchCatalog(context.Background())
	if !ok {
		t.Fatal("catalog unreachable")
	}
	byID := map[string]ModelDef{}
	for _, m := range models {
		byID[m.ID] = m
	}
	if len(models) != 2 {
		t.Fatalf("models = %+v", models)
	}
	if m := byID["ovh/gpt-oss-120b"]; m.ContextWindow != 555 || !m.Reasoning {
		t.Errorf("known model = %+v", m)
	}
	if m := byID["ovh/new-model"]; m.MaxTokens != 42 || m.Name != "new-model (OVH)" {
		t.Errorf("probed model = %+v", m)
	}
}

func TestZenCatalog(t *testing.T) {
	t.Setenv("BANSOS_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	index := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"opencode":{"models":{
			"big-pickle":{"name":"Big Pickle","reasoning":true,
				"limit":{"context":200000,"output":32000},"modalities":{"input":["text"]}},
			"old-free":{"status":"deprecated"}
		}}}`))
	}))
	defer index.Close()
	listing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("authorization") != "Bearer public" {
			t.Errorf("auth = %q", r.Header.Get("authorization"))
		}
		if r.Header.Get("x-opencode-request") == "" {
			t.Error("missing x-opencode-request on catalog fetch")
		}
		_, _ = w.Write([]byte(`{"data":[
			{"id":"big-pickle","type":"chat","cost":{"text":{"input":{"price":0},"output":{"price":0}}}},
			{"id":"paid-model","type":"chat","cost":{"text":{"input":{"price":1},"output":{"price":2}}}},
			{"id":"old-free","type":"chat"},
			{"id":"embed-free","type":"embedding"},
			{"id":"fresh-free","type":"chat","name":"Fresh",
			 "limit":{"context":123,"output":45},
			 "modalities":{"input":["text","image/png","application/pdf"]},
			 "capabilities":{"reasoning":{"supported":true}}}
		]}`))
	}))
	defer listing.Close()

	u := newZenUpstream(listing.Client())
	u.modelsURL = listing.URL
	u.indexURL = index.URL
	models, ok := u.FetchCatalog(context.Background())
	if !ok {
		t.Fatal("catalog unreachable")
	}
	byID := map[string]ModelDef{}
	for _, m := range models {
		byID[m.ID] = m
	}
	if len(models) != 2 {
		t.Fatalf("models = %+v", models)
	}
	if m := byID["fresh-free"]; m.Name != "Fresh" || m.ContextWindow != 123 ||
		m.MaxTokens != 45 || !m.Reasoning || len(m.Input) != 2 {
		// pdf is not deliverable on the chat wire
		t.Errorf("fresh = %+v", m)
	}
}

func TestZenHeadersPassthrough(t *testing.T) {
	t.Setenv("BANSOS_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	u := newZenUpstream(nil)
	caller := http.Header{}
	caller.Set("User-Agent", "curl/8.0")
	caller.Set("x-opencode-session", "ses_caller")
	caller.Set("x-opencode-project", "proj_caller")
	headers := u.RequestHeaders(nil, caller)
	if headers["User-Agent"] != "opencode/latest/2.1.3/cli" {
		t.Errorf("UA = %q, non-opencode UA must not pass through", headers["User-Agent"])
	}
	if headers["x-opencode-session"] != "ses_caller" || headers["x-session-affinity"] != "ses_caller" {
		t.Errorf("session headers = %v", headers)
	}
	if headers["authorization"] != "Bearer public" || headers["x-opencode-client"] != "cli" {
		t.Errorf("headers = %v", headers)
	}
	if headers["b3"] == "" || headers["traceparent"] == "" {
		t.Errorf("trace headers missing: %v", headers)
	}
	caller.Set("User-Agent", "opencode/latest/9.9.9/cli")
	if got := u.RequestHeaders(nil, caller)["User-Agent"]; got != "opencode/latest/9.9.9/cli" {
		t.Errorf("opencode UA passthrough = %q", got)
	}
}

func TestZenTransformChat(t *testing.T) {
	u := newZenUpstream(nil)
	body := map[string]any{
		"model": "big-pickle",
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "1", "type": "function",
					"function": map[string]any{"name": "my_tool", "arguments": "{}"}},
			}},
		},
		"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{
				"name": "edit",
				"parameters": map[string]any{"type": "object",
					"properties": map[string]any{"file_path": map[string]any{"type": "string"}}},
			}},
			map[string]any{"type": "function", "function": map[string]any{
				"name": "read",
				"parameters": map[string]any{"type": "object",
					"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
					"required":   []any{"file_path"}},
			}},
			map[string]any{"type": "function", "function": map[string]any{
				"name": "my_tool", "parameters": map[string]any{"type": "object"},
			}},
		},
	}
	out := u.TransformRequestBody(body, ModelDef{ID: "big-pickle", Source: "zen"})
	if out["stream"] != true {
		t.Error("stream not forced")
	}
	names := []string{}
	for _, tool := range out["tools"].([]any) {
		names = append(names, toolNameOf(tool))
	}
	joined := strings.Join(names, ",")
	for _, want := range []string{"apply_edit", "read", "shell", "mcp__bansos__my"} {
		if !strings.Contains(joined, want) {
			t.Errorf("tools = %v, missing %q", names, want)
		}
	}
	// read file_path renamed to filePath
	for _, tool := range out["tools"].([]any) {
		if toolNameOf(tool) == "read" {
			props := asMap(toolParams(toolFunction(tool))["properties"])
			if _, ok := props["filePath"]; !ok {
				t.Errorf("read props = %v", props)
			}
		}
	}
	messages := out["messages"].([]any)
	sys := asMap(messages[0])
	if sys["role"] != "system" || !strings.Contains(sys["content"].(string), "</env>") {
		t.Errorf("env system prompt missing: %+v", sys)
	}
	// foreign assistant call aliased to match the advertised tool
	assistant := asMap(messages[2])
	call := asMap(asSlice(assistant["tool_calls"])[0])
	if name := asMap(call["function"])["name"]; !strings.HasPrefix(name.(string), "mcp__bansos__") {
		t.Errorf("foreign call name = %v", name)
	}
	// caller's body untouched
	if _, ok := body["stream"]; ok {
		t.Error("input body mutated")
	}

	// retry shape: fingerprint pair only, nil when already the pair
	shaped := u.RetryShape(out, ModelDef{ID: "big-pickle", Source: "zen"})
	if shaped == nil || len(shaped["tools"].([]any)) != 2 {
		t.Fatalf("retry shape = %+v", shaped)
	}
	if again := u.RetryShape(shaped, ModelDef{ID: "big-pickle", Source: "zen"}); again != nil {
		t.Errorf("retry shape of fingerprint = %+v, want nil", again)
	}
	if none := u.RetryShape(map[string]any{}, ModelDef{}); none != nil {
		t.Errorf("retry shape without tools = %+v, want nil", none)
	}
}

func TestZenTransformResponses(t *testing.T) {
	u := newZenUpstream(nil)
	body := map[string]any{
		"model":      "muse-spark-1.3-contributor-free",
		"max_tokens": float64(100),
		"input": []any{
			map[string]any{"type": "reasoning", "encrypted_content": "x"},
			map[string]any{"role": "user", "content": "hi", "encrypted_content": "y"},
		},
	}
	out := u.TransformRequestBody(body, ModelDef{
		ID: "muse-spark-1.3-contributor-free", Source: "zen", WireAPI: "responses",
	})
	if out["max_output_tokens"] != float64(100) {
		t.Errorf("max_output_tokens = %v", out["max_output_tokens"])
	}
	if _, ok := out["max_tokens"]; ok {
		t.Error("max_tokens not removed")
	}
	if out["store"] != false || out["stream"] != true {
		t.Errorf("store/stream = %v/%v", out["store"], out["stream"])
	}
	input := out["input"].([]any)
	if len(input) != 1 {
		t.Fatalf("input = %+v, reasoning item should be dropped", input)
	}
	if _, ok := asMap(input[0])["encrypted_content"]; ok {
		t.Error("encrypted_content not stripped")
	}
	tools := out["tools"].([]any)
	if len(tools) != 2 || asMap(tools[0])["name"] != "read" {
		t.Errorf("responses fingerprint tools = %+v", tools)
	}
}

func TestZenTransformRetargetsAliasedHistoryAndChoice(t *testing.T) {
	u := newZenUpstream(nil)
	body := map[string]any{
		"model": "big-pickle",
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "1", "type": "function",
					"function": map[string]any{"name": "edit", "arguments": `{"file_path":"a.go"}`}},
				map[string]any{"id": "2", "type": "function",
					"function": map[string]any{"name": "read", "arguments": `{"file_path":"b.go"}`}},
			}},
		},
		"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{
				"name": "edit",
				"parameters": map[string]any{"type": "object",
					"properties": map[string]any{"file_path": map[string]any{"type": "string"}}},
			}},
			map[string]any{"type": "function", "function": map[string]any{
				"name": "read",
				"parameters": map[string]any{"type": "object",
					"properties": map[string]any{"file_path": map[string]any{"type": "string"}},
					"required":   []any{"file_path"}},
			}},
			map[string]any{"type": "function", "function": map[string]any{
				"name": "my_tool", "parameters": map[string]any{"type": "object"},
			}},
		},
		"tool_choice": map[string]any{"type": "function",
			"function": map[string]any{"name": "my_tool"}},
	}
	out := u.TransformRequestBody(body, ModelDef{ID: "big-pickle", Source: "zen"})
	messages := out["messages"].([]any)
	assistant := asMap(messages[2])
	calls := asSlice(assistant["tool_calls"])
	editFn := asMap(asMap(calls[0])["function"])
	if editFn["name"] != "apply_edit" {
		t.Errorf("history edit call = %v, want apply_edit", editFn["name"])
	}
	readFn := asMap(asMap(calls[1])["function"])
	if args := readFn["arguments"].(string); !strings.Contains(args, `"filePath":"b.go"`) || strings.Contains(args, "file_path") {
		t.Errorf("history read args = %s, want filePath key", args)
	}
	choice := asMap(asMap(out["tool_choice"])["function"])
	if name, _ := choice["name"].(string); !strings.HasPrefix(name, "mcp__bansos__") {
		t.Errorf("tool_choice = %v, want mcp alias", name)
	}
}
