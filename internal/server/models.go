package server

import (
	"net/http"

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
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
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

	s.sendJSON(w, r, 200, map[string]any{
		"object": "list",
		// false while the first live refresh runs: list is only the seed
		"catalog_ready":      cat.Ready(),
		"catalog_refreshing": cat.Refreshing(),
		"data":               data,
	}, nil)
}
