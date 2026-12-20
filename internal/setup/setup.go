// Package setup writes (and removes) bansos-router provider config for
// every supported agent harness. It is the hand port of the TS
// src/adapters/index.ts render/undo definitions plus src/cli/setup.ts
// applyAdapter/undoAdapter/runSetup, which go-anything refused
// (function-typed adapter objects, printing entry point); see
// docs/go-anything/gaps-setup.md. The pure pieces it builds on —
// adapters.BuildSetupContext, adapters.DshMergeProviders and the
// internal/cli file writers — are the go-anything gated ports.
//
// Apply and Undo are exported for the admin endpoint as well as the CLI:
// both take a harness id ("deepseek" is accepted as an alias for "dsh")
// and Options, and return a Result of report lines instead of printing.
package setup

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jamesandrs/bansos-router-go/internal/adapters"
	"github.com/jamesandrs/bansos-router-go/internal/cli"
	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
	"github.com/jamesandrs/bansos-router-go/internal/upstreams"
)

const (
	startMarker = "bansos-router:start"
	endMarker   = "bansos-router:end"
)

// Options controls Apply/Undo. The zero value targets the default daemon
// (http://127.0.0.1:17070/v1) and the real home directory.
type Options struct {
	// BaseURL is the daemon API base including /v1.
	BaseURL string
	// Model pins a single model; Models/Upstreams narrow the written list.
	// Model combined with either list is an error (buildSetupContext).
	Model     string
	Models    []string
	Upstreams []string
	// DryRun renders and reports without writing or removing anything.
	DryRun bool
	// Home overrides the home directory "~" expands to (tests).
	Home string
	// JcodeHome overrides $JCODE_HOME (tests).
	JcodeHome string
	// Pool overrides the model pool; when nil the daemon /models list is
	// fetched (800ms) and upstreams.SeededModels is the offline fallback.
	Pool []upstreams.ModelDef
	// DisableDaemonFetch skips the /models fetch and uses SeededModels.
	DisableDaemonFetch bool
	// HTTPClient overrides the client used for the /models fetch.
	HTTPClient *http.Client
	// Report, when set, receives each line as it is produced; lines are
	// also collected in Result.Lines either way.
	Report func(Line)
}

// Line is one report line, mirroring TS SetupLine (plus "info" for
// dry-run output the TS prints without a symbol).
type Line struct {
	Kind string `json:"kind"` // ok | removed | skip | error | info
	Text string `json:"text"`
}

// Write is one rendered config write (ConfigWrite in the TS).
type Write struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Mode    string `json:"mode"` // merge | overwrite-block | toml-block | yaml-block

	markers    [2]string
	hasMarkers bool
	tomlTable  string
	fillOnly   bool
	yamlParent string
	replace    []string
}

// Result is the outcome of one Apply/Undo call.
type Result struct {
	Harness      string  `json:"harness"`
	Name         string  `json:"name"`
	Wire         string  `json:"wire"`
	DefaultModel string  `json:"defaultModel"`
	FromDaemon   bool    `json:"fromDaemon"`
	Failures     int     `json:"failures"`
	Lines        []Line  `json:"lines"`
	Writes       []Write `json:"writes,omitempty"`
}

// Info describes one harness adapter.
type Info struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Wire        string   `json:"wire"`
	ModelMode   string   `json:"modelMode"`
	ConfigPaths []string `json:"configPaths"`
}

type adapter struct {
	Info
	undoPaths []string // defaults to ConfigPaths
	undoKeys  []string
	render    func(*engine) []Write
	// undoContent cleans up when the harness rewrote the file and dropped
	// our marker comments (jcode, continue).
	undoContent func(string) (string, error)
}

func stdMarkers() [2]string { return [2]string{"# " + startMarker, "# " + endMarker} }

func blockWrite(path, content string) Write {
	return Write{Path: path, Content: content, Mode: "overwrite-block", markers: stdMarkers(), hasMarkers: true}
}

func yamlWrite(path, content, parent string) Write {
	return Write{Path: path, Content: content, Mode: "yaml-block", markers: stdMarkers(), hasMarkers: true, yamlParent: parent}
}

func mergeWrite(path, content string, replace ...string) Write {
	return Write{Path: path, Content: content, Mode: "merge", replace: replace}
}

