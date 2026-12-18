package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/jamesandrs/bansos-router-go/internal/activity"
	"github.com/jamesandrs/bansos-router-go/internal/catalog"
	"github.com/jamesandrs/bansos-router-go/internal/config"
	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
	"github.com/jamesandrs/bansos-router-go/internal/plugins"
	"github.com/jamesandrs/bansos-router-go/internal/routing"
	"github.com/jamesandrs/bansos-router-go/internal/security"
	"github.com/jamesandrs/bansos-router-go/internal/state"
)

// ---- /bansos/config settings view + save (TS admin.ts) ----

func securityView(sec security.Config) map[string]any {
	return map[string]any{
		"mode": sec.Mode, "dlp": sec.DLP,
		"allowedUpstreams":           orEmpty(sec.AllowedUpstreams),
		"allowCrossProviderFailover": sec.AllowCrossProviderFailover,
	}
}

func settingsView(cfg config.Config) map[string]any {
	maxBody := cfg.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = config.DefaultBodyBytes
	}
	combos := cfg.Combos
	if combos == nil {
		combos = []routing.Combo{}
	}
	return map[string]any{
		"security": securityView(cfg.Security), "refreshIntervalMs": cfg.RefreshIntervalMs,
		"port": cfg.Port, "bind": cfg.Bind, "maxBodyBytes": maxBody,
		"retry": cfg.Retry, "combos": combos, "plugins": cfg.Plugins,
	}
}

func (s *Server) configView() map[string]any {
	saved, invalid := config.Load(s.configFile)
	running := s.Config()
	_, statErr := os.Stat(s.configFile)
	warnings, _ := state.LoadConfigWarnings(jsonv.Str(s.configFile))
	if warnings == nil {
		warnings = []string{}
	}
	restartRequired := []string{}
	sameJSON := func(a, b any) bool {
		da, _ := json.Marshal(a)
		db, _ := json.Marshal(b)
		return string(da) == string(db)
	}
	if !sameJSON(securityView(saved.Security), securityView(running.Security)) {
		restartRequired = append(restartRequired, "security")
	}
	if saved.RefreshIntervalMs != running.RefreshIntervalMs {
		restartRequired = append(restartRequired, "refreshIntervalMs")
	}
	if saved.Port != running.Port {
		restartRequired = append(restartRequired, "port")
	}
	if saved.Bind != running.Bind {
		restartRequired = append(restartRequired, "bind")
	}
	savedBody, runBody := saved.MaxBodyBytes, running.MaxBodyBytes
	if savedBody <= 0 {
		savedBody = config.DefaultBodyBytes
	}
	if runBody <= 0 {
		runBody = config.DefaultBodyBytes
	}
	if savedBody != runBody {
		restartRequired = append(restartRequired, "maxBodyBytes")
	}
	return map[string]any{
		"path": s.configFile, "exists": statErr == nil, "invalid": invalid,
		"warnings": warnings, "saved": settingsView(saved), "running": settingsView(running),
		"upstreams": orEmpty(s.Catalog().UpstreamIDs()),
		"flags": map[string]any{"port": false, "bind": false,
			"unsafeAllowNonLoopback": s.unsafe},
		"restartRequired": restartRequired, "canRestart": false,
	}
}

func isRecord(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	return m, ok
}

func intField(v any) (int, bool) {
	n, ok := v.(float64)
	if !ok || n != float64(int(n)) {
		return 0, false
	}
	return int(n), true
}

