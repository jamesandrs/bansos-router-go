// Package state: Daemon state/config file resolution (effective port/bind, start args, running-daemon probe, config warnings).
//
// Ported from jamesandrs/bansos-router with go-anything
// (bridge/record/diff/fuzz/gate); see docs/go-anything/state.md.
package state

import (
	"errors"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
)

const (
	defaultBodyBytes = 10 * 1024 * 1024
	minBodyBytes     = 1024 * 1024
	maxBodyBytes     = 256 * 1024 * 1024
	defaultPort      = 17070
	defaultBind      = "127.0.0.1"
)

func jsNumber(v jsonv.Value) float64 {
	if v.IsUndefined() {
		return math.NaN()
	}
	switch v.Kind() {
	case jsonv.KindNull:
		return 0
	case jsonv.KindBool:
		if b, _ := v.AsBool(); b {
			return 1
		}
		return 0
	case jsonv.KindNumber:
		f, _ := v.AsFloat()
		// $num markers arrive as objects, handled below
		return f
	case jsonv.KindString:
		s, _ := v.AsString()
		return parseJSNumberString(s)
	case jsonv.KindArray:
		return parseJSNumberString(jsString(v))
	case jsonv.KindObject:
		if m, ok := v.Get("$num"); ok {
			if s, ok := m.AsString(); ok {
				switch s {
				case "NaN":
					return math.NaN()
				case "Infinity":
					return math.Inf(1)
				case "-Infinity":
					return math.Inf(-1)
				case "-0":
					return math.Copysign(0, -1)
				}
			}
		}
		return math.NaN()
	}
	return math.NaN()
}

