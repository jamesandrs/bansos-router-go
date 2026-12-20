package server

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jamesandrs/bansos-router-go/internal/autostart"
	"github.com/jamesandrs/bansos-router-go/internal/config"
	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
	"github.com/jamesandrs/bansos-router-go/internal/security"
	"github.com/jamesandrs/bansos-router-go/internal/upstreams"
)

// newGapServer builds a server with one fake upstream/model and lets
// the test tweak Options before construction.
func newGapServer(t *testing.T, cfg config.Config, tweak func(*Options)) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "config.json")
	ups := []upstreams.Upstream{&fakeUpstream{
		id: "a", chatURL: "http://127.0.0.1:1/chat",
		models: []upstreams.ModelDef{model("m-a", "a", 200_000, 8192)},
	}}
	opts := Options{Config: cfg, ConfigFile: cfgFile, Version: "test",
		Upstreams: ups, ActivityDir: filepath.Join(dir, "activity")}
	if tweak != nil {
		tweak(&opts)
	}
	s := New(opts)
	s.Catalog().Seed(ups[0].(*fakeUpstream).models)
	return s, cfgFile
}

func writeSaved(t *testing.T, cfgFile string, port int, bind string) {
	t.Helper()
	body := fmt.Sprintf(`{"port":%d,"bind":%q}`, port, bind)
	if err := os.WriteFile(cfgFile, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRestartNoHook501(t *testing.T) {
	s, _ := newGapServer(t, config.Default(), nil)
	code, body, _ := do(t, s, "POST", "/bansos-go/restart", "", nil)
	if code != 501 {
		t.Fatalf("restart without hook: %d %v", code, body)
	}
	code, body, _ = do(t, s, "GET", "/bansos-go/config", "", nil)
	if code != 200 || body["canRestart"] != false {
		t.Fatalf("config canRestart: %d %v", code, body)
	}
}

func TestRestartHook202AfterResponse(t *testing.T) {
	called := make(chan struct{}, 1)
	cfg := config.Default()
	s, cfgFile := newGapServer(t, cfg, func(o *Options) {
		o.Restart = func() { called <- struct{}{} }
	})
	writeSaved(t, cfgFile, cfg.Port, cfg.Bind)
	code, body, _ := do(t, s, "POST", "/bansos-go/restart", "", nil)
	if code != 202 || body["restarting"] != true ||
		body["port"] != float64(cfg.Port) || body["bind"] != cfg.Bind {
		t.Fatalf("restart: %d %v", code, body)
	}
	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("restart hook not called after response")
	}
	_, body, _ = do(t, s, "GET", "/bansos-go/config", "", nil)
	if body["canRestart"] != true {
		t.Fatalf("canRestart with hook: %v", body)
	}
}

func TestRestartMovingPort(t *testing.T) {
	called := make(chan struct{}, 1)
	cfg := config.Default()
	s, cfgFile := newGapServer(t, cfg, func(o *Options) {
		o.Restart = func() { called <- struct{}{} }
	})
	// saved port occupied -> 409, hook untouched
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	busy := ln.Addr().(*net.TCPAddr).Port
	writeSaved(t, cfgFile, busy, "127.0.0.1")
	code, body, _ := do(t, s, "POST", "/bansos-go/restart", "", nil)
	if code != 409 {
		t.Fatalf("moving to busy port: %d %v", code, body)
	}
	msg := body["error"].(map[string]any)["message"].(string)
	if !strings.Contains(msg, fmt.Sprintf("port %d on 127.0.0.1 is already in use", busy)) {
		t.Fatalf("409 message: %q", msg)
	}
	select {
	case <-called:
		t.Fatal("hook called despite 409")
	case <-time.After(100 * time.Millisecond):
	}
	// saved port free -> 202 naming the new port, hook fires
	_ = ln.Close()
	writeSaved(t, cfgFile, busy, "127.0.0.1")
	code, body, _ = do(t, s, "POST", "/bansos-go/restart", "", nil)
	if code != 202 || body["port"] != float64(busy) {
		t.Fatalf("moving to free port: %d %v", code, body)
	}
	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("hook not called")
	}
}

