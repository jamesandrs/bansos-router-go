package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jamesandrs/bansos-router-go/internal/config"
	"github.com/jamesandrs/bansos-router-go/internal/routing"
	"github.com/jamesandrs/bansos-router-go/internal/security"
	"github.com/jamesandrs/bansos-router-go/internal/upstreams"
)

type fakeUpstream struct {
	id      string
	chatURL string
	models  []upstreams.ModelDef
}

func (f *fakeUpstream) ID() string           { return f.id }
func (f *fakeUpstream) Kind() string         { return "remote-keyless" }
func (f *fakeUpstream) RelayAllowed() bool   { return true }
func (f *fakeUpstream) ChatURL() string      { return f.chatURL }
func (f *fakeUpstream) ResponsesURL() string { return "" }
func (f *fakeUpstream) FetchCatalog(context.Context) ([]upstreams.ModelDef, bool) {
	return f.models, true
}
func (f *fakeUpstream) RequestHeaders(*upstreams.ModelDef, http.Header) map[string]string {
	return nil
}
func (f *fakeUpstream) TransformRequestBody(body map[string]any, _ upstreams.ModelDef) map[string]any {
	return body
}
func (f *fakeUpstream) RetryShape(map[string]any, upstreams.ModelDef) map[string]any { return nil }
func (f *fakeUpstream) Pace(context.Context, upstreams.ModelDef) error               { return nil }

func model(id, source string, ctxWin, maxTok int) upstreams.ModelDef {
	return upstreams.ModelDef{ID: id, Name: id, Source: source,
		ContextWindow: ctxWin, MaxTokens: maxTok, Input: []string{"text"}}
}

func chatOK(content string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-1", "object": "chat.completion", "created": 1,
			"model": req["model"],
			"choices": []any{map[string]any{"index": 0,
				"message":       map[string]any{"role": "assistant", "content": content},
				"finish_reason": "stop"}},
			"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 2},
		})
	}
}

func newTestServer(t *testing.T, cfg config.Config, ups []upstreams.Upstream, client *http.Client) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.json")
	s := New(Options{Config: cfg, ConfigFile: cfgFile, Client: client,
		Version: "test", Upstreams: ups, ActivityDir: filepath.Join(dir, "activity")})
	// seed the fake catalogs (Refresh would too, but keep it offline-deterministic)
	for _, up := range ups {
		if models, ok := up.FetchCatalog(context.Background()); ok {
			s.Catalog().Seed(models)
		}
	}
	return s, cfgFile
}

func do(t *testing.T, s *Server, method, path, body string, headers map[string]string) (int, map[string]any, string) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Host = "127.0.0.1:17070"
	req.RemoteAddr = "127.0.0.1:1234"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	raw := rec.Body.String()
	var out map[string]any
	_ = json.Unmarshal([]byte(raw), &out)
	return rec.Code, out, raw
}

func TestHealthzAndModelsCombo(t *testing.T) {
	cfg := config.Default()
	cfg.Combos = []routing.Combo{{Name: "fast", Models: []string{"m-a", "m-b"}}}
	ups := []upstreams.Upstream{
		&fakeUpstream{id: "a", chatURL: "http://127.0.0.1:1/chat",
			models: []upstreams.ModelDef{model("m-a", "a", 200_000, 8192)}},
		&fakeUpstream{id: "b", chatURL: "http://127.0.0.1:2/chat",
			models: []upstreams.ModelDef{model("m-b", "b", 100_000, 4096)}},
	}
	s, _ := newTestServer(t, cfg, ups, nil)

	code, body, _ := do(t, s, "GET", "/healthz", "", nil)
	if code != 200 || body["status"] != "ok" {
		t.Fatalf("healthz: %d %v", code, body)
	}
	code, body, _ = do(t, s, "GET", "/v1/models", "", nil)
	if code != 200 {
		t.Fatalf("models: %d", code)
	}
	if _, ok := body["catalog_ready"]; !ok {
		t.Fatal("missing catalog_ready")
	}
	data := body["data"].([]any)
	combo := data[0].(map[string]any)
	if combo["id"] != "combo/fast" || combo["source"] != "combo" {
		t.Fatalf("combo not first: %v", combo)
	}
	// min context / min max output across members, every alias present
	for _, k := range []string{"context_window", "context_length"} {
		if combo[k] != float64(100_000) {
			t.Fatalf("%s = %v, want min 100000", k, combo[k])
		}
	}
	for _, k := range []string{"max_tokens", "max_completion_tokens", "maxTokens"} {
		if combo[k] != float64(4096) {
			t.Fatalf("%s = %v, want min 4096", k, combo[k])
		}
	}
	if cm, ok := combo["combo_models"].([]any); !ok || len(cm) != 2 {
		t.Fatalf("combo_models: %v", combo["combo_models"])
	}
	var found bool
	for _, entry := range data {
		m := entry.(map[string]any)
		if m["id"] == "m-a" {
			found = true
			if m["source"] != "a" || m["context_window"] != float64(200_000) ||
				m["max_completion_tokens"] != nil && false {
				t.Fatalf("m-a entry: %v", m)
			}
		}
	}
	if !found {
		t.Fatal("m-a missing from /v1/models")
	}
}