// adapters is ADAPTERS from src/adapters/index.ts, in the same order.
// JCode's path is resolved per call because it honours JCODE_HOME.
func adapterList(jcodeHome string) []adapter {
	jcodePath := jcodeConfigPath(jcodeHome)
	return []adapter{
		{
			Info:     Info{ID: "claude-code", Name: "Claude Code", Wire: "anthropic", ModelMode: "tiered", ConfigPaths: []string{"~/.claude/settings.json"}},
			render:   renderClaudeCode,
			undoKeys: []string{"env.ANTHROPIC_BASE_URL", "env.ANTHROPIC_AUTH_TOKEN", "env.ANTHROPIC_DEFAULT_HAIKU_MODEL", "env.ANTHROPIC_DEFAULT_SONNET_MODEL", "env.ANTHROPIC_DEFAULT_OPUS_MODEL", "env.CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS"},
		},
		{
			Info:   Info{ID: "aider", Name: "Aider", Wire: "chat", ModelMode: "single", ConfigPaths: []string{"~/.aider.conf.yml", ".aider.conf.yml"}},
			render: renderAider,
		},
		{
			Info:     Info{ID: "opencode", Name: "OpenCode", Wire: "chat", ModelMode: "list", ConfigPaths: []string{"~/.config/opencode/opencode.json", "~/.config/opencode/opencode.jsonc", "opencode.json", "opencode.jsonc"}},
			render:   renderOpencode,
			undoKeys: []string{"provider.bansos"},
		},
		{
			Info:   Info{ID: "codex", Name: "Codex CLI", Wire: "responses", ModelMode: "single", ConfigPaths: []string{"~/.codex/config.toml", ".codex/config.toml"}},
			render: renderCodex,
		},
		{
			Info:   Info{ID: "hermes", Name: "Hermes (Nous)", Wire: "chat", ModelMode: "list", ConfigPaths: []string{"~/.hermes/config.yaml"}},
			render: renderHermes,
		},
		{
			Info:   Info{ID: "goose", Name: "Goose", Wire: "chat", ModelMode: "list", ConfigPaths: []string{"~/.config/goose/custom_providers/bansos.json"}},
			render: renderGoose,
			// file is dedicated to bansos; undo removes it entirely
			undoKeys: []string{"name", "engine", "display_name", "description", "api_key_env", "base_url", "headers", "models"},
		},
		{
			Info:     Info{ID: "openclaw", Name: "OpenClaw", Wire: "chat", ModelMode: "list", ConfigPaths: []string{"~/.openclaw/config.json", "~/.openclaw/openclaw.json", "openclaw.json"}},
			render:   renderOpenclaw,
			undoKeys: []string{"models.providers.bansos"},
		},
		{
			Info:        Info{ID: "jcode", Name: "JCode", Wire: "chat", ModelMode: "discovery", ConfigPaths: []string{jcodePath}},
			render:      renderJcode,
			undoContent: cli.StripJcodeDefaults,
		},
		{
			Info:     Info{ID: "9router", Name: "9Router", Wire: "chat", ModelMode: "discovery", ConfigPaths: []string{"~/.9router/db.json", "~/.9router/db/data.sqlite"}},
			render:   render9Router,
			undoKeys: []string{"providerNodes.openai-compatible-chat-bansos", "providerConnections.bansos-default", "providerNodes.bansos", "providerConnections.bansos-default"},
		},
		{
			Info:        Info{ID: "continue", Name: "Continue (VS Code / JetBrains)", Wire: "chat", ModelMode: "list", ConfigPaths: []string{"~/.continue/config.yaml", ".continue/config.yaml"}},
			render:      renderContinue,
			undoContent: cli.RemoveContinueModels,
		},
		{
			Info:     Info{ID: "cline", Name: "Cline (VS Code / CLI)", Wire: "chat", ModelMode: "single", ConfigPaths: []string{"~/.cline/data/settings/providers.json"}},
			render:   renderCline,
			undoKeys: []string{"providers.openai-compatible", "lastUsedProvider"},
		},
		{
			Info:   Info{ID: "omp", Name: "OMP (Oh My Pi)", Wire: "chat", ModelMode: "discovery", ConfigPaths: []string{"~/.omp/agent/models.yml"}},
			render: renderOmp,
		},
		{
			Info: Info{ID: "dsh", Name: "DeepSeek Harness (dsh)", Wire: "chat", ModelMode: "list", ConfigPaths: []string{
				"~/.dsh/profiles/web/cordis.patch.yml", "~/.dsh/profiles/headless/cordis.patch.yml", "~/.dsh/.env"}},
			render: renderDsh,
		},
	}
}

// Harnesses lists every supported harness in adapter order.
func Harnesses() []Info {
	list := adapterList("")
	out := make([]Info, len(list))
	for i, a := range list {
		out[i] = a.Info
	}
	return out
}

// IDs lists the harness ids accepted by Apply/Undo.
func IDs() []string {
	list := adapterList("")
	out := make([]string, len(list))
	for i, a := range list {
		out[i] = a.ID
	}
	return out
}

// Lookup resolves a harness id ("deepseek" aliases "dsh", as in the TS).
func Lookup(id string) (Info, bool) {
	a, ok := findAdapter(id, "")
	return a.Info, ok
}

func findAdapter(id, jcodeHome string) (adapter, bool) {
	// the adapter shipped as "deepseek"; keep the old word working
	if id == "deepseek" {
		id = "dsh"
	}
	for _, a := range adapterList(jcodeHome) {
		if a.ID == id {
			return a, true
		}
	}
	return adapter{}, false
}

func unknownError(id string) error {
	return fmt.Errorf("unknown harness %q (supported: %s)", id, strings.Join(IDs(), ", "))
}

// jcode honours JCODE_HOME and falls back to ~/.jcode
func jcodeConfigPath(override string) string {
	home := strings.TrimSuffix(strings.TrimSpace(override), "/")
	if home == "" {
		home = strings.TrimSuffix(strings.TrimSpace(os.Getenv("JCODE_HOME")), "/")
	}
	if home == "" {
		home = "~/.jcode"
	}
	return home + "/config.toml"
}

// ------------------------------------------------------------ engine

type setupContext struct {
	baseURL      string
	defaultModel string
	models       []upstreams.ModelDef
	specific     bool
	value        jsonv.Value // the gated BuildSetupContext result
}

type engine struct {
	opts    Options
	adapter adapter
	ctx     setupContext
	result  *Result
}

func (e *engine) report(kind, text string) {
	line := Line{Kind: kind, Text: text}
	e.result.Lines = append(e.result.Lines, line)
	if e.opts.Report != nil {
		e.opts.Report(line)
	}
}

