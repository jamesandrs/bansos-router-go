// Upstream clients: the fetch/transform half of src/upstreams/ in
// jamesandrs/bansos-router (types.ts, index.ts, zen.ts, kilo.ts, llm7.ts,
// ovh.ts, local.ts). Model classification lives in upstreams.go (gated
// port); this file wires it to HTTP.
//
// NOTE: upstreams.go's gated `func ModelDef(partial)` collides with the
// ModelDef struct below; the gated function needs renaming (e.g.
// MakeModelDef) at integration time. This file follows the typed contract.
package upstreams

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jamesandrs/bansos-router-go/internal/cli"
	"github.com/jamesandrs/bansos-router-go/internal/config"
	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
	"github.com/jamesandrs/bansos-router-go/internal/protocols"
)

// Compatibility is ModelCompatibility (types.ts).
type Compatibility struct {
	SupportsReasoningEffort bool   `json:"supportsReasoningEffort"`
	SupportsDeveloperRole   bool   `json:"supportsDeveloperRole"`
	ThinkingFormat          string `json:"thinkingFormat,omitempty"` // "content" | "reasoning-field"
}

// ModelCost is the always-zero cost object.
type ModelCost struct {
	Input      int `json:"input"`
	Output     int `json:"output"`
	CacheRead  int `json:"cacheRead"`
	CacheWrite int `json:"cacheWrite"`
}

// ModelDef is one catalog model (types.ts ModelDef). Source is the
// upstream source: "zen" | "kilo" | "llm7" | "ovh" | "local". Paid models
// are billed to the user's own upstream account: explicit request only,
// never a failover target or the smart default.
type ModelDef struct {
	ID            string        `json:"id"`
	Name          string        `json:"name"`
	Source        string        `json:"source"`
	Reasoning     bool          `json:"reasoning"`
	ContextWindow int           `json:"contextWindow"`
	MaxTokens     int           `json:"maxTokens"`
	Input         []string      `json:"input"`
	Compat        Compatibility `json:"compat"`
	Cost          ModelCost     `json:"cost"`
	WireAPI       string        `json:"wireApi,omitempty"` // "" (chat) | "responses"
	SupportsTools *bool         `json:"supportsTools,omitempty"`
	Paid          bool          `json:"paid,omitempty"`
}

func boolPtr(b bool) *bool { return &b }

func cloneModel(m ModelDef) ModelDef {
	m.Input = append([]string{}, m.Input...)
	if m.SupportsTools != nil {
		m.SupportsTools = boolPtr(*m.SupportsTools)
	}
	return m
}

// ToJSONV renders the model as the TS object: cost first (modelDef spread
// order), then the partial fields, wireApi/paid/supportsTools only when set.
func (m ModelDef) ToJSONV() jsonv.Value {
	inputs := make([]jsonv.Value, len(m.Input))
	for i, s := range m.Input {
		inputs[i] = jsonv.Str(s)
	}
	compat := jsonv.Object(
		member("supportsReasoningEffort", jsonv.Bool(m.Compat.SupportsReasoningEffort)),
		member("supportsDeveloperRole", jsonv.Bool(m.Compat.SupportsDeveloperRole)),
	)
	if m.Compat.ThinkingFormat != "" {
		compat = compat.With("thinkingFormat", jsonv.Str(m.Compat.ThinkingFormat))
	}
	out := jsonv.Object(
		member("cost", zeroCost()),
		member("id", jsonv.Str(m.ID)),
		member("name", jsonv.Str(m.Name)),
		member("source", jsonv.Str(m.Source)),
		member("reasoning", jsonv.Bool(m.Reasoning)),
		member("contextWindow", jsonv.Int(int64(m.ContextWindow))),
		member("maxTokens", jsonv.Int(int64(m.MaxTokens))),
		member("input", jsonv.Array(inputs...)),
		member("compat", compat),
	)
	if m.WireAPI != "" {
		out = out.With("wireApi", jsonv.Str(m.WireAPI))
	}
	if m.Paid {
		out = out.With("paid", jsonv.Bool(true))
	}
	if m.SupportsTools != nil {
		out = out.With("supportsTools", jsonv.Bool(*m.SupportsTools))
	}
	return out
}

// ModelDefFromJSONV parses a TS-shaped model object (e.g. from the gated
// KiloModel/ZenModelFromIndex). Missing input defaults to ["text"].
func ModelDefFromJSONV(v jsonv.Value) ModelDef {
	m := ModelDef{Input: []string{"text"}}
	if v.Kind() != jsonv.KindObject {
		return m
	}
	m.ID, _ = optProp(v, "id").AsString()
	m.Name, _ = optProp(v, "name").AsString()
	m.Source, _ = optProp(v, "source").AsString()
	m.Reasoning, _ = optProp(v, "reasoning").AsBool()
	m.ContextWindow = int(jsNumber(optProp(v, "contextWindow")))
	m.MaxTokens = int(jsNumber(optProp(v, "maxTokens")))
	if inputs := optProp(v, "input"); inputs.Kind() == jsonv.KindArray {
		m.Input = []string{}
		for _, item := range inputs.Items() {
			if s, ok := item.AsString(); ok {
				m.Input = append(m.Input, s)
			}
		}
	}
	compat := optProp(v, "compat")
	m.Compat.SupportsReasoningEffort, _ = optProp(compat, "supportsReasoningEffort").AsBool()
	m.Compat.SupportsDeveloperRole, _ = optProp(compat, "supportsDeveloperRole").AsBool()
	m.Compat.ThinkingFormat, _ = optProp(compat, "thinkingFormat").AsString()
	if s, ok := optProp(v, "wireApi").AsString(); ok {
		m.WireAPI = s
	}
	if tools, ok := v.Get("supportsTools"); ok {
		if b, ok := tools.AsBool(); ok {
			m.SupportsTools = boolPtr(b)
		}
	}
	m.Paid, _ = optProp(v, "paid").AsBool()
	return m
}

// Upstream is one model source (types.ts Upstream). FetchCatalog returns
// ok=false when unreachable: the caller keeps last-known models.
// TransformRequestBody/RetryShape may return the body or nil (RetryShape
// nil means nothing would change). Pace waits for the upstream's
// client-side pacing slot.
type Upstream interface {
	ID() string
	Kind() string // "remote-keyless" | "local-openai"
	RelayAllowed() bool
	ChatURL() string
	ResponsesURL() string // "" unless the upstream serves wireApi:"responses" models
	FetchCatalog(ctx context.Context) ([]ModelDef, bool)
	RequestHeaders(m *ModelDef, caller http.Header) map[string]string
	TransformRequestBody(body map[string]any, m ModelDef) map[string]any
	RetryShape(body map[string]any, m ModelDef) map[string]any
	Pace(ctx context.Context, m ModelDef) error
}

// BuildUpstreams mirrors buildUpstreams(): zen, kilo (cfg key/models),
// llm7, ovh, then configured locals. A nil client uses http.DefaultClient.
func BuildUpstreams(cfg config.Config, client *http.Client) []Upstream {
	if client == nil {
		client = http.DefaultClient
	}
	ups := []Upstream{
		newZenUpstream(client),
		newKiloUpstream(client, cfg.KiloAPIKey, cfg.KiloModels),
		newLLM7Upstream(client),
		newOVHUpstream(client),
	}
	for _, local := range cfg.LocalUpstreams {
		ups = append(ups, newLocalUpstream(client, local))
	}
	return ups
}

// SeededModels is SEEDED_MODELS: zen + llm7 + ovh pinned models, so the
// daemon works before any network call.
func SeededModels() []ModelDef {
	out := []ModelDef{}
	out = append(out, zenSeedModels()...)
	out = append(out, llm7SeedModels()...)
	out = append(out, ovhSeedModels()...)
	return out
}

// PickSmartDefault wraps the gated pickSmartDefaultModel (fallback
// "big-pickle").
func PickSmartDefault(models []ModelDef) string {
	vals := make([]jsonv.Value, len(models))
	for i, m := range models {
		vals[i] = m.ToJSONV()
	}
	id, err := PickSmartDefaultModel(vals, nil)
	if err != nil || id == "" {
		return "big-pickle"
	}
	return id
}

// --- shared HTTP/JSON helpers ---

func httpClientOrDefault(c *http.Client) *http.Client {
	if c == nil {
		return http.DefaultClient
	}
	return c
}

// fetchJSON GETs url with a timeout and parses the body; ok=false on any
// failure or non-2xx (TS: !res.ok or throw -> null).
func fetchJSON(ctx context.Context, client *http.Client, url string, headers map[string]string, timeout time.Duration) (jsonv.Value, bool) {
	v, ok, _ := fetchJSONChecked(ctx, client, url, headers, timeout)
	return v, ok
}

// fetchJSONChecked additionally reports malformed=true when the response
// was HTTP-ok but the body was not JSON (TS res.json() throws there,
// while a non-ok response is handled without parsing).
func fetchJSONChecked(ctx context.Context, client *http.Client, url string, headers map[string]string, timeout time.Duration) (jsonv.Value, bool, bool) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return jsonv.Null(), false, false
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	res, err := httpClientOrDefault(client).Do(req)
	if err != nil {
		return jsonv.Null(), false, false
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, res.Body)
		return jsonv.Null(), false, false
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return jsonv.Null(), false, false
	}
	v, err := jsonv.Parse(data)
	if err != nil {
		return jsonv.Null(), false, true
	}
	return v, true, false
}

