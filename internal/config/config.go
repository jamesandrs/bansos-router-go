// Package config loads and normalizes ~/.bansos/config.json.
//
// The file format is shared with the TypeScript implementation
// (jamesandrs/bansos-router src/daemon/state.ts): same field names, same
// defaults, same normalization, so either binary can read the other's
// config. Unknown fields are preserved on save via Raw.
package config

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Dir returns the bansos state directory: $BANSOS_DIR or ~/.bansos.
func Dir() string {
	if d := os.Getenv("BANSOS_DIR"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".bansos"
	}
	return filepath.Join(home, ".bansos")
}

func ConfigFile() string     { return filepath.Join(Dir(), "config.json") }
func StateFile() string      { return filepath.Join(Dir(), "state.json") }
func RelayStateFile() string { return filepath.Join(Dir(), "relay-state.json") }
func LogDir() string         { return filepath.Join(Dir(), "logs") }
func LogFile() string        { return filepath.Join(LogDir(), "bansosd.log") }

type Security struct {
	Mode                       string   `json:"mode"`
	AllowedUpstreams           []string `json:"allowedUpstreams"`
	AllowCrossProviderFailover bool     `json:"allowCrossProviderFailover"`
	UnsafeAllowNonLoopbackBind bool     `json:"unsafeAllowNonLoopbackBind"`
	DLP                        string   `json:"dlp"`
}

type LocalUpstream struct {
	Name    string `json:"name"`
	BaseURL string `json:"baseUrl"`
	APIKey  string `json:"apiKey,omitempty"`
}

type Retry struct {
	MaxRetries        int `json:"maxRetries"`
	MaxTimeoutSeconds int `json:"maxTimeoutSeconds"`
}

type Combo struct {
	Name   string   `json:"name"`
	Models []string `json:"models"`
}

type Plugin struct {
	Enabled bool   `json:"enabled"`
	Level   string `json:"level"`
}

type Plugins struct {
	RTK      Plugin `json:"rtk"`
	Caveman  Plugin `json:"caveman"`
	Ponytail Plugin `json:"ponytail"`
	ADHD     Plugin `json:"adhd"`
	Serena   Plugin `json:"serena"`
	Antislop Plugin `json:"antislop"`
}

type Config struct {
	Port              int             `json:"port"`
	Bind              string          `json:"bind"`
	RefreshIntervalMs int             `json:"refreshIntervalMs"`
	Security          Security        `json:"security"`
	MaxBodyBytes      int64           `json:"maxBodyBytes,omitempty"`
	LocalUpstreams    []LocalUpstream `json:"localUpstreams"`
	KiloAPIKey        string          `json:"kiloApiKey,omitempty"`
	KiloModels        []string        `json:"kiloModels,omitempty"`
	Retry             Retry           `json:"retry"`
	Combos            []Combo         `json:"combos"`
	Plugins           Plugins         `json:"plugins"`

	// Raw holds the unparsed config object so unknown fields survive a
	// load/save round-trip. Not serialized directly.
	Raw map[string]json.RawMessage `json:"-"`
}

const (
	DefaultBodyBytes = 10 * 1024 * 1024
	MinBodyBytes     = 1024 * 1024
	MaxBodyBytes     = 256 * 1024 * 1024

	MaxRetriesLimit        = 10
	MaxTimeoutSecondsLimit = 300
	MaxCombos              = 50
	MaxComboModels         = 20
)

var DefaultRetry = Retry{MaxRetries: 2, MaxTimeoutSeconds: 15}

func Default() Config {
	return Config{
		Port:              17070,
		Bind:              "127.0.0.1",
		RefreshIntervalMs: 30 * 60_000,
		Security: Security{
			Mode:                       "normal",
			AllowedUpstreams:           []string{},
			AllowCrossProviderFailover: true,
			DLP:                        "redact",
		},
		MaxBodyBytes:   DefaultBodyBytes,
		LocalUpstreams: []LocalUpstream{},
		Retry:          DefaultRetry,
		Combos:         []Combo{},
		Plugins:        NormalizePlugins(nil),
	}
}

// raw mirror with pointers/any so normalization can tell "absent" from
// "explicitly set", matching the TS normalize* functions.
type rawConfig struct {
	Port              *float64        `json:"port"`
	Bind              *string         `json:"bind"`
	RefreshIntervalMs *float64        `json:"refreshIntervalMs"`
	Security          json.RawMessage `json:"security"`
	MaxBodyBytes      any             `json:"maxBodyBytes"`
	LocalUpstreams    []LocalUpstream `json:"localUpstreams"`
	KiloAPIKey        any             `json:"kiloApiKey"`
	KiloModels        []any           `json:"kiloModels"`
	Retry             json.RawMessage `json:"retry"`
	Combos            json.RawMessage `json:"combos"`
	Plugins           json.RawMessage `json:"plugins"`
}