func (e *engine) home() string {
	if e.opts.Home != "" {
		return e.opts.Home
	}
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

// expandHome is write.ts expandHome.
func (e *engine) expandHome(p string) string {
	if p == "~" {
		return e.home()
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(e.home(), p[2:])
	}
	return p
}

func (e *engine) writeConfig(path, content string) error {
	full := e.expandHome(path)
	if dir := filepath.Dir(full); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(full, []byte(content), 0o644)
}

func (e *engine) readExisting(path string) (string, bool) {
	data, err := os.ReadFile(e.expandHome(path))
	if err != nil {
		return "", false
	}
	return string(data), true
}

// prepare resolves the adapter, model pool and setup context shared by
// Apply and Undo.
func prepare(harness string, opts Options) (*engine, error) {
	a, ok := findAdapter(harness, opts.JcodeHome)
	if !ok {
		return nil, unknownError(harness)
	}
	baseURL := strings.TrimSuffix(opts.BaseURL, "/")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:17070/v1"
	}
	opts.BaseURL = baseURL

	pool, fromDaemon := opts.Pool, false
	if pool == nil {
		if opts.DisableDaemonFetch {
			pool = upstreams.SeededModels()
		} else {
			pool, fromDaemon = fetchModels(opts)
		}
	}

	poolVals := make([]jsonv.Value, len(pool))
	for i, m := range pool {
		poolVals[i] = m.ToJSONV()
	}
	pick := jsonv.Object(
		jsonv.Member{Key: "models", Value: strArray(opts.Models)},
		jsonv.Member{Key: "upstreams", Value: strArray(opts.Upstreams)},
	)
	if opts.Model != "" {
		pick = pick.With("model", jsonv.Str(opts.Model))
	}
	ctxVal, err := adapters.BuildSetupContext(baseURL, poolVals, pick)
	if err != nil {
		return nil, err
	}
	if msg, ok := ctxVal.Get("error"); ok {
		s, _ := msg.AsString()
		return nil, fmt.Errorf("%s", s)
	}
	ctx := setupContext{baseURL: baseURL, value: ctxVal}
	if v, ok := ctxVal.Get("defaultModel"); ok {
		ctx.defaultModel, _ = v.AsString()
	}
	if v, ok := ctxVal.Get("specificModel"); ok {
		ctx.specific, _ = v.AsBool()
	}
	if v, ok := ctxVal.Get("models"); ok {
		for _, item := range v.Items() {
			ctx.models = append(ctx.models, upstreams.ModelDefFromJSONV(item))
		}
	}

	e := &engine{opts: opts, adapter: a, ctx: ctx, result: &Result{
		Harness: a.ID, Name: a.Name, Wire: a.Wire,
		DefaultModel: ctx.defaultModel, FromDaemon: fromDaemon,
	}}
	// a pinned model the daemon is not serving is written anyway, with a warning
	if opts.Model != "" && fromDaemon {
		served := false
		for _, m := range pool {
			if m.ID == opts.Model || strings.HasSuffix(m.ID, "/"+opts.Model) {
				served = true
				break
			}
		}
		if !served {
			e.report("skip", fmt.Sprintf("%q is not served by the daemon right now (not alive, or blocked by strict mode); writing it anyway", opts.Model))
		}
	}
	return e, nil
}

func strArray(xs []string) jsonv.Value {
	vals := make([]jsonv.Value, len(xs))
	for i, x := range xs {
		vals[i] = jsonv.Str(x)
	}
	return jsonv.Array(vals...)
}

// fetchModels is getSetupModels: daemon /models first (800ms), seeded
// offline list as fallback. Seeded definitions win over daemon rows so
// context windows / input modalities stay exact.
func fetchModels(opts Options) ([]upstreams.ModelDef, bool) {
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 800 * time.Millisecond}
	}
	resp, err := client.Get(opts.BaseURL + "/models")
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
			if err == nil {
				var doc struct {
					Data []struct {
						ID            string   `json:"id"`
						Source        string   `json:"source"`
						Name          string   `json:"name"`
						ContextWindow int      `json:"context_window"`
						MaxTokens     int      `json:"max_tokens"`
						Reasoning     bool     `json:"reasoning"`
						Input         []string `json:"input"`
					} `json:"data"`
				}
				if json.Unmarshal(body, &doc) == nil && len(doc.Data) > 0 {
					seeded := upstreams.SeededModels()
					models := make([]upstreams.ModelDef, 0, len(doc.Data))
					for _, m := range doc.Data {
						if m.ID == "" {
							continue
						}
						known := false
						for _, s := range seeded {
							if s.ID == m.ID {
								models = append(models, s)
								known = true
								break
							}
						}
						if known {
							continue
						}
						name := m.Name
						if name == "" {
							name = m.ID
						}
						source := m.Source
						if source == "" {
							source = "zen"
						}
						ctxWin := m.ContextWindow
						if ctxWin == 0 {
							ctxWin = 256000
						}
						maxTok := m.MaxTokens
						if maxTok == 0 {
							maxTok = 32000
						}
						input := m.Input
						if len(input) == 0 {
							input = []string{"text"}
						}
						models = append(models, upstreams.ModelDef{
							ID: m.ID, Name: name, Source: source, Reasoning: m.Reasoning,
							ContextWindow: ctxWin, MaxTokens: maxTok, Input: input,
						})
					}
					if len(models) > 0 {
						return models, true
					}
				}
			}
		}
	}
	return upstreams.SeededModels(), false
}

// ------------------------------------------------------------ apply

// Apply writes the harness config (applyAdapter + the runSetup dispatch).
// Render returns the adapter info and rendered config writes without
// touching disk (TS GET /bansos-go/adapters/render).
func Render(harness string, opts Options) (Info, []Write, error) {
	e, err := prepare(harness, opts)
	if err != nil {
		return Info{}, nil, err
	}
	return e.adapter.Info, e.adapter.render(e), nil
}

func Apply(harness string, opts Options) (Result, error) {
	e, err := prepare(harness, opts)
	if err != nil {
		return Result{}, err
	}
	writes := e.adapter.render(e)
	e.result.Writes = writes
	if opts.DryRun {
		for _, w := range writes {
			e.report("info", "  -> "+e.resolveTargetFile(w.Path))
			e.report("info", indentLines(w.Content, "    "))
		}
		return *e.result, nil
	}
	switch e.adapter.ID {
	case "dsh":
		for _, w := range writes {
			e.applyDshProfile(w)
		}
	case "continue":
		e.applyContinue(writes)
	default:
		e.applyGeneric(writes)
	}
	return *e.result, nil
}

// resolveTargetFile: an existing candidate config with the same extension
// wins over creating the default path (e.g. opencode.jsonc, .codex/).
func (e *engine) resolveTargetFile(defaultPath string) string {
	if _, err := os.Stat(e.expandHome(defaultPath)); err == nil {
		return defaultPath
	}
	for _, cp := range e.adapter.ConfigPaths {
		if _, err := os.Stat(e.expandHome(cp)); err == nil {
			if filepath.Ext(cp) == filepath.Ext(defaultPath) {
				return cp
			}
			break
		}
	}
	return defaultPath
}

