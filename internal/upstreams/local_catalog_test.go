package upstreams

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jamesandrs/bansos-router-go/internal/config"
)

func TestLocalCatalog(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"object":"list","data":[
			{"id":"freebuff-1","name":"Freebuff One","context_length":200000,
			 "max_completion_tokens":32000,"reasoning":true,
			 "capabilities":{"tools":true,"vision":true}},
			{"id":"plain"},
			{"id":"plain"},
			{"id":"embed-1","type":"embedding"},
			{"name":"named-only","limit":{"context":64000,"output":8000},
			 "modalities":{"input":["text","image"]}},
			{"object":"model"}
		]}`))
	}))
	defer srv.Close()
	u := newLocalUpstream(srv.Client(), config.LocalUpstream{
		Name: "freebuff", BaseURL: srv.URL + "/v1/", APIKey: "tok"})
	models, ok := u.FetchCatalog(context.Background())
	if !ok || len(models) != 3 {
		t.Fatalf("models=%+v ok=%v", models, ok)
	}
	if gotPath != "/v1/models" || gotAuth != "Bearer "+"tok" {
		t.Errorf("request = %s auth=%q", gotPath, gotAuth)
	}
	m := models[0]
	if m.ID != "freebuff-1" || m.Name != "Freebuff One" || m.Source != "local" ||
		m.ContextWindow != 200000 || m.MaxTokens != 32000 || !m.Reasoning ||
		m.SupportsTools == nil || !*m.SupportsTools || len(m.Input) != 2 {
		t.Errorf("mapped model = %+v", m)
	}
	if models[1].ContextWindow != 128000 || models[1].MaxTokens != 16384 ||
		models[1].Name != "plain" || models[1].Source != "local" {
		t.Errorf("defaults = %+v", models[1])
	}
	if models[2].ID != "named-only" || models[2].ContextWindow != 64000 ||
		models[2].MaxTokens != 8000 || len(models[2].Input) != 2 {
		t.Errorf("limit/modalities = %+v", models[2])
	}
	if u.RelayAllowed() {
		t.Error("local upstream must stay relayAllowed=false")
	}
}

func TestLocalCatalogFailures(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"http error": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) },
		"empty":      func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"data":[]}`)) },
		"malformed":  func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`nope`)) },
	} {
		srv := httptest.NewServer(handler)
		u := newLocalUpstream(srv.Client(), config.LocalUpstream{Name: "x", BaseURL: srv.URL})
		if _, ok := u.FetchCatalog(context.Background()); ok {
			t.Errorf("%s: ok=true, want false", name)
		}
		srv.Close()
	}
	// {models:[...]} shape
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"models":[{"id":"m1","max_model_len":32768}]}`))
	}))
	defer srv.Close()
	u := newLocalUpstream(srv.Client(), config.LocalUpstream{Name: "x", BaseURL: srv.URL})
	models, ok := u.FetchCatalog(context.Background())
	if !ok || len(models) != 1 || models[0].ContextWindow != 32768 {
		t.Errorf("models shape = %+v ok=%v", models, ok)
	}
}