// validatePatch mirrors TS validatePatch; returns the patch to merge.
func (s *Server) validatePatch(body any) (map[string]any, string) {
	rec, ok := isRecord(body)
	if !ok {
		return nil, "body must be a JSON object"
	}
	patch := map[string]any{}
	if v, present := rec["security"]; present {
		sec, ok := isRecord(v)
		if !ok {
			return nil, "security must be an object"
		}
		out := map[string]any{}
		if mode, present := sec["mode"]; present {
			if mode != "normal" && mode != "strict" {
				return nil, `security.mode must be "normal" or "strict"`
			}
			out["mode"] = mode
		}
		if dlp, present := sec["dlp"]; present {
			if dlp != "redact" && dlp != "block" {
				return nil, `security.dlp must be "redact" or "block"`
			}
			out["dlp"] = dlp
		}
		if au, present := sec["allowedUpstreams"]; present {
			list, ok := au.([]any)
			if !ok {
				return nil, "security.allowedUpstreams must be a list of upstream ids"
			}
			ids := s.Catalog().UpstreamIDs()
			seen := map[string]bool{}
			clean := []string{}
			for _, item := range list {
				id, ok := item.(string)
				if !ok {
					return nil, "security.allowedUpstreams must be a list of upstream ids"
				}
				known := false
				for _, k := range ids {
					if k == id {
						known = true
					}
				}
				if !known {
					return nil, "unknown upstream: " + id
				}
				if !seen[id] {
					seen[id] = true
					clean = append(clean, id)
				}
			}
			out["allowedUpstreams"] = clean
		}
		if f, present := sec["allowCrossProviderFailover"]; present {
			if _, ok := f.(bool); !ok {
				return nil, "security.allowCrossProviderFailover must be true or false"
			}
			out["allowCrossProviderFailover"] = f
		}
		patch["security"] = out
	}
	if v, present := rec["refreshIntervalMs"]; present {
		n, ok := intField(v)
		if !ok || (n != 0 && (n < 60_000 || n > 24*60*60_000)) {
			return nil, "refreshIntervalMs must be 0 (off) or between 1 minute and 24 hours"
		}
		patch["refreshIntervalMs"] = n
	}
	if v, present := rec["port"]; present {
		n, ok := intField(v)
		if !ok || n < 1 || n > 65535 {
			return nil, "port must be a number from 1 to 65535"
		}
		patch["port"] = n
	}
	if v, present := rec["bind"]; present {
		str, _ := v.(string)
		str = strings.TrimSpace(str)
		if str != "localhost" && net.ParseIP(str) == nil {
			return nil, "bind must be an IP address such as 127.0.0.1, or localhost"
		}
		patch["bind"] = str
	}
	if v, present := rec["retry"]; present {
		retry, ok := isRecord(v)
		if !ok {
			return nil, "retry must be an object"
		}
		maxRetries, ok1 := intField(retry["maxRetries"])
		if !ok1 || maxRetries < 0 || maxRetries > routing.MaxRetriesLimit {
			return nil, fmt.Sprintf("retry.maxRetries must be a whole number from 0 to %d", routing.MaxRetriesLimit)
		}
		maxTimeout, ok2 := intField(retry["maxTimeoutSeconds"])
		if !ok2 || maxTimeout < 0 || maxTimeout > routing.MaxTimeoutSecondsLimit {
			return nil, fmt.Sprintf("retry.maxTimeoutSeconds must be a whole number from 0 to %d", routing.MaxTimeoutSecondsLimit)
		}
		patch["retry"] = map[string]any{"maxRetries": maxRetries, "maxTimeoutSeconds": maxTimeout}
	}
	if v, present := rec["combos"]; present {
		list, ok := v.([]any)
		if !ok {
			return nil, "combos must be a list"
		}
		for _, entry := range list {
			e, ok := isRecord(entry)
			name, _ := e["name"].(string)
			if !ok || !routing.ComboNameRE.MatchString(strings.TrimSpace(name)) {
				return nil, "each combo needs a name of letters, numbers, dot, dash or underscore"
			}
			models, ok := e["models"].([]any)
			if !ok || len(models) == 0 {
				return nil, fmt.Sprintf("combo %q needs at least one model id", name)
			}
			for _, m := range models {
				if str, ok := m.(string); !ok || strings.TrimSpace(str) == "" {
					return nil, fmt.Sprintf("combo %q needs at least one model id", name)
				}
			}
		}
		raw, _ := json.Marshal(list)
		combos := routing.NormalizeCombos(raw)
		if len(combos) != len(list) {
			return nil, "combo names must be unique"
		}
		patch["combos"] = combos
	}
	if v, present := rec["plugins"]; present {
		pl, ok := isRecord(v)
		if !ok {
			return nil, "plugins must be an object"
		}
		for _, key := range []string{"rtk", "caveman", "ponytail", "adhd", "serena", "antislop"} {
			pv, present := pl[key]
			if !present {
				continue
			}
			p, ok := isRecord(pv)
			if !ok {
				return nil, fmt.Sprintf("plugins.%s.enabled must be true or false", key)
			}
			if _, ok := p["enabled"].(bool); !ok {
				return nil, fmt.Sprintf("plugins.%s.enabled must be true or false", key)
			}
			if level, present := p["level"]; present {
				if level != "lite" && level != "full" && level != "ultra" {
					return nil, fmt.Sprintf("plugins.%s.level must be lite, full or ultra", key)
				}
			}
		}
		raw, _ := json.Marshal(pl)
		patch["plugins"] = plugins.Normalize(raw)
	}
	if v, present := rec["maxBodyBytes"]; present {
		n, ok := intField(v)
		if !ok || int64(n) < config.MinBodyBytes || int64(n) > config.MaxBodyBytes {
			return nil, fmt.Sprintf("maxBodyBytes must be a whole number from %d to %d",
				config.MinBodyBytes, config.MaxBodyBytes)
		}
		patch["maxBodyBytes"] = n
	}
	return patch, ""
}

