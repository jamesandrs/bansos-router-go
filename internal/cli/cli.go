// Package cli: CLI setup file writers (JSONC/TOML/YAML block edits, harness status).
//
// Ported from jamesandrs/bansos-router with go-anything
// (bridge/record/diff/fuzz/gate); see docs/go-anything/cli.md.
package cli

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/jamesandrs/bansos-router-go/internal/jsonv"
)

// ---------- JS string helpers ----------

func isJSSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x00a0, 0xfeff, 0x1680,
		0x2000, 0x2001, 0x2002, 0x2003, 0x2004, 0x2005, 0x2006, 0x2007,
		0x2008, 0x2009, 0x200a, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000:
		return true
	}
	return false
}

func trimJS(s string, left, right bool) string {
	if left {
		s = strings.TrimLeftFunc(s, isJSSpace)
	}
	if right {
		s = strings.TrimRightFunc(s, isJSSpace)
	}
	return s
}
func trimEndJS(s string) string   { return trimJS(s, false, true) }
func trimStartJS(s string) string { return trimJS(s, true, false) }
func trimBothJS(s string) string  { return trimJS(s, true, true) }

// jsNumString is JS Number::toString (and JSON.stringify's number form).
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
			exp = 0 // INFALLIBLE: FormatFloat exponent is an integer
		}
		sign := "+"
		if exp < 0 {
			sign, exp = "-", -exp
		}
		return parts[0] + "e" + sign + strconv.Itoa(exp)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// jsStringValue is JS String(v) for a wire value.
func jsStringValue(v jsonv.Value) string {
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
		parts := make([]string, len(v.Items()))
		for i, item := range v.Items() {
			if item.IsNull() || item.IsUndefined() {
				parts[i] = ""
			} else {
				parts[i] = jsStringValue(item)
			}
		}
		return strings.Join(parts, ",")
	case jsonv.KindObject:
		if f, ok := v.AsFloat(); ok {
			// $num marker
			if _, isNum := v.Get("$num"); isNum {
				return jsNumString(f)
			}
		}
		if units, ok := jsonv.StringUnits(v); ok {
			return unitsToJSString(units)
		}
		return "[object Object]"
	}
	return ""
}

// unitsToJSString keeps lone surrogates as CESU-8 bytes in the Go string.
func unitsToJSString(units []uint16) string {
	var b strings.Builder
	for i := 0; i < len(units); i++ {
		u := units[i]
		if u >= 0xd800 && u < 0xdc00 && i+1 < len(units) && units[i+1] >= 0xdc00 && units[i+1] < 0xe000 {
			b.WriteRune(utf16.DecodeRune(rune(u), rune(units[i+1])))
			i++
		} else if u >= 0xd800 && u < 0xe000 {
			b.WriteString(encodeWTF8(rune(u)))
		} else {
			b.WriteRune(rune(u))
		}
	}
	return b.String()
}

func jsUnits(s string) []uint16 {
	var units []uint16
	for _, r := range decodeWTF8(s) {
		if r >= 0x10000 {
			a, b := utf16.EncodeRune(r)
			units = append(units, uint16(a), uint16(b))
		} else {
			units = append(units, uint16(r))
		}
	}
	return units
}

