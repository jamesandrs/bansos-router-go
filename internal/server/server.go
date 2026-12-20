// Package server is the HTTP daemon: OpenAI chat/responses, Anthropic
// messages, /v1/models, health/status, the /bansos-go admin API and the
// dashboard. Ported from src/daemon/{server,admin,index}.ts in
// jamesandrs/bansos-router; headers and JSON shapes stay compatible
// where clients see them. Deliberate route renames vs the original:
// /healthz -> /health, /bansos/* admin API -> /bansos-go/*.
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jamesandrs/bansos-router-go/internal/activity"
	"github.com/jamesandrs/bansos-router-go/internal/autostart"
	"github.com/jamesandrs/bansos-router-go/internal/catalog"
	"github.com/jamesandrs/bansos-router-go/internal/cli"
	"github.com/jamesandrs/bansos-router-go/internal/config"
	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
	"github.com/jamesandrs/bansos-router-go/internal/logger"
	"github.com/jamesandrs/bansos-router-go/internal/ratelimit"
	"github.com/jamesandrs/bansos-router-go/internal/security"
	"github.com/jamesandrs/bansos-router-go/internal/tlsroots"
	"github.com/jamesandrs/bansos-router-go/internal/update"
	"github.com/jamesandrs/bansos-router-go/internal/upstreams"
)

// Options wires a Server. ConfigFile defaults to config.ConfigFile();
// Client defaults to http.DefaultClient; Version is reported by
// /bansos-go/status and /bansos-go/doctor.
type Options struct {
	Config                 config.Config
	ConfigFile             string
	Logger                 *logger.Logger
	Client                 *http.Client
	Version                string
	UnsafeAllowNonLoopback bool
	// Upstreams overrides BuildUpstreams (tests inject fakes here).
	Upstreams []upstreams.Upstream
	// ActivityDir overrides the activity store directory (tests).
	ActivityDir string
	// Restart is the POST /bansos-go/restart hook, called after the 202
	// response is flushed. Nil (the default) enables the built-in
	// re-exec restart when this process was started as the daemon
	// (`bansos-go daemon` / foreground `start`), and leaves restart
	// unavailable (501, canRestart false) otherwise — e.g. in tests.
	Restart func()
	// NoRestart forces restart unavailable even in a daemon process.
	NoRestart bool
	// RequestedPort is the port the daemon was asked to bind before
	// any busy-port increment (TS opts.requestedPort); 0 = Config.Port.
	RequestedPort int
	// PortFlag/BindFlag mark port/bind pinned by CLI flags: a restart
	// then keeps them instead of adopting the saved config values
	// (TS opts.flags). When unset they are inferred from os.Args in a
	// daemon process.
	PortFlag bool
	BindFlag bool
	// AutostartEnv overrides the /bansos-go/autostart environment (tests).
	AutostartEnv *autostart.Env
}

// Server owns the live config, catalog and activity store. Settings
// saves mutate the config under mu and live-apply: retry/combos/plugins
// are read per request, security is re-checked per request and the
// catalog is rebuilt (same upstreams, new security) + refreshed when
// the security policy changes. Port/bind/refreshIntervalMs/maxBodyBytes
// persist but need a restart, exactly like the TS daemon (they surface
// in restartRequired).
type Server struct {
	mu         sync.RWMutex
	cfg        config.Config
	configFile string
	log        *logger.Logger
	client     *http.Client
	// zenClient sends direct Zen requests over the raw ordered
	// HTTP/1.1 transport (Node header order/casing); nil when a
	// client was injected via Options, so tests keep full control.
	// Its transport delegates non-opencode.ai hosts (relay egress)
	// to http.DefaultTransport unchanged.
	zenClient *http.Client
	version   string
	unsafe    bool
	startedAt time.Time

	ups      []upstreams.Upstream
	injected bool // upstreams came from Options, don't rebuild on save
	cat      *catalog.Catalog
	act      *activity.Store
	limiter  *ratelimit.RateLimiter

	restartHook   func() // nil = cannot restart itself (501)
	restarting    bool   // guarded by mu; dedupes rapid restart posts
	requestedPort int
	portFlag      bool
	bindFlag      bool
	flagPort      int    // pinned --port value, when portFlag
	flagBind      string // pinned --bind value, when bindFlag
	autostartEnv  *autostart.Env
	// injectable for tests; default to internal/update + internal/cli
	checkUpdate     func() (jsonv.Value, error)
	peekUpdate      func() (jsonv.Value, error)
	harnessStatuses func() ([]jsonv.Value, error)
}