// saveConfig persists the patch (unknown fields preserved) and
// live-applies security + retry/combos/plugins.
func (s *Server) saveConfig(body any) (int, map[string]any) {
	rawData, readErr := os.ReadFile(s.configFile)
	current := map[string]json.RawMessage{}
	if readErr == nil {
		if json.Unmarshal(rawData, &current) != nil || current == nil {
			return 409, errBody(fmt.Sprintf(
				"%s is not valid JSON; fix or delete it by hand before saving from the UI", s.configFile))
		}
	}
	patch, verr := s.validatePatch(body)
	if verr != "" {
		return 400, errBody(verr)
	}
	merged := map[string]any{}
	for k, v := range current {
		var val any
		_ = json.Unmarshal(v, &val)
		merged[k] = val
	}
	for k, v := range patch {
		if k == "security" {
			sec := map[string]any{}
			if existing, ok := isRecord(merged["security"]); ok {
				for ek, ev := range existing {
					sec[ek] = ev
				}
			}
			for pk, pv := range v.(map[string]any) {
				sec[pk] = pv
			}
			merged["security"] = sec
		} else {
			merged[k] = v
		}
	}
	secRaw, _ := json.Marshal(merged["security"])
	nextSecurity := security.NormalizeConfig(secRaw)
	nextBind := s.Config().Bind
	if b, ok := merged["bind"].(string); ok {
		nextBind = b
	}
	if err := security.AssertBindAllowed(nextBind, nextSecurity, s.unsafe); err != nil {
		return 400, errBody(err.Error())
	}
	if err := security.AssertBindAllowed(s.Config().Bind, nextSecurity, s.unsafe); err != nil {
		return 400, errBody(err.Error())
	}
	if err := config.WriteJSONAtomic(s.configFile, merged); err != nil {
		return 500, errBody(err.Error())
	}

	// live-apply: security, retry, combos, plugins (port/bind/refresh/
	// maxBodyBytes persist for the next restart, as in TS)
	s.mu.Lock()
	before, _ := json.Marshal(s.cfg.Security)
	s.cfg.Security = nextSecurity
	retryRaw, _ := json.Marshal(merged["retry"])
	s.cfg.Retry = routing.NormalizeRetry(retryRaw)
	combosRaw, _ := json.Marshal(merged["combos"])
	s.cfg.Combos = routing.NormalizeCombos(combosRaw)
	pluginsRaw, _ := json.Marshal(merged["plugins"])
	s.cfg.Plugins = plugins.Normalize(pluginsRaw)
	if saved, _ := config.Load(s.configFile); saved.Raw != nil {
		s.cfg.Raw = saved.Raw
	}
	after, _ := json.Marshal(nextSecurity)
	securityChanged := string(before) != string(after)
	if securityChanged {
		// rebuild the catalog so servableModels/refresh honour the new
		// allowlist; upstreams themselves don't change via settings
		old := s.cat
		s.cat = catalog.New(s.ups, s.log, nextSecurity)
		s.cat.Seed(old.Models())
	}
	cat := s.cat
	s.mu.Unlock()
	if securityChanged {
		go cat.Refresh(context.Background())
	}
	return 200, s.configView()
}