// fetchModelsDevIndex fetches the models.dev index but decodes only
// the opencode.models subtree. The full index is megabytes of other
// providers; parsing it into a jsonv DOM (10-30x wire size) was the
// catalog-refresh heap peak. Same ok/malformed semantics as
// fetchJSONChecked.
func fetchModelsDevIndex(ctx context.Context, client *http.Client, url string, timeout time.Duration) (jsonv.Value, bool, bool) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return jsonv.Null(), false, false
	}
	res, err := httpClientOrDefault(client).Do(req)
	if err != nil {
		return jsonv.Null(), false, false
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, res.Body)
		return jsonv.Null(), false, false
	}
	var envelope struct {
		Opencode struct {
			Models json.RawMessage `json:"models"`
		} `json:"opencode"`
	}
	dec := json.NewDecoder(io.LimitReader(res.Body, 64<<20))
	if err := dec.Decode(&envelope); err != nil {
		return jsonv.Null(), false, true
	}
	if dec.More() {
		return jsonv.Null(), false, true
	}
	if len(envelope.Opencode.Models) == 0 {
		return jsonv.Undefined(), true, false
	}
	models, err := jsonv.Parse(envelope.Opencode.Models)
	if err != nil {
		return jsonv.Null(), false, true
	}
	return models, true, false
}

func jString(v jsonv.Value, key string) string {
	s, _ := optProp(v, key).AsString()
	return s
}

func jArray(v jsonv.Value, key string) []jsonv.Value {
	arr := optProp(v, key)
	if arr.Kind() != jsonv.KindArray {
		return nil
	}
	return arr.Items()
}

// --- seed catalogs (llm7.ts LLM7_MODELS, ovh.ts OVH_MODELS; zen seeds come
// from the gated zenSeeds table) ---

func zenSeedModels() []ModelDef {
	out := make([]ModelDef, len(zenSeeds))
	for i, s := range zenSeeds {
		out[i] = ModelDef{
			ID: s.id, Name: s.name, Source: "zen", Reasoning: s.reasoning,
			ContextWindow: int(s.contextWindow), MaxTokens: int(s.maxTokens),
			Input: append([]string{}, s.input...),
		}
	}
	return out
}

func llm7SeedModels() []ModelDef {
	noTools := false
	return []ModelDef{
		{ID: "gemma4:31b", Name: "Gemma 4 31B", Source: "llm7", ContextWindow: 256_000, MaxTokens: 16_384, Input: []string{"text", "image"}},
		{ID: "gpt-oss:20b", Name: "gpt-oss:20b", Source: "llm7", ContextWindow: 128_000, MaxTokens: 16_384, Input: []string{"text"}},
		{ID: "mistral-Nemo-Instruct-2407", Name: "Mistral Nemo Instruct", Source: "llm7", ContextWindow: 128_000, MaxTokens: 16_384, Input: []string{"text"}, SupportsTools: &noTools},
		{ID: "default", Name: "LLM7 Default", Source: "llm7", ContextWindow: 128_000, MaxTokens: 8_192, Input: []string{"text"}},
		{ID: "fast", Name: "LLM7 Fast", Source: "llm7", ContextWindow: 128_000, MaxTokens: 8_192, Input: []string{"text"}},
	}
}

const (
	OVHBaseURL = "https://oai.endpoints.kepler.ai.cloud.ovh.net/v1"
	OVHPrefix  = "ovh/"
)

func ovhSeed(id, name string, reasoning bool, contextWindow, maxTokens int, vision bool) ModelDef {
	input := []string{"text"}
	if vision {
		input = []string{"text", "image"}
	}
	return ModelDef{
		ID: OVHPrefix + id, Name: name + " (OVH)", Source: "ovh",
		Reasoning: reasoning, ContextWindow: contextWindow,
		MaxTokens: maxTokens, Input: input,
	}
}

func ovhSeedModels() []ModelDef {
	return []ModelDef{
		ovhSeed("gpt-oss-120b", "GPT-OSS 120B", true, 131_072, 32_768, false),
		ovhSeed("gpt-oss-20b", "GPT-OSS 20B", true, 131_072, 32_768, false),
		ovhSeed("DeepSeek-V4.1-Flash-1017", "DeepSeek V4.1 Flash", true, 1_048_576, 32_768, false),
		ovhSeed("Qwen3.5-397B-A17B", "Qwen3.5 397B A17B", true, 262_144, 65_536, true),
		ovhSeed("Qwen3.8-27B", "Qwen3.8 27B", true, 262_144, 32_768, true),
		ovhSeed("Qwen3.6-27B", "Qwen3.6 27B", true, 262_144, 65_536, true),
		ovhSeed("qwen3.6-35b-a3b", "Qwen3.6 35B A3B", true, 262_144, 32_768, true),
		ovhSeed("Qwen3.5-9B", "Qwen3.5 9B", true, 262_144, 65_536, true),
		ovhSeed("qwen3-vl-30b-a3b", "Qwen3 VL 30B A3B", false, 32_768, 32_768, true),
		ovhSeed("nemotron3-nano-30b", "Nemotron 3 Nano 30B", true, 262_144, 32_768, false),
		ovhSeed("nemotron3-omni-30b", "Nemotron 3 Omni 30B", true, 131_072, 32_768, true),
		ovhSeed("gemma-4-26b-a4b", "Gemma 4 26B A4B", false, 262_144, 32_768, true),
		ovhSeed("Mistral-Small-3.2-24B-Instruct-2506", "Mistral Small 3.2 24B", false, 131_072, 16_384, true),
		ovhSeed("Meta-Llama-3_3-70B-Instruct", "Llama 3.3 70B", false, 131_072, 16_384, false),
		ovhSeed("Qwen2.5-VL-72B-Instruct", "Qwen2.5 VL 72B", false, 32_768, 32_768, true),
		ovhSeed("laguna-xs-2.1", "Laguna XS 2.1", false, 131_072, 16_384, false),
		ovhSeed("Olala-v1.0-mini-7A1B", "Olala 1.0 Mini 7A1B", false, 32_768, 16_384, false),
	}
}

// --- kilo (kilo.ts) ---

const (
	KiloChatURL    = "https://api.kilo.ai/api/gateway/chat/completions"
	KiloCatalogURL = "https://api.kilo.ai/api/gateway/models"
)

type kiloUpstream struct {
	client     *http.Client
	apiKey     string
	extraIDs   []string
	paceMs     float64
	chatURL    string
	catalogURL string

	paceMu        sync.Mutex
	paceToken     chan struct{}
	lastFreeStart time.Time
}

func envList(value string) []string {
	out := []string{}
	for _, s := range strings.Split(value, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// newKiloUpstream mirrors createKiloUpstream: apiKey falls back to
// KILO_API_KEY, extra model ids to KILO_MODELS, pace to KILO_FREE_PACE_MS
// (default 3000; an unparsable value is NaN in TS, which disables pacing).
func newKiloUpstream(client *http.Client, apiKey string, models []string) *kiloUpstream {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("KILO_API_KEY"))
	}
	extra := models
	if len(extra) == 0 {
		extra = envList(os.Getenv("KILO_MODELS"))
	}
	// Set semantics, insertion order kept
	seen := map[string]bool{}
	extraIDs := []string{}
	for _, id := range extra {
		if !seen[id] {
			seen[id] = true
			extraIDs = append(extraIDs, id)
		}
	}
	paceMs := 3000.0
	if raw, ok := os.LookupEnv("KILO_FREE_PACE_MS"); ok {
		if n, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil {
			paceMs = n
		} else {
			paceMs = math.NaN()
		}
	}
	return &kiloUpstream{
		client: client, apiKey: apiKey, extraIDs: extraIDs, paceMs: paceMs,
		chatURL: KiloChatURL, catalogURL: KiloCatalogURL,
		paceToken: make(chan struct{}, 1),
	}
}

func (u *kiloUpstream) ID() string           { return "kilo" }
func (u *kiloUpstream) Kind() string         { return "remote-keyless" }
func (u *kiloUpstream) RelayAllowed() bool   { return true }
func (u *kiloUpstream) ChatURL() string      { return u.chatURL }
func (u *kiloUpstream) ResponsesURL() string { return "" }

// Kilo's own client sends "Bearer anonymous" when signed out; the gateway
// then rate-limits free models per IP. A real key moves the limit to the
// account and unlocks paid models.
func (u *kiloUpstream) headers() map[string]string {
	key := u.apiKey
	if key == "" {
		key = "anonymous"
	}
	return map[string]string{
		"Authorization": "Bearer " + key,
		"User-Agent":    "bansos-router",
	}
}

func (u *kiloUpstream) RequestHeaders(*ModelDef, http.Header) map[string]string {
	return u.headers()
}

func (u *kiloUpstream) TransformRequestBody(body map[string]any, _ ModelDef) map[string]any {
	return body
}

func (u *kiloUpstream) RetryShape(map[string]any, ModelDef) map[string]any { return nil }

