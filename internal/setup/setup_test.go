package setup

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jamesandrs/bansos-router-go/internal/upstreams"
)

func testPool() []upstreams.ModelDef {
	return []upstreams.ModelDef{
		{ID: "big-reasoning", Name: "Big Reasoning", Source: "zen", Reasoning: true, ContextWindow: 500000, MaxTokens: 64000, Input: []string{"text", "image"}},
		{ID: "small-reasoning", Name: "Small Reasoning", Source: "kilo", Reasoning: true, ContextWindow: 200000, MaxTokens: 32000, Input: []string{"text"}},
		{ID: "fast-chat", Name: "Fast Chat", Source: "llm7", Reasoning: false, ContextWindow: 128000, MaxTokens: 16000, Input: []string{"text"}},
		{ID: "safety-guard", Name: "Safety Guard", Source: "zen", Reasoning: false, ContextWindow: 999999, MaxTokens: 99999, Input: []string{"text"}},
	}
}

func testOpts(home string) Options {
	return Options{
		BaseURL:   "http://127.0.0.1:17070/v1",
		Home:      home,
		JcodeHome: filepath.Join(home, ".jcode"),
		Pool:      testPool(),
	}
}

// primary file each harness writes, relative to HOME, and a substring that
// must be present after apply and absent after undo.
var harnessFiles = map[string]struct {
	file    string
	present string
	absent  string // defaults to present
}{
	"claude-code": {".claude/settings.json", "ANTHROPIC_BASE_URL", ""},
	"aider":       {".aider.conf.yml", "openai_api_base: http://127.0.0.1:17070/v1", ""},
	"opencode":    {".config/opencode/opencode.json", `"bansos"`, ""},
	"codex":       {".codex/config.toml", "[model_providers.bansos]", "bansos"},
	"hermes":      {".hermes/config.yaml", "model_aliases:", "bansos"},
	"goose":       {".config/goose/custom_providers/bansos.json", `"name": "bansos"`, ""},
	"openclaw":    {".openclaw/config.json", `"bansos"`, ""},
	"jcode":       {".jcode/config.toml", "[providers.bansos]", "bansos"},
	"9router":     {".9router/db.json", "openai-compatible-chat-bansos", ""},
	"continue":    {".continue/config.yaml", "- name: Bansos - ", "Bansos - "},
	"cline":       {".cline/data/settings/providers.json", "openai-compatible", ""},
	"omp":         {".omp/agent/models.yml", "bansos:", ""},
	"dsh":         {".dsh/profiles/web/cordis.patch.yml", "bansos:", ""},
}

func TestApplyUndoEveryHarness(t *testing.T) {
	if len(IDs()) != 13 {
		t.Fatalf("expected 13 harnesses, got %v", IDs())
	}
	for _, id := range IDs() {
		t.Run(id, func(t *testing.T) {
			home := t.TempDir()
			t.Chdir(t.TempDir()) // relative candidates (.aider.conf.yml …) stay in temp
			opts := testOpts(home)

			res, err := Apply(id, opts)
			if err != nil {
				t.Fatalf("Apply: %v", err)
			}
			if res.Failures != 0 {
				t.Fatalf("Apply failures=%d lines=%v", res.Failures, res.Lines)
			}
			spec := harnessFiles[id]
			path := filepath.Join(home, spec.file)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v (lines %v)", path, err, res.Lines)
			}
			if !strings.Contains(string(data), spec.present) {
				t.Errorf("%s missing %q:\n%s", spec.file, spec.present, data)
			}
			if !strings.Contains(string(data), "17070") && id != "continue" {
				// continue carries apiBase with the port too; all should
				t.Errorf("%s missing base url:\n%s", spec.file, data)
			}
			if id == "dsh" {
				for _, extra := range []string{".dsh/profiles/headless/cordis.patch.yml", ".dsh/.env"} {
					b, err := os.ReadFile(filepath.Join(home, extra))
					if err != nil || !strings.Contains(string(b), "bansos") && !strings.Contains(string(b), "BANSOS") {
						t.Errorf("dsh %s: err=%v content=%s", extra, err, b)
					}
				}
			}

			// re-apply must not duplicate the marker block
			if _, err := Apply(id, opts); err != nil {
				t.Fatalf("re-Apply: %v", err)
			}
			data2, _ := os.ReadFile(path)
			if n := strings.Count(string(data2), "# "+startMarker); n > 1 {
				t.Errorf("%s has %d start markers after re-apply:\n%s", spec.file, n, data2)
			}

			res, err = Undo(id, opts)
			if err != nil {
				t.Fatalf("Undo: %v", err)
			}
			if res.Failures != 0 {
				t.Fatalf("Undo failures=%d lines=%v", res.Failures, res.Lines)
			}
			absent := spec.absent
			if absent == "" {
				absent = spec.present
			}
			data3, err := os.ReadFile(path)
			if err == nil && strings.Contains(string(data3), absent) {
				t.Errorf("%s still contains %q after undo:\n%s", spec.file, absent, data3)
			}
			if id == "goose" && err == nil {
				t.Errorf("goose dedicated file should be removed, left:\n%s", data3)
			}
			if id == "dsh" {
				for _, extra := range []string{".dsh/profiles/headless/cordis.patch.yml", ".dsh/.env"} {
					b, _ := os.ReadFile(filepath.Join(home, extra))
					if strings.Contains(string(b), "bansos") || strings.Contains(string(b), "BANSOS") {
						t.Errorf("dsh %s still has bansos after undo:\n%s", extra, b)
					}
				}
			}
		})
	}
}

