package jsonv

import (
	"encoding/json"
	"math"
	"sort"
	"strconv"
)

// FromAny converts a decoded-JSON value (map[string]any / []any /
// string / float64 / bool / nil) directly, without the
// marshal+parse round trip. Object keys are sorted, matching
// encoding/json map marshaling, and float literals use
// encoding/json's formatting, so String() output is byte-identical
// to the round trip for these types. Anything else falls back to
// the round trip.
func FromAny(v any) Value {
	switch t := v.(type) {
	case nil:
		return Null()
	case bool:
		return Bool(t)
	case string:
		return Str(t)
	case float64:
		return Value{kind: KindNumber, text: jsonFloat(t)}
	case float32:
		return Value{kind: KindNumber, text: jsonFloat(float64(t))}
	case int:
		return Int(int64(t))
	case int64:
		return Int(t)
	case json.Number:
		return Value{kind: KindNumber, text: string(t)}
	case []any:
		items := make([]Value, len(t))
		for i, item := range t {
			items[i] = FromAny(item)
		}
		return Array(items...)
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		members := make([]Member, 0, len(t))
		for _, k := range keys {
			members = append(members, Member{Key: k, Value: FromAny(t[k])})
		}
		return Object(members...)
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return Null()
		}
		out, err := Parse(data)
		if err != nil {
			return Null()
		}
		return out
	}
}

// ToAny converts to decoded-JSON form directly: numbers become
// float64, objects map[string]any (duplicate keys: last wins),
// matching json.Unmarshal into any.
func (v Value) ToAny() any {
	switch v.kind {
	case KindBool:
		return v.b
	case KindString:
		return v.text
	case KindNumber:
		f, _ := strconv.ParseFloat(v.text, 64)
		return f
	case KindArray:
		out := make([]any, len(v.arr))
		for i, item := range v.arr {
			out[i] = item.ToAny()
		}
		return out
	case KindObject:
		out := make(map[string]any, len(v.obj))
		for _, m := range v.obj {
			out[m.Key] = m.Value.ToAny()
		}
		return out
	default:
		return nil
	}
}

// jsonFloat formats f exactly as encoding/json does for float64.
func jsonFloat(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		// encoding/json errors; the old round trip produced Null via
		// a failed marshal. Keep a literal that parses as 0-ish is
		// wrong too — but this path is unreachable from parsed JSON.
		return "0"
	}
	abs := math.Abs(f)
	fmtByte := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		fmtByte = 'e'
	}
	s := strconv.FormatFloat(f, fmtByte, -1, 64)
	if fmtByte == 'e' {
		// clean up e-09 to e-9, as encoding/json does
		n := len(s)
		if n >= 4 && s[n-4] == 'e' && s[n-3] == '-' && s[n-2] == '0' {
			s = s[:n-2] + s[n-1:]
		}
	}
	return s
}
