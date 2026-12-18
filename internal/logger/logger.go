// Package logger is the daemon log writer, ported from src/logger.ts in
// jamesandrs/bansos-router.
//
// Only allowlisted field names are emitted, and any message or field value
// the secret guard flags is suppressed (replaced by its secret types), so a
// credential can never reach the log file through a log call. BANSOS_LOG=json
// switches to one JSON object per line; otherwise lines are
// "✓ [prefix] msg key=value ...".
package logger

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jamesandrs/bansos-router-go/internal/security"
)

// Level ordering mirrors LEVEL_ORDER in logger.ts.
var levelOrder = map[string]int{
	"debug": 10,
	"info":  20,
	"warn":  30,
	"error": 40,
}

// SAFE_FIELD_NAMES from logger.ts: the only field keys ever emitted.
var safeFieldNames = map[string]bool{
	"model":           true,
	"upstream":        true,
	"status":          true,
	"durationMs":      true,
	"inputTokens":     true,
	"outputTokens":    true,
	"finishReason":    true,
	"toolCalls":       true,
	"failoverBlocked": true,
	"dlpBlocked":      true,
	"dlpRedacted":     true,
	"redactions":      true,
	"secretType":      true,
	"secretTypes":     true,
	"attempt":         true,
	"attempts":        true,
	"from":            true,
	"to":              true,
	"fromUpstream":    true,
	"failoverFrom":    true,
	"stream":          true,
	"upstreamError":   true,
}

var secretTypes = map[string]bool{
	"openai_api_key":        true,
	"anthropic_api_key":     true,
	"github_pat":            true,
	"aws_access_key":        true,
	"private_key":           true,
	"ssh_private_key":       true,
	"credential_assignment": true,
}

// Options mirrors LoggerOptions in logger.ts.
type Options struct {
	// Level is "debug", "info", "warn" or "error"; empty means "info".
	Level string
	// JSON forces JSON lines; when false, BANSOS_LOG=json still enables it
	// only via New (NewWithOptions takes JSON as given, like createLogger
	// taking opts.json over the env default).
	JSON   bool
	Prefix string
	Out    io.Writer
}

// Logger writes levelled, secret-filtered log lines. A nil *Logger is a
// valid no-op logger, so callers may pass nil.
type Logger struct {
	level  string
	json   bool
	prefix string
	out    io.Writer
	mu     *sync.Mutex
}

// New creates a logger at info level, JSON when BANSOS_LOG=json, writing to
// out (os.Stdout when nil). Mirrors createLogger({prefix, out}).
func New(prefix string, out io.Writer) *Logger {
	return NewWithOptions(Options{
		Level:  "info",
		JSON:   os.Getenv("BANSOS_LOG") == "json",
		Prefix: prefix,
		Out:    out,
	})
}

// NewWithOptions mirrors createLogger(opts) exactly: JSON is taken as given
// (callers wanting the env default use New).
func NewWithOptions(opts Options) *Logger {
	level := opts.Level
	if _, ok := levelOrder[level]; !ok {
		level = "info"
	}
	out := opts.Out
	if out == nil {
		out = os.Stdout
	}
	return &Logger{
		level:  level,
		json:   opts.JSON,
		prefix: opts.Prefix,
		out:    out,
		mu:     &sync.Mutex{},
	}
}

// Child returns a logger with prefix replaced (not appended), matching
// logger.ts child(). Nil-safe.
func (l *Logger) Child(prefix string) *Logger {
	if l == nil {
		return nil
	}
	return &Logger{level: l.level, json: l.json, prefix: prefix, out: l.out, mu: l.mu}
}

func (l *Logger) Debug(msg string, fields map[string]any) { l.write("debug", msg, fields) }
func (l *Logger) Info(msg string, fields map[string]any)  { l.write("info", msg, fields) }
func (l *Logger) Warn(msg string, fields map[string]any)  { l.write("warn", msg, fields) }
func (l *Logger) Error(msg string, fields map[string]any) { l.write("error", msg, fields) }

func validatedSecretTypes(value any) []string {
	var values []any
	if arr, ok := value.([]any); ok {
		values = arr
	} else if arr, ok := value.([]string); ok {
		for _, s := range arr {
			values = append(values, s)
		}
	} else {
		values = []any{value}
	}
	out := []string{}
	for _, item := range values {
		if s, ok := item.(string); ok && secretTypes[s] {
			out = append(out, s)
		}
	}
	return out
}

