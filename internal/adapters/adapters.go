// Package adapters: Harness adapter setup context/provider merging.
//
// Ported from jamesandrs/bansos-router with go-anything
// (bridge/record/diff/fuzz/gate); see docs/go-anything/adapters.md.
package adapters

import (
	"errors"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
)

// --- JS semantics helpers ---

func isNullish(v jsonv.Value) bool { return v.Kind() == jsonv.KindNull || v.IsUndefined() }

// unwrap resolves the $object marker: a plain object whose single key
// looked like a marker, sent wrapped.
func unwrap(v jsonv.Value) jsonv.Value {
	if v.Kind() == jsonv.KindObject && v.Len() == 1 {
		if inner, ok := v.Get("$object"); ok && inner.Kind() == jsonv.KindObject {
			return inner
		}
	}
	return v
}

func isNumMarker(v jsonv.Value) (string, bool) {
	if v.Kind() != jsonv.KindObject || v.Len() != 1 {
		return "", false
	}
	m, ok := v.Get("$num")
	if !ok {
		return "", false
	}
	s, ok := m.AsString()
	return s, ok
}

// prop is JS property access: null/undefined throw TypeError; primitives
// box (strings/arrays expose length; other props undefined).
func prop(v jsonv.Value, key string) (jsonv.Value, error) {
	if v.Kind() == jsonv.KindNull {
		return jsonv.Null(), errors.New("TypeError: Cannot read properties of null (reading '" + key + "')")
	}
	if v.IsUndefined() {
		return jsonv.Null(), errors.New("TypeError: Cannot read properties of undefined (reading '" + key + "')")
	}
	return propOr(v, key), nil
}

// propOr is prop for a receiver already known non-nullish.
func propOr(v jsonv.Value, key string) jsonv.Value {
	v = unwrap(v)
	if _, isNum := isNumMarker(v); isNum {
		return jsonv.Undefined()
	}
	if v.Kind() == jsonv.KindObject {
		if got, ok := v.Get(key); ok {
			return got
		}
		return jsonv.Undefined()
	}
	if key == "length" {
		switch v.Kind() {
		case jsonv.KindString:
			s, _ := v.AsString()
			return jsonv.Int(int64(len(utf16.Encode([]rune(s)))))
		case jsonv.KindArray:
			return jsonv.Int(int64(len(v.Items())))
		}
	}
	return jsonv.Undefined()
}

func truthy(v jsonv.Value) bool {
	if isNullish(v) {
		return false
	}
	if s, ok := isNumMarker(v); ok {
		return s != "NaN" && s != "-0"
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
	}
	return true
}

// isJSWS is the JS \s / trim whitespace set.
func isJSWS(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x00a0, 0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000, 0xfeff:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}

func trimJS(s string) string {
	return strings.TrimFunc(s, isJSWS)
}

// indentOf is line.length - line.trimStart().length, in UTF-16 units;
// every JS whitespace character is one unit.
func indentOf(line string) int {
	n := 0
	for _, r := range line {
		if !isJSWS(r) {
			break
		}
		n++
	}
	return n
}

var jsDecimalRe = regexp.MustCompile(`^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$`)

// parseJSNumberString is JS Number(string).
func parseJSNumberString(s string) float64 {
	t := trimJS(s)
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
			rest := t[2:]
			if rest == "" {
				return math.NaN()
			}
			n, err := strconv.ParseUint(rest, p.base, 64)
			if err != nil {
				// A huge literal still parses in JS; fall back to float.
				if f, ferr := strconv.ParseFloat("0x"+rest, 64); ferr == nil && p.base == 16 {
					return f
				}
				return math.NaN()
			}
			return float64(n)
		}
	}
	if !jsDecimalRe.MatchString(t) {
		return math.NaN()
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil {
		return math.NaN()
	}
	return f
}