func TestChatFailover429(t *testing.T) {
	var aCalls atomic.Int32
	aSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aCalls.Add(1)
		w.Header().Set("Retry-After", "120") // beyond retry budget: fall back
		w.WriteHeader(429)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limited, retry after 120s"}}`))
	}))
	defer aSrv.Close()
	bSrv := httptest.NewServer(chatOK("from-b"))
	defer bSrv.Close()

	cfg := config.Default()
	ups := []upstreams.Upstream{
		&fakeUpstream{id: "a", chatURL: aSrv.URL, models: []upstreams.ModelDef{model("m-a", "a", 100_000, 4096)}},
		&fakeUpstream{id: "b", chatURL: bSrv.URL, models: []upstreams.ModelDef{model("m-b", "b", 100_000, 4096)}},
	}
	s, _ := newTestServer(t, cfg, ups, nil)

	code, body, raw := do(t, s, "POST", "/v1/chat/completions",
		`{"model":"m-a","messages":[{"role":"user","content":"hi"}]}`, nil)
	if code != 200 || !strings.Contains(raw, "from-b") {
		t.Fatalf("failover: %d %s", code, raw)
	}
	_ = body
	if aCalls.Load() != 1 {
		t.Fatalf("a called %d times, want 1 (Retry-After over budget)", aCalls.Load())
	}
	// activity recorded the completion
	code, body, _ = do(t, s, "GET", "/bansos/events", "", nil)
	if code != 200 || len(body["events"].([]any)) == 0 {
		t.Fatalf("events: %d %v", code, body)
	}
	// no-failover header: the 429 surfaces (model now cooling down, still 429)
	code, _, _ = do(t, s, "POST", "/v1/chat/completions",
		`{"model":"m-a","messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"x-bansos-no-failover": "1"})
	if code != 429 {
		t.Fatalf("no-failover: got %d, want 429", code)
	}
}

func TestChatRetrySameModel(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After-Ms", "1")
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
			return
		}
		chatOK("retried")(w, r)
	}))
	defer srv.Close()
	cfg := config.Default()
	ups := []upstreams.Upstream{
		&fakeUpstream{id: "a", chatURL: srv.URL, models: []upstreams.ModelDef{model("m-a", "a", 100_000, 4096)}},
	}
	s, _ := newTestServer(t, cfg, ups, nil)
	code, _, raw := do(t, s, "POST", "/v1/chat/completions",
		`{"model":"m-a","messages":[{"role":"user","content":"hi"}]}`, nil)
	if code != 200 || !strings.Contains(raw, "retried") || calls.Load() != 2 {
		t.Fatalf("retry: %d calls=%d %s", code, calls.Load(), raw)
	}
}

func TestAdminSettingsPutLiveApply(t *testing.T) {
	cfg := config.Default()
	ups := []upstreams.Upstream{
		&fakeUpstream{id: "a", chatURL: "http://127.0.0.1:1/chat",
			models: []upstreams.ModelDef{model("m-a", "a", 100_000, 4096)}},
	}
	s, cfgFile := newTestServer(t, cfg, ups, nil)
	if err := os.WriteFile(cfgFile, []byte(`{"customField":{"keep":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, body, raw := do(t, s, "PUT", "/bansos/config",
		`{"retry":{"maxRetries":5,"maxTimeoutSeconds":30},`+
			`"combos":[{"name":"fast","models":["m-a"]}],`+
			`"plugins":{"caveman":{"enabled":true,"level":"lite"}}}`, nil)
	if code != 200 {
		t.Fatalf("PUT config: %d %s", code, raw)
	}
	running := body["running"].(map[string]any)
	if running["retry"].(map[string]any)["maxRetries"] != float64(5) {
		t.Fatalf("running retry not live-applied: %v", running["retry"])
	}
	if s.Config().Retry.MaxRetries != 5 || len(s.Config().Combos) != 1 {
		t.Fatalf("live config: %+v", s.Config())
	}
	// unknown field preserved on disk, combo visible in /v1/models
	data, _ := os.ReadFile(cfgFile)
	if !strings.Contains(string(data), "customField") {
		t.Fatalf("unknown field lost: %s", data)
	}
	_, models, _ := do(t, s, "GET", "/v1/models", "", nil)
	first := models["data"].([]any)[0].(map[string]any)
	if first["id"] != "combo/fast" {
		t.Fatalf("combo not live in models: %v", first)
	}
	// invalid patch rejected
	code, _, _ = do(t, s, "PUT", "/bansos/config", `{"retry":{"maxRetries":99,"maxTimeoutSeconds":1}}`, nil)
	if code != 400 {
		t.Fatalf("invalid retry: got %d", code)
	}
}

type captureTransport struct {
	body   string
	called atomic.Int32
}

func (c *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.called.Add(1)
	data, _ := io.ReadAll(req.Body)
	c.body = string(data)
	payload := `{"id":"x","object":"chat.completion","created":1,"model":"m-a",` +
		`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":1,"completion_tokens":1}}`
	return &http.Response{StatusCode: 200,
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   io.NopCloser(strings.NewReader(payload))}, nil
}

const secret = "sk-proj-abcdefghijklmnopqrstuvwxyz0123456789"

func strictServer(t *testing.T, dlp string, allowed []string) (*Server, *captureTransport) {
	t.Helper()
	cfg := config.Default()
	cfg.Security = security.Config{Mode: "strict", DLP: dlp,
		AllowedUpstreams: allowed, AllowCrossProviderFailover: true}
	ups := []upstreams.Upstream{
		&fakeUpstream{id: "a", chatURL: "https://upstream.example.com/v1/chat/completions",
			models: []upstreams.ModelDef{model("m-a", "a", 100_000, 4096)}},
	}
	transport := &captureTransport{}
	s, _ := newTestServer(t, cfg, ups, &http.Client{Transport: transport})
	return s, transport
}

func TestDLPBlockAndRedact(t *testing.T) {
	payload := `{"model":"m-a","messages":[{"role":"user","content":"key is ` + secret + `"}]}`

	s, transport := strictServer(t, "block", []string{"a"})
	code, body, _ := do(t, s, "POST", "/v1/chat/completions", payload, nil)
	if code != 422 || transport.called.Load() != 0 {
		t.Fatalf("dlp block: %d called=%d", code, transport.called.Load())
	}
	if _, ok := body["secret_types"]; !ok {
		t.Fatalf("missing secret_types: %v", body)
	}

	s, transport = strictServer(t, "redact", []string{"a"})
	code, _, raw := do(t, s, "POST", "/v1/chat/completions", payload, nil)
	if code != 200 {
		t.Fatalf("dlp redact: %d %s", code, raw)
	}
	if strings.Contains(transport.body, secret) {
		t.Fatalf("secret leaked upstream: %s", transport.body)
	}
}

func TestStrictUpstreamBlock(t *testing.T) {
	s, transport := strictServer(t, "redact", []string{})
	code, body, _ := do(t, s, "POST", "/v1/chat/completions",
		`{"model":"m-a","messages":[{"role":"user","content":"hi"}]}`, nil)
	if code != 403 || transport.called.Load() != 0 {
		t.Fatalf("strict block: %d called=%d %v", code, transport.called.Load(), body)
	}
}

func TestStaticDashboardAndFavicon(t *testing.T) {
	s, _ := newTestServer(t, config.Default(), nil, nil)
	req := httptest.NewRequest("GET", "/", nil)
	req.Host = "127.0.0.1:17070"
	req.RemoteAddr = "127.0.0.1:1234"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Bansos Router") {
		t.Fatalf("dashboard: %d", rec.Code)
	}
	req = httptest.NewRequest("GET", "/favicon.ico", nil)
	req.Host = "127.0.0.1:17070"
	req.RemoteAddr = "127.0.0.1:1234"
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.Len() == 0 {
		t.Fatalf("favicon: %d", rec.Code)
	}
}

func TestProtocolsAndStreaming(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		if req["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m-a\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hel\"},\"finish_reason\":null}]}\n\n" +
				"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m-a\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":2}}\n\n" +
				"data: [DONE]\n\n"))
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		chatOK("hello")(w, r)
	}))
	defer srv.Close()
	ups := []upstreams.Upstream{
		&fakeUpstream{id: "a", chatURL: srv.URL, models: []upstreams.ModelDef{model("m-a", "a", 100_000, 4096)}},
	}
	s, _ := newTestServer(t, config.Default(), ups, nil)

	code, _, raw := do(t, s, "POST", "/v1/chat/completions",
		`{"model":"m-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if code != 200 || !strings.Contains(raw, "hel") || !strings.Contains(raw, "[DONE]") {
		t.Fatalf("chat stream: %d %s", code, raw)
	}
	code, body, raw := do(t, s, "POST", "/v1/messages",
		`{"model":"m-a","max_tokens":100,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if code != 200 || body["type"] != "message" || !strings.Contains(raw, "hello") {
		t.Fatalf("anthropic: %d %s", code, raw)
	}
	code, _, raw = do(t, s, "POST", "/v1/responses",
		`{"model":"m-a","input":"hi"}`, nil)
	if code != 200 || !strings.Contains(raw, "hello") {
		t.Fatalf("responses: %d %s", code, raw)
	}
	code, _, raw = do(t, s, "POST", "/v1/messages",
		`{"model":"m-a","max_tokens":100,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if code != 200 || !strings.Contains(raw, "message_start") || !strings.Contains(raw, "hel") {
		t.Fatalf("anthropic stream: %d %s", code, raw)
	}
	code, _, raw = do(t, s, "POST", "/v1/responses",
		`{"model":"m-a","input":"hi","stream":true}`, nil)
	if code != 200 || !strings.Contains(raw, "response.created") || !strings.Contains(raw, "hel") {
		t.Fatalf("responses stream: %d %s", code, raw)
	}
}