// safeFields filters fields to the allowlist, suppressing any value the
// secret guard flags and collecting the detected secret types instead.
// Returns the safe fields plus their keys in render order (sorted, with
// secretTypes last as in logger.ts). Nil when nothing survives.
func safeFields(fields map[string]any, initialSecretTypes []string) (map[string]any, []string) {
	safe := map[string]any{}
	detected := map[string]bool{}
	for _, t := range initialSecretTypes {
		detected[t] = true
	}
	// sorted iteration for deterministic output; TS uses insertion order,
	// which a Go map cannot carry.
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := fields[key]
		if !safeFieldNames[key] {
			continue
		}
		if key == "secretType" || key == "secretTypes" {
			for _, t := range validatedSecretTypes(value) {
				detected[t] = true
			}
			continue
		}
		scan := security.Scan(value)
		if scan.Blocked {
			for _, t := range scan.SecretTypes {
				detected[t] = true
			}
			continue
		}
		safe[key] = value
	}
	order := make([]string, 0, len(safe)+1)
	for k := range safe {
		order = append(order, k)
	}
	sort.Strings(order)
	if len(detected) > 0 {
		types := make([]string, 0, len(detected))
		for t := range detected {
			types = append(types, t)
		}
		sort.Strings(types)
		safe["secretTypes"] = types
		order = append(order, "secretTypes")
	}
	if len(safe) == 0 {
		return nil, nil
	}
	return safe, order
}

func (l *Logger) write(level, msg string, fields map[string]any) {
	if l == nil {
		return
	}
	if levelOrder[level] < levelOrder[l.level] {
		return
	}
	messageScan := security.Scan(msg)
	safeMessage := msg
	if messageScan.Blocked {
		safeMessage = "sensitive log message suppressed"
	}
	filtered, order := safeFields(fields, messageScan.SecretTypes)

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.json {
		// {timestamp, level, msg, ...fields} with stable key order
		var b strings.Builder
		b.WriteString(`{"timestamp":`)
		writeJSONString(&b, time.Now().UTC().Format("2006-01-02T15:04:05.000Z"))
		b.WriteString(`,"level":`)
		writeJSONString(&b, level)
		b.WriteString(`,"msg":`)
		writeJSONString(&b, safeMessage)
		for _, k := range order {
			b.WriteByte(',')
			writeJSONString(&b, k)
			b.WriteByte(':')
			data, err := json.Marshal(filtered[k])
			if err != nil {
				data = []byte("null")
			}
			b.Write(data)
		}
		b.WriteString("}\n")
		_, _ = io.WriteString(l.out, b.String())
		return
	}
	tag := "✓"
	switch level {
	case "error":
		tag = "✗"
	case "warn":
		tag = "⚠"
	case "debug":
		tag = "·"
	}
	line := safeMessage
	if l.prefix != "" {
		line = "[" + l.prefix + "] " + safeMessage
	}
	_, _ = io.WriteString(l.out, tag+" "+line+renderFields(filtered, order)+"\n")
}

func writeJSONString(b *strings.Builder, s string) {
	data, _ := json.Marshal(s)
	b.Write(data)
}

// renderFields is the plain-mode " k=v k=v" suffix.
func renderFields(fields map[string]any, order []string) string {
	if len(fields) == 0 {
		return ""
	}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		parts = append(parts, k+"="+fmtValue(fields[k]))
	}
	return " " + strings.Join(parts, " ")
}

// fmtValue mirrors fmtValue in logger.ts: null, arrays comma-joined,
// objects JSON, everything else String(v).
func fmtValue(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case string:
		return t
	case bool:
		return strconv.FormatBool(t)
	case []any:
		parts := make([]string, len(t))
		for i, item := range t {
			parts[i] = fmtValue(item)
		}
		return strings.Join(parts, ",")
	case []string:
		return strings.Join(t, ",")
	case float64:
		return formatJSNumber(t)
	case float32:
		return formatJSNumber(float64(t))
	case int:
		return strconv.Itoa(t)
	case int64:
		return strconv.FormatInt(t, 10)
	case uint64:
		return strconv.FormatUint(t, 10)
	case json.Number:
		return t.String()
	default:
		if data, err := json.Marshal(v); err == nil {
			return string(data)
		}
		return fmt.Sprint(v)
	}
}

func formatJSNumber(f float64) string {
	if math.IsNaN(f) {
		return "NaN"
	}
	if math.IsInf(f, 1) {
		return "Infinity"
	}
	if math.IsInf(f, -1) {
		return "-Infinity"
	}
	if f == math.Trunc(f) && math.Abs(f) < 1e21 {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}