func TestPreservesExistingConfig(t *testing.T) {
	home := t.TempDir()
	t.Chdir(t.TempDir())
	opts := testOpts(home)
	write := func(rel, content string) {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(home, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	write(".claude/settings.json", "{\n  \"theme\": \"dark\",\n  \"env\": {\"KEEP\": \"1\"}\n}\n")
	write(".codex/config.toml", "model = \"gpt-5\"\n\n[profiles.x]\nmodel = \"other\"\n")
	write(".config/opencode/opencode.json", "{\n  // comment\n  \"provider\": {\"mine\": {}}\n}\n")
	write(".omp/agent/models.yml", "providers:\n  mine:\n    baseUrl: http://example.test/v1\n")

	for _, id := range []string{"claude-code", "codex", "opencode", "omp"} {
		if _, err := Apply(id, opts); err != nil {
			t.Fatalf("Apply %s: %v", id, err)
		}
	}
	if got := read(".claude/settings.json"); !strings.Contains(got, `"theme": "dark"`) || !strings.Contains(got, `"KEEP": "1"`) {
		t.Errorf("claude existing keys lost:\n%s", got)
	}
	if got := read(".config/opencode/opencode.json"); !strings.Contains(got, `"mine"`) || !strings.Contains(got, `"bansos"`) {
		t.Errorf("opencode existing provider lost:\n%s", got)
	}
	if got := read(".omp/agent/models.yml"); !strings.Contains(got, "mine:") || !strings.Contains(got, "bansos:") {
		t.Errorf("omp providers not merged:\n%s", got)
	}

	for _, id := range []string{"claude-code", "codex", "opencode", "omp"} {
		if _, err := Undo(id, opts); err != nil {
			t.Fatalf("Undo %s: %v", id, err)
		}
	}
	if got := read(".claude/settings.json"); !strings.Contains(got, `"theme": "dark"`) || strings.Contains(got, "ANTHROPIC") {
		t.Errorf("claude undo wrong:\n%s", got)
	}
	if got := read(".codex/config.toml"); !strings.Contains(got, `model = "gpt-5"`) || strings.Contains(got, "bansos") {
		t.Errorf("codex undo did not restore previous model:\n%s", got)
	}
	if got := read(".config/opencode/opencode.json"); !strings.Contains(got, `"mine"`) || strings.Contains(got, "bansos") {
		t.Errorf("opencode undo wrong:\n%s", got)
	}
	if got := read(".omp/agent/models.yml"); !strings.Contains(got, "mine:") || strings.Contains(got, "bansos") {
		t.Errorf("omp undo wrong:\n%s", got)
	}
}

func TestClaudeTiers(t *testing.T) {
	home := t.TempDir()
	t.Chdir(t.TempDir())
	if _, err := Apply("claude-code", testOpts(home)); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(home, ".claude/settings.json"))
	s := string(b)
	// haiku = fast non-reasoning (safety excluded), opus = top reasoning,
	// sonnet = default (big-reasoning is the smart default)
	for _, want := range []string{
		`"ANTHROPIC_BASE_URL": "http://127.0.0.1:17070"`,
		`"ANTHROPIC_DEFAULT_HAIKU_MODEL": "fast-chat"`,
		`"ANTHROPIC_DEFAULT_OPUS_MODEL": "big-reasoning"`,
		`"ANTHROPIC_DEFAULT_SONNET_MODEL": "big-reasoning"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %s in:\n%s", want, s)
		}
	}
}

func TestPicksAndErrors(t *testing.T) {
	home := t.TempDir()
	t.Chdir(t.TempDir())
	opts := testOpts(home)

	if _, err := Apply("nope", opts); err == nil || !strings.Contains(err.Error(), "claude-code") || !strings.Contains(err.Error(), "dsh") {
		t.Errorf("unknown harness error should list ids, got %v", err)
	}
	if _, err := Undo("nope", opts); err == nil {
		t.Error("Undo unknown harness should error")
	}

	pinned := opts
	pinned.Model = "fast-chat"
	res, err := Apply("aider", pinned)
	if err != nil || res.DefaultModel != "fast-chat" {
		t.Fatalf("pinned: res=%+v err=%v", res, err)
	}
	b, _ := os.ReadFile(filepath.Join(home, ".aider.conf.yml"))
	if !strings.Contains(string(b), "model: fast-chat") {
		t.Errorf("aider pinned model missing:\n%s", b)
	}

	both := opts
	both.Model, both.Models = "fast-chat", []string{"big-reasoning"}
	if _, err := Apply("aider", both); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Errorf("model+models should error, got %v", err)
	}

	list := opts
	list.Models = []string{"fast-chat", "small-reasoning"}
	if _, err := Apply("opencode", list); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(home, ".config/opencode/opencode.json"))
	if !strings.Contains(string(b), `"fast-chat"`) || strings.Contains(string(b), `"big-reasoning"`) {
		t.Errorf("--models narrowing wrong:\n%s", b)
	}

	up := opts
	up.Upstreams = []string{"llm7"}
	if _, err := Apply("opencode", up); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(home, ".config/opencode/opencode.json"))
	if !strings.Contains(string(b), `"fast-chat"`) || strings.Contains(string(b), `"small-reasoning"`) {
		t.Errorf("--upstream narrowing wrong:\n%s", b)
	}

	bad := opts
	bad.Models = []string{"ghost"}
	if _, err := Apply("opencode", bad); err == nil || !strings.Contains(err.Error(), "ghost") {
		t.Errorf("unknown model should error, got %v", err)
	}
	badUp := opts
	badUp.Upstreams = []string{"ghost"}
	if _, err := Apply("opencode", badUp); err == nil || !strings.Contains(err.Error(), "ghost") {
		t.Errorf("unknown upstream should error, got %v", err)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	home := t.TempDir()
	t.Chdir(t.TempDir())
	opts := testOpts(home)
	opts.DryRun = true
	res, err := Apply("omp", opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Writes) != 1 || !strings.Contains(res.Writes[0].Content, "bansos:") {
		t.Errorf("dry-run writes: %+v", res.Writes)
	}
	if _, err := os.Stat(filepath.Join(home, ".omp/agent/models.yml")); err == nil {
		t.Error("dry-run wrote the file")
	}
	// undo dry-run also touches nothing
	opts.DryRun = false
	if _, err := Apply("omp", opts); err != nil {
		t.Fatal(err)
	}
	opts.DryRun = true
	if _, err := Undo("omp", opts); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(home, ".omp/agent/models.yml"))
	if !strings.Contains(string(b), "bansos:") {
		t.Error("undo --dry-run removed the block")
	}
}

func TestDeepseekAliasAndDshMerge(t *testing.T) {
	home := t.TempDir()
	t.Chdir(t.TempDir())
	opts := testOpts(home)
	// existing llm-pi-ai entry with a providers mapping: splice inside it
	p := filepath.Join(home, ".dsh/profiles/web/cordis.patch.yml")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := "- id: llm-pi-ai\n  config:\n    providers:\n      mine:\n        baseURL: http://example.test/v1\n"
	if err := os.WriteFile(p, []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := Apply("deepseek", opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Harness != "dsh" || res.Failures != 0 {
		t.Fatalf("alias apply: %+v", res)
	}
	b, _ := os.ReadFile(p)
	if !strings.Contains(string(b), "mine:") || !strings.Contains(string(b), "bansos:") {
		t.Errorf("dsh merge lost existing provider:\n%s", b)
	}
	if _, err := Undo("dsh", opts); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(p)
	if !strings.Contains(string(b), "mine:") || strings.Contains(string(b), "bansos") {
		t.Errorf("dsh undo wrong:\n%s", b)
	}
}

func Test9RouterSqliteLimitation(t *testing.T) {
	home := t.TempDir()
	t.Chdir(t.TempDir())
	opts := testOpts(home)
	sqlite := filepath.Join(home, ".9router/db/data.sqlite")
	if err := os.MkdirAll(filepath.Dir(sqlite), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sqlite, []byte("not a real db"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := Apply("9router", opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Failures != 0 {
		t.Errorf("sqlite limitation should not count as failure: %+v", res.Lines)
	}
	found := false
	for _, l := range res.Lines {
		if l.Kind == "error" && strings.Contains(l.Text, "data.sqlite") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected sqlite limitation line, got %v", res.Lines)
	}
	b, _ := os.ReadFile(filepath.Join(home, ".9router/db.json"))
	if !strings.Contains(string(b), "openai-compatible-chat-bansos") {
		t.Errorf("db.json not written:\n%s", b)
	}
}

func TestDaemonModelsFetch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"daemon-model","source":"kilo","name":"Daemon Model","context_window":123456,"max_tokens":7890,"reasoning":true}]}`))
	}))
	defer srv.Close()

	home := t.TempDir()
	t.Chdir(t.TempDir())
	opts := Options{BaseURL: srv.URL + "/v1", Home: home, JcodeHome: filepath.Join(home, ".jcode")}
	res, err := Apply("goose", opts)
	if err != nil {
		t.Fatal(err)
	}
	if !res.FromDaemon || res.DefaultModel != "daemon-model" {
		t.Fatalf("daemon fetch not used: %+v", res)
	}
	b, _ := os.ReadFile(filepath.Join(home, ".config/goose/custom_providers/bansos.json"))
	if !strings.Contains(string(b), `"context_limit": 123456`) {
		t.Errorf("daemon context window not carried:\n%s", b)
	}

	// daemon down: seeded fallback
	opts.BaseURL = "http://127.0.0.1:1/v1"
	res, err = Apply("aider", opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.FromDaemon || res.DefaultModel == "" {
		t.Errorf("seeded fallback wrong: %+v", res)
	}
}

func TestResolveTargetRelativeCandidate(t *testing.T) {
	home := t.TempDir()
	cwd := t.TempDir()
	t.Chdir(cwd)
	// ~/.aider.conf.yml missing but ./.aider.conf.yml exists (same ext): write there
	if err := os.WriteFile(filepath.Join(cwd, ".aider.conf.yml"), []byte("model: mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Apply("aider", testOpts(home)); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(cwd, ".aider.conf.yml"))
	if !strings.Contains(string(b), "model: mine") || !strings.Contains(string(b), "openai_api_base") {
		t.Errorf("relative candidate not used:\n%s", b)
	}
	if _, err := os.Stat(filepath.Join(home, ".aider.conf.yml")); err == nil {
		t.Error("home aider config created despite relative candidate")
	}
	if _, err := Undo("aider", testOpts(home)); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(cwd, ".aider.conf.yml"))
	if !strings.Contains(string(b), "model: mine") || strings.Contains(string(b), "openai_api_base") {
		t.Errorf("relative undo wrong:\n%s", b)
	}
}