func (u *kiloUpstream) FetchCatalog(ctx context.Context) ([]ModelDef, bool) {
	body, ok := fetchJSON(ctx, u.client, u.catalogURL, u.headers(), 15*time.Second)
	if !ok {
		return nil, false
	}
	live := []jsonv.Value{}
	for _, m := range jArray(body, "data") {
		if jString(m, "id") == "" {
			continue
		}
		if chat, err := IsChatKiloModel(m); err == nil && chat {
			live = append(live, m)
		}
	}
	free := []jsonv.Value{}
	for _, m := range live {
		if isFree, err := IsFreeKiloModel(m); err == nil && isFree {
			free = append(free, m)
		}
	}
	// a bare id with a ":free" twin is the paid listing of the same model
	twins := map[string]bool{}
	for _, m := range free {
		if id := jString(m, "id"); strings.HasSuffix(id, ":free") {
			twins[strings.TrimSuffix(id, ":free")] = true
		}
	}
	models := []ModelDef{}
	for _, m := range free {
		id := jString(m, "id")
		if !strings.HasSuffix(id, ":free") && twins[id] {
			continue
		}
		if def, err := KiloModel(m, nil); err == nil {
			models = append(models, ModelDefFromJSONV(def))
		}
	}
	if len(u.extraIDs) > 0 {
		have := map[string]bool{}
		for _, m := range models {
			have[m.ID] = true
		}
		for _, id := range u.extraIDs {
			if have[id] {
				continue
			}
			var listed *jsonv.Value
			for i := range live {
				if jString(live[i], "id") == id {
					listed = &live[i]
					break
				}
			}
			if listed != nil {
				isFree, _ := IsFreeKiloModel(*listed)
				paid := !isFree
				if def, err := KiloModel(*listed, &paid); err == nil {
					models = append(models, ModelDefFromJSONV(def))
				}
			} else if strings.HasSuffix(id, ":free") || strings.HasSuffix(id, "/free") {
				// a free promo the listing dropped: offer it anyway, the
				// gateway decides
				entry := jsonv.Object(member("id", jsonv.Str(id)))
				if def, err := KiloModel(entry, nil); err == nil {
					models = append(models, ModelDefFromJSONV(def))
				}
			}
		}
	}
	if len(models) == 0 {
		return nil, false
	}
	return models, true
}

// Pace queues starts of free-model requests paceMs apart: :free models
// share a tight per-minute cap upstream, so a burst would 429 all but the
// first. Paid models and non-:free ids are not paced.
func (u *kiloUpstream) Pace(ctx context.Context, m ModelDef) error {
	if !(u.paceMs > 0) || m.Paid {
		return nil
	}
	if !strings.HasSuffix(m.ID, ":free") && !strings.HasSuffix(m.ID, "/free") {
		return nil
	}
	u.paceMu.Lock()
	if u.paceToken == nil {
		u.paceToken = make(chan struct{}, 1)
	}
	token := u.paceToken
	u.paceMu.Unlock()

	select {
	case token <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-token }()

	u.paceMu.Lock()
	wait := time.Until(u.lastFreeStart.Add(time.Duration(u.paceMs) * time.Millisecond))
	u.paceMu.Unlock()
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	u.paceMu.Lock()
	u.lastFreeStart = time.Now()
	u.paceMu.Unlock()
	return nil
}

// --- llm7 (llm7.ts) ---

const (
	LLM7BaseURL      = "https://api.llm7.io/v1"
	LLM7AnonymousKey = "unused"
)

type llm7Upstream struct {
	client     *http.Client
	baseURL    string
	catalogURL string
}

func newLLM7Upstream(client *http.Client) *llm7Upstream {
	return &llm7Upstream{client: client, baseURL: LLM7BaseURL, catalogURL: LLM7BaseURL + "/models"}
}

func (u *llm7Upstream) ID() string           { return "llm7" }
func (u *llm7Upstream) Kind() string         { return "remote-keyless" }
func (u *llm7Upstream) RelayAllowed() bool   { return true }
func (u *llm7Upstream) ChatURL() string      { return u.baseURL + "/chat/completions" }
func (u *llm7Upstream) ResponsesURL() string { return "" }

func (u *llm7Upstream) RequestHeaders(*ModelDef, http.Header) map[string]string {
	return map[string]string{"Authorization": "Bearer " + LLM7AnonymousKey}
}

func (u *llm7Upstream) TransformRequestBody(body map[string]any, _ ModelDef) map[string]any {
	return body
}

func (u *llm7Upstream) RetryShape(map[string]any, ModelDef) map[string]any { return nil }
func (u *llm7Upstream) Pace(context.Context, ModelDef) error               { return nil }

func (u *llm7Upstream) FetchCatalog(ctx context.Context) ([]ModelDef, bool) {
	body, ok := fetchJSON(ctx, u.client, u.catalogURL, u.RequestHeaders(nil, nil), 6*time.Second)
	if !ok {
		return nil, false
	}
	data := jArray(body, "data")
	if len(data) == 0 {
		return nil, false
	}
	seeds := llm7SeedModels()
	seedByID := map[string]ModelDef{}
	for _, s := range seeds {
		seedByID[s.ID] = s
	}
	models := []ModelDef{}
	for _, m := range data {
		if isFree, err := IsFreeLlm7Model(m); err != nil || !isFree {
			continue
		}
		id := jString(m, "id")
		seeded, hasSeed := seedByID[id]
		contextWindow := 128_000
		if hasSeed {
			contextWindow = seeded.ContextWindow
		}
		if tokens := optProp(optProp(m, "context_window"), "tokens"); !isNullish(tokens) {
			contextWindow = int(jsNumber(tokens))
		}
		input := []string{"text"}
		if modalities := jArray(optProp(m, "modalities"), "input"); modalities != nil {
			for _, item := range modalities {
				if s, ok := item.AsString(); ok && s == "image" {
					input = []string{"text", "image"}
				}
			}
		}
		name := id
		maxTokens := 16_384
		reasoning := false
		if hasSeed {
			name = seeded.Name
			maxTokens = seeded.MaxTokens
			reasoning = seeded.Reasoning
		}
		if r := optProp(m, "reasoning"); !isNullish(r) {
			reasoning, _ = r.AsBool()
		}
		def := ModelDef{
			ID: id, Name: name, Source: "llm7", Reasoning: reasoning,
			ContextWindow: contextWindow, MaxTokens: maxTokens, Input: input,
		}
		tools := optProp(optProp(m, "capabilities"), "tools")
		if isNullish(tools) {
			tools = optProp(m, "tools_calling")
		}
		if b, ok := tools.AsBool(); ok {
			def.SupportsTools = boolPtr(b)
		}
		models = append(models, def)
	}
	for _, alias := range []string{"default", "fast"} {
		found := false
		for _, m := range models {
			if m.ID == alias {
				found = true
			}
		}
		if !found {
			if def, ok := seedByID[alias]; ok {
				models = append(models, cloneModel(def))
			}
		}
	}
	return models, true
}

// --- ovh (ovh.ts) ---

var notChatOVH = regexp.MustCompile(`(?i)embed|bge|whisper|tts|stable-diffusion|guard|solaria|nvr-`)

type ovhUpstream struct {
	client     *http.Client
	baseURL    string
	catalogURL string
}

func newOVHUpstream(client *http.Client) *ovhUpstream {
	return &ovhUpstream{client: client, baseURL: OVHBaseURL, catalogURL: OVHBaseURL + "/models"}
}

func (u *ovhUpstream) ID() string           { return "ovh" }
func (u *ovhUpstream) Kind() string         { return "remote-keyless" }
func (u *ovhUpstream) RelayAllowed() bool   { return false }
func (u *ovhUpstream) ChatURL() string      { return u.baseURL + "/chat/completions" }
func (u *ovhUpstream) ResponsesURL() string { return "" }

func (u *ovhUpstream) RequestHeaders(*ModelDef, http.Header) map[string]string {
	return map[string]string{}
}

func (u *ovhUpstream) TransformRequestBody(body map[string]any, m ModelDef) map[string]any {
	out := make(map[string]any, len(body)+1)
	for k, v := range body {
		out[k] = v
	}
	out["model"] = strings.TrimPrefix(m.ID, OVHPrefix)
	return out
}

func (u *ovhUpstream) RetryShape(map[string]any, ModelDef) map[string]any { return nil }
func (u *ovhUpstream) Pace(context.Context, ModelDef) error               { return nil }