func TestRestartFlagPinnedPortWins(t *testing.T) {
	called := make(chan struct{}, 1)
	cfg := config.Default()
	s, cfgFile := newGapServer(t, cfg, func(o *Options) {
		o.Restart = func() { called <- struct{}{} }
		o.PortFlag = true
		o.RequestedPort = cfg.Port
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	writeSaved(t, cfgFile, ln.Addr().(*net.TCPAddr).Port, "127.0.0.1")
	code, body, _ := do(t, s, "POST", "/bansos-go/restart", "", nil)
	if code != 202 || body["port"] != float64(cfg.Port) {
		t.Fatalf("flag-pinned restart: %d %v", code, body)
	}
	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("hook not called")
	}
	_, body, _ = do(t, s, "GET", "/bansos-go/config", "", nil)
	flags := body["flags"].(map[string]any)
	if flags["port"] != true || flags["bind"] != false {
		t.Fatalf("config flags: %v", flags)
	}
}

func TestAutostartEndpoint(t *testing.T) {
	// Android: unsupported, enable 409s with the TS reason
	android := autostart.Env{Platform: "android", Home: t.TempDir(),
		Command: []string{"/data/bansos-go"}}
	s, _ := newGapServer(t, config.Default(), func(o *Options) { o.AutostartEnv = &android })
	code, body, _ := do(t, s, "GET", "/bansos-go/autostart", "", nil)
	if code != 200 || body["supported"] != false || body["manager"] != nil ||
		body["enabled"] != false {
		t.Fatalf("android autostart GET: %d %v", code, body)
	}
	code, body, _ = do(t, s, "POST", "/bansos-go/autostart", `{"enabled":true}`, nil)
	if code != 409 || !strings.Contains(fmt.Sprint(body), "not supported on android") {
		t.Fatalf("android enable: %d %v", code, body)
	}
	code, _, _ = do(t, s, "POST", "/bansos-go/autostart", `{}`, nil)
	if code != 400 {
		t.Fatalf("missing enabled: %d", code)
	}
	code, body, _ = do(t, s, "POST", "/bansos-go/autostart", `{"enabled":false}`, nil)
	if code != 200 || body["supported"] != false {
		t.Fatalf("android disable: %d %v", code, body)
	}

	// Linux/systemd with a fake systemctl
	enabled := false
	linux := autostart.Env{Platform: "linux", Home: t.TempDir(),
		Command: []string{"/bin/true"},
		Run: func(cmd string, args ...string) (bool, string) {
			joined := strings.Join(args, " ")
			switch {
			case strings.Contains(joined, "is-enabled"):
				if enabled {
					return true, "enabled\n"
				}
				return false, "disabled\n"
			case strings.Contains(joined, "enable"):
				enabled = true
			case strings.Contains(joined, "disable"):
				enabled = false
			}
			return true, ""
		}}
	s2, _ := newGapServer(t, config.Default(), func(o *Options) { o.AutostartEnv = &linux })
	code, body, _ = do(t, s2, "POST", "/bansos-go/autostart", `{"enabled":true}`, nil)
	if code != 200 || body["enabled"] != true || body["manager"] != "systemd" {
		t.Fatalf("linux enable: %d %v", code, body)
	}
	if _, err := os.Stat(body["path"].(string)); err != nil {
		t.Fatalf("unit not written: %v", err)
	}
	code, body, _ = do(t, s2, "POST", "/bansos-go/autostart", `{"enabled":false}`, nil)
	if code != 200 || body["enabled"] != false {
		t.Fatalf("linux disable: %d %v", code, body)
	}
}

func TestDoctorAndStatusUpdate(t *testing.T) {
	s, _ := newGapServer(t, config.Default(), nil)
	info := jsonv.Object(
		jsonv.Member{Key: "hasUpdate", Value: jsonv.Bool(true)},
		jsonv.Member{Key: "current", Value: jsonv.Str("0.1.0")},
		jsonv.Member{Key: "latest", Value: jsonv.Str("0.2.0")},
	)
	s.checkUpdate = func() (jsonv.Value, error) { return info, nil }
	s.peekUpdate = func() (jsonv.Value, error) { return info, nil }
	s.harnessStatuses = func() ([]jsonv.Value, error) {
		return []jsonv.Value{jsonv.Object(
			jsonv.Member{Key: "id", Value: jsonv.Str("omp")},
			jsonv.Member{Key: "status", Value: jsonv.Str("configured")},
			jsonv.Member{Key: "path", Value: jsonv.Str("/home/u/.omp/agent/models.yml")},
		)}, nil
	}
	code, body, _ := do(t, s, "GET", "/bansos-go/doctor", "", nil)
	if code != 200 || body["version"] != "test" {
		t.Fatalf("doctor: %d %v", code, body)
	}
	upd := body["update"].(map[string]any)
	if upd["hasUpdate"] != true || upd["latest"] != "0.2.0" {
		t.Fatalf("doctor update: %v", upd)
	}
	harnesses := body["harnesses"].([]any)
	if len(harnesses) != 1 || harnesses[0].(map[string]any)["id"] != "omp" {
		t.Fatalf("doctor harnesses: %v", harnesses)
	}
	if _, ok := body["configWarnings"]; !ok {
		t.Fatalf("doctor warnings missing: %v", body)
	}

	code, body, _ = do(t, s, "GET", "/bansos-go/status", "", nil)
	if code != 200 || body["update"].(map[string]any)["latest"] != "0.2.0" {
		t.Fatalf("status update: %d %v", code, body)
	}
	s.peekUpdate = func() (jsonv.Value, error) { return jsonv.Null(), nil }
	_, body, _ = do(t, s, "GET", "/bansos-go/status", "", nil)
	if _, present := body["update"]; present {
		t.Fatalf("status update must be omitted when unknown: %v", body)
	}
}

func TestAdaptersApplyOmp(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := config.Default()
	s, _ := newGapServer(t, cfg, nil)

	code, body, _ := do(t, s, "POST", "/bansos-go/adapters/apply", `{"id":"omp"}`, nil)
	if code != 200 || body["ok"] != true {
		t.Fatalf("apply omp: %d %v", code, body)
	}
	lines := body["lines"].([]any)
	if len(lines) != 1 || lines[0].(map[string]any)["kind"] != "ok" {
		t.Fatalf("lines: %v", lines)
	}
	if h := body["harness"].(map[string]any); h["id"] != "omp" || h["status"] != "configured" {
		t.Fatalf("harness status after apply: %v", h)
	}
	data, err := os.ReadFile(filepath.Join(home, ".omp", "agent", "models.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"providers:", "# bansos-router:start",
		"bansos:", `baseUrl: "http://127.0.0.1:17070/v1"`, "discovery:"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("models.yml missing %q:\n%s", want, data)
		}
	}
	// idempotent re-apply keeps one block
	code, _, _ = do(t, s, "POST", "/bansos-go/adapters/apply", `{"harness":"omp","model":"m-a"}`, nil)
	if code != 200 {
		t.Fatalf("re-apply via harness alias: %d", code)
	}
	data, _ = os.ReadFile(filepath.Join(home, ".omp", "agent", "models.yml"))
	if strings.Count(string(data), "bansos-router:start") != 1 {
		t.Fatalf("duplicate block:\n%s", data)
	}
	// undo removes it; second undo skips
	code, body, _ = do(t, s, "POST", "/bansos-go/adapters/apply", `{"id":"omp","undo":true}`, nil)
	if code != 200 || body["ok"] != true ||
		body["lines"].([]any)[0].(map[string]any)["kind"] != "removed" {
		t.Fatalf("undo: %d %v", code, body)
	}
	data, _ = os.ReadFile(filepath.Join(home, ".omp", "agent", "models.yml"))
	if strings.Contains(string(data), "bansos-router:start") {
		t.Fatalf("block survived undo:\n%s", data)
	}
	_, body, _ = do(t, s, "POST", "/bansos-go/adapters/apply", `{"id":"omp","undo":true}`, nil)
	if body["lines"].([]any)[0].(map[string]any)["kind"] != "skip" {
		t.Fatalf("second undo: %v", body)
	}
}

func TestAdaptersApplyValidationAndHook(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	s, _ := newGapServer(t, config.Default(), nil)
	cases := []struct {
		body string
		code int
	}{
		{`{}`, 400},
		{`{"id":"nope"}`, 404},
		{`{"id":"codex"}`, 200},
		{`{"id":"omp","model":"nope"}`, 400},
		{`{"id":"omp","models":"m-a"}`, 400},
		{`{"id":"omp","upstreams":[1]}`, 400},
		{`{"id":"omp","model":"m-a","models":["m-a"]}`, 400},
		{`{"id":"omp","upstreams":["nope"]}`, 400},
	}
	for _, c := range cases {
		code, body, _ := do(t, s, "POST", "/bansos-go/adapters/apply", c.body, nil)
		if code != c.code {
			t.Fatalf("%s: %d want %d (%v)", c.body, code, c.code, body)
		}
	}
	// full setup engine is wired: non-omp harnesses apply for real
	_, body, _ := do(t, s, "POST", "/bansos-go/adapters/apply", `{"id":"codex","undo":true}`, nil)
	if body["ok"] != true {
		t.Fatalf("codex undo via setup engine: %v", body)
	}
	// adapters list + render
	code, list, _ := do(t, s, "GET", "/bansos-go/adapters", "", nil)
	if code != 200 {
		t.Fatalf("adapters list: %d %v", code, list)
	}
	code, render, _ := do(t, s, "GET", "/bansos-go/adapters/render?id=omp", "", nil)
	if code != 200 || render["id"] != "omp" {
		t.Fatalf("adapters render: %d %v", code, render)
	}

	// hook delegation: full setup engine takes over when wired
	var got SetupRequest
	ApplySetupHook = func(req SetupRequest) ([]SetupLine, int, error) {
		got = req
		return []SetupLine{{Kind: "ok", Text: "wrote ~/.codex/config.toml"}}, 0, nil
	}
	defer func() { ApplySetupHook = nil }()
	code, body, _ = do(t, s, "POST", "/bansos-go/adapters/apply",
		`{"id":"codex","model":"m-a"}`, nil)
	if code != 200 || body["ok"] != true || got.ID != "codex" || got.Model != "m-a" ||
		got.BaseURL != "http://127.0.0.1:17070/v1" || len(got.Servable) == 0 {
		t.Fatalf("hook apply: %d %v req=%+v", code, body, got)
	}
}

func TestAdaptersApplyStrictBlockedModel(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cfg := config.Default()
	cfg.Security = security.Config{Mode: "strict", AllowedUpstreams: []string{"other"},
		DLP: "redact"}
	s, _ := newGapServer(t, cfg, nil)
	code, body, _ := do(t, s, "POST", "/bansos-go/adapters/apply",
		`{"id":"omp","model":"m-a"}`, nil)
	if code != 400 || !strings.Contains(fmt.Sprint(body), "strict mode blocks") {
		t.Fatalf("strict blocked: %d %v", code, body)
	}
}