// ---- admin dispatch ----

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request, method, path string) {
	if !isLoopbackHost(peerIP(r)) {
		s.sendJSON(w, r, 403, errBody("settings can only be changed from the machine running bansos"), nil)
		return
	}
	readJSON := func() (any, bool) {
		data, err := s.readBody(r, 1024*1024)
		if err != nil {
			return nil, false
		}
		if len(data) == 0 {
			return map[string]any{}, true
		}
		var v any
		if json.Unmarshal(data, &v) != nil {
			return nil, false
		}
		return v, true
	}
	badJSON := func() { s.sendJSON(w, r, 400, errBody("invalid json body"), nil) }

	switch {
	case path == "/bansos/config" && method == "GET":
		s.sendJSON(w, r, 200, s.configView(), nil)
	case path == "/bansos/config" && (method == "POST" || method == "PUT"):
		body, ok := readJSON()
		if !ok {
			badJSON()
			return
		}
		status, out := s.saveConfig(body)
		s.sendJSON(w, r, status, out, nil)
	case path == "/bansos/restart" && method == "POST":
		s.sendJSON(w, r, 501, errBody("this daemon cannot restart itself"), nil)
	case path == "/bansos/logs" && method == "GET":
		max := 200
		if n, err := strconv.Atoi(r.URL.Query().Get("lines")); err == nil && n > 0 {
			max = min(n, 2000)
		}
		file := config.LogFile()
		s.sendJSON(w, r, 200, map[string]any{"path": file, "lines": tailLines(file, max)}, nil)
	case path == "/bansos/doctor" && method == "GET":
		warnings, _ := state.LoadConfigWarnings(jsonv.Str(s.configFile))
		if warnings == nil {
			warnings = []string{}
		}
		s.sendJSON(w, r, 200, map[string]any{
			"version": s.version, "update": nil, "configWarnings": warnings,
			"security": securityView(s.Config().Security), "harnesses": []any{}}, nil)
	case path == "/bansos/activity/clear" && method == "POST":
		_ = s.act.Clear()
		s.sendJSON(w, r, 200, map[string]any{"ok": true, "cleared": true}, nil)
	case path == "/bansos/backup" && method == "GET":
		s.sendJSON(w, r, 200, s.createBackup(r), nil)
	case path == "/bansos/restore" && method == "POST":
		body, ok := readJSON()
		if !ok {
			badJSON()
			return
		}
		status, out := s.restoreBackup(body)
		s.sendJSON(w, r, status, out, nil)
	case path == "/bansos/autostart" || path == "/bansos/adapters/apply":
		// autostart + harness setup writers live in cli/adapters units
		s.sendJSON(w, r, 501, errBody("not implemented in this build"), nil)
	default:
		s.sendJSON(w, r, 405, errBody("method not allowed"), nil)
	}
}

func tailLines(file string, max int) []string {
	f, err := os.Open(file)
	if err != nil {
		return []string{}
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return []string{}
	}
	const tailBytes = 512 * 1024
	start := info.Size() - tailBytes
	if start < 0 {
		start = 0
	}
	buf := make([]byte, info.Size()-start)
	if _, err := f.ReadAt(buf, start); err != nil && err != io.EOF {
		return []string{}
	}
	lines := strings.Split(string(buf), "\n")
	if start > 0 && len(lines) > 0 {
		lines = lines[1:]
	}
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) > max {
		lines = lines[len(lines)-max:]
	}
	if lines == nil {
		lines = []string{}
	}
	return lines
}

// ---- backup / restore ----

func (s *Server) createBackup(r *http.Request) map[string]any {
	include := []string{"config", "activity", "relay"}
	if inc := r.URL.Query().Get("include"); inc != "" {
		include = strings.Split(inc, ",")
		for i := range include {
			include[i] = strings.ToLower(strings.TrimSpace(include[i]))
		}
	}
	inc := map[string]bool{}
	for _, i := range include {
		inc[i] = true
	}
	data := map[string]any{}
	if inc["config"] {
		saved, _ := config.Load(s.configFile)
		data["config"] = saved
	}
	if inc["activity"] {
		data["activity"] = map[string]any{
			"updatedAt": time.Now().UnixMilli(), "events": s.act.GetAllEvents()}
	}
	if inc["relay"] {
		data["relay"] = loadRelayState()
	}
	return map[string]any{
		"version": 1, "generator": "bansos-router",
		"timestamp": time.Now().UTC().Format(time.RFC3339),
		"daemon":    map[string]any{"version": s.version, "platform": runtime.GOOS},
		"data":      data,
	}
}

