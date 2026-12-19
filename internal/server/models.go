package server

import (
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/jamesandrs/bansos-router-go/internal/routing"
	"github.com/jamesandrs/bansos-router-go/internal/upstreams"
)

func supportsTools(m upstreams.ModelDef) bool {
	return m.SupportsTools == nil || *m.SupportsTools
}

func hasImage(m upstreams.ModelDef) bool {
	for _, in := range m.Input {
		if in == "image" {
			return true
		}
	}
	return false
}

// GET /v1/models (and /models): combos first with min context / min max
// output across members, then servable models (?all for the full list).
var modelsCache struct {
	sync.Mutex
	key  string
	body []byte
	at   time.Time
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	// 2s response cache: catalog/config change rarely, marshaling
	// 48 model maps per request dominated this endpoint.
	cacheKey := r.URL.RawQuery
	modelsCache.Lock()
	if modelsCache.key == cacheKey && time.Since(modelsCache.at) < 2*time.Second && modelsCache.body != nil {
		body := modelsCache.body
		modelsCache.Unlock()
		h := w.Header()
		h.Set("Content-Type", "application/json")
		h.Set("Content-Length", strconv.Itoa(len(body)))
		for k, v := range corsHeadersForOrigin(r.Header.Get("Origin")) {
			h.Set(k, v)
		}
		w.WriteHeader(200)
		_, _ = w.Write(body)
		return
	}
	modelsCache.Unlock()
	cfg := s.Config()
	cat := s.Catalog()
	_, listAll := r.URL.Query()["all"]

	data := []map[string]any{}
	for _, combo := range cfg.Combos {
		members := []upstreams.ModelDef{}
		for _, id := range combo.Models {
			if m, ok := cat.Resolve(id); ok {
				members = append(members, m)
			}
		}
		if len(members) == 0 {
			continue
		}
		ctxWin, maxTok := members[0].ContextWindow, members[0].MaxTokens
		reasoning, image, tools := false, false, false
		for _, m := range members {
			ctxWin = min(ctxWin, m.ContextWindow)
			maxTok = min(maxTok, m.MaxTokens)
			reasoning = reasoning || m.Reasoning
			image = image || hasImage(m)
			tools = tools || supportsTools(m)
		}
		input := []string{"text"}
		if image {
			input = []string{"text", "image"}
		}
		data = append(data, map[string]any{
			"id": routing.ComboID(combo.Name), "object": "model", "created": 0,
			"owned_by": "combo", "source": "combo", "name": "Combo: " + combo.Name,
			"context_window": ctxWin, "context_length": ctxWin,
			"max_tokens": maxTok, "max_completion_tokens": maxTok, "maxTokens": maxTok,
			"reasoning": reasoning, "input": input, "supports_tools": tools,
			"combo_models": combo.Models,
		})
	}

	models := cat.ServableModels()
	if listAll {
		models = cat.Models()
	}
	for _, m := range models {
		data = append(data, map[string]any{
			"id": m.ID, "object": "model", "created": 0,
			"owned_by": m.Source, "source": m.Source, "name": m.Name,
			"context_window": m.ContextWindow, "context_length": m.ContextWindow,
			"max_tokens": m.MaxTokens, "maxTokens": m.MaxTokens,
			"reasoning": m.Reasoning, "input": orEmpty(m.Input),
			"supports_tools": supportsTools(m),
		})
	}

	payload, _ := json.Marshal(map[string]any{
		"object": "list",
		// false while the first live refresh runs: list is only the seed
		"catalog_ready":      cat.Ready(),
		"catalog_refreshing": cat.Refreshing(),
		"data":               data,
	})
	modelsCache.Lock()
	modelsCache.key, modelsCache.body, modelsCache.at = cacheKey, payload, time.Now()
	modelsCache.Unlock()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(payload)))
	for k, v := range corsHeadersForOrigin(r.Header.Get("Origin")) {
		h.Set(k, v)
	}
	w.WriteHeader(200)
	_, _ = w.Write(payload)
}