func markersValue(m [2]string) jsonv.Value {
	return jsonv.Array(jsonv.Str(m[0]), jsonv.Str(m[1]))
}

func (e *engine) applyGeneric(writes []Write) {
	// setup never overwrites a provider the user already selected, so say what stayed
	keptDefault := ""
	if e.adapter.ID == "jcode" {
		keptDefault = readProviderDefault(e.expandHome(e.adapter.ConfigPaths[0]))
	}
	for _, w := range writes {
		target := e.resolveTargetFile(w.Path)
		existing, exists := e.readExisting(target)
		var content string
		var err error
		switch w.Mode {
		case "merge":
			var existingPtr *string
			if exists {
				existingPtr = &existing
			}
			replace := w.replace
			content, err = cli.ApplyMergeWrite(existingPtr, w.Content, &replace)
			if err != nil {
				e.report("error", target+": existing file is not valid JSON, skipping")
				e.result.Failures++
				continue
			}
		case "toml-block":
			fill := w.fillOnly
			content, err = cli.ApplyTomlBlockWrite(existing, w.Content, markersValue(w.markers), w.tomlTable, &fill)
		case "yaml-block":
			content, err = cli.ApplyYamlBlockWrite(existing, w.Content, markersValue(w.markers), w.yamlParent)
			if err != nil {
				e.report("error", target+": "+err.Error())
				e.result.Failures++
				continue
			}
		default: // overwrite-block
			content, err = cli.ApplyBlockWrite(existing, w.Content, markersValue(w.markers))
		}
		if err != nil {
			e.report("error", target+": "+err.Error())
			e.result.Failures++
			continue
		}
		if err := e.writeConfig(target, content); err != nil {
			e.report("error", target+": "+err.Error())
			e.result.Failures++
			continue
		}
		e.report("ok", "wrote "+target)
	}
	if keptDefault != "" && keptDefault != "bansos" {
		e.report("skip", fmt.Sprintf("%s: kept default_provider = %q; pick bansos with /model", e.adapter.ConfigPaths[0], keptDefault))
	}
	if e.adapter.ID == "9router" {
		e.note9RouterSqlite(false)
	}
}

const continueHeader = "name: bansos-router\nversion: 0.0.1\nschema: v1\n"

// a config.yaml without the header fails continue's schema check, so a fresh file gets one first
func (e *engine) applyContinue(writes []Write) {
	for _, w := range writes {
		existing, exists := e.readExisting(w.Path)
		if strings.TrimSpace(existing) == "" && !exists {
			e.report("ok", w.Path+": created with a schema header")
		}
		seeded := existing
		if strings.TrimSpace(existing) == "" {
			seeded = continueHeader
		}
		content, err := cli.ApplyYamlBlockWrite(seeded, w.Content, markersValue(w.markers), w.yamlParent)
		if err != nil {
			e.report("error", w.Path+": "+err.Error())
			e.result.Failures++
			continue
		}
		if err := e.writeConfig(w.Path, content); err != nil {
			e.report("error", w.Path+": "+err.Error())
			e.result.Failures++
			continue
		}
		e.report("ok", "wrote "+w.Path)
	}
}

// dsh keeps one llm-pi-ai entry per profile, so the provider is spliced into it instead of appended
func (e *engine) applyDshProfile(w Write) {
	target := w.Path // one real path per profile: never redirect elsewhere
	existing, _ := e.readExisting(target)
	stripped, err := cli.RemoveBlock(existing, markersValue(w.markers))
	if err != nil {
		stripped = existing
	}
	finish := func(content, note string) {
		if err := e.writeConfig(target, content); err != nil {
			e.report("error", target+": "+err.Error())
			e.result.Failures++
			return
		}
		e.report("ok", "wrote "+target+note)
	}
	if strings.HasSuffix(target, ".env") {
		content, err := cli.ApplyBlockWrite(stripped, w.Content, markersValue(w.markers))
		if err != nil {
			e.report("error", target+": "+err.Error())
			e.result.Failures++
			return
		}
		finish(content, " (BANSOS_API_KEY, any value: the router checks none)")
		return
	}
	merge, err := adapters.DshMergeProviders(stripped, e.ctx.value)
	if err != nil {
		e.report("error", target+": "+err.Error())
		e.result.Failures++
		return
	}
	status, _ := merge.Get("status")
	switch s, _ := status.AsString(); s {
	case "merged":
		contentVal, _ := merge.Get("content")
		content, _ := contentVal.AsString()
		content, err = cli.DshEnsureDefaultModel(content, e.ctx.value)
		if err != nil {
			e.report("error", target+": "+err.Error())
			e.result.Failures++
			return
		}
		finish(content, " (bansos provider inside the existing llm-pi-ai entry)")
	case "present":
		e.report("skip", target+": llm-pi-ai already serves a bansos provider")
	case "manual":
		e.report("error", target+": llm-pi-ai providers are not a block mapping, add the bansos provider by hand")
		e.report("error", "bansos-go setup dsh --dry-run prints the block to paste")
		e.result.Failures++
	default: // no-entry
		content, err := cli.ApplyBlockWrite(stripped, w.Content, markersValue(w.markers))
		if err == nil {
			content, err = cli.DshEnsureDefaultModel(content, e.ctx.value)
		}
		if err != nil {
			e.report("error", target+": "+err.Error())
			e.result.Failures++
			return
		}
		finish(content, "")
	}
}

// 9Router also keeps provider rows in ~/.9router/db/data.sqlite. The Go
// port has no SQLite driver (stdlib only, no cgo), so db.json is written
// and an existing sqlite store is reported, not updated — see
// docs/go-anything/gaps-setup.md. Like the TS node:sqlite failure this is
// an error line, not a counted failure.
func (e *engine) note9RouterSqlite(undo bool) {
	sqlitePath := "~/.9router/db/data.sqlite"
	if _, err := os.Stat(e.expandHome(sqlitePath)); err != nil {
		return
	}
	verb := "updated"
	if undo {
		verb = "cleaned"
	}
	e.report("error", sqlitePath+": not "+verb+" — the Go port has no SQLite driver; db.json was handled, remove/add the bansos provider in 9Router if it reads the sqlite store")
}

