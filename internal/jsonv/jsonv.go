// Package jsonv is an insertion-ordered JSON value, preserving object
// key order and number literals the way JS objects do. Protocol
// translation depends on both.
package jsonv

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

type Kind int

const (
	KindNull Kind = iota
	KindBool
	KindNumber
	KindString
	KindArray
	KindObject
)

type Member struct {
	Key   string
	Value Value
}

type Value struct {
	kind Kind
	b    bool
	text string
	arr  []Value
	obj  []Member
}

func Null() Value        { return Value{} }
func Undefined() Value   { return Object(Member{"$undefined", Bool(true)}) }
func Bool(b bool) Value  { return Value{kind: KindBool, b: b} }
func Str(s string) Value { return Value{kind: KindString, text: s} }
func Int(n int64) Value  { return Value{kind: KindNumber, text: strconv.FormatInt(n, 10)} }
func Float(f float64) Value {
	if math.IsNaN(f) {
		return Object(Member{"$num", Str("NaN")})
	}
	if math.IsInf(f, 1) {
		return Object(Member{"$num", Str("Infinity")})
	}
	if math.IsInf(f, -1) {
		return Object(Member{"$num", Str("-Infinity")})
	}
	return Value{kind: KindNumber, text: strconv.FormatFloat(f, 'g', -1, 64)}
}
func Array(items ...Value) Value {
	if items == nil {
		items = []Value{}
	}
	return Value{kind: KindArray, arr: items}
}
func Object(members ...Member) Value {
	if members == nil {
		members = []Member{}
	}
	return Value{kind: KindObject, obj: members}
}

func (v Value) Kind() Kind   { return v.kind }
func (v Value) IsNull() bool { return v.kind == KindNull }
func (v Value) IsUndefined() bool {
	if v.kind != KindObject || len(v.obj) != 1 {
		return false
	}
	m := v.obj[0]
	return m.Key == "$undefined" && m.Value.kind == KindBool && m.Value.b
}
func (v Value) AsBool() (bool, bool)     { return v.b, v.kind == KindBool }
func (v Value) AsString() (string, bool) { return v.text, v.kind == KindString }
func (v Value) Literal() string          { return v.text }
func (v Value) AsFloat() (float64, bool) {
	if v.kind != KindNumber {
		return 0, false
	}
	f, err := strconv.ParseFloat(v.text, 64)
	return f, err == nil
}
func (v Value) Items() []Value    { return v.arr }
func (v Value) Members() []Member { return v.obj }
func (v Value) Len() int          { return len(v.arr) + len(v.obj) }
func (v Value) Get(key string) (Value, bool) {
	if v.kind != KindObject {
		return Null(), false
	}
	for _, m := range v.obj {
		if m.Key == key {
			return m.Value, true
		}
	}
	return Null(), false
}

// With returns a copy with key set (existing key keeps its position,
// new key appends — JS spread/assignment order).
func (v Value) With(key string, val Value) Value {
	out := Object(append([]Member{}, v.obj...)...)
	for i, m := range out.obj {
		if m.Key == key {
			out.obj[i].Value = val
			return out
		}
	}
	out.obj = append(out.obj, Member{key, val})
	return out
}

func Equal(a, b Value) bool {
	if a.kind != b.kind {
		return false
	}
	switch a.kind {
	case KindBool:
		return a.b == b.b
	case KindNumber, KindString:
		return a.text == b.text
	case KindArray:
		if len(a.arr) != len(b.arr) {
			return false
		}
		for i := range a.arr {
			if !Equal(a.arr[i], b.arr[i]) {
				return false
			}
		}
		return true
	case KindObject:
		if len(a.obj) != len(b.obj) {
			return false
		}
		for i := range a.obj {
			if a.obj[i].Key != b.obj[i].Key || !Equal(a.obj[i].Value, b.obj[i].Value) {
				return false
			}
		}
		return true
	}
	return true
}

func (v Value) String() string { return string(v.Append(nil)) }

func (v Value) Append(dst []byte) []byte {
	switch v.kind {
	case KindNull:
		return append(dst, "null"...)
	case KindBool:
		return strconv.AppendBool(dst, v.b)
	case KindNumber:
		return append(dst, v.text...)
	case KindString:
		return appendString(dst, v.text)
	case KindArray:
		dst = append(dst, '[')
		for i, item := range v.arr {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = item.Append(dst)
		}
		return append(dst, ']')
	case KindObject:
		dst = append(dst, '{')
		for i, m := range v.obj {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendString(dst, m.Key)
			dst = append(dst, ':')
			dst = m.Value.Append(dst)
		}
		return append(dst, '}')
	}
	return dst
}