// jsNumber is JS Number(v) / ToNumber.
func jsNumber(v jsonv.Value) float64 {
	if v.IsUndefined() {
		return math.NaN()
	}
	if s, ok := isNumMarker(v); ok {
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
	}
	return math.NaN()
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
		exp, err := strconv.Atoi(parts[1])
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

// jsString is JS ToString (template interpolation).
func jsString(v jsonv.Value) string {
	if v.IsUndefined() {
		return "undefined"
	}
	if s, ok := isNumMarker(v); ok {
		if s == "-0" {
			return "0"
		}
		return s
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
		return joinValues(v.Items(), ",")
	}
	return "[object Object]"
}

// joinValues is Array.prototype.join: null/undefined elements are "".
func joinValues(items []jsonv.Value, sep string) string {
	parts := make([]string, len(items))
	for i, item := range items {
		if !isNullish(item) {
			parts[i] = jsString(item)
		}
	}
	return strings.Join(parts, sep)
}

func isRef(v jsonv.Value) bool {
	if isNullish(v) {
		return false
	}
	if _, ok := isNumMarker(v); ok {
		return false
	}
	return v.Kind() == jsonv.KindArray || v.Kind() == jsonv.KindObject
}

// strictEq is JS === for values arriving as distinct JSON values:
// arrays/objects are never identical across positions.
func strictEq(a, b jsonv.Value) bool {
	if isRef(a) || isRef(b) {
		return false
	}
	if isNullish(a) || isNullish(b) {
		return (a.Kind() == jsonv.KindNull && b.Kind() == jsonv.KindNull) ||
			(a.IsUndefined() && b.IsUndefined())
	}
	_, aNum := isNumMarker(a)
	_, bNum := isNumMarker(b)
	if a.Kind() == jsonv.KindNumber || aNum || b.Kind() == jsonv.KindNumber || bNum {
		if !(a.Kind() == jsonv.KindNumber || aNum) || !(b.Kind() == jsonv.KindNumber || bNum) {
			return false
		}
		return jsNumber(a) == jsNumber(b) // NaN !== NaN; -0 === 0
	}
	if a.Kind() != b.Kind() {
		return false
	}
	switch a.Kind() {
	case jsonv.KindBool:
		x, _ := a.AsBool()
		y, _ := b.AsBool()
		return x == y
	case jsonv.KindString:
		x, _ := a.AsString()
		y, _ := b.AsString()
		return x == y
	}
	return false
}

// sameValueZero is Set.has / Array.includes equality (NaN matches NaN).
func sameValueZero(a, b jsonv.Value) bool {
	if strictEq(a, b) {
		return true
	}
	_, aNum := isNumMarker(a)
	_, bNum := isNumMarker(b)
	aIsNum := a.Kind() == jsonv.KindNumber || aNum
	bIsNum := b.Kind() == jsonv.KindNumber || bNum
	return aIsNum && bIsNum && math.IsNaN(jsNumber(a)) && math.IsNaN(jsNumber(b))
}

func member(key string, v jsonv.Value) jsonv.Member { return jsonv.Member{Key: key, Value: v} }

func typeErr(msg string) error { return errors.New("TypeError: " + msg) }

// --- dshMergeProviders ---

const jsWS = `[\t\n\v\f\r \x{00a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}]`
const jsNonWS = `[^\t\n\v\f\r \x{00a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}\x{feff}]`

var (
	dshEntryRe             = regexp.MustCompile(`^` + jsWS + `*-` + jsWS + `*(?:id|name):` + jsWS + `*['"]?(?:llm-pi-ai|@deepseek-ai/dsh-llm-pi-ai)['"]?` + jsWS + `*$`)
	dashRe                 = regexp.MustCompile(`^` + jsWS + `*-`)
	providersEmptyRe       = regexp.MustCompile(`^` + jsWS + `*providers:` + jsWS + `*(#[^\r\n\x{2028}\x{2029}]*)?$`)
	providersInlineRe      = regexp.MustCompile(`^` + jsWS + `*providers:` + jsWS + `*` + jsNonWS)
	bansosRe               = regexp.MustCompile(`^` + jsWS + `*bansos:`)
	startMarker, endMarker = "bansos-router:start", "bansos-router:end"
)

func dshProviderBlock(ctx jsonv.Value, indent int) ([]string, error) {
	pad := func(n int) string { return strings.Repeat(" ", indent+n) }
	modelsVal, err := prop(ctx, "models")
	if err != nil {
		return nil, err
	}
	length, err := prop(modelsVal, "length")
	if err != nil {
		return nil, err
	}
	var models []jsonv.Value
	if jsNumber(length) > 0 {
		if modelsVal.Kind() != jsonv.KindArray {
			return nil, typeErr("models.flatMap is not a function")
		}
		models = modelsVal.Items()
	} else {
		models = []jsonv.Value{jsonv.Object(member("id", propOr(ctx, "defaultModel")))}
	}
	out := []string{
		pad(0) + "bansos:",
		pad(2) + "displayName: Bansos Router",
		pad(2) + "api: openai-completions",
		pad(2) + "baseURL: " + jsString(propOr(ctx, "baseUrl")),
		pad(2) + "apiKeyEnv: BANSOS_API_KEY",
		pad(2) + "# dsh reads the key from the env or .credentials.yaml; the router checks none",
		pad(2) + "headers:",
		pad(4) + "x-bansos-client: dsh",
		pad(2) + "models:",
	}
	for _, m := range models {
		id, err := prop(m, "id")
		if err != nil {
			return nil, err
		}
		out = append(out, pad(4)+"- id: "+jsString(id))
		cw, err := prop(m, "contextWindow")
		if err != nil {
			return nil, err
		}
		if truthy(cw) {
			out = append(out, pad(6)+"contextWindow: "+jsString(cw))
		}
		mt, err := prop(m, "maxTokens")
		if err != nil {
			return nil, err
		}
		if truthy(mt) {
			out = append(out, pad(6)+"maxTokens: "+jsString(mt))
		}
		input, err := prop(m, "input")
		if err != nil {
			return nil, err
		}
		if !isNullish(input) && truthy(propOr(input, "length")) {
			if input.Kind() != jsonv.KindArray {
				return nil, typeErr("m.input.join is not a function")
			}
			out = append(out, pad(6)+"input: ["+joinValues(input.Items(), ", ")+"]")
		}
	}
	return out, nil
}

func statusOnly(status string) jsonv.Value {
	return jsonv.Object(member("status", jsonv.Str(status)))
}

// DshMergeProviders is the port of `dshMergeProviders` (src/adapters/index.ts:608).
func DshMergeProviders(content string, ctx jsonv.Value) (jsonv.Value, error) {
	lines := strings.Split(content, "\n")
	entryIdx := -1
	for i, l := range lines {
		if dshEntryRe.MatchString(l) {
			entryIdx = i
			break
		}
	}
	if entryIdx == -1 {
		return statusOnly("no-entry"), nil
	}
	entryIndent := indentOf(lines[entryIdx])

	entryEnd := len(lines)
	for i := entryIdx + 1; i < len(lines); i++ {
		line := lines[i]
		if trimJS(line) == "" {
			continue
		}
		if indentOf(line) <= entryIndent && dashRe.MatchString(line) {
			entryEnd = i
			break
		}
	}

	providersIdx := -1
	for i := entryIdx + 1; i < entryEnd; i++ {
		if providersEmptyRe.MatchString(lines[i]) {
			providersIdx = i
			break
		}
		if providersInlineRe.MatchString(lines[i]) {
			return statusOnly("manual"), nil
		}
	}
	if providersIdx == -1 {
		return statusOnly("manual"), nil
	}

	providersIndent := indentOf(lines[providersIdx])
	insertAt := providersIdx + 1
	for i := providersIdx + 1; i < entryEnd; i++ {
		line := lines[i]
		if trimJS(line) == "" {
			continue
		}
		if indentOf(line) <= providersIndent {
			break
		}
		if bansosRe.MatchString(line) {
			return statusOnly("present"), nil
		}
		insertAt = i + 1
	}

	indent := providersIndent + 2
	marker := strings.Repeat(" ", indent)
	block, err := dshProviderBlock(ctx, indent)
	if err != nil {
		return jsonv.Null(), err
	}
	insert := append([]string{marker + "# " + startMarker}, block...)
	insert = append(insert, marker+"# "+endMarker)
	merged := make([]string, 0, len(lines)+len(insert))
	merged = append(merged, lines[:insertAt]...)
	merged = append(merged, insert...)
	merged = append(merged, lines[insertAt:]...)
	return jsonv.Object(
		member("status", jsonv.Str("merged")),
		member("content", jsonv.Str(strings.Join(merged, "\n"))),
	), nil
}

// --- buildSetupContext ---

func compareModelsByCapacity(a, b jsonv.Value) float64 {
	bCtx := propOr(b, "contextWindow")
	aCtx := propOr(a, "contextWindow")
	if !strictEq(bCtx, aCtx) {
		return jsNumber(bCtx) - jsNumber(aCtx)
	}
	return jsNumber(propOr(b, "maxTokens")) - jsNumber(propOr(a, "maxTokens"))
}

var preferredDefaultModels = []string{"deepseek-v4.1-flash-free", "big-pickle"}

// pickSmartDefaultModel is the port of `pickSmartDefaultModel`
// (src/upstreams/types.ts:59) with its default fallback.
func pickSmartDefaultModel(models []jsonv.Value) (jsonv.Value, error) {
	valid := []jsonv.Value{}
	for _, m := range models {
		paid, err := prop(m, "paid")
		if err != nil {
			return jsonv.Null(), err
		}
		if truthy(paid) {
			continue
		}
		source, err := prop(m, "source")
		if err != nil {
			return jsonv.Null(), err
		}
		if src, ok := source.AsString(); ok && src == "combo" {
			continue
		}
		id, err := prop(m, "id")
		if err != nil {
			return jsonv.Null(), err
		}
		if isNullish(id) {
			kind := "undefined"
			if id.Kind() == jsonv.KindNull {
				kind = "null"
			}
			return jsonv.Null(), typeErr("Cannot read properties of " + kind + " (reading 'toLowerCase')")
		}
		s, ok := id.AsString()
		if !ok {
			return jsonv.Null(), typeErr("m.id.toLowerCase is not a function")
		}
		if strings.Contains(strings.ToLower(strings.ReplaceAll(s, "İ", "i̇")), "safety") {
			continue
		}
		valid = append(valid, m)
	}
	for _, want := range preferredDefaultModels {
		for _, m := range valid {
			if strictEq(propOr(m, "id"), jsonv.Str(want)) {
				return jsonv.Str(want), nil
			}
		}
	}
	byCapacity := func(list []jsonv.Value) []jsonv.Value {
		out := append([]jsonv.Value{}, list...)
		sort.SliceStable(out, func(i, j int) bool {
			c := compareModelsByCapacity(out[i], out[j])
			return !math.IsNaN(c) && c < 0
		})
		return out
	}
	reasoning := []jsonv.Value{}
	for _, m := range valid {
		if truthy(propOr(m, "reasoning")) {
			reasoning = append(reasoning, m)
		}
	}
	if len(reasoning) > 0 {
		return propOr(byCapacity(reasoning)[0], "id"), nil
	}
	if len(valid) > 0 {
		return propOr(byCapacity(valid)[0], "id"), nil
	}
	return jsonv.Str("big-pickle"), nil
}

func setupContext(baseUrl string, defaultModel jsonv.Value, models []jsonv.Value, specific bool) jsonv.Value {
	if models == nil {
		models = []jsonv.Value{}
	}
	return jsonv.Object(
		member("baseUrl", jsonv.Str(baseUrl)),
		member("defaultModel", defaultModel),
		member("models", jsonv.Array(models...)),
		member("specificModel", jsonv.Bool(specific)),
	)
}

func errorObject(msg string) jsonv.Value {
	return jsonv.Object(member("error", jsonv.Str(msg)))
}

func nullishOr(v jsonv.Value) jsonv.Value {
	if isNullish(v) {
		return jsonv.Array()
	}
	return v
}

// BuildSetupContext is the port of `buildSetupContext` (src/adapters/index.ts:729).
func BuildSetupContext(baseUrl string, pool []jsonv.Value, pick jsonv.Value) (jsonv.Value, error) {
	modelsPick, err := prop(pick, "models")
	if err != nil {
		return jsonv.Null(), err
	}
	ids := nullishOr(modelsPick)
	upstreamsPick, err := prop(pick, "upstreams")
	if err != nil {
		return jsonv.Null(), err
	}
	upstreams := nullishOr(upstreamsPick)
	idsLen, err := prop(ids, "length")
	if err != nil {
		return jsonv.Null(), err
	}
	upLen, err := prop(upstreams, "length")
	if err != nil {
		return jsonv.Null(), err
	}
	modelVal := propOr(pick, "model")
	if truthy(modelVal) {
		if jsNumber(idsLen) > 0 || jsNumber(upLen) > 0 {
			return errorObject("pick either one model or a model list, not both"), nil
		}
		return setupContext(baseUrl, modelVal, pool, true), nil
	}
	if strictEq(idsLen, jsonv.Int(0)) && strictEq(upLen, jsonv.Int(0)) {
		def, err := pickSmartDefaultModel(pool)
		if err != nil {
			return jsonv.Null(), err
		}
		return setupContext(baseUrl, def, pool, false), nil
	}
	known := []jsonv.Value{}
	for _, m := range pool {
		src, err := prop(m, "source")
		if err != nil {
			return jsonv.Null(), err
		}
		known = append(known, src)
	}
	if upstreams.Kind() != jsonv.KindArray {
		return jsonv.Null(), typeErr("upstreams.filter is not a function")
	}
	badUpstreams := []jsonv.Value{}
	for _, u := range upstreams.Items() {
		found := false
		for _, k := range known {
			if sameValueZero(k, u) {
				found = true
				break
			}
		}
		if !found {
			badUpstreams = append(badUpstreams, u)
		}
	}
	if len(badUpstreams) > 0 {
		return errorObject("no models from upstream: " + joinValues(badUpstreams, ", ")), nil
	}
	find := func(id jsonv.Value) (int, bool, error) {
		for i, m := range pool {
			mid, err := prop(m, "id")
			if err != nil {
				return 0, false, err
			}
			if strictEq(mid, id) {
				return i, true, nil
			}
		}
		suffix := "/" + jsString(id)
		for i, m := range pool {
			mid, err := prop(m, "id")
			if err != nil {
				return 0, false, err
			}
			if isNullish(mid) {
				kind := "undefined"
				if mid.Kind() == jsonv.KindNull {
					kind = "null"
				}
				return 0, false, typeErr("Cannot read properties of " + kind + " (reading 'endsWith')")
			}
			s, ok := mid.AsString()
			if !ok {
				return 0, false, typeErr("m.id.endsWith is not a function")
			}
			if strings.HasSuffix(s, suffix) {
				return i, true, nil
			}
		}
		return 0, false, nil
	}
	if ids.Kind() != jsonv.KindArray {
		return jsonv.Null(), typeErr("ids.filter is not a function")
	}
	missing := []jsonv.Value{}
	for _, id := range ids.Items() {
		_, ok, err := find(id)
		if err != nil {
			return jsonv.Null(), err
		}
		if !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return errorObject("unknown or unavailable model: " + joinValues(missing, ", ")), nil
	}
	// wanted: the found elements' ids, as a JS Set. A reference id matches
	// only the very element it came from.
	wantedIdx := map[int]bool{}
	wantedVals := []jsonv.Value{}
	for _, id := range ids.Items() {
		i, _, err := find(id)
		if err != nil {
			return jsonv.Null(), err
		}
		wantedIdx[i] = true
		if idVal := propOr(pool[i], "id"); !isRef(idVal) {
			wantedVals = append(wantedVals, idVal)
		}
	}
	models := []jsonv.Value{}
	for i, m := range pool {
		idVal, err := prop(m, "id")
		if err != nil {
			return jsonv.Null(), err
		}
		keep := false
		if isRef(idVal) {
			keep = wantedIdx[i]
		} else {
			for _, w := range wantedVals {
				if sameValueZero(w, idVal) {
					keep = true
					break
				}
			}
		}
		if !keep {
			src, err := prop(m, "source")
			if err != nil {
				return jsonv.Null(), err
			}
			if s, ok := upstreams.AsString(); ok {
				keep = strings.Contains(s, jsString(src))
			} else if upstreams.Kind() == jsonv.KindArray {
				for _, u := range upstreams.Items() {
					if sameValueZero(u, src) {
						keep = true
						break
					}
				}
			} else {
				return jsonv.Null(), typeErr("upstreams.includes is not a function")
			}
		}
		if keep {
			models = append(models, m)
		}
	}
	def, err := pickSmartDefaultModel(models)
	if err != nil {
		return jsonv.Null(), err
	}
	return setupContext(baseUrl, def, models, false), nil
}
