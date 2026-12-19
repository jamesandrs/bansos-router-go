// Package ratelimit: Per-key sliding-window rate limiter.
//
// Ported from jamesandrs/bansos-router with go-anything
// (bridge/record/diff/fuzz/gate); see docs/go-anything/ratelimit.md.
package ratelimit

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
	"time"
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
	abs := math.Abs(f)
	if abs >= 1e21 || abs < 1e-6 {
		s := strconv.FormatFloat(f, 'e', -1, 64)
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

// JS `a + b`: string concat if either primitive is a string (arrays
// stringify), else numeric addition.
func jsAdd(a, b jsonv.Value) jsonv.Value {
	aStr := a.Kind() == jsonv.KindString || a.Kind() == jsonv.KindArray
	bStr := b.Kind() == jsonv.KindString || b.Kind() == jsonv.KindArray
	if aStr || bStr {
		return jsonv.Str(jsString(a) + jsString(b))
	}
	return jsonv.Float(jsNumber(a) + jsNumber(b))
}

// RateLimiter is the port of class `RateLimiter`.
type RateLimiter struct {
	mu   sync.Mutex
	opts jsonv.Value
	hits map[string][]jsonv.Value
}

// NewRateLimiter is the port of the constructor of `RateLimiter`.
func NewRateLimiter(opts jsonv.Value) (*RateLimiter, error) {
	return &RateLimiter{opts: opts, hits: map[string][]jsonv.Value{}}, nil
}

func (r *RateLimiter) optField(key string) (jsonv.Value, error) {
	if r.opts.IsNull() {
		return jsonv.Null(), errors.New("TypeError: Cannot read properties of null (reading '" + key + "')")
	}
	if r.opts.IsUndefined() {
		return jsonv.Null(), errors.New("TypeError: Cannot read properties of undefined (reading '" + key + "')")
	}
	if r.opts.Kind() == jsonv.KindObject {
		if f, ok := r.opts.Get(key); ok {
			return f, nil
		}
	}
	return jsonv.Undefined(), nil
}

func nowValue(now jsonv.Value) jsonv.Value {
	if now.IsUndefined() {
		return jsonv.Float(float64(time.Now().UnixMilli()))
	}
	return now
}

func (r *RateLimiter) recent(key string, windowStart float64) []jsonv.Value {
	recent := []jsonv.Value{}
	for _, t := range r.hits[key] {
		if jsNumber(t) > windowStart {
			recent = append(recent, t)
		}
	}
	return recent
}

// Check is the port of `RateLimiter.check`.
func (r *RateLimiter) Check(key string, now jsonv.Value) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	limit, err := r.optField("limit")
	if err != nil {
		return false, err
	}
	if jsNumber(limit) <= 0 {
		return true, nil
	}
	windowMs, err := r.optField("windowMs")
	if err != nil {
		return false, err
	}
	now = nowValue(now)
	windowStart := jsNumber(now) - jsNumber(windowMs)
	recent := r.recent(key, windowStart)
	if float64(len(recent)) >= jsNumber(limit) {
		r.hits[key] = recent
		return false, nil
	}
	recent = append(recent, now)
	r.hits[key] = recent
	return true, nil
}

// RetryAfterMs is the port of `RateLimiter.retryAfterMs`.
func (r *RateLimiter) RetryAfterMs(key string, now jsonv.Value) (float64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	limit, err := r.optField("limit")
	if err != nil {
		return 0, err
	}
	if jsNumber(limit) <= 0 {
		return 0, nil
	}
	windowMs, err := r.optField("windowMs")
	if err != nil {
		return 0, err
	}
	now = nowValue(now)
	recent := r.recent(key, jsNumber(now)-jsNumber(windowMs))
	if float64(len(recent)) < jsNumber(limit) {
		return 0, nil
	}
	idx := float64(len(recent)) - jsNumber(limit)
	if idx != math.Trunc(idx) || idx < 0 || idx >= float64(len(recent)) {
		return 0, nil
	}
	oldest := recent[int(idx)]
	result := jsNumber(jsAdd(oldest, windowMs)) - jsNumber(now)
	return math.Max(0, result), nil
}

// Reset is the port of `RateLimiter.reset`.
func (r *RateLimiter) Reset() error {
	r.hits = map[string][]jsonv.Value{}
	return nil
}