// first default_provider inside [provider]; jcode ignores it at root scope
func readProviderDefault(file string) string {
	data, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	headerRe := regexp.MustCompile(`^\s*\[([^\]]+)\]\s*$`)
	matchRe := regexp.MustCompile(`^\s*default_provider\s*=\s*"([^"]*)"`)
	inProvider := false
	for _, line := range strings.Split(string(data), "\n") {
		if h := headerRe.FindStringSubmatch(line); h != nil {
			inProvider = h[1] == "provider"
			continue
		}
		if !inProvider {
			continue
		}
		if m := matchRe.FindStringSubmatch(line); m != nil {
			return m[1]
		}
	}
	return ""
}

// ------------------------------------------------------------ undo

// Undo removes what Apply wrote (undoAdapter). With DryRun it reports
// what would be removed and touches nothing (the TS ignores --dry-run
// under --undo; not writing is the safer reading of the flag).
func Undo(harness string, opts Options) (Result, error) {
	e, err := prepare(harness, opts)
	if err != nil {
		return Result{}, err
	}
	a := e.adapter
	writes := a.render(e)
	e.result.Writes = writes

	candidates := []string{}
	seen := map[string]bool{}
	undoPaths := a.undoPaths
	if undoPaths == nil {
		undoPaths = a.ConfigPaths
	}
	for _, p := range append(append([]string{}, a.ConfigPaths...), undoPaths...) {
		if !seen[p] {
			seen[p] = true
			candidates = append(candidates, p)
		}
	}

	for _, path := range candidates {
		if strings.HasSuffix(path, ".sqlite") {
			continue
		}
		existing, exists := e.readExisting(path)
		if !exists {
			continue
		}
		if len(a.undoKeys) > 0 {
			e.undoKeys(path, existing)
			continue
		}
		// Remove every distinct marker block the render writes (the TS
		// only removes the first write's block, which leaves jcode's
		// [providers.bansos] table behind).
		out := existing
		done := map[[2]string]bool{}
		for _, w := range writes {
			if !w.hasMarkers || done[w.markers] {
				continue
			}
			done[w.markers] = true
			var next string
			var err error
			if w.Mode == "toml-block" && strings.HasSuffix(path, ".toml") {
				next, err = cli.RemoveTomlBlock(out, markersValue(w.markers))
			} else {
				next, err = cli.RemoveBlock(out, markersValue(w.markers))
			}
			if err == nil {
				out = next
			}
		}
		// the harness may have rewritten the file without our comments
		if out == existing && a.undoContent != nil {
			if cleaned, err := a.undoContent(existing); err == nil {
				out = cleaned
			}
		}
		if out == existing {
			e.report("skip", path+": no bansos block found")
			continue
		}
		if opts.DryRun {
			e.report("removed", path+": bansos block would be removed (dry-run)")
			continue
		}
		if err := e.writeConfig(path, out); err != nil {
			e.report("error", path+": "+err.Error())
			e.result.Failures++
			continue
		}
		e.report("removed", path+": bansos block removed")
	}
	if a.ID == "9router" {
		e.note9RouterSqlite(true)
	}
	return *e.result, nil
}

func (e *engine) undoKeys(path, existing string) {
	obj, err := cli.ParseJsonc(existing)
	if err != nil {
		e.report("skip", path+" not valid JSON, skipping")
		return
	}
	root := jsonv.Object()
	for _, k := range obj.Keys() {
		v, _ := obj.Get(k)
		root = root.With(k, v)
	}
	root = removeKeys(root, e.adapter.undoKeys)
	if root.Len() == 0 {
		if e.opts.DryRun {
			e.report("removed", path+" would be removed (dry-run)")
			return
		}
		if err := os.Remove(e.expandHome(path)); err != nil {
			e.report("error", path+": "+err.Error())
			e.result.Failures++
			return
		}
		e.report("removed", "removed "+path)
		return
	}
	if e.opts.DryRun {
		e.report("removed", path+": bansos keys would be removed (dry-run)")
		return
	}
	if err := e.writeConfig(path, prettyJSON(root)+"\n"); err != nil {
		e.report("error", path+": "+err.Error())
		e.result.Failures++
		return
	}
	e.report("removed", path+": bansos keys removed")
}

// removeKeys is write.ts removeKeys over jsonv values: dotted paths,
// array entries matched by id/title/model, trailing * is a prefix match.
func removeKeys(root jsonv.Value, keys []string) jsonv.Value {
	for _, kp := range keys {
		root = removeKeyPath(root, strings.Split(kp, "."))
	}
	return root
}

func removeKeyPath(v jsonv.Value, parts []string) jsonv.Value {
	if len(parts) == 0 {
		return v
	}
	last := parts[len(parts)-1]
	matches := func(k string, defined bool) bool {
		if strings.HasSuffix(last, "*") {
			return defined && strings.HasPrefix(k, strings.TrimSuffix(last, "*"))
		}
		return defined && k == last
	}
	if len(parts) == 1 {
		switch v.Kind() {
		case jsonv.KindArray:
			kept := []jsonv.Value{}
			for _, item := range v.Items() {
				if !matches(itemKey(item)) {
					kept = append(kept, item)
				}
			}
			return jsonv.Array(kept...)
		case jsonv.KindObject:
			out := jsonv.Object()
			for _, m := range v.Members() {
				if !matches(m.Key, true) {
					out = out.With(m.Key, m.Value)
				}
			}
			return out
		}
		return v
	}
	if v.Kind() != jsonv.KindObject {
		return v
	}
	child, ok := v.Get(parts[0])
	if !ok || (child.Kind() != jsonv.KindObject && child.Kind() != jsonv.KindArray) {
		return v
	}
	return v.With(parts[0], removeKeyPath(child, parts[1:]))
}

