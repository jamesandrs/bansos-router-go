package relay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type fakeDoer struct {
	calls     []*http.Request
	bodies    []string
	failFirst bool
	status    int
}

func (f *fakeDoer) Do(req *http.Request) (*http.Response, error) {
	f.calls = append(f.calls, req)
	data, _ := io.ReadAll(req.Body)
	f.bodies = append(f.bodies, string(data))
	if f.failFirst && len(f.calls) == 1 {
		return nil, errors.New("relay down")
	}
	status := f.status
	if status == 0 {
		status = 200
	}
	return &http.Response{StatusCode: status, Header: http.Header{},
		Body: io.NopCloser(strings.NewReader("ok"))}, nil
}

func TestFetchViaRelay(t *testing.T) {
	client := &fakeDoer{}
	headers := http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer dummy"}}
	res, err := Fetch(context.Background(), client,
		State{Enabled: true, URL: "https://relay.example/egress"}, "POST",
		"https://opencode.ai/inference/openai/v1/chat/completions?x=1",
		headers, []byte(`{"model":"m"}`), true)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("res=%v err=%v", res, err)
	}
	if len(client.calls) != 1 {
		t.Fatalf("calls = %d", len(client.calls))
	}
	req := client.calls[0]
	if req.URL.String() != "https://relay.example/egress" || req.Method != "POST" {
		t.Errorf("relay request = %s %s", req.Method, req.URL)
	}
	if got := req.Header.Get("x-relay-target"); got != "https://opencode.ai" {
		t.Errorf("x-relay-target = %q", got)
	}
	if got := req.Header.Get("x-relay-path"); got != "/inference/openai/v1/chat/completions?x=1" {
		t.Errorf("x-relay-path = %q", got)
	}
	if req.Header.Get("Authorization") != "Bearer dummy" || client.bodies[0] != `{"model":"m"}` {
		t.Errorf("headers/body not preserved: %v %q", req.Header, client.bodies[0])
	}
	if headers.Get("x-relay-target") != "" {
		t.Error("caller headers mutated")
	}
}

func TestFetchDirectCases(t *testing.T) {
	cases := []struct {
		name      string
		state     State
		target    string
		permitted bool
	}{
		{"disabled", State{Enabled: false, URL: "https://relay.example"}, "https://api.kilo.ai/api/gateway/chat/completions", true},
		{"no url", State{Enabled: true}, "https://api.kilo.ai/api/gateway/chat/completions", true},
		{"not permitted (strict/local)", State{Enabled: true, URL: "https://relay.example"}, "https://api.llm7.io/v1/chat/completions", false},
		{"origin not allowed", State{Enabled: true, URL: "https://relay.example"}, "https://oai.endpoints.kepler.ai.cloud.ovh.net/v1/chat/completions", true},
		{"local origin", State{Enabled: true, URL: "https://relay.example"}, "http://127.0.0.1:3457/v1/chat/completions", true},
		{"lookalike host", State{Enabled: true, URL: "https://relay.example"}, "https://opencode.ai.evil.example/chat/completions", true},
		{"http scheme", State{Enabled: true, URL: "https://relay.example"}, "http://opencode.ai/chat/completions", true},
	}
	for _, tc := range cases {
		client := &fakeDoer{}
		if _, err := Fetch(context.Background(), client, tc.state, "POST", tc.target, nil, []byte("{}"), tc.permitted); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(client.calls) != 1 || client.calls[0].URL.String() != tc.target {
			t.Errorf("%s: calls = %v, want direct to %s", tc.name, client.calls, tc.target)
		}
		if client.calls[0].Header.Get("x-relay-target") != "" {
			t.Errorf("%s: relay headers leaked on direct request", tc.name)
		}
	}
}

func TestFetchFallsBackOnRelayError(t *testing.T) {
	client := &fakeDoer{failFirst: true}
	res, err := Fetch(context.Background(), client,
		State{Enabled: true, URL: "https://relay.example"}, "POST",
		"https://api.llm7.io/v1/chat/completions", nil, []byte(`{"a":1}`), true)
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("res=%v err=%v", res, err)
	}
	if len(client.calls) != 2 || client.calls[1].URL.String() != "https://api.llm7.io/v1/chat/completions" {
		t.Fatalf("calls = %v", client.calls)
	}
	if client.bodies[1] != `{"a":1}` {
		t.Errorf("fallback body = %q", client.bodies[1])
	}
}

func TestFetchRelayHTTPErrorNoFallback(t *testing.T) {
	client := &fakeDoer{status: 502}
	res, err := Fetch(context.Background(), client,
		State{Enabled: true, URL: "https://relay.example"}, "POST",
		"https://api.kilo.ai/api/gateway/chat/completions", nil, []byte("{}"), true)
	if err != nil || res.StatusCode != 502 || len(client.calls) != 1 {
		t.Fatalf("res=%v err=%v calls=%d", res, err, len(client.calls))
	}
}

func TestOrigin(t *testing.T) {
	for raw, want := range map[string]string{
		"https://OPENCODE.ai:443/x":  "https://opencode.ai",
		"https://api.kilo.ai:8443/x": "https://api.kilo.ai:8443",
		"http://127.0.0.1:3457/v1":   "http://127.0.0.1:3457",
	} {
		if got, ok := Origin(raw); !ok || got != want {
			t.Errorf("Origin(%q) = %q,%v want %q", raw, got, ok, want)
		}
	}
	if _, ok := Origin("/relative"); ok {
		t.Error("relative URL should have no origin")
	}
}
