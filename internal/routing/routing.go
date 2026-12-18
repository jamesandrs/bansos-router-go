// Package routing holds retry policy and model combos.
//
// Ported from src/daemon/routing.ts in jamesandrs/bansos-router with
// go-anything (bridge/record/diff/fuzz/gate); see
// docs/go-anything/routing.md for the evidence. normalizeRetry,
// normalizeRouting, defaultRouting and findCombo stayed in the original
// at bridge time (class-typed / function-typed signatures) and land with
// their callers in later units.
package routing

import (
	"encoding/json"
	"math"
	"regexp"
	"strings"
)

type Retry struct {
	MaxRetries        int `json:"maxRetries"`
	MaxTimeoutSeconds int `json:"maxTimeoutSeconds"`
}

type Combo struct {
	Name   string   `json:"name"`
	Models []string `json:"models"`
}

var DefaultRetry = Retry{MaxRetries: 2, MaxTimeoutSeconds: 15}

const (
	MaxRetriesLimit        = 10
	MaxTimeoutSecondsLimit = 300
	MaxCombos              = 50
	MaxComboModels         = 20
)

// ComboNameRE: combo names become model ids (combo/<name>), keep id-safe.
var ComboNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// NormalizeRetry clamps retry settings to their limits (TS normalizeRetry).
func NormalizeRetry(raw json.RawMessage) Retry {
	var r struct {
		MaxRetries        any `json:"maxRetries"`
		MaxTimeoutSeconds any `json:"maxTimeoutSeconds"`
	}
	_ = json.Unmarshal(raw, &r)
	return Retry{
		MaxRetries:        clampInt(r.MaxRetries, DefaultRetry.MaxRetries, 0, MaxRetriesLimit),
		MaxTimeoutSeconds: clampInt(r.MaxTimeoutSeconds, DefaultRetry.MaxTimeoutSeconds, 0, MaxTimeoutSecondsLimit),
	}
}

// NormalizeCombos drops invalid/duplicate combos and empty model lists,
// dedupes model ids, caps counts (TS normalizeCombos, gate-passed).
func NormalizeCombos(raw json.RawMessage) []Combo {
	var entries []struct {
		Name   any   `json:"name"`
		Models []any `json:"models"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil {
		return []Combo{}
	}
	combos := []Combo{}
	seen := map[string]bool{}
	for _, e := range entries {
		name, ok := e.Name.(string)
		if !ok || !ComboNameRE.MatchString(strings.TrimSpace(name)) {
			continue
		}
		cleanName := strings.TrimSpace(name)
		if seen[strings.ToLower(cleanName)] || e.Models == nil {
			continue
		}
		models := []string{}
		modelSeen := map[string]bool{}
		for _, m := range e.Models {
			s, ok := m.(string)
			if !ok || strings.TrimSpace(s) == "" {
				continue
			}
			trimmed := strings.TrimSpace(s)
			if modelSeen[trimmed] {
				continue
			}
			modelSeen[trimmed] = true
			models = append(models, trimmed)
			if len(models) >= MaxComboModels {
				break
			}
		}
		if len(models) == 0 {
			continue
		}
		seen[strings.ToLower(cleanName)] = true
		combos = append(combos, Combo{Name: cleanName, Models: models})
		if len(combos) >= MaxCombos {
			break
		}
	}
	return combos
}

// ComboID is the model id a combo is requested and listed as (TS comboId).
func ComboID(name string) string { return "combo/" + name }

func clampInt(value any, fallback, min, max int) int {
	n, ok := value.(float64)
	if !ok || math.IsNaN(n) || math.IsInf(n, 0) {
		if s, isStr := value.(string); isStr {
			if f, err := json.Number(s).Float64(); err == nil {
				n, ok = f, true
			}
		}
		if !ok {
			return fallback
		}
	}
	r := int(math.Round(n))
	if r < min {
		return min
	}
	if r > max {
		return max
	}
	return r
}
