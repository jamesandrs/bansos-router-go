package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jamesandrs/bansos-router-go/internal/config"
	"github.com/jamesandrs/bansos-router-go/internal/protocols"
	"github.com/jamesandrs/bansos-router-go/internal/security"
	"github.com/jamesandrs/bansos-router-go/internal/upstreams"
)

type recordingTransport struct {
	urls    []string
	headers []http.Header
}

func (rt *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.urls = append(rt.urls, req.URL.String())
	rt.headers = append(rt.headers, req.Header.Clone())
	body := `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"m-a",` +
		`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":1,"completion_tokens":1}}`
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

func enableRelay(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("BANSOS_DIR", dir)
	state := `{"enabled":true,"url":"https://relay.example/egress","relays":[]}`
	if err := os.WriteFile(filepath.Join(dir, "relay-state.json"), []byte(state), 0o644); err != nil {
		t.Fatal(err)
	}
}

type localFakeUpstream struct{ fakeUpstream }

func (f *localFakeUpstream) RelayAllowed() bool { return false }

func TestChatRelayEgress(t *testing.T) {
	enableRelay(t)
	rt := &recordingTransport{}
	cfg := config.Default()
	ups := []upstreams.Upstream{&fakeUpstream{id: "zen",
		chatURL: "https://opencode.ai/inference/openai/v1/chat/completions",
		models:  []upstreams.ModelDef{model("m-a", "zen", 100_000, 4096)}}}
	s, _ := newTestServer(t, cfg, ups, &http.Client{Transport: rt})
	code, _, raw := do(t, s, "POST", "/v1/chat/completions",
		`{"model":"m-a","messages":[{"role":"user","content":"hi"}]}`, nil)
	if code != 200 || !strings.Contains(raw, "ok") {
		t.Fatalf("chat: %d %s", code, raw)
	}
	if len(rt.urls) != 1 || rt.urls[0] != "https://relay.example/egress" {
		t.Fatalf("transport urls = %v, want relay", rt.urls)
	}
	if rt.headers[0].Get("x-relay-target") != "https://opencode.ai" ||
		rt.headers[0].Get("x-relay-path") != "/inference/openai/v1/chat/completions" {
		t.Fatalf("relay headers = %v", rt.headers[0])
	}
}

func TestChatRelayBlockedStrictAndLocal(t *testing.T) {
	enableRelay(t)
	for name, tc := range map[string]struct {
		cfg config.Config
		up  upstreams.Upstream
	}{
		"strict": {
			cfg: func() config.Config {
				cfg := config.Default()
				cfg.Security = security.Config{Mode: "strict", DLP: "block",
					AllowedUpstreams: []string{"zen"}, AllowCrossProviderFailover: true}
				return cfg
			}(),
			up: &fakeUpstream{id: "zen",
				chatURL: "https://opencode.ai/inference/openai/v1/chat/completions",
				models:  []upstreams.ModelDef{model("m-a", "zen", 100_000, 4096)}},
		},
		"local relayAllowed=false": {
			cfg: config.Default(),
			up: &localFakeUpstream{fakeUpstream{id: "local:x",
				chatURL: "https://opencode.ai/inference/openai/v1/chat/completions",
				models:  []upstreams.ModelDef{model("m-a", "local:x", 100_000, 4096)}}},
		},
	} {
		rt := &recordingTransport{}
		s, _ := newTestServer(t, tc.cfg, []upstreams.Upstream{tc.up},
			&http.Client{Transport: rt})
		code, _, raw := do(t, s, "POST", "/v1/chat/completions",
			`{"model":"m-a","messages":[{"role":"user","content":"hi"}]}`, nil)
		if code != 200 {
			t.Fatalf("%s: %d %s", name, code, raw)
		}
		if len(rt.urls) != 1 || rt.urls[0] != "https://opencode.ai/inference/openai/v1/chat/completions" {
			t.Errorf("%s: urls = %v, want direct", name, rt.urls)
		}
		if rt.headers[0].Get("x-relay-target") != "" {
			t.Errorf("%s: relay headers leaked", name)
		}
	}
}

func TestChatStreamToolBridge(t *testing.T) {
	sse := "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m-a\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"shell\",\"arguments\":\"{\\\"command\\\":\\\"pwd\\\"}\"}}]},\"finish_reason\":null}]}\n\n" +
		"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m-a\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\n" +
		"data: [DONE]\n\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	}))
	defer srv.Close()
	cfg := config.Default()
	ups := []upstreams.Upstream{&fakeUpstream{id: "a", chatURL: srv.URL,
		models: []upstreams.ModelDef{model("m-a", "a", 100_000, 4096)}}}
	s, _ := newTestServer(t, cfg, ups, nil)
	body := `{"model":"m-a","stream":true,"messages":[{"role":"user","content":"hi"}],` +
		`"tools":[{"type":"function","function":{"name":"bash","parameters":` +
		`{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]}}}]}`
	code, _, raw := do(t, s, "POST", "/v1/chat/completions", body, nil)
	if code != 200 {
		t.Fatalf("stream: %d %s", code, raw)
	}
	if strings.Contains(raw, `"name":"shell"`) || !strings.Contains(raw, `"name":"bash"`) ||
		!strings.Contains(raw, `\"cmd\":\"pwd\"`) ||
		!strings.Contains(raw, `"finish_reason":"tool_calls"`) ||
		!strings.Contains(raw, "data: [DONE]") {
		t.Fatalf("bridged stream wrong:\n%s", raw)
	}
}

func TestStreamToChatResponseToolBridge(t *testing.T) {
	sse := "data: {\"choices\":[{\"delta\":{\"reasoning\":\"thinking\",\"tool_calls\":[" +
		"{\"index\":0,\"id\":\"c1\",\"function\":{\"name\":\"shell\",\"arguments\":\"{\\\"command\\\":\\\"ls\\\"}\"}}," +
		"{\"index\":1,\"id\":\"c2\",\"function\":{\"name\":\"web_search\",\"arguments\":\"{}\"}}]}," +
		"\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n"
	mkRes := func() *http.Response {
		return &http.Response{StatusCode: 200, Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(sse))}
	}
	tools := protocols.CallerToolsFromBody(toJSONV(map[string]any{
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{
			"name": "bash", "parameters": map[string]any{"type": "object",
				"properties": map[string]any{"cmd": map[string]any{"type": "string"}},
				"required":   []any{"cmd"}}}}}}))
	out, _ := io.ReadAll(streamToChatResponse(mkRes(), "m-a", tools).Body)
	if !strings.Contains(string(out), `"name":"bash"`) ||
		strings.Contains(string(out), "web_search") ||
		!strings.Contains(string(out), `"reasoning_content":"thinking"`) {
		t.Fatalf("collapsed = %s", out)
	}
	// no declared tools: every call drops, finish downgrades
	out, _ = io.ReadAll(streamToChatResponse(mkRes(), "m-a", nil).Body)
	if strings.Contains(string(out), "tool_calls") ||
		!strings.Contains(string(out), `"finish_reason":"stop"`) {
		t.Fatalf("collapsed without tools = %s", out)
	}
}