func (s *Server) restoreBackup(body any) (int, map[string]any) {
	rec, ok := isRecord(body)
	if !ok {
		return 400, errBody("body must be a JSON object")
	}
	rawData := rec
	if d, ok := isRecord(rec["data"]); ok {
		rawData = d
	}
	options, _ := isRecord(rec["options"])
	want := func(key string) bool { return options[key] != false }
	configRestored, relayRestored := false, false
	activityCount := 0
	restartRequired := []string{}
	if want("restoreConfig") && rawData["config"] != nil {
		cfgRec, ok := isRecord(rawData["config"])
		if !ok {
			return 400, errBody("data.config must be an object")
		}
		status, out := s.saveConfig(cfgRec)
		if status != 200 {
			return status, out
		}
		configRestored = true
		if rr, ok := out["restartRequired"].([]string); ok {
			restartRequired = rr
		}
	}
	if want("restoreActivity") && (rawData["activity"] != nil || rawData["events"] != nil) {
		var eventsRaw any
		if a, ok := isRecord(rawData["activity"]); ok {
			eventsRaw = a["events"]
		} else {
			eventsRaw = rawData["events"]
		}
		data, _ := json.Marshal(eventsRaw)
		var events []activity.Event
		_ = json.Unmarshal(data, &events)
		activityCount = s.act.ImportEvents(events, options["replaceActivity"] == true)
	}
	if want("restoreRelay") {
		if relayRec, ok := isRecord(rawData["relay"]); ok {
			enabled, _ := relayRec["enabled"].(bool)
			relayURL, _ := relayRec["url"].(string)
			relays := []relayEntry{}
			if list, ok := relayRec["relays"].([]any); ok {
				data, _ := json.Marshal(list)
				_ = json.Unmarshal(data, &relays)
			}
			saveRelayState(relayState{Enabled: enabled, URL: relayURL, Relays: relays})
			relayRestored = true
		}
	}
	return 200, map[string]any{"ok": true,
		"restored": map[string]any{"config": configRestored,
			"activityCount": activityCount, "relay": relayRestored},
		"restartRequired": restartRequired}
}

// ---- relay state / probe ----
// NOTE: relay egress forwarding is not wired into forward() yet; state
// and probe behave as TS, requests still go direct.

type relayEntry struct {
	URL     string `json:"url"`
	Label   string `json:"label,omitempty"`
	AddedAt string `json:"addedAt,omitempty"`
}

type relayState struct {
	Enabled bool         `json:"enabled"`
	URL     string       `json:"url"`
	Relays  []relayEntry `json:"relays"`
}

func loadRelayState() relayState {
	st := relayState{Relays: []relayEntry{}}
	data, err := os.ReadFile(config.RelayStateFile())
	if err == nil {
		_ = json.Unmarshal(data, &st)
	}
	if st.Relays == nil {
		st.Relays = []relayEntry{}
	}
	return st
}

func saveRelayState(st relayState) {
	if st.Relays == nil {
		st.Relays = []relayEntry{}
	}
	_ = config.WriteJSONAtomic(config.RelayStateFile(), st)
}

func (s *Server) visibleRelay() relayState {
	st := loadRelayState()
	if !s.Config().Security.RelayAllowed() {
		st.Enabled = false
	}
	return st
}

func (s *Server) relayView() map[string]any {
	st := s.visibleRelay()
	cfg := s.Config()
	return map[string]any{
		"enabled": st.Enabled, "url": st.URL, "relays": st.Relays,
		"securityMode": cfg.Security.Mode, "locked": !cfg.Security.RelayAllowed(),
	}
}

func isValidRelayURL(v any) bool {
	str, ok := v.(string)
	if !ok {
		return false
	}
	str = strings.TrimSpace(str)
	if str == "" || len(str) > 2048 {
		return false
	}
	u, err := url.Parse(str)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return u.User == nil && u.Hostname() != ""
}

func (s *Server) handleRelay(w http.ResponseWriter, r *http.Request, method, path string) {
	cfg := s.Config()
	if path == "/bansos/relay" && method == "GET" {
		s.sendJSON(w, r, 200, s.relayView(), nil)
		return
	}
	if method != "POST" {
		s.sendJSON(w, r, 405, errBody("method not allowed"), nil)
		return
	}
	if !cfg.Security.RelayAllowed() {
		what := "relay mutation"
		if path == "/bansos/relay/probe" {
			what = "relay"
		}
		s.sendJSON(w, r, 403, map[string]any{"error": map[string]any{
			"message": what + " is disabled by strict security mode",
			"type":    "security_policy_error"}}, nil)
		return
	}
	data, err := s.readBody(r, s.bodyCap())
	if err != nil {
		s.sendJSON(w, r, 413, errBody("request body too large"), nil)
		return
	}
	body := map[string]any{}
	if len(data) > 0 && json.Unmarshal(data, &body) != nil {
		s.sendJSON(w, r, 400, errBody("invalid json body"), nil)
		return
	}
	if path == "/bansos/relay/probe" {
		s.relayProbe(w, r, body)
		return
	}
	updated, msg := applyRelayMutation(loadRelayState(), body)
	if msg != "" {
		s.sendJSON(w, r, 400, errBody(msg), nil)
		return
	}
	saveRelayState(updated)
	s.sendJSON(w, r, 200, updated, nil)
}