// includesJS is JS String.includes over UTF-16 code units (lone-surrogate needles match).
func includesJS(haystack, needle string) bool {
	if needle == "" {
		return true
	}
	h, n := jsUnits(haystack), jsUnits(needle)
	if len(n) > len(h) {
		return false
	}
	for i := 0; i+len(n) <= len(h); i++ {
		match := true
		for j := range n {
			if h[i+j] != n[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func typeErr(msg string) error { return errors.New("TypeError: " + msg) }

// propValue is JS v[key]; null/undefined throw.
func propValue(v jsonv.Value, key string) (jsonv.Value, error) {
	if v.IsNull() {
		return jsonv.Value{}, typeErr("Cannot read properties of null (reading '" + key + "')")
	}
	if v.IsUndefined() {
		return jsonv.Value{}, typeErr("Cannot read properties of undefined (reading '" + key + "')")
	}
	switch v.Kind() {
	case jsonv.KindObject:
		if got, ok := v.Get(key); ok {
			return got, nil
		}
	case jsonv.KindArray:
		if key == "length" {
			return jsonv.Int(int64(len(v.Items()))), nil
		}
		if i, err := strconv.Atoi(key); err == nil && strconv.Itoa(i) == key && i >= 0 && i < len(v.Items()) {
			return v.Items()[i], nil
		}
	case jsonv.KindString:
		s, _ := v.AsString()
		units := jsonv.Units(s)
		if key == "length" {
			return jsonv.Int(int64(len(units))), nil
		}
		if i, err := strconv.Atoi(key); err == nil && strconv.Itoa(i) == key && i >= 0 && i < len(units) {
			return jsonv.UTF16String(units[i : i+1]), nil
		}
	}
	return jsonv.Undefined(), nil
}

// markerPair reads markers[0] and markers[1] as JS strings (includes/template coercion).
func markerPair(markers jsonv.Value) (string, string, error) {
	start, end, _, _, err := markerPairJoin(markers)
	return start, end, err
}

// markerPairJoin also returns the Array.join forms (null/undefined become "").
func markerPairJoin(markers jsonv.Value) (string, string, string, string, error) {
	a, err := propValue(markers, "0")
	if err != nil {
		return "", "", "", "", err
	}
	b, err := propValue(markers, "1")
	if err != nil {
		return "", "", "", "", err
	}
	join := func(v jsonv.Value) string {
		if v.IsNull() || v.IsUndefined() {
			return ""
		}
		return jsStringValue(v)
	}
	return jsStringValue(a), jsStringValue(b), join(a), join(b), nil
}

func findBlock(lines []string, start, end string) (int, int, bool) {
	si, ei := -1, -1
	for i, l := range lines {
		if si == -1 && includesJS(l, start) {
			si = i
		}
		if ei == -1 && includesJS(l, end) {
			ei = i
		}
	}
	if si == -1 || ei == -1 || ei < si {
		return 0, 0, false
	}
	return si, ei, true
}

func markerBlock(content, start, end string) string {
	if includesJS(content, start) {
		return trimEndJS(content) + "\n"
	}
	return start + "\n" + trimEndJS(content) + "\n" + end + "\n"
}

func removeBlockStr(existing, start, end string) string {
	lines := strings.Split(existing, "\n")
	si, ei, ok := findBlock(lines, start, end)
	if !ok {
		return existing
	}
	head := trimEndJS(strings.Join(lines[:si], "\n"))
	tail := strings.Join(lines[ei+1:], "\n")
	// replace(/^[ \t]*\n/, "")
	if i := strings.Index(tail, "\n"); i >= 0 && strings.Trim(tail[:i], " \t") == "" {
		tail = tail[i+1:]
	}
	parts := []string{}
	if head != "" {
		parts = append(parts, head)
	}
	if tail != "" {
		parts = append(parts, tail)
	}
	return strings.Join(parts, "\n\n") + "\n"
}

// ---------- regex-shaped line tests (JS \s, $, . semantics) ----------

func startsBracket(line string) bool { // /^\s*\[/
	return strings.HasPrefix(trimStartJS(line), "[")
}

const (
	tomlRootTag = "# bansos-router"
	tomlPrevTag = "# bansos-router-prev: "
)

func tomlTagged(line string) bool { // /#\s*bansos-router\s*$/
	t := trimEndJS(line)
	if !strings.HasSuffix(t, "bansos-router") {
		return false
	}
	rest := trimEndJS(t[:len(t)-len("bansos-router")])
	return strings.HasSuffix(rest, "#")
}

func tomlKeyMatch(line, key string) bool { // /^\s*<key>\s*=/
	s := trimStartJS(line)
	if !strings.HasPrefix(s, key) {
		return false
	}
	return strings.HasPrefix(trimStartJS(s[len(key):]), "=")
}

func headerName(line string) (string, bool) { // /^\s*\[([^\]]+)\]\s*$/
	t := trimBothJS(line)
	if len(t) < 3 || t[0] != '[' || t[len(t)-1] != ']' {
		return "", false
	}
	inner := t[1 : len(t)-1]
	if inner == "" || strings.Contains(inner, "]") {
		return "", false
	}
	return inner, true
}

func collapseBlankLines(s string) string { // /\n{3,}/g -> "\n\n"
	var b strings.Builder
	run := 0
	for _, r := range s {
		if r == '\n' {
			run++
			if run <= 2 {
				b.WriteRune(r)
			}
		} else {
			run = 0
			b.WriteRune(r)
		}
	}
	return b.String()
}

func splitEqKey(line string) string { // line.split("=", 1)[0]
	if i := strings.Index(line, "="); i >= 0 {
		return line[:i]
	}
	return line
}

// ---------- JSON value model (JS object key order, __proto__, numbers) ----------

type jval struct {
	kind byte // n null, u undefined, b bool, d number, s string, a array, o object, f function-ish builtin
	b    bool
	num  float64
	str  string
	arr  []*jval
	obj  *jobj
}

type jobj struct {
	keys  []string
	vals  map[string]*jval
	proto *jobj
}

var objectProto = &jobj{vals: map[string]*jval{}}

func newJObj() *jobj { return &jobj{vals: map[string]*jval{}, proto: objectProto} }

func (o *jobj) setOwn(k string, v *jval) {
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = v
}

func (o *jobj) deleteOwn(k string) {
	if _, ok := o.vals[k]; !ok {
		return
	}
	delete(o.vals, k)
	for i, key := range o.keys {
		if key == k {
			o.keys = append(o.keys[:i], o.keys[i+1:]...)
			break
		}
	}
}

func isArrayIndexKey(k string) (uint32, bool) {
	if k == "" || (len(k) > 1 && k[0] == '0') {
		return 0, false
	}
	n, err := strconv.ParseUint(k, 10, 32)
	if err != nil || n >= 4294967295 || strconv.FormatUint(n, 10) != k {
		return 0, false
	}
	return uint32(n), true
}

// orderedKeys is JS own-key order: array indices ascending, then insertion order.
func (o *jobj) orderedKeys() []string {
	var idx []string
	var rest []string
	for _, k := range o.keys {
		if _, ok := isArrayIndexKey(k); ok {
			idx = append(idx, k)
		} else {
			rest = append(rest, k)
		}
	}
	sort.Slice(idx, func(i, j int) bool {
		a, _ := isArrayIndexKey(idx[i])
		b, _ := isArrayIndexKey(idx[j])
		return a < b
	})
	return append(idx, rest...)
}

var jNull = &jval{kind: 'n'}
var jUndef = &jval{kind: 'u'}
var jFunc = &jval{kind: 'f'}

// getProp is JS v[key] for a JSON-shaped value (no throw on primitives; caller checks null).
func getProp(v *jval, key string) *jval {
	switch v.kind {
	case 'o':
		if got, ok := v.obj.vals[key]; ok {
			return got
		}
		if key == "__proto__" {
			if v.obj.proto == nil {
				return jNull
			}
			return &jval{kind: 'o', obj: v.obj.proto}
		}
		if v.obj.proto != nil {
			if got, ok := v.obj.proto.vals[key]; ok {
				return got
			}
		}
		switch key {
		case "constructor", "toString", "valueOf", "hasOwnProperty", "isPrototypeOf",
			"propertyIsEnumerable", "toLocaleString", "__defineGetter__", "__defineSetter__",
			"__lookupGetter__", "__lookupSetter__":
			return jFunc
		}
	case 'a':
		if key == "length" {
			return &jval{kind: 'd', num: float64(len(v.arr))}
		}
		if i, ok := isArrayIndexKey(key); ok && int(i) < len(v.arr) {
			return v.arr[i]
		}
		if key == "__proto__" {
			return &jval{kind: 'o', obj: objectProto}
		}
	case 's':
		units := utf16.Encode([]rune(v.str))
		if key == "length" {
			return &jval{kind: 'd', num: float64(len(units))}
		}
		if i, ok := isArrayIndexKey(key); ok && int(i) < len(units) {
			return &jval{kind: 's', str: string(utf16.Decode(units[i : i+1]))}
		}
	}
	return jUndef
}

func setProp(v *jval, key string, val *jval) error {
	switch v.kind {
	case 'o':
		if key == "__proto__" {
			if _, own := v.obj.vals[key]; !own {
				switch val.kind {
				case 'o':
					v.obj.proto = val.obj
				case 'a':
					// array prototype: only __proto__ reads observe it; keep object proto
				case 'n':
					v.obj.proto = nil
				}
				return nil
			}
		}
		v.obj.setOwn(key, val)
		return nil
	case 'a':
		if key == "length" {
			if val.kind == 'd' && val.num >= 0 && val.num == math.Trunc(val.num) && val.num <= 4294967295 {
				n := int(val.num)
				for len(v.arr) < n {
					v.arr = append(v.arr, jNull)
				}
				v.arr = v.arr[:n]
			}
			return nil
		}
		if i, ok := isArrayIndexKey(key); ok {
			for len(v.arr) <= int(i) {
				v.arr = append(v.arr, jNull)
			}
			v.arr[i] = val
		}
		return nil
	case 'n', 'u':
		return typeErr("Cannot set properties of null (setting '" + key + "')")
	default:
		return typeErr("Cannot create property '" + key + "' on " + jTypeName(v))
	}
}

func jTypeName(v *jval) string {
	switch v.kind {
	case 's':
		return "string '" + v.str + "'"
	case 'd':
		return "number '" + jsNumString(v.num) + "'"
	case 'b':
		return "boolean '" + strconv.FormatBool(v.b) + "'"
	}
	return "object"
}

// entriesOf is Object.entries(v).
func entriesOf(v *jval) ([]string, error) {
	switch v.kind {
	case 'o':
		return v.obj.orderedKeys(), nil
	case 'a':
		keys := make([]string, len(v.arr))
		for i := range v.arr {
			keys[i] = strconv.Itoa(i)
		}
		return keys, nil
	case 's':
		units := utf16.Encode([]rune(v.str))
		keys := make([]string, len(units))
		for i := range units {
			keys[i] = strconv.Itoa(i)
		}
		return keys, nil
	case 'n', 'u':
		return nil, typeErr("Cannot convert undefined or null to object")
	}
	return nil, nil
}

// ---------- strict JSON parser (JSON.parse) ----------

type jsonParser struct {
	s string
	i int
}

func syntaxErr(msg string) error { return errors.New("SyntaxError: " + msg) }

func (p *jsonParser) ws() {
	for p.i < len(p.s) {
		switch p.s[p.i] {
		case ' ', '\t', '\n', '\r':
			p.i++
		default:
			return
		}
	}
}

func encodeWTF8(r rune) string {
	// CESU-8 style encoding so a lone surrogate survives in a Go string.
	if r < 0x800 {
		return string([]byte{0xc0 | byte(r>>6), 0x80 | byte(r)&0x3f})
	}
	return string([]byte{0xe0 | byte(r>>12), 0x80 | byte(r>>6)&0x3f, 0x80 | byte(r)&0x3f})
}

func (p *jsonParser) parseString() (string, error) {
	p.i++ // opening quote
	var b strings.Builder
	for {
		if p.i >= len(p.s) {
			return "", syntaxErr("Unterminated string in JSON")
		}
		c := p.s[p.i]
		if c == '"' {
			p.i++
			return b.String(), nil
		}
		if c < 0x20 {
			return "", syntaxErr("Bad control character in string literal in JSON")
		}
		if c == '\\' {
			p.i++
			if p.i >= len(p.s) {
				return "", syntaxErr("Unterminated string in JSON")
			}
			switch e := p.s[p.i]; e {
			case '"', '\\', '/':
				b.WriteByte(e)
				p.i++
			case 'b':
				b.WriteByte('\b')
				p.i++
			case 'f':
				b.WriteByte('\f')
				p.i++
			case 'n':
				b.WriteByte('\n')
				p.i++
			case 'r':
				b.WriteByte('\r')
				p.i++
			case 't':
				b.WriteByte('\t')
				p.i++
			case 'u':
				if p.i+4 >= len(p.s)+1 || p.i+5 > len(p.s) {
					return "", syntaxErr("Bad Unicode escape in JSON")
				}
				hex := p.s[p.i+1 : p.i+5]
				n, err := strconv.ParseUint(hex, 16, 32)
				if err != nil {
					return "", syntaxErr("Bad Unicode escape in JSON")
				}
				p.i += 5
				r := rune(n)
				if r >= 0xd800 && r < 0xdc00 {
					// try to pair with a following \uDC00-\uDFFF
					if p.i+6 <= len(p.s) && p.s[p.i] == '\\' && p.s[p.i+1] == 'u' {
						if n2, err2 := strconv.ParseUint(p.s[p.i+2:p.i+6], 16, 32); err2 == nil && n2 >= 0xdc00 && n2 < 0xe000 {
							b.WriteRune(utf16.DecodeRune(r, rune(n2)))
							p.i += 6
							continue
						}
					}
					b.WriteString(encodeWTF8(r))
				} else if r >= 0xdc00 && r < 0xe000 {
					b.WriteString(encodeWTF8(r))
				} else {
					b.WriteRune(r)
				}
			default:
				return "", syntaxErr("Bad escaped character in JSON")
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(p.s[p.i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(0xfffd)
			p.i++
		} else {
			b.WriteString(p.s[p.i : p.i+size])
			p.i += size
		}
	}
}

func (p *jsonParser) parseNumber() (*jval, error) {
	start := p.i
	if p.i < len(p.s) && p.s[p.i] == '-' {
		p.i++
	}
	if p.i >= len(p.s) {
		return nil, syntaxErr("Unexpected end of JSON input")
	}
	if p.s[p.i] == '0' {
		p.i++
	} else if p.s[p.i] >= '1' && p.s[p.i] <= '9' {
		for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
			p.i++
		}
	} else {
		return nil, syntaxErr("Unexpected token in JSON")
	}
	if p.i < len(p.s) && p.s[p.i] == '.' {
		p.i++
		if p.i >= len(p.s) || p.s[p.i] < '0' || p.s[p.i] > '9' {
			return nil, syntaxErr("Unexpected token in JSON")
		}
		for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
			p.i++
		}
	}
	if p.i < len(p.s) && (p.s[p.i] == 'e' || p.s[p.i] == 'E') {
		p.i++
		if p.i < len(p.s) && (p.s[p.i] == '+' || p.s[p.i] == '-') {
			p.i++
		}
		if p.i >= len(p.s) || p.s[p.i] < '0' || p.s[p.i] > '9' {
			return nil, syntaxErr("Unexpected token in JSON")
		}
		for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
			p.i++
		}
	}
	f, err := strconv.ParseFloat(p.s[start:p.i], 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return nil, syntaxErr("Unexpected token in JSON")
	}
	return &jval{kind: 'd', num: f}, nil
}

func (p *jsonParser) parseValue() (*jval, error) {
	p.ws()
	if p.i >= len(p.s) {
		return nil, syntaxErr("Unexpected end of JSON input")
	}
	switch c := p.s[p.i]; {
	case c == '{':
		p.i++
		obj := newJObj()
		p.ws()
		if p.i < len(p.s) && p.s[p.i] == '}' {
			p.i++
			return &jval{kind: 'o', obj: obj}, nil
		}
		for {
			p.ws()
			if p.i >= len(p.s) || p.s[p.i] != '"' {
				return nil, syntaxErr("Expected property name in JSON")
			}
			key, err := p.parseString()
			if err != nil {
				return nil, err
			}
			p.ws()
			if p.i >= len(p.s) || p.s[p.i] != ':' {
				return nil, syntaxErr("Expected ':' in JSON")
			}
			p.i++
			val, err := p.parseValue()
			if err != nil {
				return nil, err
			}
			obj.setOwn(key, val)
			p.ws()
			if p.i < len(p.s) && p.s[p.i] == ',' {
				p.i++
				continue
			}
			if p.i < len(p.s) && p.s[p.i] == '}' {
				p.i++
				return &jval{kind: 'o', obj: obj}, nil
			}
			return nil, syntaxErr("Expected ',' or '}' in JSON")
		}
	case c == '[':
		p.i++
		arr := &jval{kind: 'a', arr: []*jval{}}
		p.ws()
		if p.i < len(p.s) && p.s[p.i] == ']' {
			p.i++
			return arr, nil
		}
		for {
			val, err := p.parseValue()
			if err != nil {
				return nil, err
			}
			arr.arr = append(arr.arr, val)
			p.ws()
			if p.i < len(p.s) && p.s[p.i] == ',' {
				p.i++
				continue
			}
			if p.i < len(p.s) && p.s[p.i] == ']' {
				p.i++
				return arr, nil
			}
			return nil, syntaxErr("Expected ',' or ']' in JSON")
		}
	case c == '"':
		s, err := p.parseString()
		if err != nil {
			return nil, err
		}
		return &jval{kind: 's', str: s}, nil
	case c == '-' || (c >= '0' && c <= '9'):
		return p.parseNumber()
	case strings.HasPrefix(p.s[p.i:], "true"):
		p.i += 4
		return &jval{kind: 'b', b: true}, nil
	case strings.HasPrefix(p.s[p.i:], "false"):
		p.i += 5
		return &jval{kind: 'b'}, nil
	case strings.HasPrefix(p.s[p.i:], "null"):
		p.i += 4
		return &jval{kind: 'n'}, nil
	}
	return nil, syntaxErr("Unexpected token in JSON")
}

func parseJSONStrict(s string) (*jval, error) {
	p := &jsonParser{s: s}
	v, err := p.parseValue()
	if err != nil {
		return nil, err
	}
	p.ws()
	if p.i != len(p.s) {
		return nil, syntaxErr("Unexpected non-whitespace character after JSON")
	}
	return v, nil
}

// parseJsoncValue is parseJsonc from write.ts, returning the generic JS value.
func parseJsoncValue(text string) (*jval, error) {
	clean := []rune(strings.TrimPrefix(text, "\ufeff"))
	out := make([]rune, 0, len(clean))
	inString := false
	var quote rune
	escaped := false
	for i := 0; i < len(clean); i++ {
		ch := clean[i]
		var next rune
		hasNext := i+1 < len(clean)
		if hasNext {
			next = clean[i+1]
		}
		if inString {
			out = append(out, ch)
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == quote {
				inString = false
			}
		} else {
			switch {
			case ch == '"' || ch == '\'':
				inString, quote = true, ch
				out = append(out, ch)
			case ch == '/' && hasNext && next == '/':
				for i < len(clean) && clean[i] != '\n' {
					i++
				}
				if i < len(clean) {
					out = append(out, clean[i])
				}
			case ch == '/' && hasNext && next == '*':
				i += 2
				for i < len(clean) && !(clean[i] == '*' && i+1 < len(clean) && clean[i+1] == '/') {
					i++
				}
				i++ // skip /
			case ch == '}' || ch == ']':
				j := len(out) - 1
				for j >= 0 && isJSSpace(out[j]) {
					j--
				}
				if j >= 0 && out[j] == ',' {
					out = append(out[:j], out[j+1:]...)
				}
				out = append(out, ch)
			default:
				out = append(out, ch)
			}
		}
	}
	return parseJSONStrict(string(out))
}

// decodeWTF8 walks a string that may hold CESU-8 lone surrogates.
func decodeWTF8(s string) []rune {
	var out []rune
	for i := 0; i < len(s); {
		if i+2 < len(s) && s[i] == 0xed && s[i+1] >= 0xa0 && s[i+1] <= 0xbf && s[i+2] >= 0x80 && s[i+2] <= 0xbf {
			out = append(out, rune(s[i]&0x0f)<<12|rune(s[i+1]&0x3f)<<6|rune(s[i+2]&0x3f))
			i += 3
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			out = append(out, 0xfffd)
			i++
		} else {
			out = append(out, r)
			i += size
		}
	}
	return out
}

func jvalToWire(v *jval) jsonv.Value {
	switch v.kind {
	case 'n', 'u', 'f':
		return jsonv.Null()
	case 'b':
		return jsonv.Bool(v.b)
	case 'd':
		return jsonv.Float(v.num)
	case 's':
		runes := decodeWTF8(v.str)
		for _, r := range runes {
			if r >= 0xd800 && r < 0xe000 {
				units := make([]uint16, 0, len(runes))
				for _, rr := range runes {
					if rr >= 0x10000 {
						a, b := utf16.EncodeRune(rr)
						units = append(units, uint16(a), uint16(b))
					} else {
						units = append(units, uint16(rr))
					}
				}
				return jsonv.UTF16String(units)
			}
		}
		return jsonv.Str(v.str)
	case 'a':
		items := make([]jsonv.Value, len(v.arr))
		for i, item := range v.arr {
			items[i] = jvalToWire(item)
		}
		return jsonv.Array(items...)
	case 'o':
		keys := v.obj.orderedKeys()
		members := make([]jsonv.Member, 0, len(keys))
		for _, k := range keys {
			members = append(members, jsonv.Member{Key: k, Value: jvalToWire(v.obj.vals[k])})
		}
		return jsonv.Object(members...)
	}
	return jsonv.Null()
}

// ---------- JSON.stringify(v, null, 2) ----------

func quoteJSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range decodeWTF8(s) {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || (r >= 0xd800 && r < 0xe000) {
				hex := strconv.FormatInt(int64(r), 16)
				b.WriteString(`\u` + strings.Repeat("0", 4-len(hex)) + hex)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func stringifyPretty(v *jval, indent string) string {
	switch v.kind {
	case 'n', 'u', 'f':
		return "null"
	case 'b':
		return strconv.FormatBool(v.b)
	case 'd':
		if math.IsNaN(v.num) || math.IsInf(v.num, 0) {
			return "null"
		}
		return jsNumString(v.num)
	case 's':
		return quoteJSONString(v.str)
	case 'a':
		if len(v.arr) == 0 {
			return "[]"
		}
		inner := indent + "  "
		parts := make([]string, len(v.arr))
		for i, item := range v.arr {
			parts[i] = inner + stringifyPretty(item, inner)
		}
		return "[\n" + strings.Join(parts, ",\n") + "\n" + indent + "]"
	case 'o':
		keys := v.obj.orderedKeys()
		if len(keys) == 0 {
			return "{}"
		}
		inner := indent + "  "
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, inner+quoteJSONString(k)+": "+stringifyPretty(v.obj.vals[k], inner))
		}
		return "{\n" + strings.Join(parts, ",\n") + "\n" + indent + "}"
	}
	return "null"
}

// ---------- exported ports: write.ts / setup.ts ----------

// ParseJsonc is the port of `parseJsonc` (src/cli/write.ts:16).
func ParseJsonc(text string) (*jsonv.Map[jsonv.Value], error) {
	v, err := parseJsoncValue(text)
	if err != nil {
		return nil, err
	}
	m := jsonv.NewMap[jsonv.Value]()
	if v.kind == 'o' {
		for _, k := range v.obj.orderedKeys() {
			m.Set(k, jvalToWire(v.obj.vals[k]))
		}
	}
	return m, nil
}

// ApplyBlockWrite is the port of `applyBlockWrite` (src/cli/write.ts:81).
func ApplyBlockWrite(existing string, content string, markers jsonv.Value) (string, error) {
	start, end, err := markerPair(markers)
	if err != nil {
		return "", err
	}
	block := markerBlock(content, start, end)
	lines := strings.Split(existing, "\n")
	if si, ei, ok := findBlock(lines, start, end); ok {
		head := trimEndJS(strings.Join(lines[:si], "\n"))
		tail := trimStartJS(strings.Join(lines[ei+1:], "\n"))
		parts := []string{}
		for _, s := range []string{head, trimEndJS(block), tail} {
			if s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n\n") + "\n", nil
	}
	base := trimEndJS(existing)
	if base != "" {
		return base + "\n\n" + block, nil
	}
	return block, nil
}

func upsertTomlRootKeys(lines []string, rootKeys []string) []string {
	for _, raw := range rootKeys {
		line := trimBothJS(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key := trimBothJS(splitEqKey(line))
		rootEnd := len(lines)
		for i, l := range lines {
			if startsBracket(l) {
				rootEnd = i
				break
			}
		}
		tagged := line + "  " + tomlRootTag
		idx := -1
		for i := 0; i < rootEnd; i++ {
			if tomlKeyMatch(lines[i], key) {
				idx = i
				break
			}
		}
		if idx == -1 {
			at := rootEnd
			for at > 0 && trimBothJS(lines[at-1]) == "" {
				at--
			}
			lines = spliceLines(lines, at, 0, tagged)
			if at+1 < len(lines) && startsBracket(lines[at+1]) {
				lines = spliceLines(lines, at+1, 0, "")
			}
		} else if tomlTagged(lines[idx]) || trimBothJS(lines[idx]) == line {
			lines[idx] = tagged
		} else {
			lines = spliceLines(lines, idx, 1, tomlPrevTag+trimBothJS(lines[idx]), tagged)
		}
	}
	return lines
}

func spliceLines(lines []string, at, del int, insert ...string) []string {
	out := make([]string, 0, len(lines)-del+len(insert))
	out = append(out, lines[:at]...)
	out = append(out, insert...)
	out = append(out, lines[at+del:]...)
	return out
}

// ApplyTomlBlockWrite is the port of `applyTomlBlockWrite` (src/cli/write.ts:132).
func ApplyTomlBlockWrite(existing string, content string, markers jsonv.Value, tableName string, fillOnly *bool) (string, error) {
	start, end, err := markerPair(markers)
	if err != nil {
		return "", err
	}
	fill := fillOnly != nil && *fillOnly
	stripped := trimEndJS(removeBlockStr(existing, start, end))
	var lines []string
	if stripped != "" {
		lines = strings.Split(stripped, "\n")
	}
	contentLines := strings.Split(trimEndJS(content), "\n")
	tblIdx := -1
	for i, l := range contentLines {
		if strings.HasPrefix(trimBothJS(l), "[") {
			tblIdx = i
			break
		}
	}
	var rootKeys, tableBody, tableSection []string
	if tblIdx == -1 {
		rootKeys = contentLines
	} else {
		rootKeys = contentLines[:tblIdx]
		tableBody = contentLines[tblIdx+1:]
		tableSection = contentLines[tblIdx:]
	}
	lines = upsertTomlRootKeys(lines, rootKeys)

	// headerRe escapes only dots in tableName; other regex syntax is live, and an
	// invalid pattern throws SyntaxError in the original.
	pattern := `^\[` + strings.ReplaceAll(tableName, ".", `\.`) + `\]\s*$`
	headerRe, err := regexp.Compile(pattern)
	if err != nil {
		return "", syntaxErr("Invalid regular expression: /" + pattern + "/: " + err.Error())
	}
	headerIdx := -1
	for i, l := range lines {
		if headerRe.MatchString(trimBothJS(l)) {
			headerIdx = i
			break
		}
	}
	if headerIdx == -1 {
		base := trimEndJS(strings.Join(lines, "\n"))
		if len(tableSection) == 0 {
			return base + "\n", nil
		}
		block := markerBlock(strings.Join(tableSection, "\n"), start, end)
		if base != "" {
			return base + "\n\n" + block, nil
		}
		return block, nil
	}
	sectionEnd := len(lines)
	for i := headerIdx + 1; i < len(lines); i++ {
		if startsBracket(lines[i]) {
			sectionEnd = i
			break
		}
	}
	for _, line := range tableBody {
		if trimBothJS(line) == "" || strings.HasPrefix(trimBothJS(line), "#") {
			continue
		}
		key := trimBothJS(splitEqKey(line))
		replaced := false
		for i := headerIdx + 1; i < sectionEnd; i++ {
			if tomlKeyMatch(lines[i], key) {
				if !fill {
					lines[i] = line
				}
				replaced = true
				break
			}
		}
		if !replaced {
			lines = spliceLines(lines, sectionEnd, 0, line)
			sectionEnd++
		}
	}
	return trimEndJS(strings.Join(lines, "\n")) + "\n", nil
}

// RemoveTomlSection is the port of `removeTomlSection` (src/cli/write.ts:187).
func RemoveTomlSection(content string, table string) (string, error) {
	headerRe := regexp.MustCompile(`^\[\[?` + regexp.QuoteMeta(table) + `(\.[^\]]+)?\]\]?$`)
	out := []string{}
	skipping := false
	for _, line := range strings.Split(content, "\n") {
		if startsBracket(line) {
			skipping = headerRe.MatchString(trimBothJS(line))
		}
		if !skipping {
			out = append(out, line)
		}
	}
	return trimEndJS(collapseBlankLines(strings.Join(out, "\n"))) + "\n", nil
}

// StripJcodeDefaults is the port of `stripJcodeDefaults` (src/cli/write.ts:200).
func StripJcodeDefaults(content string) (string, error) {
	without, _ := RemoveTomlSection(content, "providers.bansos")
	out := []string{}
	inProvider := false
	for _, line := range strings.Split(without, "\n") {
		if name, ok := headerName(line); ok {
			inProvider = name == "provider"
		}
		if inProvider {
			s := trimStartJS(line)
			for _, key := range []string{"default_provider", "default_model"} {
				if strings.HasPrefix(s, key) && strings.HasPrefix(trimStartJS(s[len(key):]), "=") {
					goto skip
				}
			}
		}
		out = append(out, line)
	skip:
	}
	return trimEndJS(collapseBlankLines(strings.Join(out, "\n"))) + "\n", nil
}

// RemoveTomlBlock is the port of `removeTomlBlock` (src/cli/write.ts:212).
func RemoveTomlBlock(existing string, markers jsonv.Value) (string, error) {
	start, end, err := markerPair(markers)
	if err != nil {
		return "", err
	}
	lines := strings.Split(removeBlockStr(existing, start, end), "\n")
	out := []string{}
	for _, l := range lines {
		if tomlTagged(l) {
			continue
		}
		out = append(out, strings.TrimPrefix(l, tomlPrevTag))
	}
	return strings.TrimLeft(trimEndJS(strings.Join(out, "\n"))+"\n", "\n"), nil
}

func yamlParentMatch(line, parentKey string) bool { // ^key:\s*(#.*)?$
	if !strings.HasPrefix(line, parentKey+":") {
		return false
	}
	rest := trimStartJS(line[len(parentKey)+1:])
	if rest == "" {
		return true
	}
	if rest[0] != '#' {
		return false
	}
	// .* does not cross line terminators
	return !strings.ContainsAny(rest, "\r\u2028\u2029")
}

func yamlInlineMatch(line, parentKey string) bool { // ^key:\s*\S
	if !strings.HasPrefix(line, parentKey+":") {
		return false
	}
	rest := line[len(parentKey)+1:]
	// \s* may give back characters, but \S still needs a non-space somewhere after
	return trimStartJS(rest) != ""
}

// ApplyYamlBlockWrite is the port of `applyYamlBlockWrite` (src/cli/write.ts:223).
func ApplyYamlBlockWrite(existing string, content string, markers jsonv.Value, parentKey string) (string, error) {
	start, end, startJoin, endJoin, err := markerPairJoin(markers)
	if err != nil {
		return "", err
	}
	stripped := trimEndJS(removeBlockStr(existing, start, end))
	var lines []string
	if stripped != "" {
		lines = strings.Split(stripped, "\n")
	}
	for _, l := range lines {
		if yamlInlineMatch(l, parentKey) && !yamlParentMatch(l, parentKey) {
			return "", errors.New("Error: cannot merge under inline \"" + parentKey + ":\"; edit the file by hand")
		}
	}
	body := strings.Split(trimEndJS(content), "\n")
	parentIdx := -1
	for i, l := range lines {
		if yamlParentMatch(l, parentKey) {
			parentIdx = i
			break
		}
	}
	if parentIdx == -1 {
		inner := make([]string, len(body))
		for i, l := range body {
			if l != "" {
				inner[i] = "  " + l
			}
		}
		blockLines := append([]string{startJoin, parentKey + ":"}, inner...)
		blockLines = append(blockLines, endJoin)
		block := strings.Join(blockLines, "\n")
		if stripped != "" {
			return stripped + "\n\n" + block + "\n", nil
		}
		return block + "\n", nil
	}
	childIndent := 2
	for i := parentIdx + 1; i < len(lines); i++ {
		if trimBothJS(lines[i]) == "" {
			continue
		}
		indent := len(lines[i]) - len(trimStartJS(lines[i]))
		// JS indent counts UTF-16 units; leading whitespace here is spaces/tabs in practice,
		// but count runes of the JS-space prefix to stay close for unicode spaces.
		indent = len([]rune(lines[i][:len(lines[i])-len(trimStartJS(lines[i]))]))
		if indent > 0 {
			childIndent = indent
		}
		break
	}
	pad := strings.Repeat(" ", childIndent)
	block := []string{pad + start}
	for _, l := range body {
		if l != "" {
			block = append(block, pad+l)
		} else {
			block = append(block, l)
		}
	}
	block = append(block, pad+end)
	insertAt := len(lines)
	for i := parentIdx + 1; i < len(lines); i++ {
		if trimBothJS(lines[i]) == "" {
			continue
		}
		indent := len([]rune(lines[i][:len(lines[i])-len(trimStartJS(lines[i]))]))
		if indent == 0 {
			insertAt = i
			break
		}
	}
	lines = spliceLines(lines, insertAt, 0, block...)
	return trimEndJS(strings.Join(lines, "\n")) + "\n", nil
}

func continueItemMatch(line string) bool { // /^[ \t]*-[ \t]*name:[ \t]*['"]?Bansos - /
	s := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(s, "-") {
		return false
	}
	s = strings.TrimLeft(s[1:], " \t")
	if !strings.HasPrefix(s, "name:") {
		return false
	}
	s = strings.TrimLeft(s[len("name:"):], " \t")
	if strings.HasPrefix(s, "'") || strings.HasPrefix(s, "\"") {
		s = s[1:]
	}
	return strings.HasPrefix(s, "Bansos - ")
}

// RemoveContinueModels is the port of `removeContinueModels` (src/cli/write.ts:278).
func RemoveContinueModels(content string) (string, error) {
	out := []string{}
	inItem := false
	for _, line := range strings.Split(content, "\n") {
		if continueItemMatch(line) {
			inItem = true
			continue
		}
		if inItem {
			s := trimStartJS(line)
			dashItem := strings.HasPrefix(s, "-") && len(s) > 1 && isJSSpace(rune(s[1]))
			// /^\s*-\s/ : the \s after - may be any JS space (first byte check covers ASCII;
			// check the first rune properly)
			if strings.HasPrefix(s, "-") {
				rest := s[1:]
				if rest != "" {
					r, _ := utf8.DecodeRuneInString(rest)
					dashItem = isJSSpace(r)
				} else {
					dashItem = false
				}
			}
			topLevel := line != "" && !isJSSpace(firstRune(line))
			if dashItem || topLevel {
				inItem = false
			}
		}
		if !inItem {
			out = append(out, line)
		}
	}
	return trimEndJS(collapseBlankLines(strings.Join(out, "\n"))) + "\n", nil
}

func firstRune(s string) rune {
	r, _ := utf8.DecodeRuneInString(s)
	return r
}

// RemoveBlock is the port of `removeBlock` (src/cli/write.ts:292).
func RemoveBlock(existing string, markers jsonv.Value) (string, error) {
	start, end, err := markerPair(markers)
	if err != nil {
		return "", err
	}
	return removeBlockStr(existing, start, end), nil
}

func getItemKey(item *jval) (string, bool) {
	if item.kind == 'o' || item.kind == 'a' {
		for _, k := range []string{"id", "title", "model"} {
			if v := getProp(item, k); v.kind == 's' {
				return v.str, true
			}
		}
	}
	return "", false
}

func deepMerge(target, patch *jval) error {
	keys, err := entriesOf(patch)
	if err != nil {
		return err
	}
	for _, k := range keys {
		v := getProp(patch, k)
		if target.kind == 'n' || target.kind == 'u' {
			return typeErr("Cannot read properties of null (reading '" + k + "')")
		}
		tv := getProp(target, k)
		if v.kind == 'o' && tv.kind == 'o' {
			if err := deepMerge(tv, v); err != nil {
				return err
			}
		} else if v.kind == 'a' && tv.kind == 'a' {
			for _, item := range v.arr {
				itemKey, hasKey := getItemKey(item)
				if hasKey {
					idx := -1
					for i, t := range tv.arr {
						if tk, ok := getItemKey(t); ok && tk == itemKey {
							idx = i
							break
						}
					}
					if idx >= 0 {
						tv.arr[idx] = item
					} else {
						tv.arr = append(tv.arr, item)
					}
				} else {
					tv.arr = append(tv.arr, item)
				}
			}
		} else {
			if err := setProp(target, k, v); err != nil {
				return err
			}
		}
	}
	return nil
}

func removeKeys(obj *jval, keys []string) {
	for _, kp := range keys {
		parts := strings.Split(kp, ".")
		cur := obj
		for i := 0; i < len(parts)-1; i++ {
			if cur.kind == 'n' || cur.kind == 'u' {
				cur = jUndef
			} else {
				cur = getProp(cur, parts[i])
			}
			if cur.kind != 'o' && cur.kind != 'a' {
				break
			}
		}
		if cur.kind != 'o' && cur.kind != 'a' {
			continue
		}
		last := parts[len(parts)-1]
		matches := func(k string, defined bool) bool {
			if strings.HasSuffix(last, "*") {
				return defined && strings.HasPrefix(k, last[:len(last)-1])
			}
			return defined && k == last
		}
		if cur.kind == 'a' {
			for idx := len(cur.arr) - 1; idx >= 0; idx-- {
				k, defined := getItemKey(cur.arr[idx])
				if matches(k, defined) {
					cur.arr = append(cur.arr[:idx], cur.arr[idx+1:]...)
				}
			}
		} else {
			for _, k := range cur.obj.orderedKeys() {
				if matches(k, true) {
					cur.obj.deleteOwn(k)
				}
			}
		}
	}
}

// ApplyMergeWrite is the port of `applyMergeWrite` (src/cli/write.ts:345).
func ApplyMergeWrite(existing *string, content string, replace *[]string) (string, error) {
	patch, err := parseJsoncValue(content)
	if err != nil {
		return "", err
	}
	var base *jval
	if existing != nil && trimBothJS(*existing) != "" {
		base, err = parseJsoncValue(*existing)
		if err != nil {
			return "", err
		}
	} else {
		base = &jval{kind: 'o', obj: newJObj()}
	}
	var keys []string
	if replace != nil {
		keys = *replace
	}
	removeKeys(base, keys)
	if err := deepMerge(base, patch); err != nil {
		return "", err
	}
	return stringifyPretty(base, "") + "\n", nil
}

// DshEnsureDefaultModel is the port of `dshEnsureDefaultModel` (src/cli/setup.ts:220).
func DshEnsureDefaultModel(content string, ctx jsonv.Value) (string, error) {
	for _, line := range strings.Split(content, "\n") {
		if dshDefaultEntryLine(line) {
			return content, nil
		}
	}
	model, err := propValue(ctx, "defaultModel")
	if err != nil {
		return "", err
	}
	entry := []string{"- id: agent-default-model", "  config:", "    provider: bansos", "    model: " + jsStringValue(model)}
	lines := strings.Split(content, "\n")
	end := -1
	for i, l := range lines {
		if trimBothJS(l) == "# bansos-router:end" {
			end = i
			break
		}
	}
	if end == -1 {
		return trimEndJS(content) + "\n" + strings.Join(entry, "\n") + "\n", nil
	}
	lines = spliceLines(lines, end, 0, entry...)
	return strings.Join(lines, "\n"), nil
}

func dshDefaultEntryLine(line string) bool { // /^[ \t]*-[ \t]*id:[ \t]*['"]?agent-default-model['"]?[ \t]*$/
	s := strings.TrimLeft(line, " \t")
	if !strings.HasPrefix(s, "-") {
		return false
	}
	s = strings.TrimLeft(s[1:], " \t")
	if !strings.HasPrefix(s, "id:") {
		return false
	}
	s = strings.TrimLeft(s[len("id:"):], " \t")
	if strings.HasPrefix(s, "'") || strings.HasPrefix(s, "\"") {
		s = s[1:]
	}
	if !strings.HasPrefix(s, "agent-default-model") {
		return false
	}
	s = s[len("agent-default-model"):]
	if strings.HasPrefix(s, "'") || strings.HasPrefix(s, "\"") {
		s = s[1:]
	}
	return strings.Trim(s, " \t") == ""
}

// ---------- harnessStatuses (doctor.ts) + adapters table ----------

type adapterInfo struct {
	id       string
	paths    []string
	undoKeys []string
	detect   string // "", "jcode", "continue"
}

func jcodeConfigPath() string {
	home := trimBothJS(os.Getenv("JCODE_HOME"))
	home = strings.TrimSuffix(home, "/")
	if home == "" {
		home = "~/.jcode"
	}
	return home + "/config.toml"
}

func adapters() []adapterInfo {
	return []adapterInfo{
		{id: "claude-code", paths: []string{"~/.claude/settings.json"}, undoKeys: []string{
			"env.ANTHROPIC_BASE_URL", "env.ANTHROPIC_AUTH_TOKEN", "env.ANTHROPIC_DEFAULT_HAIKU_MODEL",
			"env.ANTHROPIC_DEFAULT_SONNET_MODEL", "env.ANTHROPIC_DEFAULT_OPUS_MODEL", "env.CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS"}},
		{id: "aider", paths: []string{"~/.aider.conf.yml", ".aider.conf.yml"}},
		{id: "opencode", paths: []string{"~/.config/opencode/opencode.json", "~/.config/opencode/opencode.jsonc", "opencode.json", "opencode.jsonc"},
			undoKeys: []string{"provider.bansos"}},
		{id: "codex", paths: []string{"~/.codex/config.toml", ".codex/config.toml"}},
		{id: "hermes", paths: []string{"~/.hermes/config.yaml"}},
		{id: "goose", paths: []string{"~/.config/goose/custom_providers/bansos.json"},
			undoKeys: []string{"name", "engine", "display_name", "description", "api_key_env", "base_url", "headers", "models"}},
		{id: "openclaw", paths: []string{"~/.openclaw/config.json", "~/.openclaw/openclaw.json", "openclaw.json"},
			undoKeys: []string{"models.providers.bansos"}},
		{id: "jcode", paths: []string{jcodeConfigPath()}, detect: "jcode"},
		{id: "9router", paths: []string{"~/.9router/db.json", "~/.9router/db/data.sqlite"},
			undoKeys: []string{"providerNodes.openai-compatible-chat-bansos", "providerConnections.bansos-default", "providerNodes.bansos", "providerConnections.bansos-default"}},
		{id: "continue", paths: []string{"~/.continue/config.yaml", ".continue/config.yaml"}, detect: "continue"},
		{id: "cline", paths: []string{"~/.cline/data/settings/providers.json"},
			undoKeys: []string{"providers.openai-compatible", "lastUsedProvider"}},
		{id: "omp", paths: []string{"~/.omp/agent/models.yml"}},
		{id: "dsh", paths: []string{"~/.dsh/profiles/web/cordis.patch.yml", "~/.dsh/profiles/headless/cordis.patch.yml", "~/.dsh/.env"}},
	}
}

func homeDir() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

// expandHome is write.ts expandHome (path.join semantics on POSIX).
func expandHome(p string) string {
	if p == "~" {
		return homeDir()
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, "~\\") {
		return filepath.Join(homeDir(), p[2:])
	}
	return p
}

const maxTextConfigBytes = 8 << 20
const startMarker = "bansos-router:start"

// HarnessStatuses is the port of `harnessStatuses` (src/cli/doctor.ts:100).
func HarnessStatuses() ([]jsonv.Value, error) {
	out := []jsonv.Value{}
	for _, adapter := range adapters() {
		found := ""
		for _, p := range adapter.paths {
			full := expandHome(p)
			if _, err := os.Stat(full); err == nil {
				found = full
				break
			}
		}
		if found == "" {
			out = append(out, jsonv.Object(
				jsonv.Member{Key: "id", Value: jsonv.Str(adapter.id)},
				jsonv.Member{Key: "status", Value: jsonv.Str("missing")},
			))
			continue
		}
		status := "unconfigured"
		if strings.HasSuffix(found, ".sqlite") {
			if len(adapter.undoKeys) > 0 && sqliteKeysExist(found, adapter.undoKeys) {
				status = "configured"
			}
		} else if content, ok := readTextConfig(found); ok {
			configured := false
			switch {
			case len(adapter.undoKeys) > 0:
				configured = hasKeys(content, adapter.undoKeys)
			case adapter.detect == "jcode":
				for _, line := range strings.Split(content, "\n") {
					if strings.HasPrefix(line, "[providers.bansos]") && trimBothJS(line[len("[providers.bansos]"):]) == "" {
						configured = true
						break
					}
				}
			case adapter.detect == "continue":
				for _, line := range strings.Split(content, "\n") {
					if continueItemMatch(line) {
						configured = true
						break
					}
				}
			default:
				configured = strings.Contains(content, startMarker)
			}
			if configured {
				status = "configured"
			}
		}
		out = append(out, jsonv.Object(
			jsonv.Member{Key: "id", Value: jsonv.Str(adapter.id)},
			jsonv.Member{Key: "status", Value: jsonv.Str(status)},
			jsonv.Member{Key: "path", Value: jsonv.Str(found)},
		))
	}
	return out, nil
}

func readTextConfig(path string) (string, bool) {
	info, err := os.Stat(path)
	if err != nil || info.Size() > maxTextConfigBytes {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	if strings.IndexByte(string(data), 0) >= 0 {
		return "", false
	}
	return string(data), true
}

func hasKeys(content string, keys []string) bool {
	obj, err := parseJsoncValue(content)
	if err != nil || len(keys) == 0 {
		return false
	}
	cur := obj
	for _, p := range strings.Split(keys[0], ".") {
		match := func(k *jval) bool {
			if strings.HasSuffix(p, "*") {
				return k.kind == 's' && strings.HasPrefix(k.str, p[:len(p)-1])
			}
			return k.kind == 's' && k.str == p
		}
		if cur.kind == 'a' {
			found := jUndef
			for _, item := range cur.arr {
				if item.kind == 'o' || item.kind == 'a' {
					k := getProp(item, "id")
					if k.kind == 'n' || k.kind == 'u' {
						k = getProp(item, "title")
					}
					if k.kind == 'n' || k.kind == 'u' {
						k = getProp(item, "model")
					}
					if match(k) {
						found = item
						break
					}
				}
			}
			cur = found
		} else if cur.kind == 'o' {
			obj := cur.obj
			cur = jUndef
			for _, k := range obj.orderedKeys() {
				if match(&jval{kind: 's', str: k}) {
					cur = obj.vals[k]
					break
				}
			}
		} else {
			cur = jUndef
		}
		if cur.kind == 'u' {
			return false
		}
	}
	return true
}

// ---------- minimal SQLite reader for sqliteKeysExist ----------
// SELECT 1 FROM <table> WHERE id = ? over the database file (plus a -wal overlay).

type sqliteDB struct {
	data     []byte
	pageSize int
	reserved int
	walPages map[int][]byte
}

func sqliteKeysExist(dbPath string, keys []string) bool {
	type pair struct{ table, id string }
	var valid []pair
	for _, k := range keys {
		parts := strings.Split(k, ".")
		if len(parts) < 2 {
			continue
		}
		table, id := parts[0], parts[1]
		if table == "" || id == "" || !validTableName(table) {
			continue
		}
		valid = append(valid, pair{table, id})
	}
	if len(valid) == 0 {
		return false
	}
	db, err := openSQLite(dbPath)
	if err != nil {
		return false
	}
	for _, p := range valid {
		found, err := db.idExists(p.table, p.id)
		if err != nil {
			return false
		}
		if found {
			return true
		}
	}
	return false
}

func validTableName(s string) bool {
	for i, r := range s {
		if r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return s != ""
}

func openSQLite(path string) (*sqliteDB, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) < 100 || string(data[:16]) != "SQLite format 3\x00" {
		return nil, errors.New("not a sqlite database")
	}
	pageSize := int(data[16])<<8 | int(data[17])
	if pageSize == 1 {
		pageSize = 65536
	}
	if pageSize <= 0 {
		return nil, errors.New("bad page size")
	}
	db := &sqliteDB{data: data, pageSize: pageSize, reserved: int(data[20]), walPages: map[int][]byte{}}
	// -wal overlay: frames up to the last commit frame, newest page wins.
	if wal, err := os.ReadFile(path + "-wal"); err == nil && len(wal) >= 32 {
		walPageSize := int(wal[8])<<24 | int(wal[9])<<16 | int(wal[10])<<8 | int(wal[11])
		if walPageSize == pageSize {
			type frame struct {
				page int
				data []byte
			}
			var pending []frame
			off := 32
			for off+24+pageSize <= len(wal) {
				pgno := int(wal[off])<<24 | int(wal[off+1])<<16 | int(wal[off+2])<<8 | int(wal[off+3])
				commitSize := int(wal[off+4])<<24 | int(wal[off+5])<<16 | int(wal[off+6])<<8 | int(wal[off+7])
				pending = append(pending, frame{pgno, wal[off+24 : off+24+pageSize]})
				if commitSize != 0 {
					for _, f := range pending {
						db.walPages[f.page] = f.data
					}
					pending = nil
				}
				off += 24 + pageSize
			}
		}
	}
	return db, nil
}

func (db *sqliteDB) page(n int) ([]byte, error) {
	if p, ok := db.walPages[n]; ok {
		return p, nil
	}
	start := (n - 1) * db.pageSize
	if n < 1 || start+db.pageSize > len(db.data) {
		// last page may be short in a truncated file; pad check
		if n >= 1 && start < len(db.data) {
			page := make([]byte, db.pageSize)
			copy(page, db.data[start:])
			return page, nil
		}
		return nil, errors.New("page out of range")
	}
	return db.data[start : start+db.pageSize], nil
}

func readVarint(b []byte, off int) (int64, int, error) {
	var v int64
	for i := 0; i < 9; i++ {
		if off+i >= len(b) {
			return 0, 0, errors.New("varint out of range")
		}
		c := b[off+i]
		if i == 8 {
			v = v<<8 | int64(c)
			return v, 9, nil
		}
		v = v<<7 | int64(c&0x7f)
		if c&0x80 == 0 {
			return v, i + 1, nil
		}
	}
	return v, 9, nil
}

type sqliteRecord struct {
	rowid  int64
	values []sqliteValue
}

type sqliteValue struct {
	kind string // null, int, float, text, blob
	i    int64
	f    float64
	s    string
}

func (db *sqliteDB) tableRecords(rootPage int) ([]sqliteRecord, error) {
	var out []sqliteRecord
	var walk func(pageNo int, depth int) error
	walk = func(pageNo int, depth int) error {
		if depth > 100 {
			return errors.New("btree too deep")
		}
		page, err := db.page(pageNo)
		if err != nil {
			return err
		}
		hdr := 0
		if pageNo == 1 {
			hdr = 100
		}
		if hdr+8 > len(page) {
			return errors.New("short page")
		}
		pageType := page[hdr]
		nCells := int(page[hdr+3])<<8 | int(page[hdr+4])
		cellPtr := hdr + 8
		if pageType == 0x05 { // interior table
			cellPtr = hdr + 12
			right := int(page[hdr+8])<<24 | int(page[hdr+9])<<16 | int(page[hdr+10])<<8 | int(page[hdr+11])
			for i := 0; i < nCells; i++ {
				off, err := cellOffset(page, cellPtr, i)
				if err != nil {
					return err
				}
				if off+4 > len(page) {
					return errors.New("cell out of range")
				}
				child := int(page[off])<<24 | int(page[off+1])<<16 | int(page[off+2])<<8 | int(page[off+3])
				if err := walk(child, depth+1); err != nil {
					return err
				}
			}
			return walk(right, depth+1)
		}
		if pageType != 0x0d { // leaf table
			return errors.New("not a table btree page")
		}
		for i := 0; i < nCells; i++ {
			off, err := cellOffset(page, cellPtr, i)
			if err != nil {
				return err
			}
			rec, err := db.readTableLeafCell(page, off)
			if err != nil {
				return err
			}
			out = append(out, rec)
		}
		return nil
	}
	if err := walk(rootPage, 0); err != nil {
		return nil, err
	}
	return out, nil
}

func cellOffset(page []byte, cellPtr, i int) (int, error) {
	if cellPtr+2*i+2 > len(page) {
		return 0, errors.New("cell pointer out of range")
	}
	return int(page[cellPtr+2*i])<<8 | int(page[cellPtr+2*i+1]), nil
}

func (db *sqliteDB) readTableLeafCell(page []byte, off int) (sqliteRecord, error) {
	payloadLen, n, err := readVarint(page, off)
	if err != nil {
		return sqliteRecord{}, err
	}
	off += n
	rowid, n, err := readVarint(page, off)
	if err != nil {
		return sqliteRecord{}, err
	}
	off += n
	usable := db.pageSize - db.reserved
	local := int(payloadLen)
	overflowPage := 0
	if int(payloadLen) > usable-35 {
		m := ((usable - 12) * 32 / 255) - 23
		k := m + (int(payloadLen)-m)%(usable-4)
		if k <= usable-35 {
			local = k
		} else {
			local = m
		}
		if off+local+4 > len(page) {
			return sqliteRecord{}, errors.New("cell payload out of range")
		}
		overflowPage = int(page[off+local])<<24 | int(page[off+local+1])<<16 | int(page[off+local+2])<<8 | int(page[off+local+3])
	}
	if off+local > len(page) {
		return sqliteRecord{}, errors.New("cell payload out of range")
	}
	payload := append([]byte{}, page[off:off+local]...)
	for overflowPage != 0 && len(payload) < int(payloadLen) {
		op, err := db.page(overflowPage)
		if err != nil {
			return sqliteRecord{}, err
		}
		next := int(op[0])<<24 | int(op[1])<<16 | int(op[2])<<8 | int(op[3])
		take := usable - 4
		if remain := int(payloadLen) - len(payload); take > remain {
			take = remain
		}
		payload = append(payload, op[4:4+take]...)
		overflowPage = next
	}
	values, err := decodeRecord(payload)
	if err != nil {
		return sqliteRecord{}, err
	}
	return sqliteRecord{rowid: rowid, values: values}, nil
}

func decodeRecord(payload []byte) ([]sqliteValue, error) {
	hdrLen, n, err := readVarint(payload, 0)
	if err != nil || int(hdrLen) > len(payload) {
		return nil, errors.New("bad record header")
	}
	var serials []int64
	off := n
	for off < int(hdrLen) {
		s, m, err := readVarint(payload, off)
		if err != nil {
			return nil, err
		}
		serials = append(serials, s)
		off += m
	}
	values := make([]sqliteValue, 0, len(serials))
	pos := int(hdrLen)
	for _, s := range serials {
		switch {
		case s == 0:
			values = append(values, sqliteValue{kind: "null"})
		case s >= 1 && s <= 6:
			size := []int{0, 1, 2, 3, 4, 6, 8}[s]
			if pos+size > len(payload) {
				return nil, errors.New("record value out of range")
			}
			var v int64
			for i := 0; i < size; i++ {
				v = v<<8 | int64(payload[pos+i])
			}
			if size > 0 && payload[pos]&0x80 != 0 {
				v -= 1 << (8 * size)
			}
			values = append(values, sqliteValue{kind: "int", i: v})
			pos += size
		case s == 7:
			if pos+8 > len(payload) {
				return nil, errors.New("record value out of range")
			}
			bits := uint64(0)
			for i := 0; i < 8; i++ {
				bits = bits<<8 | uint64(payload[pos+i])
			}
			values = append(values, sqliteValue{kind: "float", f: math.Float64frombits(bits)})
			pos += 8
		case s == 8:
			values = append(values, sqliteValue{kind: "int", i: 0})
		case s == 9:
			values = append(values, sqliteValue{kind: "int", i: 1})
		case s >= 12 && s%2 == 0:
			size := int((s - 12) / 2)
			if pos+size > len(payload) {
				return nil, errors.New("record value out of range")
			}
			values = append(values, sqliteValue{kind: "blob", s: string(payload[pos : pos+size])})
			pos += size
		case s >= 13:
			size := int((s - 13) / 2)
			if pos+size > len(payload) {
				return nil, errors.New("record value out of range")
			}
			values = append(values, sqliteValue{kind: "text", s: string(payload[pos : pos+size])})
			pos += size
		default:
			return nil, errors.New("bad serial type")
		}
	}
	return values, nil
}

// idExists runs SELECT 1 FROM table WHERE id = ? (error like sqlite: no table / no column).
func (db *sqliteDB) idExists(table, id string) (bool, error) {
	schema, err := db.tableRecords(1)
	if err != nil {
		return false, err
	}
	rootPage := 0
	var createSQL string
	for _, rec := range schema {
		if len(rec.values) < 5 {
			continue
		}
		typ, name := rec.values[0], rec.values[1]
		if typ.kind == "text" && typ.s == "table" && name.kind == "text" && strings.EqualFold(name.s, table) {
			if rec.values[3].kind == "int" {
				rootPage = int(rec.values[3].i)
			}
			if rec.values[4].kind == "text" {
				createSQL = rec.values[4].s
			}
			break
		}
	}
	if rootPage == 0 {
		return false, errors.New("no such table: " + table)
	}
	cols := sqliteColumns(createSQL)
	idIdx := -1
	rowidAlias := false
	for i, col := range cols {
		if strings.EqualFold(col.name, "id") {
			idIdx = i
			rowidAlias = col.rowidAlias
		}
	}
	if idIdx == -1 {
		return false, errors.New("no such column: id")
	}
	records, err := db.tableRecords(rootPage)
	if err != nil {
		return false, err
	}
	for _, rec := range records {
		if rowidAlias {
			if strconv.FormatInt(rec.rowid, 10) == id {
				return true, nil
			}
			continue
		}
		if idIdx >= len(rec.values) {
			continue
		}
		v := rec.values[idIdx]
		if v.kind == "text" && v.s == id {
			return true, nil
		}
	}
	return false, nil
}

type sqliteColumn struct {
	name       string
	rowidAlias bool
}

// sqliteColumns extracts column names (and INTEGER PRIMARY KEY rowid alias) from CREATE TABLE.
func sqliteColumns(sql string) []sqliteColumn {
	open := strings.Index(sql, "(")
	if open == -1 {
		return nil
	}
	depth := 0
	end := -1
	inQuote := byte(0)
	for i := open; i < len(sql); i++ {
		c := sql[i]
		if inQuote != 0 {
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			inQuote = c
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if end != -1 {
			break
		}
	}
	if end == -1 {
		return nil
	}
	body := sql[open+1 : end]
	var defs []string
	depth = 0
	inQuote = 0
	start := 0
	for i := 0; i < len(body); i++ {
		c := body[i]
		if inQuote != 0 {
			if c == inQuote {
				inQuote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			inQuote = c
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				defs = append(defs, body[start:i])
				start = i + 1
			}
		}
	}
	defs = append(defs, body[start:])
	var cols []sqliteColumn
	for _, def := range defs {
		fields := strings.Fields(strings.TrimSpace(def))
		if len(fields) == 0 {
			continue
		}
		name := strings.Trim(fields[0], "\"`[]")
		switch strings.ToUpper(name) {
		case "PRIMARY", "UNIQUE", "CHECK", "FOREIGN", "CONSTRAINT":
			continue
		}
		upper := strings.ToUpper(def)
		alias := strings.Contains(upper, "INTEGER") && strings.Contains(upper, "PRIMARY KEY")
		cols = append(cols, sqliteColumn{name: name, rowidAlias: alias})
	}
	return cols
}