func itemKey(item jsonv.Value) (string, bool) {
	if item.Kind() != jsonv.KindObject {
		return "", false
	}
	for _, k := range []string{"id", "title", "model"} {
		if v, ok := item.Get(k); ok {
			if s, ok := v.AsString(); ok {
				return s, true
			}
		}
	}
	return "", false
}

// ------------------------------------------------------------ renders

func member(k string, v jsonv.Value) jsonv.Member { return jsonv.Member{Key: k, Value: v} }

func obj(members ...jsonv.Member) jsonv.Value { return jsonv.Object(members...) }

// prettyJSON is JSON.stringify(v, null, 2) for jsonv values.
func prettyJSON(v jsonv.Value) string {
	var b strings.Builder
	writePretty(&b, v, "")
	return b.String()
}

func writePretty(b *strings.Builder, v jsonv.Value, indent string) {
	switch v.Kind() {
	case jsonv.KindObject:
		members := v.Members()
		if len(members) == 0 {
			b.WriteString("{}")
			return
		}
		b.WriteString("{\n")
		for i, m := range members {
			b.WriteString(indent + "  " + jsonv.Str(m.Key).String() + ": ")
			writePretty(b, m.Value, indent+"  ")
			if i < len(members)-1 {
				b.WriteString(",")
			}
			b.WriteString("\n")
		}
		b.WriteString(indent + "}")
	case jsonv.KindArray:
		items := v.Items()
		if len(items) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteString("[\n")
		for i, item := range items {
			b.WriteString(indent + "  ")
			writePretty(b, item, indent+"  ")
			if i < len(items)-1 {
				b.WriteString(",")
			}
			b.WriteString("\n")
		}
		b.WriteString(indent + "]")
	default:
		b.WriteString(v.String())
	}
}

func jsonContent(v jsonv.Value) string { return prettyJSON(v) + "\n" }

func indentLines(s, pad string) string {
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	for i := range lines {
		lines[i] = pad + lines[i]
	}
	return strings.Join(lines, "\n")
}

// compareModelsByCapacity: bigger context first, then bigger max output.
func sortByCapacity(models []upstreams.ModelDef) []upstreams.ModelDef {
	out := append([]upstreams.ModelDef{}, models...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].ContextWindow != out[j].ContextWindow {
			return out[i].ContextWindow > out[j].ContextWindow
		}
		return out[i].MaxTokens > out[j].MaxTokens
	})
	return out
}

func renderClaudeCode(e *engine) []Write {
	ctx := e.ctx
	var valid, nonReasoning, reasoning []upstreams.ModelDef
	for _, m := range ctx.models {
		if strings.Contains(strings.ToLower(m.ID), "safety") {
			continue
		}
		valid = append(valid, m)
		if m.Reasoning {
			reasoning = append(reasoning, m)
		} else {
			nonReasoning = append(nonReasoning, m)
		}
	}
	_ = valid
	sortedReasoning := sortByCapacity(reasoning)
	sortedNonReasoning := sortByCapacity(nonReasoning)
	var defaultDef *upstreams.ModelDef
	for i := range ctx.models {
		if ctx.models[i].ID == ctx.defaultModel {
			defaultDef = &ctx.models[i]
			break
		}
	}
	// haiku maps to fast non-reasoning, opus to top reasoning, sonnet to daily
	haiku, opus, sonnet := ctx.defaultModel, ctx.defaultModel, ctx.defaultModel
	if !ctx.specific {
		if len(sortedNonReasoning) > 0 {
			haiku = sortedNonReasoning[0].ID
		}
		if len(sortedReasoning) > 0 {
			opus = sortedReasoning[0].ID
		} else if len(reasoning) > 0 {
			opus = reasoning[0].ID
		}
		if defaultDef != nil && defaultDef.Reasoning {
			sonnet = defaultDef.ID
		} else if len(sortedReasoning) > 1 {
			sonnet = sortedReasoning[1].ID
		} else if len(sortedReasoning) > 0 {
			sonnet = sortedReasoning[0].ID
		}
	}
	env := obj(
		member("ANTHROPIC_BASE_URL", jsonv.Str(strings.TrimSuffix(ctx.baseURL, "/v1"))),
		member("ANTHROPIC_AUTH_TOKEN", jsonv.Str("bansos")),
		member("ANTHROPIC_DEFAULT_HAIKU_MODEL", jsonv.Str(haiku)),
		member("ANTHROPIC_DEFAULT_SONNET_MODEL", jsonv.Str(sonnet)),
		member("ANTHROPIC_DEFAULT_OPUS_MODEL", jsonv.Str(opus)),
		member("CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS", jsonv.Str("1")),
	)
	return []Write{mergeWrite("~/.claude/settings.json", jsonContent(obj(member("env", env))))}
}

func renderAider(e *engine) []Write {
	lines := []string{
		"# " + startMarker,
		"openai_api_base: " + e.ctx.baseURL,
		"openai_api_key: bansos",
		"model: " + e.ctx.defaultModel,
		"# " + endMarker,
	}
	return []Write{blockWrite("~/.aider.conf.yml", strings.Join(lines, "\n")+"\n")}
}

func renderOpencode(e *engine) []Write {
	ctx := e.ctx
	entries := jsonv.Object()
	if ctx.specific {
		entries = entries.With(ctx.defaultModel, jsonv.Object())
	} else {
		list := ctx.models
		if len(list) == 0 {
			list = []upstreams.ModelDef{{ID: ctx.defaultModel}}
		}
		for _, m := range list {
			entries = entries.With(m.ID, jsonv.Object())
		}
	}
	provider := obj(member("bansos", obj(
		member("npm", jsonv.Str("@ai-sdk/openai-compatible")),
		member("options", obj(
			member("baseURL", jsonv.Str(ctx.baseURL)),
			member("apiKey", jsonv.Str("bansos")),
			member("headers", obj(member("x-bansos-client", jsonv.Str("opencode")))),
		)),
		member("models", entries),
	)))
	return []Write{mergeWrite("~/.config/opencode/opencode.json",
		jsonContent(obj(member("provider", provider))), "provider.bansos.models")}
}