func applyRelayMutation(initial relayState, body map[string]any) (relayState, string) {
	current := initial
	current.Relays = append([]relayEntry{}, initial.Relays...)
	if list, present := body["relays"]; present {
		entries, ok := list.([]any)
		if !ok {
			return current, "relays must be an array of objects"
		}
		relays := []relayEntry{}
		for _, entry := range entries {
			rec, ok := isRecord(entry)
			if !ok {
				return current, "relays must be an array of objects"
			}
			if !isValidRelayURL(rec["url"]) {
				return current, "invalid relay url in relays list"
			}
			e := relayEntry{URL: strings.TrimSpace(rec["url"].(string))}
			if label, ok := rec["label"].(string); ok && strings.TrimSpace(label) != "" {
				e.Label = strings.TrimSpace(label)
				if len(e.Label) > 100 {
					e.Label = e.Label[:100]
				}
			}
			if added, ok := rec["addedAt"].(string); ok {
				e.AddedAt = added
			}
			relays = append(relays, e)
		}
		current.Relays = relays
	}
	if enabled, ok := body["enabled"].(bool); ok {
		current.Enabled = enabled
	}
	label := ""
	if l, ok := body["label"].(string); ok {
		label = strings.TrimSpace(l)
		if len(label) > 100 {
			label = label[:100]
		}
	}
	rawURL, _ := body["url"].(string)
	hasURL := strings.TrimSpace(rawURL) != ""
	if hasURL && !isValidRelayURL(rawURL) {
		return current, "invalid relay url"
	}
	if hasURL {
		clean := strings.TrimSpace(rawURL)
		switch body["action"] {
		case nil:
			current.URL = clean
			found := false
			for _, e := range current.Relays {
				if e.URL == clean {
					found = true
				}
			}
			if !found {
				current.Relays = append(current.Relays, relayEntry{
					URL: clean, Label: label, AddedAt: time.Now().UTC().Format(time.RFC3339)})
			}
		case "add":
			found := false
			for _, e := range current.Relays {
				if e.URL == clean {
					found = true
				}
			}
			if !found {
				current.Relays = append(current.Relays, relayEntry{
					URL: clean, Label: label, AddedAt: time.Now().UTC().Format(time.RFC3339)})
			}
		case "remove":
			kept := []relayEntry{}
			for _, e := range current.Relays {
				if e.URL != clean {
					kept = append(kept, e)
				}
			}
			current.Relays = kept
			if current.URL == clean {
				current.URL = ""
			}
		}
	}
	return current, ""
}

func (s *Server) relayProbe(w http.ResponseWriter, r *http.Request, body map[string]any) {
	target, _ := body["url"].(string)
	if target == "" {
		target = loadRelayState().URL
	}
	if target == "" {
		s.sendJSON(w, r, 400, errBody("no url specified or active"), nil)
		return
	}
	// SSRF guard: only the active/saved relay or a public address
	u, err := url.Parse(strings.TrimSpace(target))
	reason := ""
	switch {
	case err != nil:
		reason = "invalid url"
	case u.Scheme != "http" && u.Scheme != "https":
		reason = "only http(s) targets can be probed"
	case u.User != nil:
		reason = "url must not contain credentials"
	default:
		st := loadRelayState()
		known := st.URL == strings.TrimSpace(target)
		for _, e := range st.Relays {
			if e.URL == strings.TrimSpace(target) {
				known = true
			}
		}
		if !known {
			if sensitive, _ := security.IsSensitiveNetworkHost(u.Hostname()); sensitive {
				reason = "target resolves to a loopback/private network address"
			}
		}
	}
	if reason != "" {
		s.sendJSON(w, r, 403, map[string]any{"error": map[string]any{
			"message": "relay probe blocked: " + reason, "type": "security_policy_error"}}, nil)
		return
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), 7*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", target, nil)
	res, err := s.client.Do(req)
	ms := time.Since(start).Milliseconds()
	if err != nil {
		s.sendJSON(w, r, 200, map[string]any{"ok": false, "latencyMs": ms, "error": err.Error()}, nil)
		return
	}
	_ = res.Body.Close()
	s.sendJSON(w, r, 200, map[string]any{
		"ok": res.StatusCode < 500, "status": res.StatusCode, "latencyMs": ms}, nil)
}