func New(opts Options) *Server {
	cfg := opts.Config
	if cfg.Port == 0 {
		cfg = config.Default()
	}
	file := opts.ConfigFile
	if file == "" {
		file = config.ConfigFile()
	}
	client := opts.Client
	var zenClient *http.Client
	if client == nil {
		client = http.DefaultClient
		zenClient = &http.Client{Transport: &tlsroots.OrderedTransport{
			Match: func(req *http.Request) bool {
				return req.URL != nil && strings.EqualFold(req.URL.Hostname(), "opencode.ai")
			},
		}}
	}
	s := &Server{
		cfg: cfg, configFile: file, log: opts.Logger, client: client,
		zenClient: zenClient,
		version:   opts.Version, unsafe: opts.UnsafeAllowNonLoopback,
		startedAt: time.Now(),
	}
	s.requestedPort = opts.RequestedPort
	s.portFlag, s.bindFlag = opts.PortFlag, opts.BindFlag
	s.autostartEnv = opts.AutostartEnv
	versionArg := jsonv.Undefined()
	if opts.Version != "" {
		versionArg = jsonv.Str(opts.Version)
	}
	s.checkUpdate = func() (jsonv.Value, error) { return update.CheckUpdate(nil, versionArg) }
	s.peekUpdate = func() (jsonv.Value, error) { return update.PeekUpdate(nil, versionArg) }
	s.harnessStatuses = cli.HarnessStatuses
	if opts.Restart != nil {
		s.restartHook = opts.Restart
	} else if !opts.NoRestart {
		// Default-enabled when run as the daemon: main.go does not pass
		// a hook, so detect `daemon`/`start` argv and re-exec self.
		// Any other process (tests, library use) cannot restart.
		if d, ok := daemonArgv(); ok {
			if !s.portFlag && d.hasPort {
				s.portFlag, s.flagPort = true, d.port
			}
			if !s.bindFlag && d.hasBind {
				s.bindFlag, s.flagBind = true, d.bind
			}
			if s.requestedPort == 0 && d.hasPort {
				s.requestedPort = d.port
			}
			s.restartHook = func() { s.reExecDaemon(d) }
		}
	}
	if s.portFlag && s.flagPort == 0 {
		s.flagPort = cfg.Port
	}
	if s.bindFlag && s.flagBind == "" {
		s.flagBind = cfg.Bind
	}
	s.ups = opts.Upstreams
	s.injected = opts.Upstreams != nil
	if s.ups == nil {
		s.ups = upstreams.BuildUpstreams(cfg, client)
	}
	s.cat = catalog.New(s.ups, s.log, cfg.Security)
	s.cat.Seed(upstreams.SeededModels())
	dir := opts.ActivityDir
	if dir == "" {
		dir = filepath.Join(config.Dir(), "activity")
	}
	s.act = activity.New(dir)
	limit := 300
	if v := os.Getenv("BANSOS_RATE_LIMIT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	s.limiter, _ = ratelimit.NewRateLimiter(jsonv.Object(
		jsonv.Member{Key: "limit", Value: jsonv.Int(int64(limit))},
		jsonv.Member{Key: "windowMs", Value: jsonv.Int(60_000)},
	))
	return s
}

