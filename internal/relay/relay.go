// Package relay: Relay egress state (load/add/remove, Vercel deploy stub).
//
// Ported from jamesandrs/bansos-router with go-anything
// (bridge/record/diff/fuzz/gate); see docs/go-anything/relay.md.
package relay

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
)

// jsKind classifies a wire value as the JS value it stands for: marker
// objects ($undefined, $num, $utf16) are the undefined / number / string
// they encode, not plain objects.
func isUndefined(v jsonv.Value) bool { return v.IsUndefined() }

func isNull(v jsonv.Value) bool { return v.IsNull() }

// markerKey returns the wire marker a one-member object stands for, or ""
// for a plain object.
func markerKey(v jsonv.Value) string {
	if v.Kind() != jsonv.KindObject {
		return ""
	}
	members := v.Members()
	if len(members) != 1 {
		return ""
	}
	switch members[0].Key {
	case "$undefined", "$num", "$bigint", "$utf16", "$map", "$set", "$date", "$bytes", "$buffer", "$typed", "$object":
		return members[0].Key
	}
	return ""
}

func isNumMarker(v jsonv.Value) bool { return markerKey(v) == "$num" }

// stringValue returns the JS string a value stands for, if it is one.
func stringValue(v jsonv.Value) (string, bool) {
	if s, ok := v.AsString(); ok {
		return s, true
	}
	if markerKey(v) == "$utf16" {
		s, err := jsonv.String(v)
		return s, err == nil
	}
	return "", false
}

// getProp is JS `v[key]` for the keys this unit reads: null and undefined
// throw, plain objects look the key up, everything else (arrays, strings,
// numbers, booleans, marker values) has no such property.
func getProp(v jsonv.Value, key string) (jsonv.Value, error) {
	if isNull(v) {
		return jsonv.Undefined(), errors.New("TypeError: Cannot read properties of null (reading '" + key + "')")
	}
	if isUndefined(v) {
		return jsonv.Undefined(), errors.New("TypeError: Cannot read properties of undefined (reading '" + key + "')")
	}
	if v.Kind() == jsonv.KindObject && markerKey(v) == "$object" {
		if inner, ok := v.Get("$object"); ok {
			v = inner
		}
	}
	if v.Kind() == jsonv.KindObject && markerKey(v) == "" {
		if field, ok := v.Get(key); ok {
			return field, nil
		}
	}
	return jsonv.Undefined(), nil
}

// truthy is JS Boolean(v).
func truthy(v jsonv.Value) bool {
	if isNull(v) || isUndefined(v) {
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
		if isNumMarker(v) {
			f, _ := v.AsFloat()
			return f != 0 && !math.IsNaN(f)
		}
		if s, ok := stringValue(v); ok {
			return s != ""
		}
		return true
	}
	return true
}

// jsTrim is JS String.prototype.trim: WhiteSpace and line terminators,
// including U+FEFF, which Go's strings.TrimSpace leaves alone.
func jsTrim(s string) string {
	return strings.Trim(s, "\t\n\v\f\r \u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff")
}

// relaysArray resolves `state.relays.<method>`: it throws as JS does when
// state or relays is null/undefined, or relays has no such method.
func relaysArray(state jsonv.Value, method string) ([]jsonv.Value, error) {
	relays, err := getProp(state, "relays")
	if err != nil {
		return nil, err
	}
	if isNull(relays) {
		return nil, errors.New("TypeError: Cannot read properties of null (reading '" + method + "')")
	}
	if isUndefined(relays) {
		return nil, errors.New("TypeError: Cannot read properties of undefined (reading '" + method + "')")
	}
	if relays.Kind() != jsonv.KindArray {
		return nil, errors.New("TypeError: state.relays." + method + " is not a function")
	}
	return relays.Items(), nil
}

// entryURL is `r.url` inside the some/filter callbacks.
func entryURL(entry jsonv.Value) (jsonv.Value, error) {
	return getProp(entry, "url")
}

// strictEqString is `v === s` for a JS string s.
func strictEqString(v jsonv.Value, s string) bool {
	got, ok := stringValue(v)
	return ok && got == s
}