func renderCodex(e *engine) []Write {
	ctx := e.ctx
	toml := []string{
		fmt.Sprintf("model = %q", ctx.defaultModel),
		`model_provider = "bansos"`,
		"",
		"[model_providers.bansos]",
		`name = "Bansos Router"`,
		fmt.Sprintf("base_url = %q", ctx.baseURL),
		`experimental_bearer_token = "bansos"`,
		`wire_api = "responses"`,
		`http_headers = { "x-bansos-client" = "codex" }`,
	}
	return []Write{{
		Path: "~/.codex/config.toml", Content: strings.Join(toml, "\n") + "\n",
		Mode: "toml-block", markers: stdMarkers(), hasMarkers: true,
		tomlTable: "model_providers.bansos",
	}}
}

func renderHermes(e *engine) []Write {
	ctx := e.ctx
	var aliases []upstreams.ModelDef
	if !ctx.specific {
		for _, m := range ctx.models {
			if m.ID != ctx.defaultModel {
				aliases = append(aliases, m)
			}
		}
	}
	yaml := []string{
		"# " + startMarker,
		"model:",
		"  provider: custom",
		fmt.Sprintf("  default: %q", ctx.defaultModel),
		fmt.Sprintf("  base_url: %q", ctx.baseURL),
		"  api_key: bansos",
	}
	if len(aliases) > 0 {
		yaml = append(yaml, "model_aliases:")
		for _, m := range aliases {
			yaml = append(yaml,
				"  "+m.ID+":",
				"    model: "+m.ID,
				"    provider: custom",
				fmt.Sprintf("    base_url: %q", ctx.baseURL),
				"    api_key: bansos",
			)
		}
	}
	yaml = append(yaml, "# "+endMarker)
	return []Write{blockWrite("~/.hermes/config.yaml", strings.Join(yaml, "\n")+"\n")}
}

func renderGoose(e *engine) []Write {
	ctx := e.ctx
	var models []jsonv.Value
	if ctx.specific {
		models = []jsonv.Value{obj(
			member("name", jsonv.Str(ctx.defaultModel)),
			member("context_limit", jsonv.Int(256000)),
		)}
	} else {
		list := ctx.models
		if len(list) == 0 {
			list = []upstreams.ModelDef{{ID: ctx.defaultModel, ContextWindow: 256000}}
		}
		for _, m := range list {
			limit := m.ContextWindow
			if limit == 0 {
				limit = 256000
			}
			models = append(models, obj(
				member("name", jsonv.Str(m.ID)),
				member("context_limit", jsonv.Int(int64(limit))),
			))
		}
	}
	provider := obj(
		member("name", jsonv.Str("bansos")),
		member("engine", jsonv.Str("openai")),
		member("display_name", jsonv.Str("Bansos Router")),
		member("description", jsonv.Str("Free keyless models via bansos-router")),
		member("api_key_env", jsonv.Str("BANSOS_API_KEY")),
		member("base_url", jsonv.Str(ctx.baseURL)),
		member("headers", obj(member("x-bansos-client", jsonv.Str("goose")))),
		member("models", jsonv.Array(models...)),
	)
	return []Write{mergeWrite("~/.config/goose/custom_providers/bansos.json", jsonContent(provider), "models")}
}

func renderOpenclaw(e *engine) []Write {
	ctx := e.ctx
	var models []jsonv.Value
	if ctx.specific {
		models = []jsonv.Value{obj(member("id", jsonv.Str(ctx.defaultModel)))}
	} else {
		list := ctx.models
		if len(list) == 0 {
			list = []upstreams.ModelDef{{ID: ctx.defaultModel}}
		}
		for _, m := range list {
			models = append(models, obj(member("id", jsonv.Str(m.ID))))
		}
	}
	config := obj(member("models", obj(member("providers", obj(member("bansos", obj(
		member("baseUrl", jsonv.Str(ctx.baseURL)),
		member("apiKey", jsonv.Str("bansos")),
		member("api", jsonv.Str("openai-completions")),
		member("models", jsonv.Array(models...)),
	)))))))
	return []Write{mergeWrite("~/.openclaw/config.json", jsonContent(config), "models.providers.bansos.models")}
}

func renderJcode(e *engine) []Write {
	ctx := e.ctx
	path := jcodeConfigPath(e.opts.JcodeHome)
	// each table needs its own marker pair: the writer strips the whole block
	// between markers first, so shared markers would delete the other table
	defaultMarkers := [2]string{"# bansos-router:provider-start", "# bansos-router:provider-end"}
	// jcode only reads its startup selection from [provider], and only builds picker
	// routes for a non-active profile from this static list
	var ids []string
	if ctx.specific || len(ctx.models) == 0 {
		ids = []string{ctx.defaultModel}
	} else {
		for _, m := range ctx.models {
			ids = append(ids, m.ID)
		}
	}
	items := make([]string, len(ids))
	for i, id := range ids {
		items[i] = fmt.Sprintf("{ id = %q }", id)
	}
	profile := strings.Join([]string{
		"[providers.bansos]",
		`type = "openai-compatible"`,
		fmt.Sprintf("base_url = %q", ctx.baseURL),
		// the router accepts any key; naming one only sends jcode looking for a file
		`auth = "none"`,
		"requires_api_key = false",
		"model_catalog = true",
		fmt.Sprintf("default_model = %q", ctx.defaultModel),
		"models = [" + strings.Join(items, ", ") + "]",
	}, "\n")
	return []Write{
		{
			Path: path,
			Content: strings.Join([]string{
				"[provider]",
				`default_provider = "bansos"`,
				fmt.Sprintf("default_model = %q", ctx.defaultModel),
			}, "\n"),
			Mode: "toml-block", markers: defaultMarkers, hasMarkers: true,
			tomlTable: "provider", fillOnly: true,
		},
		{
			Path: path, Content: profile, Mode: "toml-block",
			markers: stdMarkers(), hasMarkers: true, tomlTable: "providers.bansos",
		},
	}
}