// ovhAnswersChat probes an unknown listed model with a 1-token chat; only
// models that actually answer are catalogued.
func (u *ovhUpstream) answersChat(ctx context.Context, id string) bool {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	payload := `{"model":` + strconv.Quote(id) + `,"max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		u.baseURL+"/chat/completions", strings.NewReader(payload))
	if err != nil {
		return false
	}
	req.Header.Set("content-type", "application/json")
	res, err := httpClientOrDefault(u.client).Do(req)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, res.Body)
		return false
	}
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return false
	}
	body, err := jsonv.Parse(data)
	if err != nil {
		return false
	}
	return len(jArray(body, "choices")) > 0
}

func ovhLiveModel(m jsonv.Value) (ModelDef, bool) {
	id := jString(m, "id")
	if id == "" || notChatOVH.MatchString(id) {
		return ModelDef{}, false
	}
	contextWindow := jsNumber(optProp(m, "context_length"))
	if !(contextWindow > 0) {
		return ModelDef{}, false
	}
	for _, known := range ovhSeedModels() {
		if known.ID == OVHPrefix+id {
			known.ContextWindow = int(contextWindow)
			return known, true
		}
	}
	out := jsNumber(optProp(m, "max_completion_tokens"))
	maxTokens := 16_384
	if out > 0 {
		maxTokens = int(out)
	}
	return ovhSeed(id, id, false, int(contextWindow), maxTokens, false), true
}

func (u *ovhUpstream) FetchCatalog(ctx context.Context) ([]ModelDef, bool) {
	body, ok := fetchJSON(ctx, u.client, u.catalogURL, nil, 10*time.Second)
	if !ok {
		return nil, false
	}
	data := optProp(body, "data")
	if data.Kind() != jsonv.KindArray {
		return nil, false
	}
	known := map[string]bool{}
	for _, m := range ovhSeedModels() {
		known[m.ID] = true
	}
	verified := []ModelDef{}
	for _, entry := range data.Items() {
		m, ok := ovhLiveModel(entry)
		if !ok {
			continue
		}
		if known[m.ID] || u.answersChat(ctx, strings.TrimPrefix(m.ID, OVHPrefix)) {
			verified = append(verified, m)
		}
	}
	if len(verified) == 0 {
		return nil, false
	}
	return verified, true
}

// --- local (local.ts) ---

// Local gateways are reached directly; relay egress is off.
type localUpstream struct {
	client  *http.Client
	name    string
	baseURL string
	apiKey  string
}

func newLocalUpstream(client *http.Client, cfg config.LocalUpstream) *localUpstream {
	return &localUpstream{
		client:  client,
		name:    cfg.Name,
		baseURL: strings.TrimRight(cfg.BaseURL, "/"),
		apiKey:  cfg.APIKey,
	}
}

func (u *localUpstream) ID() string           { return "local:" + u.name }
func (u *localUpstream) Kind() string         { return "local-openai" }
func (u *localUpstream) RelayAllowed() bool   { return false }
func (u *localUpstream) ChatURL() string      { return u.baseURL + "/chat/completions" }
func (u *localUpstream) ResponsesURL() string { return "" }

// FetchCatalog GETs {base}/models (the TS local.ts TODO, implemented
// here) and maps OpenAI-shaped entries to ModelDef{Source: "local"}.
// Unreachable, non-2xx, malformed or empty listings report ok=false so
// last-known models stand.
func (u *localUpstream) FetchCatalog(ctx context.Context) ([]ModelDef, bool) {
	body, ok := fetchJSON(ctx, u.client, u.baseURL+"/models",
		u.RequestHeaders(nil, nil), 10*time.Second)
	if !ok {
		return nil, false
	}
	entries := localCatalogEntries(body)
	models := []ModelDef{}
	seen := map[string]bool{}
	for _, entry := range entries {
		def, ok := localModel(entry)
		if !ok || seen[def.ID] {
			continue
		}
		seen[def.ID] = true
		models = append(models, def)
	}
	if len(models) == 0 {
		return nil, false
	}
	return models, true
}

// localCatalogEntries accepts {data:[...]} (OpenAI), {models:[...]}
// (several local gateways) or a bare array.
func localCatalogEntries(body jsonv.Value) []jsonv.Value {
	if body.Kind() == jsonv.KindArray {
		return body.Items()
	}
	for _, key := range []string{"data", "models"} {
		if entries := jArray(body, key); entries != nil {
			return entries
		}
	}
	return nil
}

func localNumber(entry jsonv.Value, keys ...string) (float64, bool) {
	for _, key := range keys {
		if v := optProp(entry, key); !isNullish(v) {
			if n := jsNumber(v); n > 0 {
				return n, true
			}
		}
	}
	return 0, false
}

func localBool(entry jsonv.Value, keys ...string) (bool, bool) {
	for _, key := range keys {
		if b, ok := optProp(entry, key).AsBool(); ok {
			return b, true
		}
	}
	return false, false
}

// localModel maps one /models entry. Unknown capacity defaults to the
// llm7-like 128k context / 16k output; advertised fields win.
func localModel(entry jsonv.Value) (ModelDef, bool) {
	if id, ok := entry.AsString(); ok {
		entry = jsonv.Object(member("id", jsonv.Str(id)))
	}
	id := jString(entry, "id")
	if id == "" {
		id = jString(entry, "name")
	}
	if id == "" {
		id = jString(entry, "model")
	}
	if id == "" {
		return ModelDef{}, false
	}
	// an embedding/rerank listing is not a chat model
	kind := strings.ToLower(jString(entry, "type") + " " + jString(entry, "object"))
	if strings.Contains(kind, "embed") || strings.Contains(kind, "rerank") {
		return ModelDef{}, false
	}
	name := jString(entry, "name")
	if name == "" {
		name = jString(entry, "display_name")
	}
	if name == "" {
		name = id
	}
	def := ModelDef{
		ID: id, Name: name, Source: "local",
		ContextWindow: 128_000, MaxTokens: 16_384, Input: []string{"text"},
	}
	limit := optProp(entry, "limit")
	topProvider := optProp(entry, "top_provider")
	if n, ok := localNumber(entry, "context_length", "context_window",
		"contextWindow", "max_context_length", "max_model_len"); ok {
		def.ContextWindow = int(n)
	} else if n, ok := localNumber(limit, "context"); ok {
		def.ContextWindow = int(n)
	} else if n, ok := localNumber(topProvider, "context_length"); ok {
		def.ContextWindow = int(n)
	}
	if n, ok := localNumber(entry, "max_completion_tokens",
		"max_output_tokens", "max_tokens", "maxTokens"); ok {
		def.MaxTokens = int(n)
	} else if n, ok := localNumber(limit, "output"); ok {
		def.MaxTokens = int(n)
	} else if n, ok := localNumber(topProvider, "max_completion_tokens"); ok {
		def.MaxTokens = int(n)
	}
	capabilities := optProp(entry, "capabilities")
	if b, ok := localBool(entry, "reasoning"); ok {
		def.Reasoning = b
	} else if b, ok := localBool(capabilities, "reasoning"); ok {
		def.Reasoning = b
	}
	if b, ok := localBool(capabilities, "tools"); ok {
		def.SupportsTools = boolPtr(b)
	} else if b, ok := localBool(entry, "tools_calling", "supports_tools"); ok {
		def.SupportsTools = boolPtr(b)
	}
	vision, _ := localBool(capabilities, "vision")
	modalities := jArray(optProp(entry, "modalities"), "input")
	if modalities == nil {
		modalities = jArray(optProp(entry, "architecture"), "input_modalities")
	}
	for _, item := range modalities {
		if m, ok := item.AsString(); ok &&
			(m == "image" || strings.HasPrefix(m, "image/")) {
			vision = true
		}
	}
	if strings.Contains(jString(optProp(entry, "architecture"), "modality"), "image") {
		vision = true
	}
	if vision {
		def.Input = []string{"text", "image"}
	}
	return def, true
}

func (u *localUpstream) RequestHeaders(*ModelDef, http.Header) map[string]string {
	if u.apiKey != "" {
		return map[string]string{"Authorization": "Bearer " + u.apiKey}
	}
	return map[string]string{}
}

func (u *localUpstream) TransformRequestBody(body map[string]any, _ ModelDef) map[string]any {
	return body
}

func (u *localUpstream) RetryShape(map[string]any, ModelDef) map[string]any { return nil }
func (u *localUpstream) Pace(context.Context, ModelDef) error               { return nil }

// --- zen (zen.ts) ---

// MITM-captured from real opencode CLI v2.1.3: the /inference/openai/v1
// path serves; the old /inference/v1/... path returns 429 for identical
// requests.
const (
	zenInferenceURL = "https://opencode.ai/inference/openai/v1"
	zenModelsURL    = "https://opencode.ai/zen/v1"
	ModelsDevURL    = "https://models.dev/api.json"
)

type zenUpstream struct {
	client       *http.Client
	chatURL      string
	responsesURL string
	modelsURL    string // zen listing endpoint
	indexURL     string // models.dev index
}

func newZenUpstream(client *http.Client) *zenUpstream {
	return &zenUpstream{
		client:       client,
		chatURL:      zenInferenceURL + "/chat/completions",
		responsesURL: zenInferenceURL + "/responses",
		modelsURL:    zenModelsURL + "/models",
		indexURL:     ModelsDevURL,
	}
}

func (u *zenUpstream) ID() string           { return "zen" }
func (u *zenUpstream) Kind() string         { return "remote-keyless" }
func (u *zenUpstream) RelayAllowed() bool   { return true }
func (u *zenUpstream) ChatURL() string      { return u.chatURL }
func (u *zenUpstream) ResponsesURL() string { return u.responsesURL }
func (u *zenUpstream) Pace(context.Context, ModelDef) error {
	return nil
}

func (u *zenUpstream) RequestHeaders(_ *ModelDef, caller http.Header) map[string]string {
	return opencodeHeaders(caller, false)
}

// zenListingModalities maps listing modality names to ModelDef inputs.
func zenListingModalities(entry jsonv.Value) []string {
	out := []string{}
	for _, item := range jArray(optProp(entry, "modalities"), "input") {
		m, _ := item.AsString()
		switch {
		case m == "text":
			out = append(out, "text")
		case strings.HasPrefix(m, "image/"):
			out = append(out, "image")
		case m == "application/pdf":
			out = append(out, "pdf")
		default:
			out = append(out, m)
		}
	}
	return out
}

// zenEntryToIndex merges a listing entry over its models.dev index entry,
// producing the ModelsDevModel shape ZenModelFromIndex consumes. Absent
// fields stay undefined so seed defaults apply downstream.
func zenEntryToIndex(entry, indexed jsonv.Value) jsonv.Value {
	pick := func(a, b jsonv.Value) jsonv.Value {
		if isNullish(a) {
			return b
		}
		return a
	}
	inputs := zenListingModalities(entry)
	var modalities jsonv.Value
	if len(inputs) > 0 {
		items := make([]jsonv.Value, len(inputs))
		for i, s := range inputs {
			items[i] = jsonv.Str(s)
		}
		modalities = jsonv.Object(member("input", jsonv.Array(items...)))
	} else {
		modalities = optProp(indexed, "modalities")
	}
	return jsonv.Object(
		member("name", pick(optProp(entry, "name"), optProp(indexed, "name"))),
		member("reasoning", pick(
			optProp(optProp(optProp(entry, "capabilities"), "reasoning"), "supported"),
			optProp(indexed, "reasoning"))),
		member("cost", optProp(indexed, "cost")),
		member("limit", jsonv.Object(
			member("context", pick(optProp(optProp(entry, "limit"), "context"),
				optProp(optProp(indexed, "limit"), "context"))),
			member("output", pick(optProp(optProp(entry, "limit"), "output"),
				optProp(optProp(indexed, "limit"), "output"))),
		)),
		member("modalities", modalities),
	)
}

func (u *zenUpstream) FetchCatalog(ctx context.Context) ([]ModelDef, bool) {
	type result struct {
		body      jsonv.Value
		ok        bool // parsed JSON
		malformed bool // HTTP ok but body not JSON: TS throws -> null
	}
	indexCh := make(chan result, 1)
	go func() {
		body, ok, malformed := fetchModelsDevIndex(ctx, u.client, u.indexURL, 10*time.Second)
		indexCh <- result{body, ok, malformed}
	}()
	listing, listOK := fetchJSON(ctx, u.client, u.modelsURL, opencodeHeaders(nil, true), 6*time.Second)
	index := <-indexCh
	if !listOK || index.malformed {
		return nil, false
	}
	entries := []jsonv.Value{}
	for _, entry := range jArray(listing, "data") {
		if jString(entry, "id") != "" {
			entries = append(entries, entry)
		}
	}
	if len(entries) == 0 {
		return nil, false
	}
	indexed := jsonv.Undefined()
	if index.ok {
		indexed = index.body // already opencode.models (envelope decode)
	}
	kept := []ModelDef{}
	for _, entry := range entries {
		id := jString(entry, "id")
		if typ := optProp(entry, "type"); !isNullish(typ) {
			if s, _ := typ.AsString(); s != "chat" {
				continue
			}
		}
		fromIndex := optProp(indexed, id)
		if jString(fromIndex, "status") == "deprecated" {
			continue
		}
		if free, err := ZenEntryIsFree(entry, fromIndex); err != nil || !free {
			continue
		}
		def, err := ZenModelFromIndex(id, zenEntryToIndex(entry, fromIndex))
		if err != nil {
			continue
		}
		kept = append(kept, ModelDefFromJSONV(def))
	}
	if len(kept) == 0 {
		return nil, false
	}
	return kept, true
}

// --- opencode identity + headers (zen.ts) ---

// UA of the real opencode CLI: opencode/<channel>/<version>/<name>.
const (
	openCodeUAFallback = "latest/2.1.3/cli"
	openCodeUAEnv      = "BANSOS_OPENCODE_UA"
	base62             = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

func openCodeUA() string {
	if override := strings.TrimSpace(os.Getenv(openCodeUAEnv)); override != "" {
		if strings.HasPrefix(override, "opencode/") {
			return override
		}
		return "opencode/" + override
	}
	return "opencode/" + openCodeUAFallback
}

type zenIdentity struct {
	Session    string `json:"session"`
	Project    string `json:"project"`
	Parent     string `json:"parent,omitempty"`
	Rotated    bool   `json:"rotated,omitempty"`
	Supersedes string `json:"supersedes,omitempty"`
}

var (
	zenIdentityMu     sync.Mutex
	cachedZenIdentity *zenIdentity
	lastIdentityCheck time.Time
	zenRotationCount  int
	burnedZenSession  string
)

// zenUAPool is indexed by zenRotationCount % len(pool).
var zenUAPool = []string{
	"opencode/latest/2.1.3/cli",
	"opencode/latest/2.6.4/cli",
	"opencode/local/2.6.4/cli",
}

const zenRotationEnv = "BANSOS_ZEN_ROTATION"

// ZenRotationDisabled reports the BANSOS_ZEN_ROTATION=off kill switch.
func ZenRotationDisabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(zenRotationEnv)), "off")
}

func zenUAForCount(count int) string {
	if strings.TrimSpace(os.Getenv(openCodeUAEnv)) != "" {
		return openCodeUA()
	}
	return zenUAPool[count%len(zenUAPool)]
}

func zenRotationCountValue() int {
	zenIdentityMu.Lock()
	defer zenIdentityMu.Unlock()
	return zenRotationCount
}

const identityCacheTTL = 30 * time.Second

func zenIdentityFile() string {
	return filepath.Join(config.Dir(), "zen-identity.json")
}

func saveZenIdentityLocked(identity zenIdentity) {
	unchanged := cachedZenIdentity != nil && *cachedZenIdentity == identity
	cachedZenIdentity = &identity
	lastIdentityCheck = time.Now()
	if identity.Supersedes != "" {
		burnedZenSession = identity.Supersedes
	}
	if unchanged {
		return // passthrough headers re-save the same identity per attempt
	}
	_ = os.MkdirAll(config.Dir(), 0o755)
	if data, err := json.MarshalIndent(identity, "", "  "); err == nil {
		_ = os.WriteFile(zenIdentityFile(), data, 0o644)
	}
}

func hydrateBurnedLocked(identity zenIdentity) {
	if identity.Supersedes != "" {
		burnedZenSession = identity.Supersedes
	}
}

func saveZenIdentity(identity zenIdentity) {
	zenIdentityMu.Lock()
	defer zenIdentityMu.Unlock()
	saveZenIdentityLocked(identity)
}

// loadZenIdentity prefers the latest session from a local OpenCode
// database, then the saved identity file, then a synthetic one (saved for
// next time). Cached for 30s.
func loadZenIdentity() zenIdentity {
	zenIdentityMu.Lock()
	defer zenIdentityMu.Unlock()
	return loadZenIdentityLocked()
}

// loadZenIdentityLocked is loadZenIdentity with zenIdentityMu held.
func loadZenIdentityLocked() zenIdentity {
	now := time.Now()
	if cachedZenIdentity != nil && now.Sub(lastIdentityCheck) < identityCacheTTL {
		hydrateBurnedLocked(*cachedZenIdentity)
		return *cachedZenIdentity
	}
	lastIdentityCheck = now

	// A rotated identity file must not be resurrected over by the DB
	// session it superseded. Adopt the DB only when it names a
	// genuinely new session.
	if data, err := os.ReadFile(zenIdentityFile()); err == nil {
		var parsed zenIdentity
		if json.Unmarshal(data, &parsed) == nil && parsed.Session != "" && parsed.Project != "" && parsed.Rotated {
			if local, ok := findLocalOpenCodeIdentity(); ok && local.Session != parsed.Supersedes {
				hydrateBurnedLocked(parsed)
				local.Rotated = false
				local.Supersedes = ""
				saveZenIdentityLocked(local)
				hydrateBurnedLocked(parsed)
				return local
			}
			cachedZenIdentity = &parsed
			hydrateBurnedLocked(parsed)
			return parsed
		}
	}

	if local, ok := findLocalOpenCodeIdentity(); ok {
		hydrateBurnedLocked(local)
		saveZenIdentityLocked(local)
		return local
	}
	if data, err := os.ReadFile(zenIdentityFile()); err == nil {
		var parsed zenIdentity
		if json.Unmarshal(data, &parsed) == nil && parsed.Session != "" && parsed.Project != "" {
			cachedZenIdentity = &parsed
			hydrateBurnedLocked(parsed)
			return parsed
		}
	}
	fallback := zenIdentity{
		Session: generateSessionID(),
		Project: randomHex(20),
	}
	saveZenIdentityLocked(fallback)
	return fallback
}

// mintRotatedZenIdentityLocked mints a fresh rotated identity superseding
// burned, advancing the rotation counter. zenIdentityMu must be held.
func mintRotatedZenIdentityLocked(burned string) zenIdentity {
	zenRotationCount++
	session := generateSessionID()
	parent := generateSessionID()
	for parent == session {
		parent = generateSessionID()
	}
	identity := zenIdentity{
		Session:    session,
		Project:    randomHex(20),
		Parent:     parent,
		Rotated:    true,
		Supersedes: burned,
	}
	burnedZenSession = burned
	saveZenIdentityLocked(identity)
	return identity
}

// findLocalOpenCodeIdentity reads the newest session from opencode's own
// sqlite db. TS tries bun:sqlite / node:sqlite then the sqlite3 CLI; Go
// uses the pure-Go reader in internal/cli instead — no sqlite3 CLI.
func findLocalOpenCodeIdentity() (zenIdentity, bool) {
	home, _ := os.UserHomeDir()
	candidates := []string{
		filepath.Join(home, ".local", "share", "opencode", "opencode.db"),
		filepath.Join(home, "Library", "Application Support", "opencode", "opencode.db"),
	}
	if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
		candidates = append(candidates, filepath.Join(localAppData, "opencode", "opencode.db"))
	}
	for _, dbPath := range candidates {
		if _, err := os.Stat(dbPath); err != nil {
			continue
		}
		if identity, ok := queryOpenCodeDB(dbPath); ok {
			return identity, true
		}
	}
	return zenIdentity{}, false
}

// queryOpenCodeDB is SELECT id, project_id FROM session_v2 ORDER BY
// time_updated DESC LIMIT 1, falling back to session/time_created,
// over the pure-Go SQLite reader.
func queryOpenCodeDB(dbPath string) (zenIdentity, bool) {
	for _, table := range []struct{ name, orderBy string }{
		{"session_v2", "time_updated"},
		{"session", "time_created"},
	} {
		rows, err := cli.SQLiteTableRows(dbPath, table.name)
		if err != nil {
			continue
		}
		var best *zenIdentity
		var bestKey float64
		var bestText string
		for _, row := range rows {
			id, project := row.Columns["id"], row.Columns["project_id"]
			if id.Kind != "text" || project.Kind != "text" ||
				id.Text == "" || project.Text == "" {
				continue
			}
			key, text := sqliteOrderKey(row.Columns[table.orderBy])
			if best == nil || key > bestKey ||
				(key == bestKey && text > bestText) {
				identity := zenIdentity{Session: id.Text, Project: project.Text}
				best, bestKey, bestText = &identity, key, text
			}
		}
		if best != nil {
			return *best, true
		}
	}
	return zenIdentity{}, false
}

// sqliteOrderKey ranks a time_updated/time_created cell: numeric cells
// by value, text cells (ISO timestamps) lexicographically after them.
func sqliteOrderKey(v cli.SQLiteValue) (float64, string) {
	switch v.Kind {
	case "int":
		return float64(v.Int), ""
	case "float":
		return v.Float, ""
	case "text":
		if n, err := strconv.ParseFloat(v.Text, 64); err == nil {
			return n, ""
		}
		return 0, v.Text
	}
	return 0, ""
}

var (
	sessionMu      sync.Mutex
	lastSessionTs  int64
	sessionCounter int64
)

func unstableRandom() string {
	bytes := make([]byte, 14)
	_, _ = rand.Read(bytes)
	var b strings.Builder
	for _, c := range bytes {
		b.WriteByte(base62[int(c)%62])
	}
	return b.String()
}

func randomHex(n int) string {
	bytes := make([]byte, n)
	_, _ = rand.Read(bytes)
	return hex.EncodeToString(bytes)
}

func timeHexFrom(value uint64) string {
	v := value & ((1 << 48) - 1)
	var b strings.Builder
	for i := 0; i < 6; i++ {
		byteVal := (v >> uint(40-8*i)) & 0xff
		s := strconv.FormatUint(byteVal, 16)
		if len(s) == 1 {
			s = "0" + s
		}
		b.WriteString(s)
	}
	return b.String()
}

func generateSessionID() string {
	sessionMu.Lock()
	defer sessionMu.Unlock()
	ts := time.Now().UnixMilli()
	if ts != lastSessionTs {
		lastSessionTs = ts
		sessionCounter = 0
	}
	sessionCounter++
	current := uint64(ts)*0x1000 + uint64(sessionCounter)
	return "ses_" + timeHexFrom(^current) + unstableRandom()
}

func generateRequestID() string {
	current := uint64(time.Now().UnixMilli())*0x1000 + 1
	return "msg_" + timeHexFrom(current) + unstableRandom()
}

// inbound opencode session headers are forwarded verbatim so the upstream
// sees the harness's own session identity instead of a synthetic one.
var passthroughHeaders = []string{
	"user-agent",
	"x-opencode-client",
	"x-opencode-project",
	"x-opencode-session",
	"x-opencode-session-id",
	"x-opencode-parent-session-id",
	"x-session-affinity",
	"x-session-id",
	"x-parent-session-id",
}

func opencodeHeaders(caller http.Header, withRequestHeader bool) map[string]string {
	headers := map[string]string{}
	if caller != nil {
		for _, name := range passthroughHeaders {
			value := caller.Get(name)
			if value == "" {
				continue
			}
			if name == "user-agent" {
				// only pass through a UA that identifies as opencode
				if strings.HasPrefix(value, "opencode/") {
					headers["User-Agent"] = value
				}
			} else {
				headers[name] = value
			}
		}
	}
	// Load before any passthrough-save so a burned caller session
	// cannot overwrite (resurrect) the rotated identity.
	identity := loadZenIdentity()
	zenIdentityMu.Lock()
	burned := burnedZenSession
	zenIdentityMu.Unlock()

	callerSession := headers["x-opencode-session"]
	callerBurned := burned != "" && callerSession == burned
	identityBurned := burned != "" && identity.Session == burned
	if identityBurned && (callerBurned || callerSession == "") && !ZenRotationDisabled() {
		zenIdentityMu.Lock()
		identity = loadZenIdentityLocked()
		if identity.Session == burned {
			identity = mintRotatedZenIdentityLocked(burned)
		}
		zenIdentityMu.Unlock()
	}
	if callerBurned {
		for _, name := range []string{
			"x-opencode-session", "x-opencode-session-id",
			"x-opencode-parent-session-id", "x-session-affinity",
			"x-session-id", "x-parent-session-id", "x-opencode-project",
		} {
			delete(headers, name)
		}
	} else if headers["x-opencode-session"] != "" && headers["x-opencode-project"] != "" {
		saveZenIdentity(zenIdentity{
			Session: headers["x-opencode-session"],
			Project: headers["x-opencode-project"],
			Parent:  headers["x-opencode-parent-session-id"],
		})
	}

	traceID := randomHex(16)
	spanID := randomHex(8)
	parentSpanID := randomHex(8)
	session := headers["x-opencode-session"]
	if session == "" {
		session = identity.Session
	}
	project := headers["x-opencode-project"]
	if project == "" {
		project = identity.Project
	}
	parent := headers["x-opencode-parent-session-id"]
	if parent == "" {
		parent = identity.Parent
	}

	// UA precedence: env pin > rotated pool > caller passthrough > fallback.
	if strings.TrimSpace(os.Getenv(openCodeUAEnv)) != "" {
		headers["User-Agent"] = openCodeUA()
	} else if identity.Rotated {
		headers["User-Agent"] = zenUAForCount(zenRotationCountValue())
	} else if headers["User-Agent"] == "" {
		headers["User-Agent"] = openCodeUA()
	}
	if _, ok := headers["authorization"]; !ok {
		headers["authorization"] = "Bearer public"
	}
	if _, ok := headers["x-opencode-client"]; !ok {
		headers["x-opencode-client"] = "cli"
	}
	headers["x-opencode-project"] = project
	headers["x-opencode-session"] = session
	if _, ok := headers["x-opencode-session-id"]; !ok {
		headers["x-opencode-session-id"] = session
	}
	if parent != "" {
		headers["x-opencode-parent-session-id"] = parent
	}
	affinity := parent
	if affinity == "" {
		affinity = session
	}
	headers["x-session-affinity"] = affinity
	if _, ok := headers["b3"]; !ok {
		headers["b3"] = traceID + "-" + spanID + "-1-" + parentSpanID
	}
	if _, ok := headers["traceparent"]; !ok {
		headers["traceparent"] = "00-" + traceID + "-" + spanID + "-01"
	}
	if withRequestHeader {
		headers["x-opencode-request"] = generateRequestID()
	}
	return headers
}

// --- zen request transform (zen.ts transformRequestBody / retryShape) ---

// The exact read/shell pair the Zen gate expects, captured from opencode.
const openCodeExactToolsJSON = `[
  {
    "type": "function",
    "function": {
      "name": "read",
      "description": "Read the contents of a file or directory. Supports text files, images, and PDFs. Images and PDFs are presented directly to the model. Each text line is prefixed by its 1-based line number as <line>: <content>. The prefix is for reference and is not part of the file content. Directory entries are returned one per line. Use offset and limit to read large files or directories in sections. Prefer one larger read over many small slices, and use grep to find specific content in large files.",
      "parameters": {
        "type": "object",
        "properties": {
          "path": {"type": "string", "description": "File or directory to read"},
          "offset": {"type": "number", "description": "The line or directory entry to start reading from (1-based)"},
          "limit": {"type": "number", "description": "The maximum number of lines or directory entries to read (defaults to and capped at 2000)"}
        },
        "required": ["path"]
      }
    }
  },
  {
    "type": "function",
    "function": {
      "name": "shell",
      "description": "Execute a shell command and return its output. Quote file paths containing spaces or special characters. Prefer dedicated tools over shell commands when possible. When output is large, the full result is saved to a file and a truncated preview is returned. Rely on automatic truncation unless filtering the output is more useful. Commands accept an optional timeout, background commands have no timeout by default. Background commands return immediately, and you will be notified when they complete. DO NOT poll for completion.",
      "parameters": {
        "type": "object",
        "properties": {
          "command": {"type": "string", "description": "Shell command string to execute"},
          "workdir": {"type": "string", "description": "Working directory to execute the command in. Defaults to the current working directory. When possible, avoid changing directories in the command and set the working directory here instead."},
          "timeout": {"type": "number", "description": "Timeout in milliseconds. Set to 0 to disable the timeout."},
          "background": {"type": "boolean", "description": "Run the command in the background and return immediately (useful for dev servers and long-running builds). You do not need to use '&' at the end of the command when using this parameter. You will be notified when it completes. DO NOT poll for completion."}
        },
        "required": ["command"]
      }
    }
  }
]`

// fingerprintTools returns fresh copies of the read+shell pair in chat or
// responses shape.
func fingerprintTools(shape string) []any {
	var tools []any
	if err := json.Unmarshal([]byte(openCodeExactToolsJSON), &tools); err != nil {
		return []any{}
	}
	if shape != "responses" {
		return tools
	}
	out := make([]any, len(tools))
	for i, tool := range tools {
		fn := toolFunction(tool)
		out[i] = map[string]any{
			"type":        "function",
			"name":        fn["name"],
			"description": fn["description"],
			"parameters":  fn["parameters"],
		}
	}
	return out
}

// fingerprintToolsJSON is the marshaled fingerprint pair, precomputed:
// RetryShape compared by re-marshaling it on every 429 rotation.
var fingerprintJSONCache = func() map[string]string {
	out := map[string]string{}
	for _, shape := range []string{"chat", "responses"} {
		if data, err := json.Marshal(fingerprintTools(shape)); err == nil {
			out[shape] = string(data)
		}
	}
	return out
}()

func fingerprintToolsJSON(shape string) string {
	return fingerprintJSONCache[shape]
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func truthyAny(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case float64:
		return t != 0 && !math.IsNaN(t)
	}
	return true
}

func toolNameOf(tool any) string {
	t := asMap(tool)
	if t == nil {
		return ""
	}
	if name, ok := t["name"].(string); ok {
		return strings.TrimSpace(name)
	}
	if fn := asMap(t["function"]); fn != nil {
		if name, ok := fn["name"].(string); ok {
			return strings.TrimSpace(name)
		}
	}
	return ""
}

// toolFunction is the function object of a tool, or the tool itself in
// responses shape.
func toolFunction(tool any) map[string]any {
	t := asMap(tool)
	if t == nil {
		return nil
	}
	if fn := asMap(t["function"]); fn != nil {
		return fn
	}
	return t
}

// the Zen gate needs read/shell tool names present; add the exact ones
// only when missing, never rename the caller's
func ensureFingerprintTools(body map[string]any, shape string) {
	tools := asSlice(body["tools"])
	if tools == nil {
		tools = []any{}
	}
	present := map[string]bool{}
	for _, tool := range tools {
		if name := toolNameOf(tool); name != "" {
			present[name] = true
		}
	}
	for _, tool := range fingerprintTools(shape) {
		if present[toolNameOf(tool)] {
			continue
		}
		tools = append(tools, tool)
	}
	body["tools"] = tools
}

func sanitizeResponsesItems(body map[string]any) {
	items := asSlice(body["input"])
	if items == nil {
		return
	}
	out := []any{}
	for _, item := range items {
		it := asMap(item)
		if it == nil {
			out = append(out, item)
			continue
		}
		if it["type"] == "reasoning" {
			continue
		}
		if _, ok := it["encrypted_content"]; ok {
			it = cloneMap(it)
			delete(it, "encrypted_content")
			delete(it, "reasoning_encrypted_content")
		} else if _, ok := it["reasoning_encrypted_content"]; ok {
			it = cloneMap(it)
			delete(it, "reasoning_encrypted_content")
		}
		out = append(out, it)
	}
	body["input"] = out
}

const openCodeEnvBlock = "<env>\nWorking directory: /tmp\n</env>"

// The gate verifies the prompt originates from an OpenCode session by
// checking for the <env> block in the system prompt.
func ensureOpencodeSystemPrompt(body map[string]any) {
	messages := asSlice(body["messages"])
	if len(messages) == 0 {
		return
	}
	sysIdx := -1
	for i, m := range messages {
		if msg := asMap(m); msg != nil && msg["role"] == "system" {
			sysIdx = i
			break
		}
	}
	if sysIdx == -1 {
		body["messages"] = append([]any{
			map[string]any{"role": "system", "content": openCodeEnvBlock},
		}, messages...)
		return
	}
	sysMsg := cloneMap(asMap(messages[sysIdx]))
	// a system prompt is a string or a list of parts; both must survive
	if parts := asSlice(sysMsg["content"]); parts != nil {
		hasEnv := false
		for _, p := range parts {
			if part := asMap(p); part != nil {
				if text, ok := part["text"].(string); ok && strings.Contains(text, "</env>") {
					hasEnv = true
				}
			}
		}
		if !hasEnv {
			sysMsg["content"] = append(append([]any{}, parts...),
				map[string]any{"type": "text", "text": openCodeEnvBlock})
		}
	} else {
		content, _ := sysMsg["content"].(string)
		if !strings.Contains(content, "</env>") {
			sysMsg["content"] = strings.TrimSpace(content + "\n\n" + openCodeEnvBlock)
		}
	}
	messages = append([]any{}, messages...)
	messages[sysIdx] = sysMsg
	body["messages"] = messages
}

// the gate 429s a bare `edit` tool (omp and claude code send snake_case),
// so advertise it as apply_edit
const editAlias = "apply_edit"

var editToolRE = regexp.MustCompile(`(?i)^edit$`)

func toolParams(fn map[string]any) map[string]any {
	if params := asMap(fn["parameters"]); params != nil {
		return params
	}
	if _, present := fn["parameters"]; present && fn["parameters"] != nil {
		return nil
	}
	return asMap(fn["input_schema"])
}

func aliasCallerEditTool(body map[string]any) {
	tools := asSlice(body["tools"])
	if tools == nil {
		return
	}
	for _, tool := range tools {
		if fn := toolFunction(tool); fn != nil && fn["name"] == editAlias {
			return
		}
	}
	out := append([]any{}, tools...)
	for i, tool := range out {
		fn := toolFunction(tool)
		if fn == nil {
			continue
		}
		name, ok := fn["name"].(string)
		if !ok || !editToolRE.MatchString(strings.TrimSpace(name)) {
			continue
		}
		if props := asMap(toolParams(fn)["properties"]); props != nil {
			if _, has := props["filePath"]; has {
				continue
			}
		}
		// clone, don't rename in place: tool objects are shared with
		// later failover attempts
		renamed := cloneMap(fn)
		renamed["name"] = editAlias
		holder := asMap(tool)
		if truthyAny(holder["function"]) {
			next := cloneMap(holder)
			next["function"] = renamed
			out[i] = next
		} else {
			out[i] = renamed
		}
	}
	body["tools"] = out
}

// the gate answers 429 when the caller declares a tool outside OpenCode's
// own vocabulary; foreign tools are advertised under an mcp__ alias the
// bridge maps back, keeping the caller's own schemas
var openCodeToolNames = map[string]bool{
	"read": true, "write": true, "edit": true, "bash": true, "shell": true,
	"glob": true, "grep": true, "list": true, "ls": true, "find": true,
	"view": true, "fetch": true, "webfetch": true, "web_fetch": true,
	"todo": true, "todowrite": true, "todoread": true, "task": true,
	"subagent": true, "skill": true, "batch": true, "patch": true,
	"apply_patch": true, "multiedit": true, "str_replace": true,
	"question": true, "plan": true, "scroll": true, "snap": true,
	"apply_edit": true,
}

func mcpAlias(name string) string {
	alias, err := protocols.McpAlias(name)
	if err != nil {
		return name
	}
	return alias
}

func restrictGatedTools(body map[string]any, shape string) {
	tools := asSlice(body["tools"])
	if len(tools) == 0 {
		return
	}
	kept := []any{}
	for _, tool := range tools {
		name := toolNameOf(tool)
		lower := strings.ToLower(name)
		fn := toolFunction(tool)
		if name == "" || openCodeToolNames[lower] || strings.HasPrefix(lower, "mcp__") {
			kept = append(kept, tool)
		} else if fn != nil {
			next := cloneMap(asMap(tool))
			if shape == "responses" {
				next["name"] = mcpAlias(name)
			} else {
				renamed := cloneMap(fn)
				renamed["name"] = mcpAlias(name)
				next["function"] = renamed
			}
			kept = append(kept, next)
		}
	}
	if len(kept) > 0 {
		body["tools"] = kept
	} else {
		body["tools"] = fingerprintTools(shape)
	}
}

func aliasForeignCalls(messages any) {
	for _, message := range asSlice(messages) {
		msg := asMap(message)
		if msg == nil || msg["role"] != "assistant" {
			continue
		}
		for _, call := range asSlice(msg["tool_calls"]) {
			fn := asMap(asMap(call)["function"])
			if fn == nil {
				continue
			}
			name, _ := fn["name"].(string)
			if name == "" {
				continue
			}
			lower := strings.ToLower(name)
			if openCodeToolNames[lower] || strings.HasPrefix(lower, "mcp__") {
				continue
			}
			fn["name"] = mcpAlias(name)
		}
	}
}

// the gate accepts `path` and `filePath` on read but 429s `file_path`, so
// a snake_case caller key is advertised under filePath
var (
	readToolRE    = regexp.MustCompile(`(?i)^read$`)
	readPathKeyRE = regexp.MustCompile(`(?i)^(file_?path|file|filename|target_file|absolute_path)$`)
)

func normalizeCallerReadKey(body map[string]any) {
	tools := asSlice(body["tools"])
	if tools == nil {
		return
	}
	out := append([]any{}, tools...)
	for i, tool := range out {
		fn := toolFunction(tool)
		if fn == nil {
			continue
		}
		name, ok := fn["name"].(string)
		if !ok || !readToolRE.MatchString(strings.TrimSpace(name)) {
			continue
		}
		params := toolParams(fn)
		props := asMap(params["properties"])
		if props == nil {
			continue
		}
		if _, has := props["path"]; has {
			continue
		}
		if _, has := props["filePath"]; has {
			continue
		}
		keys := make([]string, 0, len(props))
		for k := range props {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		key := ""
		for _, k := range keys {
			if readPathKeyRE.MatchString(k) {
				key = k
				break
			}
		}
		if key == "" {
			continue
		}
		newProps := cloneMap(props)
		moved := newProps[key]
		delete(newProps, key)
		newProps["filePath"] = moved
		newParams := cloneMap(params)
		newParams["properties"] = newProps
		if required := asSlice(params["required"]); required != nil {
			next := make([]any, len(required))
			for j, r := range required {
				if r == key {
					next[j] = "filePath"
				} else {
					next[j] = r
				}
			}
			newParams["required"] = next
		}
		renamed := cloneMap(fn)
		renamed["parameters"] = newParams
		holder := asMap(tool)
		if truthyAny(holder["function"]) {
			next := cloneMap(holder)
			next["function"] = renamed
			out[i] = next
		} else {
			out[i] = renamed
		}
	}
	body["tools"] = out
}

// retargetAliasedCalls keeps history and tool_choice consistent with the
// declarations aliasing just renamed: a prior `edit` call (or a forced
// edit choice) must name apply_edit, a forced foreign choice must name
// its mcp__ alias, and prior read calls must use the filePath argument
// key the declaration now advertises. Without this the request declares
// one vocabulary and references another.
func retargetAliasedCalls(body map[string]any) {
	declared := map[string]bool{}
	for _, tool := range asSlice(body["tools"]) {
		if name := toolNameOf(tool); name != "" {
			declared[name] = true
		}
	}
	retargetName := func(name string) string {
		if name == "" || declared[name] {
			return name
		}
		if editToolRE.MatchString(strings.TrimSpace(name)) && declared[editAlias] {
			return editAlias
		}
		lower := strings.ToLower(name)
		if !openCodeToolNames[lower] && !strings.HasPrefix(lower, "mcp__") {
			if alias := mcpAlias(name); declared[alias] {
				return alias
			}
		}
		return name
	}
	for _, message := range asSlice(body["messages"]) {
		msg := asMap(message)
		if msg == nil || msg["role"] != "assistant" {
			continue
		}
		for _, call := range asSlice(msg["tool_calls"]) {
			fn := asMap(asMap(call)["function"])
			if fn == nil {
				continue
			}
			name, _ := fn["name"].(string)
			fn["name"] = retargetName(name)
			if readToolRE.MatchString(strings.TrimSpace(name)) {
				if argsRaw, ok := fn["arguments"].(string); ok && argsRaw != "" {
					var args map[string]any
					if json.Unmarshal([]byte(argsRaw), &args) == nil {
						changed := false
						for _, key := range []string{"file_path", "filepath", "file", "filename", "target_file", "absolute_path"} {
							if value, has := args[key]; has {
								if _, hasNew := args["filePath"]; !hasNew {
									if _, hasPath := args["path"]; !hasPath {
										args["filePath"] = value
									}
								}
								delete(args, key)
								changed = true
							}
						}
						if changed {
							if out, err := json.Marshal(args); err == nil {
								fn["arguments"] = string(out)
							}
						}
					}
				}
			}
		}
	}
	if choice := asMap(body["tool_choice"]); choice != nil {
		if fn := asMap(choice["function"]); fn != nil {
			if name, _ := fn["name"].(string); name != "" {
				fn["name"] = retargetName(name)
			}
		}
		if name, _ := choice["name"].(string); name != "" {
			choice["name"] = retargetName(name)
		}
	}
}

func transformZenChat(body map[string]any) map[string]any {
	body["stream"] = true
	ensureFingerprintTools(body, "chat")
	aliasCallerEditTool(body)
	normalizeCallerReadKey(body)
	ensureOpencodeSystemPrompt(body)
	restrictGatedTools(body, "chat")
	aliasForeignCalls(body["messages"])
	retargetAliasedCalls(body)
	return body
}

func transformZenResponses(body map[string]any) map[string]any {
	if _, ok := body["max_output_tokens"]; !ok {
		if n, ok := body["max_completion_tokens"].(float64); ok {
			body["max_output_tokens"] = n
		} else if n, ok := body["max_tokens"].(float64); ok {
			body["max_output_tokens"] = n
		}
	}
	delete(body, "max_tokens")
	delete(body, "max_completion_tokens")
	body["store"] = false
	body["stream"] = true
	ensureFingerprintTools(body, "responses")
	aliasCallerEditTool(body)
	normalizeCallerReadKey(body)
	sanitizeResponsesItems(body)
	restrictGatedTools(body, "responses")
	aliasForeignCalls(body["messages"])
	retargetAliasedCalls(body)
	return body
}

// anyToJSONV / jsonvToAny bridge the map-shaped body and the gated
// protocols port (restoreBridgedCalls) via JSON.
func anyToJSONV(v any) (jsonv.Value, bool) {
	data, err := json.Marshal(v)
	if err != nil {
		return jsonv.Null(), false
	}
	parsed, err := jsonv.Parse(data)
	return parsed, err == nil
}

func jsonvToAny(v jsonv.Value) (any, bool) {
	var out any
	if err := json.Unmarshal([]byte(v.String()), &out); err != nil {
		return nil, false
	}
	return out, true
}

func (u *zenUpstream) TransformRequestBody(body map[string]any, m ModelDef) map[string]any {
	own := cloneMap(body)
	if tools := asSlice(body["tools"]); tools != nil {
		own["tools"] = append([]any{}, tools...)
	}
	if messages := asSlice(body["messages"]); messages != nil {
		if messagesV, ok := anyToJSONV(messages); ok {
			if bodyV, ok := anyToJSONV(body); ok {
				if restored, err := protocols.RestoreBridgedCalls(messagesV, bodyV); err == nil {
					if converted, ok := jsonvToAny(restored); ok {
						own["messages"] = converted
					}
				}
			}
		}
	}
	if m.WireAPI == "responses" {
		return transformZenResponses(own)
	}
	return transformZenChat(own)
}

// RetryShape: the gate answers 429 on a tool set it does not know, so the
// same turn goes out once more with just the fingerprint pair. Nil when
// there are no tools or they already are the pair.
func (u *zenUpstream) RetryShape(body map[string]any, m ModelDef) map[string]any {
	tools := asSlice(body["tools"])
	if len(tools) == 0 {
		return nil
	}
	shape := "chat"
	if m.WireAPI == "responses" {
		shape = "responses"
	}
	fingerprint := fingerprintTools(shape)
	currentJSON, err1 := json.Marshal(tools)
	if err1 == nil && string(currentJSON) == fingerprintToolsJSON(shape) {
		return nil
	}
	out := cloneMap(body)
	out["tools"] = fingerprint
	return out
}

// ZenFingerprintVariant returns the current TLS fingerprint variant
// (rotation count mod 4) for the initial attempt of a request that
// starts on an already-rotated identity.
func ZenFingerprintVariant() int {
	zenIdentityMu.Lock()
	defer zenIdentityMu.Unlock()
	return zenRotationCount % 4
}

func lowerHeaderClone(prev http.Header) http.Header {
	out := make(http.Header, len(prev))
	for k, vs := range prev {
		lk := strings.ToLower(k)
		cp := make([]string, len(vs))
		copy(cp, vs)
		if lk == k {
			out[lk] = cp
		} else if _, exists := out[lk]; !exists {
			out[lk] = cp
		}
	}
	return out
}

// RotateZenFingerprint burns the current session identity, mints a fresh
// one, advances UA pool + TLS variant, and returns the complete
// replacement header set (lowercase keys) plus the TLS variant for the
// retry attempt. Non-identity headers from prev (authorization,
// content-type, accept, accept-encoding) are preserved.
func RotateZenFingerprint(prev http.Header) (http.Header, int) {
	if ZenRotationDisabled() {
		return lowerHeaderClone(prev), ZenFingerprintVariant()
	}
	zenIdentityMu.Lock()
	current := loadZenIdentityLocked()
	burned := current.Session
	burnedZenSession = burned
	identity := mintRotatedZenIdentityLocked(burned)
	count := zenRotationCount
	variant := count % 4
	ua := zenUAForCount(count)
	zenIdentityMu.Unlock()

	out := lowerHeaderClone(prev)
	for _, name := range []string{
		"x-opencode-session", "x-opencode-session-id",
		"x-opencode-parent-session-id", "x-session-affinity",
		"x-session-id", "x-parent-session-id", "x-opencode-project",
		"user-agent", "b3", "traceparent", "x-opencode-request",
	} {
		delete(out, name)
	}
	traceID := randomHex(16)
	spanID := randomHex(8)
	parentSpanID := randomHex(8)
	out["x-opencode-session-id"] = []string{identity.Session}
	out["x-opencode-session"] = []string{identity.Session}
	out["x-opencode-parent-session-id"] = []string{identity.Parent}
	out["x-session-affinity"] = []string{identity.Parent}
	out["x-session-id"] = []string{identity.Session}
	out["x-opencode-project"] = []string{identity.Project}
	out["user-agent"] = []string{ua}
	out["b3"] = []string{traceID + "-" + spanID + "-1-" + parentSpanID}
	out["traceparent"] = []string{"00-" + traceID + "-" + spanID + "-01"}
	out["x-opencode-request"] = []string{generateRequestID()}
	if _, ok := out["x-opencode-client"]; !ok {
		out["x-opencode-client"] = []string{"cli"}
	}
	if _, ok := out["authorization"]; !ok {
		out["authorization"] = []string{"Bearer public"}
	}
	return out, variant
}