func bansosDir() string {
	if d := os.Getenv("BANSOS_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".bansos")
}

// normalizeParsed rewrites a parsed JSON value the way JSON.parse leaves it
// in a JS object: duplicate keys keep their first position and last value,
// and canonical array-index keys come first in ascending order.
func normalizeParsed(v jsonv.Value) jsonv.Value {
	switch v.Kind() {
	case jsonv.KindArray:
		items := make([]jsonv.Value, 0, len(v.Items()))
		for _, item := range v.Items() {
			items = append(items, normalizeParsed(item))
		}
		return jsonv.Array(items...)
	case jsonv.KindObject:
		var order []string
		vals := map[string]jsonv.Value{}
		for _, m := range v.Members() {
			if _, seen := vals[m.Key]; !seen {
				order = append(order, m.Key)
			}
			vals[m.Key] = normalizeParsed(m.Value)
		}
		var indices, rest []string
		for _, k := range order {
			if isArrayIndex(k) {
				indices = append(indices, k)
			} else {
				rest = append(rest, k)
			}
		}
		sort.Slice(indices, func(i, j int) bool {
			a, _ := strconv.ParseUint(indices[i], 10, 32)
			b, _ := strconv.ParseUint(indices[j], 10, 32)
			return a < b
		})
		members := make([]jsonv.Member, 0, len(order))
		for _, k := range append(indices, rest...) {
			members = append(members, jsonv.Member{Key: k, Value: vals[k]})
		}
		return jsonv.Object(members...)
	}
	return v
}

func isArrayIndex(k string) bool {
	if k == "" || (len(k) > 1 && k[0] == '0') {
		return false
	}
	n, err := strconv.ParseUint(k, 10, 32)
	return err == nil && n < 4294967295 && strconv.FormatUint(n, 10) == k
}

// LoadRelayState is the port of `loadRelayState` (src/relay/egress.ts:22).
// It reads $BANSOS_DIR/relay-state.json (default ~/.bansos), as
// readJson(RELAY_STATE_FILE) does: any read or parse failure is null.
func LoadRelayState() (jsonv.Value, error) {
	s := jsonv.Null()
	if data, err := os.ReadFile(filepath.Join(bansosDir(), "relay-state.json")); err == nil {
		if parsed, err := jsonv.Parse(data); err == nil {
			s = normalizeParsed(parsed)
		}
	}
	// s?.enabled / s?.url / s?.relays: null short-circuits, other
	// non-objects simply have no such properties.
	enabled, url, relays := false, "", jsonv.Array()
	if !isNull(s) {
		if field, err := getProp(s, "enabled"); err == nil {
			enabled = truthy(field)
		}
		if field, err := getProp(s, "url"); err == nil {
			if text, ok := stringValue(field); ok {
				url = text
			}
		}
		if field, err := getProp(s, "relays"); err == nil && field.Kind() == jsonv.KindArray {
			relays = field
		}
	}
	return jsonv.Object(
		jsonv.Member{Key: "enabled", Value: jsonv.Bool(enabled)},
		jsonv.Member{Key: "url", Value: jsonv.Str(url)},
		jsonv.Member{Key: "relays", Value: relays},
	), nil
}

// AddRelay is the port of `addRelay` (src/relay/egress.ts:68).
func AddRelay(state jsonv.Value, url string, label *string) (jsonv.Value, error) {
	clean := jsTrim(url)
	if clean == "" {
		return state, nil
	}
	relays, err := relaysArray(state, "some")
	if err != nil {
		return jsonv.Null(), err
	}
	for _, entry := range relays {
		entryURLValue, err := entryURL(entry)
		if err != nil {
			return jsonv.Null(), err
		}
		if strictEqString(entryURLValue, clean) {
			return state, nil
		}
	}
	labelValue := jsonv.Undefined()
	if label != nil {
		labelValue = jsonv.Str(*label)
	}
	addedAt := time.UnixMilli(int64(float64(time.Now().UnixMilli()))).UTC().Format("2006-01-02T15:04:05.000") + "Z"
	items := make([]jsonv.Value, 0, len(relays)+1)
	items = append(items, relays...)
	items = append(items, jsonv.Object(
		jsonv.Member{Key: "url", Value: jsonv.Str(clean)},
		jsonv.Member{Key: "label", Value: labelValue},
		jsonv.Member{Key: "addedAt", Value: jsonv.Str(addedAt)},
	))
	return state.With("relays", jsonv.Array(items...)), nil
}

// RemoveRelay is the port of `removeRelay` (src/relay/egress.ts:73).
func RemoveRelay(state *jsonv.Value, url string) (jsonv.Value, error) {
	relays, err := relaysArray(*state, "filter")
	if err != nil {
		return jsonv.Null(), err
	}
	kept := []jsonv.Value{}
	for _, entry := range relays {
		entryURLValue, err := entryURL(entry)
		if err != nil {
			return jsonv.Null(), err
		}
		if !strictEqString(entryURLValue, url) {
			kept = append(kept, entry)
		}
	}
	next := state.With("relays", jsonv.Array(kept...))
	current, err := getProp(*state, "url")
	if err != nil {
		return jsonv.Null(), err
	}
	if strictEqString(current, url) {
		next = next.With("url", jsonv.Str(""))
	}
	*state = next
	return next, nil
}

// DeployVercelRelay is the port of `deployVercelRelay` (src/relay/vercel.ts:5).
func DeployVercelRelay(token string, projectName *string) (jsonv.Value, error) {
	return jsonv.Null(), errors.New("Error: TODO(M4): deployVercelRelay not implemented")
}