// appendString is encoding/json with SetEscapeHTML(false), hand-rolled:
// the Encoder+Buffer per string/node was tens of thousands of tiny
// allocations on a large chat body. Byte-identical output (fuzz-diffed
// in tests): escapes ", \\, \n, \r, \t, other controls as \u00XX,
// U+2028/U+2029, and invalid UTF-8 as \ufffd.
func appendString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		if b := s[i]; b < 0x80 {
			if b >= 0x20 && b != '"' && b != '\\' {
				i++
				continue
			}
			dst = append(dst, s[start:i]...)
			switch b {
			case '"', '\\':
				dst = append(dst, '\\', b)
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hexDigit(b>>4), hexDigit(b&0xf))
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\\', 'u', 'f', 'f', 'f', 'd') // encoding/json (go1.25) escape form
			i++
			start = i
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\\', 'u', '2', '0', '2', hexDigit(byte(r&0xf)))
			i += size
			start = i
			continue
		}
		i += size
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

func hexDigit(n byte) byte {
	if n < 10 {
		return '0' + n
	}
	return 'a' + n - 10
}

func Parse(data []byte) (Value, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := decode(dec)
	if err != nil {
		return Null(), err
	}
	if dec.More() {
		return Null(), errors.New("trailing data")
	}
	return v, nil
}

func decode(dec *json.Decoder) (Value, error) {
	tok, err := dec.Token()
	if err != nil {
		return Null(), err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			members := []Member{}
			for dec.More() {
				ktok, err := dec.Token()
				if err != nil {
					return Null(), err
				}
				val, err := decode(dec)
				if err != nil {
					return Null(), err
				}
				members = append(members, Member{ktok.(string), val})
			}
			_, err := dec.Token()
			return Object(members...), err
		case '[':
			items := []Value{}
			for dec.More() {
				val, err := decode(dec)
				if err != nil {
					return Null(), err
				}
				items = append(items, val)
			}
			_, err := dec.Token()
			return Array(items...), err
		}
	case bool:
		return Bool(t), nil
	case json.Number:
		return Value{kind: KindNumber, text: t.String()}, nil
	case string:
		return Str(t), nil
	case nil:
		return Null(), nil
	}
	return Null(), errors.New("unexpected token")
}

// Map is an insertion-ordered map (JS Map/object key order).
type Map[V any] struct {
	keys []string
	vals map[string]V
}

func NewMap[V any]() *Map[V] { return &Map[V]{vals: map[string]V{}} }
func (m *Map[V]) Len() int   { return len(m.keys) }
func (m *Map[V]) Get(key string) (V, bool) {
	v, ok := m.vals[key]
	return v, ok
}
func (m *Map[V]) Has(key string) bool { _, ok := m.vals[key]; return ok }
func (m *Map[V]) Set(key string, val V) {
	if _, ok := m.vals[key]; !ok {
		m.keys = append(m.keys, key)
	}
	m.vals[key] = val
}
func (m *Map[V]) Delete(key string) bool {
	if _, ok := m.vals[key]; !ok {
		return false
	}
	delete(m.vals, key)
	for i, k := range m.keys {
		if k == key {
			m.keys = append(m.keys[:i], m.keys[i+1:]...)
			break
		}
	}
	return true
}
func (m *Map[V]) Keys() []string { return append([]string{}, m.keys...) }

// UTF-16 helpers matching JS string indexing.
func Units(s string) []uint16 { return utf16.Encode([]rune(s)) }

func SliceText(units []uint16, start, end int) string {
	if start < 0 {
		start = 0
	}
	if end > len(units) {
		end = len(units)
	}
	if start > end {
		start = end
	}
	return string(utf16.Decode(units[start:end]))
}

func UTF16String(units []uint16) Value {
	items := []Value{}
	for _, u := range units {
		items = append(items, Int(int64(u)))
	}
	return Object(Member{"$utf16", Array(items...)})
}

func StringUnits(v Value) ([]uint16, bool) {
	if v.kind == KindString {
		return Units(v.text), true
	}
	if arr, ok := v.Get("$utf16"); ok && arr.kind == KindArray {
		units := []uint16{}
		for _, item := range arr.arr {
			if f, ok := item.AsFloat(); ok {
				units = append(units, uint16(f))
			}
		}
		return units, true
	}
	return nil, false
}

func String(v Value) (string, error) {
	if units, ok := StringUnits(v); ok {
		return SliceText(units, 0, len(units)), nil
	}
	return "", errors.New("not a string")
}