func render9Router(e *engine) []Write {
	db := obj(
		member("providerNodes", jsonv.Array(obj(
			member("id", jsonv.Str("openai-compatible-chat-bansos")),
			member("name", jsonv.Str("Bansos Router")),
			member("type", jsonv.Str("openai-compatible")),
			member("prefix", jsonv.Str("bansos")),
			member("apiType", jsonv.Str("chat")),
			member("baseUrl", jsonv.Str(e.ctx.baseURL)),
		))),
		member("providerConnections", jsonv.Array(obj(
			member("id", jsonv.Str("bansos-default")),
			member("provider", jsonv.Str("openai-compatible-chat-bansos")),
			member("authType", jsonv.Str("api_key")),
			member("name", jsonv.Str("Bansos Router")),
			member("priority", jsonv.Int(1)),
			member("isActive", jsonv.Bool(true)),
			member("apiKey", jsonv.Str("bansos")),
		))),
	)
	return []Write{mergeWrite("~/.9router/db.json", jsonContent(db))}
}

func renderContinue(e *engine) []Write {
	ctx := e.ctx
	type entry struct{ id, name string }
	var list []entry
	if ctx.specific || len(ctx.models) == 0 {
		list = []entry{{ctx.defaultModel, ctx.defaultModel}}
	} else {
		for _, m := range ctx.models {
			name := m.Name
			if name == "" {
				name = m.ID
			}
			list = append(list, entry{m.ID, name})
		}
	}
	blocks := make([]string, len(list))
	for i, m := range list {
		blocks[i] = strings.Join([]string{
			"- name: Bansos - " + m.name,
			"  provider: openai",
			"  model: " + m.id,
			"  apiBase: " + ctx.baseURL,
			"  apiKey: bansos",
			"  roles: [chat, edit, apply]",
		}, "\n")
	}
	return []Write{yamlWrite("~/.continue/config.yaml", strings.Join(blocks, "\n"), "models")}
}

func renderCline(e *engine) []Write {
	ctx := e.ctx
	contextWindow, maxTokens := 262144, 65536
	for _, m := range ctx.models {
		if m.ID == ctx.defaultModel {
			if m.ContextWindow != 0 {
				contextWindow = m.ContextWindow
			}
			if m.MaxTokens != 0 {
				maxTokens = m.MaxTokens
			}
			break
		}
	}
	cfg := obj(
		member("version", jsonv.Int(1)),
		member("lastUsedProvider", jsonv.Str("openai-compatible")),
		member("providers", obj(member("openai-compatible", obj(
			member("provider", jsonv.Str("openai-compatible")),
			member("apiKey", jsonv.Str("bansos")),
			member("model", jsonv.Str(ctx.defaultModel)),
			member("baseUrl", jsonv.Str(ctx.baseURL)),
			member("contextWindow", jsonv.Int(int64(contextWindow))),
			member("maxTokens", jsonv.Int(int64(maxTokens))),
			member("headers", obj(member("x-bansos-client", jsonv.Str("cline")))),
		)))),
	)
	return []Write{mergeWrite("~/.cline/data/settings/providers.json", jsonContent(cfg), "providers.openai-compatible")}
}

func renderOmp(e *engine) []Write {
	// column 0; applyYamlBlockWrite nests it under providers: at the right indent
	child := []string{
		"bansos:",
		"  name: bansos-router",
		fmt.Sprintf("  baseUrl: %q", e.ctx.baseURL),
		"  apiKey: bansos",
		"  api: openai-completions",
		"  discovery:",
		"    type: openai-models-list",
		"    timeoutMs: 15000",
	}
	return []Write{yamlWrite("~/.omp/agent/models.yml", strings.Join(child, "\n")+"\n", "providers")}
}

// dsh ships one profile directory per entry point: web UI and terminal runs
var dshProfiles = []string{"web", "headless"}

func dshProviderBlock(ctx setupContext, indent int) []string {
	pad := func(n int) string { return strings.Repeat(" ", indent+n) }
	models := ctx.models
	if len(models) == 0 {
		models = []upstreams.ModelDef{{ID: ctx.defaultModel}}
	}
	out := []string{
		pad(0) + "bansos:",
		pad(2) + "displayName: Bansos Router",
		pad(2) + "api: openai-completions",
		pad(2) + "baseURL: " + ctx.baseURL,
		pad(2) + "apiKeyEnv: BANSOS_API_KEY",
		pad(2) + "# dsh reads the key from the env or .credentials.yaml; the router checks none",
		pad(2) + "headers:",
		pad(4) + "x-bansos-client: dsh",
		pad(2) + "models:",
	}
	for _, m := range models {
		out = append(out, pad(4)+"- id: "+m.ID)
		if m.ContextWindow != 0 {
			out = append(out, fmt.Sprintf("%scontextWindow: %d", pad(6), m.ContextWindow))
		}
		if m.MaxTokens != 0 {
			out = append(out, fmt.Sprintf("%smaxTokens: %d", pad(6), m.MaxTokens))
		}
		if len(m.Input) > 0 {
			out = append(out, pad(6)+"input: ["+strings.Join(m.Input, ", ")+"]")
		}
	}
	return out
}

func renderDsh(e *engine) []Write {
	lines := []string{
		"# " + startMarker,
		"- id: llm-pi-ai",
		"  config:",
		"    providers:",
	}
	lines = append(lines, dshProviderBlock(e.ctx, 6)...)
	lines = append(lines, "# "+endMarker)
	content := strings.Join(lines, "\n") + "\n"
	var writes []Write
	for _, p := range dshProfiles {
		writes = append(writes, blockWrite("~/.dsh/profiles/"+p+"/cordis.patch.yml", content))
	}
	// dsh fails a route whose key var is unset even though the router checks no key
	writes = append(writes, blockWrite("~/.dsh/.env", "BANSOS_API_KEY=bansos\n"))
	return writes
}