func (s *Server) Catalog() *catalog.Catalog {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cat
}

func (s *Server) Config() config.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// RefreshCatalog runs one live catalog pass (boot + interval caller).
func (s *Server) RefreshCatalog(ctx context.Context) { s.Catalog().Refresh(ctx) }

func (s *Server) logInfo(msg string, fields map[string]any)  { s.log.Info(msg, fields) }
func (s *Server) logWarn(msg string, fields map[string]any)  { s.log.Warn(msg, fields) }
func (s *Server) logError(msg string, fields map[string]any) { s.log.Error(msg, fields) }

func (s *Server) bodyCap() int64 {
	cfg := s.Config()
	if cfg.MaxBodyBytes > 0 {
		return cfg.MaxBodyBytes
	}
	return config.DefaultBodyBytes
}

// ---- request plumbing ----

func corsHeadersForOrigin(origin string) map[string]string {
	if origin == "" {
		return nil
	}
	u, err := url.Parse(origin)
	if err != nil || !isLoopbackHost(u.Hostname()) {
		return nil
	}
	return map[string]string{
		"Access-Control-Allow-Origin":  origin,
		"Access-Control-Allow-Methods": "GET, POST, OPTIONS",
		"Access-Control-Allow-Headers": "*",
		"Access-Control-Max-Age":       "86400",
		"Vary":                         "Origin",
	}
}

func isLoopbackHost(host string) bool {
	ok, err := security.IsLoopbackBind(host)
	return err == nil && ok
}

var ownAddrsOnce sync.Once
var ownAddrs map[string]bool

func isOwnAddress(host string) bool {
	ownAddrsOnce.Do(func() {
		ownAddrs = map[string]bool{}
		ifaces, _ := net.Interfaces()
		for _, iface := range ifaces {
			addrs, _ := iface.Addrs()
			for _, a := range addrs {
				ip, _, err := net.ParseCIDR(a.String())
				if err == nil {
					ownAddrs[strings.ToLower(ip.String())] = true
				}
			}
		}
	})
	return ownAddrs[strings.ToLower(host)]
}

func peerIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// DNS-rebinding guard: loopback clients must present a loopback Host.
func isHostTrusted(r *http.Request) bool {
	if r.Host == "" {
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if isLoopbackHost(host) {
		return true
	}
	if isLoopbackHost(peerIP(r)) {
		return isOwnAddress(host)
	}
	return true
}

// CSRF guard: browsers always send Origin cross-site; native clients none.
func isOriginTrusted(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if isLoopbackHost(u.Hostname()) {
		return true
	}
	return u.Host == r.Host
}

func validatePath(raw string) bool {
	p := strings.SplitN(raw, "?", 2)[0]
	cleaned := "/" + strings.TrimLeft(p, "/")
	if strings.Contains(cleaned, "..") {
		return false
	}
	decoded, err := url.PathUnescape(cleaned)
	return err == nil && decoded == cleaned
}

func (s *Server) sendJSON(w http.ResponseWriter, r *http.Request, status int, body any, headers map[string]string) {
	payload, _ := json.Marshal(body)
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Content-Length", strconv.Itoa(len(payload)))
	for k, v := range headers {
		h.Set(k, v)
	}
	for k, v := range corsHeadersForOrigin(r.Header.Get("Origin")) {
		h.Set(k, v)
	}
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

func errBody(msg string) map[string]any {
	return map[string]any{"error": map[string]any{"message": msg}}
}

func (s *Server) readBody(r *http.Request, capBytes int64) ([]byte, error) {
	defer r.Body.Close()
	data, err := io.ReadAll(io.LimitReader(r.Body, capBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > capBytes {
		return nil, fmt.Errorf("request body too large")
	}
	return data, nil
}

var harnessClaimRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]{0,31}$`)

// DetectHarness names the calling client for activity (TS detectHarness).
func DetectHarness(r *http.Request) string {
	claimed := strings.ToLower(strings.TrimSpace(r.Header.Get("x-bansos-client")))
	if harnessClaimRE.MatchString(claimed) {
		return claimed
	}
	ua := strings.ToLower(r.UserAgent())
	switch {
	case strings.Contains(ua, "oh-my-pi"), strings.Contains(ua, "omp/"), strings.Contains(ua, "omp "), ua == "omp":
		return "omp"
	case strings.HasPrefix(ua, "pi/"), strings.Contains(ua, "pi/"), strings.Contains(ua, "pi-coding-agent"), strings.Contains(ua, "pi-bansos"):
		return "pi"
	case strings.Contains(ua, "claude-code"), strings.Contains(ua, "claude_code"), strings.Contains(ua, "claude-cli"), strings.Contains(ua, "anthropic"):
		return "claude-code"
	case strings.Contains(ua, "opencode"):
		return "opencode"
	case strings.Contains(ua, "aider"):
		return "aider"
	case strings.Contains(ua, "codex"):
		return "codex"
	case strings.Contains(ua, "goose"):
		return "goose"
	case strings.Contains(ua, "cline"):
		return "cline"
	case strings.Contains(ua, "roo"):
		return "roo"
	case strings.Contains(ua, "continue"):
		return "continue"
	case strings.Contains(ua, "hermes"):
		return "hermes"
	case strings.Contains(ua, "jcode"):
		return "jcode"
	case strings.Contains(ua, "openclaw"):
		return "openclaw"
	case strings.Contains(ua, "deepseek"), strings.Contains(ua, "dsh/"):
		return "dsh"
	case strings.Contains(ua, "9router"):
		return "9router"
	case strings.Contains(ua, "litellm"):
		return "litellm"
	case strings.Contains(ua, "curl"):
		return "curl"
	}
	return "gateway"
}

// ---- activity helpers ----

type tokenUsage struct {
	input, output, cached int
	hasCached             bool
}

func extractUsage(v any) *tokenUsage {
	obj, _ := v.(map[string]any)
	usage, _ := obj["usage"].(map[string]any)
	if usage == nil {
		return nil
	}
	num := func(keys ...string) (float64, bool) {
		for _, k := range keys {
			if n, ok := usage[k].(float64); ok {
				return n, true
			}
		}
		return 0, false
	}
	prompt, ok1 := num("prompt_tokens", "input_tokens")
	completion, ok2 := num("completion_tokens", "output_tokens")
	if !ok1 || !ok2 {
		return nil
	}
	u := &tokenUsage{input: int(prompt), output: int(completion)}
	for _, k := range []string{"prompt_tokens_details", "input_tokens_details"} {
		if d, ok := usage[k].(map[string]any); ok {
			if c, ok := d["cached_tokens"].(float64); ok {
				u.cached, u.hasCached = int(c), true
			}
		}
	}
	if c, ok := usage["cache_read_input_tokens"].(float64); ok && !u.hasCached {
		u.cached, u.hasCached = int(c), true
	}
	return u
}

func (s *Server) recordCompletion(kind, doneMsg, model, requested, upstream string, usage *tokenUsage, started time.Time, client string) {
	dur := time.Since(started).Milliseconds()
	fields := map[string]any{"model": model, "upstream": upstream, "durationMs": dur,
		"inputTokens": 0, "outputTokens": 0}
	cached := int64(0)
	in := activity.Input{Kind: kind, Model: model, RequestedModel: requested,
		Upstream: upstream, DurationMs: dur, Status: "ok", Client: client,
		CachedTokens: &cached}
	if usage != nil {
		fields["inputTokens"], fields["outputTokens"] = usage.input, usage.output
		in.InputTokens, in.OutputTokens = int64(usage.input), int64(usage.output)
		cached = int64(usage.cached)
		if usage.hasCached {
			fields["cachedTokens"] = usage.cached
		}
	}
	if model != requested {
		fields["failoverFrom"] = requested
		in.FailoverFrom = requested
	}
	s.logInfo(doneMsg, fields)
	s.act.Record(in)
}

func (s *Server) recordError(kind, model, requested, upstream string, status int, started time.Time, client string) {
	s.act.Record(activity.Input{Kind: kind, Model: model, RequestedModel: requested,
		Upstream: upstream, DurationMs: time.Since(started).Milliseconds(),
		Status: "error", StatusCode: &status, Client: client})
}

func (s *Server) startFlight(client, model, upstream string) int64 {
	return s.act.StartRequest(activity.InFlight{Timestamp: time.Now().UnixMilli(),
		Client: client, Model: model, RequestedModel: model, Upstream: upstream})
}

func (s *Server) endFlight(id int64) { s.act.EndRequest(id) }

// ---- routing ----

var adminPaths = map[string]bool{
	"/bansos-go/config": true, "/bansos-go/restart": true, "/bansos-go/logs": true,
	"/bansos-go/doctor": true, "/bansos-go/adapters/apply": true,
	"/bansos-go/adapters": true, "/bansos-go/adapters/render": true,
	"/bansos-go/autostart": true, "/bansos-go/backup": true,
	"/bansos-go/restore": true, "/bansos-go/activity/clear": true,
}

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(s.serve)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			s.logWarn("request failed", map[string]any{"status": 502})
			s.sendJSON(w, r, 502, map[string]any{"error": map[string]any{
				"message": "upstream request failed", "type": "upstream_error", "status": 502}}, nil)
		}
	}()
	rawURL := r.URL.RequestURI()
	bucket := "ui"
	if strings.HasPrefix(rawURL, "/v1/") {
		bucket = "api"
	}
	key := bucket + ":" + peerIP(r)
	if ok, _ := s.limiter.Check(key, jsonv.Undefined()); !ok {
		ms, _ := s.limiter.RetryAfterMs(key, jsonv.Undefined())
		retry := int(math.Max(1, math.Ceil(ms/1000)))
		s.logWarn("rate limit exceeded", map[string]any{"ip": peerIP(r), "bucket": bucket})
		s.sendJSON(w, r, 429, errBody("rate limit exceeded"),
			map[string]string{"Retry-After": strconv.Itoa(retry)})
		return
	}
	method := r.Method
	// TS allows GET/POST/OPTIONS; PUT is accepted for the settings save.
	if method != "GET" && method != "POST" && method != "PUT" && method != "OPTIONS" {
		s.sendJSON(w, r, 405, errBody("method not allowed"), nil)
		return
	}
	if method == "OPTIONS" {
		for k, v := range corsHeadersForOrigin(r.Header.Get("Origin")) {
			w.Header().Set(k, v)
		}
		w.WriteHeader(204)
		return
	}
	if !isHostTrusted(r) {
		s.sendJSON(w, r, 403, errBody("forbidden host"), nil)
		return
	}
	if (method == "POST" || method == "PUT") && !isOriginTrusted(r) {
		s.sendJSON(w, r, 403, errBody("cross-site request blocked"), nil)
		return
	}
	if !validatePath(rawURL) {
		s.sendJSON(w, r, 403, errBody("forbidden"), nil)
		return
	}
	clean := strings.SplitN(rawURL, "?", 2)[0]
	path := strings.TrimRight(clean, "/")

	switch {
	case method == "GET" && (path == "/v1/models" || path == "/models"):
		s.handleModels(w, r)
	case path == "/health":
		s.handleHealth(w, r)
	case path == "/bansos-go/status":
		s.handleStatus(w, r)
	case method == "POST" && path == "/bansos-go/refresh":
		s.handleRefresh(w, r)
	case method == "GET" && path == "/bansos-go/usage":
		window := r.URL.Query().Get("window")
		if window == "" {
			window = "all"
		}
		s.sendJSON(w, r, 200, s.act.Stats(window), nil)
	case method == "GET" && path == "/bansos-go/events":
		limit := 100
		if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 {
			limit = min(n, 500)
		}
		window := r.URL.Query().Get("window")
		if window == "" {
			window = "all"
		}
		s.sendJSON(w, r, 200, map[string]any{
			"events": s.act.GetEvents(limit, window), "inFlight": s.act.GetInFlight()}, nil)
	case path == "/bansos-go/relay" || path == "/bansos-go/relay/probe":
		s.handleRelay(w, r, method, path)
	case adminPaths[path]:
		s.handleAdmin(w, r, method, path)
	case method == "GET" && isStaticPath(clean, path):
		s.serveUI(w, r, clean)
	case method == "POST" && (path == "/v1/responses" || path == "/responses"):
		s.handleResponses(w, r)
	case method == "POST" && (path == "/v1/chat/completions" || path == "/chat/completions"):
		s.handleChat(w, r)
	case method == "POST" && (path == "/v1/messages" || path == "/messages"):
		s.handleAnthropic(w, r)
	default:
		s.notFound(w, r)
	}
}

func (s *Server) providerCounts() []map[string]any {
	cfg := s.Config()
	counts := map[string]int{}
	order := []string{}
	for _, m := range s.Catalog().Models() {
		if counts[m.Source] == 0 {
			order = append(order, m.Source)
		}
		counts[m.Source]++
	}
	out := []map[string]any{}
	for _, id := range order {
		out = append(out, map[string]any{"id": id, "models": counts[id],
			"allowed": cfg.Security.UpstreamAllowed(id)})
	}
	return out
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	cfg := s.Config()
	cat := s.Catalog()
	relay := s.visibleRelay()
	s.sendJSON(w, r, 200, map[string]any{
		"status":            "ok",
		"uptimeSeconds":     int(time.Since(s.startedAt).Seconds()),
		"modelCount":        len(cat.ServableModels()),
		"catalogReady":      cat.Ready(),
		"catalogRefreshing": cat.Refreshing(),
		"relay":             map[string]any{"enabled": relay.Enabled, "url": relay.URL},
		"security": map[string]any{
			"mode": cfg.Security.Mode, "allowedUpstreams": orEmpty(cfg.Security.AllowedUpstreams),
			"allowCrossProviderFailover": cfg.Security.AllowCrossProviderFailover},
	}, nil)
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.Config()
	cat := s.Catalog()
	relay := s.visibleRelay()
	models := []string{}
	for _, m := range cat.ServableModels() {
		models = append(models, m.ID)
	}
	payload := map[string]any{
		"status": "ok", "version": s.version,
		"uptimeSeconds": int(time.Since(s.startedAt).Seconds()),
		"port":          cfg.Port, "modelCount": len(models), "models": models,
		"providers": s.providerCounts(),
		"relay":     map[string]any{"enabled": relay.Enabled, "url": relay.URL},
		"security": map[string]any{
			"mode": cfg.Security.Mode, "dlp": cfg.Security.DLP,
			"allowedUpstreams":           orEmpty(cfg.Security.AllowedUpstreams),
			"allowCrossProviderFailover": cfg.Security.AllowCrossProviderFailover},
	}
	// TS: peekUpdate() — cached update info only, spread in when known;
	// a stale cache refreshes in the background inside PeekUpdate.
	if info, err := s.peekUpdate(); err == nil && !info.IsNull() && !info.IsUndefined() {
		payload["update"] = jsonvAny(info)
	}
	s.sendJSON(w, r, 200, payload, nil)
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	report := s.Catalog().Refresh(r.Context())
	s.sendJSON(w, r, 200, map[string]any{
		"refreshed": true, "modelCount": len(s.Catalog().ServableModels()),
		"alive": report.Alive}, nil)
}

func orEmpty(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}