// Load reads and normalizes the config file. A missing file yields
// defaults with invalid=false; a malformed/non-object file yields defaults
// with invalid=true (TS: readRawConfig + loadConfigWarnings).
func Load(file string) (cfg Config, invalid bool) {
	cfg = Default()
	data, err := os.ReadFile(file)
	if err != nil {
		return cfg, false
	}
	var rawObj map[string]json.RawMessage
	if err := json.Unmarshal(data, &rawObj); err != nil || rawObj == nil {
		return cfg, true
	}
	cfg.Raw = rawObj
	var raw rawConfig
	if err := json.Unmarshal(data, &raw); err != nil {
		return cfg, true
	}
	if raw.Port != nil {
		cfg.Port = int(*raw.Port)
	}
	if raw.Bind != nil {
		cfg.Bind = *raw.Bind
	}
	if raw.RefreshIntervalMs != nil {
		cfg.RefreshIntervalMs = int(*raw.RefreshIntervalMs)
	}
	cfg.Security = NormalizeSecurity(raw.Security)
	cfg.MaxBodyBytes = NormalizeBodyBytes(raw.MaxBodyBytes)
	if raw.LocalUpstreams != nil {
		cfg.LocalUpstreams = raw.LocalUpstreams
	}
	if s, ok := raw.KiloAPIKey.(string); ok && strings.TrimSpace(s) != "" {
		cfg.KiloAPIKey = strings.TrimSpace(s)
	}
	if raw.KiloModels != nil {
		cfg.KiloModels = cleanStrings(raw.KiloModels)
	}
	cfg.Retry = NormalizeRetry(raw.Retry)
	cfg.Combos = NormalizeCombos(raw.Combos)
	cfg.Plugins = NormalizePlugins(raw.Plugins)
	return cfg, false
}

func NormalizeBodyBytes(value any) int64 {
	n, ok := toNumber(value)
	if !ok || n <= 0 {
		return DefaultBodyBytes
	}
	r := int64(math.Round(n))
	if r < MinBodyBytes {
		return MinBodyBytes
	}
	if r > MaxBodyBytes {
		return MaxBodyBytes
	}
	return r
}

func NormalizeSecurity(raw json.RawMessage) Security {
	out := Default().Security
	var r struct {
		Mode                       any   `json:"mode"`
		AllowedUpstreams           []any `json:"allowedUpstreams"`
		AllowCrossProviderFailover any   `json:"allowCrossProviderFailover"`
		UnsafeAllowNonLoopbackBind any   `json:"unsafeAllowNonLoopbackBind"`
		DLP                        any   `json:"dlp"`
	}
	_ = json.Unmarshal(raw, &r)
	if normalizedMode(r.Mode) == "strict" {
		out.Mode = "strict"
	}
	if r.AllowedUpstreams != nil {
		out.AllowedUpstreams = dedupe(cleanStrings(r.AllowedUpstreams))
	}
	// strict mode stays fail-closed even if a stale config says otherwise
	out.AllowCrossProviderFailover = out.Mode != "strict" && r.AllowCrossProviderFailover != false
	out.UnsafeAllowNonLoopbackBind = r.UnsafeAllowNonLoopbackBind == true
	if normalizedMode(r.DLP) == "block" {
		out.DLP = "block"
	}
	return out
}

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

// combo names become model ids (combo/<name>), so keep them id-safe
var ComboNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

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
		models := dedupe(cleanStrings(e.Models))
		if len(models) > MaxComboModels {
			models = models[:MaxComboModels]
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

var pluginLevels = map[string]bool{"lite": true, "full": true, "ultra": true}

func NormalizePlugins(raw json.RawMessage) Plugins {
	var r map[string]json.RawMessage
	_ = json.Unmarshal(raw, &r)
	style := func(key string) Plugin {
		var p struct {
			Enabled any `json:"enabled"`
			Level   any `json:"level"`
		}
		_ = json.Unmarshal(r[key], &p)
		level, _ := p.Level.(string)
		if !pluginLevels[level] {
			level = "full"
		}
		return Plugin{Enabled: p.Enabled == true, Level: level}
	}
	rtk := style("rtk")
	// RTK defaults on; the rest default off
	var rtkRaw struct {
		Enabled any `json:"enabled"`
	}
	_ = json.Unmarshal(r["rtk"], &rtkRaw)
	rtk.Enabled = rtkRaw.Enabled != false
	return Plugins{
		RTK:      rtk,
		Caveman:  style("caveman"),
		Ponytail: style("ponytail"),
		ADHD:     style("adhd"),
		Serena:   style("serena"),
		Antislop: style("antislop"),
	}
}

// ComboID is the model id a combo is requested and listed as.
func ComboID(name string) string { return "combo/" + name }

func clampInt(value any, fallback, min, max int) int {
	n, ok := toNumber(value)
	if !ok {
		return fallback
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

func toNumber(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, !math.IsNaN(v) && !math.IsInf(v, 0)
	case string:
		var f float64
		if _, err := json.Number(v).Float64(); err == nil {
			f, _ = json.Number(v).Float64()
			return f, true
		}
	}
	return 0, false
}

func cleanStrings(values []any) []string {
	out := []string{}
	for _, v := range values {
		if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

func dedupe(values []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, v := range values {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// WriteJSONAtomic writes data as indented JSON via a temp file + rename,
// mode 0600, matching the TS writeJsonAtomic.
func WriteJSONAtomic(file string, data any) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	body, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	tmp := file + "." + itoa(os.Getpid()) + ".tmp"
	if err := os.WriteFile(tmp, append(body, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	digits := []byte{}
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}

func normalizedMode(value any) string {
	s, ok := value.(string)
	if !ok {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(s))
}