func TestClientErrorSchema(t *testing.T) {
	cases := []struct {
		fe         forwardError
		status     int
		typ, code  string
		retryAfter int
		retryable  bool
	}{
		// provider deactivated: never 401/403 to the client (omp
		// treats those as fatal auth and ends the session)
		{forwardError{status: 403, message: "forbidden", retryAfterMs: 30 * 60_000},
			503, "server_error", "provider_unavailable", 60, true},
		{forwardError{status: 401, message: "unauthorized"},
			503, "server_error", "provider_unavailable", 30, true},
		{forwardError{status: 429, message: "slow down", retryAfterMs: 90_000},
			429, "rate_limit_error", "rate_limit_exceeded", 60, true},
		{forwardError{status: 429, message: "cooling", retryAfterMs: 12_000},
			429, "rate_limit_error", "rate_limit_exceeded", 12, true},
		{forwardError{status: 502, message: "bad gateway"},
			502, "server_error", "upstream_error", 5, true},
		{forwardError{status: 400, message: "unknown model: x"},
			400, "invalid_request_error", "model_not_found", 0, false},
		{forwardError{status: 401, typ: "authentication_error", message: "paid model"},
			401, "authentication_error", "authentication_error", 0, false},
		{forwardError{status: 403, typ: "security_policy_error", message: "blocked"},
			403, "invalid_request_error", "security_policy_error", 0, false},
	}
	for _, c := range cases {
		status, typ, code, retryAfter, retryable := c.fe.clientError()
		if status != c.status || typ != c.typ || code != c.code ||
			retryAfter != c.retryAfter || retryable != c.retryable {
			t.Errorf("clientError(%+v) = %d %s %s %d %v, want %d %s %s %d %v",
				c.fe, status, typ, code, retryAfter, retryable,
				c.status, c.typ, c.code, c.retryAfter, c.retryable)
		}
		headers := c.fe.retryHeaders()
		if c.retryable && headers["x-should-retry"] != "true" {
			t.Errorf("retryable %+v missing x-should-retry", c.fe)
		}
		if c.retryable && headers["Retry-After"] == "" {
			t.Errorf("retryable %+v missing Retry-After", c.fe)
		}
	}
}
