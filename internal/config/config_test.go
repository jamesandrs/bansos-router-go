package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestLoadMissingFileDefaults(t *testing.T) {
	cfg, invalid := Load(filepath.Join(t.TempDir(), "nope.json"))
	if invalid {
		t.Fatal("missing file must not be invalid")
	}
	if cfg.Port != 17070 || cfg.Bind != "127.0.0.1" || cfg.Retry != DefaultRetry {
		t.Fatalf("defaults wrong: %+v", cfg)
	}
	if cfg.Plugins.RTK.Enabled || cfg.Plugins.RTK.Level != "full" {
		t.Fatalf("rtk must default off/full (all plugins off): %+v", cfg.Plugins.RTK)
	}
	if cfg.Plugins.Caveman.Enabled || cfg.Plugins.Antislop.Enabled {
		t.Fatal("styles must default off")
	}
}

func TestLoadInvalidJSON(t *testing.T) {
	for _, body := range []string{"{nope", "[1,2]", "null", `"str"`} {
		cfg, invalid := Load(writeConfig(t, body))
		if !invalid {
			t.Fatalf("%s: want invalid", body)
		}
		if cfg.Port != 17070 {
			t.Fatalf("%s: want defaults, got port %d", body, cfg.Port)
		}
	}
}

func TestLoadFullConfig(t *testing.T) {
	cfg, invalid := Load(writeConfig(t, `{
		"port": 18080,
		"kiloApiKey": "  secret  ",
		"kiloModels": [" ~z-ai/glm-latest ", "", 42],
		"retry": {"maxRetries": 99, "maxTimeoutSeconds": -5},
		"combos": [
			{"name": "glm-first", "models": ["~z-ai/glm-latest:free", "big-pickle", "big-pickle"]},
			{"name": "GLM-FIRST", "models": ["dupe"]},
			{"name": "bad name!", "models": ["x"]},
			{"name": "empty", "models": []}
		],
		"plugins": {
			"rtk": {"enabled": true, "level": "ultra"},
			"caveman": {"enabled": true, "level": "lite"},
			"ponytail": {"enabled": true, "level": "mega"}
		},
		"security": {"mode": " Strict ", "dlp": "block", "allowCrossProviderFailover": true}
	}`))
	if invalid {
		t.Fatal("valid config marked invalid")
	}
	if cfg.Port != 18080 || cfg.KiloAPIKey != "secret" {
		t.Fatalf("port/key wrong: %+v", cfg)
	}
	if !reflect.DeepEqual(cfg.KiloModels, []string{"~z-ai/glm-latest"}) {
		t.Fatalf("kiloModels wrong: %v", cfg.KiloModels)
	}
	if cfg.Retry != (Retry{MaxRetries: 10, MaxTimeoutSeconds: 0}) {
		t.Fatalf("retry clamp wrong: %+v", cfg.Retry)
	}
	wantCombos := []Combo{{Name: "glm-first", Models: []string{"~z-ai/glm-latest:free", "big-pickle"}}}
	if !reflect.DeepEqual(cfg.Combos, wantCombos) {
		t.Fatalf("combos wrong: %+v", cfg.Combos)
	}
	if cfg.Plugins.RTK.Level != "ultra" || cfg.Plugins.Caveman.Level != "lite" ||
		!cfg.Plugins.Caveman.Enabled || !cfg.Plugins.Ponytail.Enabled ||
		cfg.Plugins.Ponytail.Level != "full" {
		t.Fatalf("plugins wrong: %+v", cfg.Plugins)
	}
	// strict mode forces cross-provider failover off
	if cfg.Security.Mode != "strict" || cfg.Security.DLP != "block" ||
		cfg.Security.AllowCrossProviderFailover {
		t.Fatalf("security wrong: %+v", cfg.Security)
	}
}

func TestNormalizeBodyBytes(t *testing.T) {
	cases := map[any]int64{
		nil:                       DefaultBodyBytes,
		"junk":                    DefaultBodyBytes,
		float64(0):                DefaultBodyBytes,
		float64(10):               MinBodyBytes,
		float64(1e12):             MaxBodyBytes,
		float64(20 * 1024 * 1024): 20 * 1024 * 1024,
	}
	for in, want := range cases {
		if got := NormalizeBodyBytes(in); got != want {
			t.Errorf("NormalizeBodyBytes(%v) = %d, want %d", in, got, want)
		}
	}
}

func TestWriteJSONAtomic(t *testing.T) {
	file := filepath.Join(t.TempDir(), "sub", "state.json")
	if err := WriteJSONAtomic(file, map[string]any{"port": 17070}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{\n  \"port\": 17070\n}\n" {
		t.Fatalf("unexpected content: %q", data)
	}
	info, _ := os.Stat(file)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
}