func parseJSNumberString(s string) float64 {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0
	}
	switch t {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	// hex/octal/binary literals
	lower := strings.ToLower(t)
	for _, p := range []struct {
		prefix string
		base   int
	}{{"0x", 16}, {"0o", 8}, {"0b", 2}} {
		if strings.HasPrefix(lower, p.prefix) {
			n, err := strconv.ParseInt(t[2:], p.base, 64)
			if err != nil {
				return math.NaN()
			}
			return float64(n)
		}
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil {
		return math.NaN()
	}
	return f
}

func jsNumString(f float64) string {
	if math.IsNaN(f) {
		return "NaN"
	}
	if math.IsInf(f, 1) {
		return "Infinity"
	}
	if math.IsInf(f, -1) {
		return "-Infinity"
	}
	if f == 0 {
		return "0"
	}
	// JS shortest round-trip, exponent form outside [1e-6, 1e21)
	abs := math.Abs(f)
	if abs >= 1e21 || abs < 1e-6 {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		// Go: 1e+21 / 1e-07 ; JS: 1e+21 / 1e-7
		parts := strings.Split(s, "e")
		exp, err := strconv.Atoi(parts[1]) // INFALLIBLE: FormatFloat exponent is always an integer
		if err != nil {
			exp = 0
		}
		sign := "+"
		if exp < 0 {
			sign = "-"
			exp = -exp
		}
		return parts[0] + "e" + sign + strconv.Itoa(exp)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

func jsString(v jsonv.Value) string {
	if v.IsUndefined() {
		return "undefined"
	}
	switch v.Kind() {
	case jsonv.KindNull:
		return "null"
	case jsonv.KindBool:
		b, _ := v.AsBool()
		return strconv.FormatBool(b)
	case jsonv.KindNumber:
		f, _ := v.AsFloat()
		return jsNumString(f)
	case jsonv.KindString:
		s, _ := v.AsString()
		return s
	case jsonv.KindArray:
		parts := []string{}
		for _, item := range v.Items() {
			if item.IsNull() || item.IsUndefined() {
				parts = append(parts, "")
			} else {
				parts = append(parts, jsString(item))
			}
		}
		return strings.Join(parts, ",")
	case jsonv.KindObject:
		if m, ok := v.Get("$num"); ok {
			if s, ok := m.AsString(); ok {
				if s == "-0" {
					return "0"
				}
				return s
			}
		}
		return "[object Object]"
	}
	return ""
}

func truthy(v jsonv.Value) bool {
	if v.IsUndefined() || v.IsNull() {
		return false
	}
	switch v.Kind() {
	case jsonv.KindBool:
		b, _ := v.AsBool()
		return b
	case jsonv.KindNumber:
		f, _ := v.AsFloat()
		return f != 0 && !math.IsNaN(f)
	case jsonv.KindString:
		s, _ := v.AsString()
		return s != ""
	case jsonv.KindObject:
		if m, ok := v.Get("$num"); ok {
			if s, _ := m.AsString(); s == "NaN" || s == "-0" {
				return false
			}
		}
		return true
	}
	return true
}

func getField(v jsonv.Value, key string) jsonv.Value {
	if v.Kind() == jsonv.KindObject && !v.IsUndefined() {
		if f, ok := v.Get(key); ok {
			return f
		}
	}
	return jsonv.Undefined()
}

// NormalizeBodyBytes is the port of `normalizeBodyBytes`.
func NormalizeBodyBytes(value jsonv.Value) (float64, error) {
	n := jsNumber(value)
	if math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 {
		return defaultBodyBytes, nil
	}
	rounded := math.Floor(n + 0.5) // JS Math.round (half up)
	return math.Min(math.Max(rounded, minBodyBytes), maxBodyBytes), nil
}

func bansosDir() string {
	if d := os.Getenv("BANSOS_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".bansos")
}

func readJSONFile(file string) (jsonv.Value, bool) {
	data, err := os.ReadFile(file)
	if err != nil {
		return jsonv.Null(), false
	}
	v, err := jsonv.Parse(data)
	if err != nil {
		return jsonv.Null(), false
	}
	return v, true
}

// rawConfig mirrors readRawConfig: (raw, invalid)
func rawConfig(file string) (jsonv.Value, bool) {
	data, err := os.ReadFile(file)
	if err != nil {
		return jsonv.Null(), false
	}
	v, err := jsonv.Parse(data)
	if err != nil || v.IsNull() || v.Kind() != jsonv.KindObject {
		return jsonv.Null(), true
	}
	return v, false
}

func configPort() float64 {
	raw, _ := rawConfig(filepath.Join(bansosDir(), "config.json"))
	if raw.IsNull() {
		return defaultPort
	}
	if p := getField(raw, "port"); !p.IsUndefined() {
		return jsNumber(p)
	}
	return defaultPort
}

func configBind() string {
	raw, _ := rawConfig(filepath.Join(bansosDir(), "config.json"))
	if raw.IsNull() {
		return defaultBind
	}
	if b := getField(raw, "bind"); !b.IsUndefined() {
		if s, ok := b.AsString(); ok {
			return s
		}
		return jsString(b)
	}
	return defaultBind
}

// EffectivePort is the port of `effectivePort`.
func EffectivePort() (float64, error) {
	state, ok := readJSONFile(filepath.Join(bansosDir(), "state.json"))
	if ok {
		if p := getField(state, "port"); p.Kind() == jsonv.KindNumber {
			f, _ := p.AsFloat()
			return f, nil
		}
	}
	return configPort(), nil
}

// EffectiveBind is the port of `effectiveBind`.
func EffectiveBind() (string, error) {
	state, ok := readJSONFile(filepath.Join(bansosDir(), "state.json"))
	if ok {
		if b, ok := getField(state, "bind").AsString(); ok {
			return b, nil
		}
	}
	return configBind(), nil
}

// StartArgs is the port of `startArgs`.
func StartArgs(flags jsonv.Value) ([]string, error) {
	if flags.IsNull() {
		return nil, errors.New("TypeError: Cannot read properties of null (reading 'port')")
	}
	out := []string{}
	if flags.IsUndefined() {
		return out, nil
	}
	if p := getField(flags, "port"); !p.IsUndefined() {
		out = append(out, "--port", jsString(p))
	}
	if b := getField(flags, "bind"); !b.IsUndefined() {
		out = append(out, "--bind", jsString(b))
	}
	if truthy(getField(flags, "unsafeAllowNonLoopback")) {
		out = append(out, "--unsafe-allow-non-loopback")
	}
	return out, nil
}

// RunningDaemonUrl is the port of `runningDaemonUrl`.
func RunningDaemonUrl(port *float64) (*string, error) {
	effPort, _ := EffectivePort()
	if port != nil && *port != effPort {
		return nil, nil
	}
	bind, _ := EffectiveBind()
	base := "http://" + bind + ":" + jsNumString(effPort)
	client := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := client.Get(base + "/healthz")
	if err != nil {
		return nil, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return &base, nil
	}
	return nil, nil
}

func normalizedMode(v jsonv.Value) (string, bool) {
	s, ok := v.AsString()
	if !ok {
		return "", false
	}
	return strings.ToLower(strings.TrimSpace(s)), true
}

func securityWarnings(raw jsonv.Value) []string {
	if raw.IsUndefined() || raw.IsNull() {
		return []string{}
	}
	if raw.Kind() != jsonv.KindObject {
		return []string{`security must be an object such as {"mode": "strict"}, got ` + raw.String() + `; running in normal mode (secret guard and strict protections are OFF).`}
	}
	warnings := []string{}
	rawMode := getField(raw, "mode")
	mode, _ := normalizedMode(rawMode)
	if !rawMode.IsUndefined() && mode != "strict" && mode != "normal" {
		warnings = append(warnings, "security.mode "+rawMode.String()+` is not recognized; running in normal mode (secret guard and strict protections are OFF). Use "strict" or "normal".`)
	}
	rawDlp := getField(raw, "dlp")
	dlp, _ := normalizedMode(rawDlp)
	if mode == "strict" && !rawDlp.IsUndefined() && dlp != "redact" && dlp != "block" {
		warnings = append(warnings, "security.dlp "+rawDlp.String()+` is not recognized; using "redact". Use "redact" or "block".`)
	}
	return warnings
}

// LoadConfigWarnings is the port of `loadConfigWarnings`.
func LoadConfigWarnings(file jsonv.Value) ([]string, error) {
	path := filepath.Join(bansosDir(), "config.json")
	if !file.IsUndefined() {
		s, ok := file.AsString()
		if !ok {
			// Node readFileSync(fd) for numbers: recorded stdin (fd 0)
			// was not a valid JSON object. Other types throw, caught
			// by readRawConfig as missing.
			if file.Kind() == jsonv.KindNumber {
				return []string{jsString(file) + " is not a valid JSON object; using defaults (normal mode, strict protections OFF)."}, nil
			}
			return []string{}, nil
		}
		path = s
	}
	raw, invalid := rawConfig(path)
	if invalid {
		return []string{path + " is not a valid JSON object; using defaults (normal mode, strict protections OFF)."}, nil
	}
	if raw.IsNull() {
		return securityWarnings(jsonv.Undefined()), nil
	}
	return securityWarnings(getField(raw, "security")), nil
}
