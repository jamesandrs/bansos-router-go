package jsonv

import (
	"bytes"
	"encoding/json"
	"errors"
	"unicode/utf16"
	"unicode/utf8"
)

// Parse decodes JSON preserving key order and number literals. The
// native recursive-descent parser is ~4x the encoding/json token
// decoder it replaced on chat-sized bodies; any input it rejects
// falls back to the decoder path, so acceptance semantics can only
// widen to match encoding/json, never narrow. Equivalence on inputs
// the native parser accepts is fuzz-diffed in tests.
func Parse(data []byte) (Value, error) {
	p := &parser{data: data}
	v, err := p.value(0)
	if err == nil {
		p.ws()
		if p.i != len(p.data) {
			err = errors.New("trailing data")
		}
	}
	if err != nil {
		return parseSlow(data)
	}
	return v, nil
}

func parseSlow(data []byte) (Value, error) {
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

var errSyntax = errors.New("invalid JSON")

type parser struct {
	data []byte
	i    int
}

func (p *parser) ws() {
	for p.i < len(p.data) {
		switch p.data[p.i] {
		case ' ', '\t', '\n', '\r':
			p.i++
		default:
			return
		}
	}
}

func (p *parser) value(depth int) (Value, error) {
	if depth > 10000 {
		return Null(), errSyntax
	}
	p.ws()
	if p.i >= len(p.data) {
		return Null(), errSyntax
	}
	switch c := p.data[p.i]; {
	case c == '{':
		p.i++
		p.ws()
		if p.i < len(p.data) && p.data[p.i] == '}' {
			p.i++
			return Object(), nil
		}
		members := make([]Member, 0, 4)
		for {
			p.ws()
			key, err := p.str()
			if err != nil {
				return Null(), err
			}
			p.ws()
			if p.i >= len(p.data) || p.data[p.i] != ':' {
				return Null(), errSyntax
			}
			p.i++
			val, err := p.value(depth + 1)
			if err != nil {
				return Null(), err
			}
			members = append(members, Member{key, val})
			p.ws()
			if p.i >= len(p.data) {
				return Null(), errSyntax
			}
			if p.data[p.i] == ',' {
				p.i++
				continue
			}
			if p.data[p.i] == '}' {
				p.i++
				return Object(members...), nil
			}
			return Null(), errSyntax
		}
	case c == '[':
		p.i++
		p.ws()
		if p.i < len(p.data) && p.data[p.i] == ']' {
			p.i++
			return Array(), nil
		}
		items := make([]Value, 0, 8)
		for {
			val, err := p.value(depth + 1)
			if err != nil {
				return Null(), err
			}
			items = append(items, val)
			p.ws()
			if p.i >= len(p.data) {
				return Null(), errSyntax
			}
			if p.data[p.i] == ',' {
				p.i++
				continue
			}
			if p.data[p.i] == ']' {
				p.i++
				return Array(items...), nil
			}
			return Null(), errSyntax
		}
	case c == '"':
		s, err := p.str()
		if err != nil {
			return Null(), err
		}
		return Str(s), nil
	case c == 't':
		return p.literal("true", Bool(true))
	case c == 'f':
		return p.literal("false", Bool(false))
	case c == 'n':
		return p.literal("null", Null())
	default:
		return p.number()
	}
}

func (p *parser) literal(word string, v Value) (Value, error) {
	if p.i+len(word) <= len(p.data) && string(p.data[p.i:p.i+len(word)]) == word {
		p.i += len(word)
		return v, nil
	}
	return Null(), errSyntax
}

func (p *parser) number() (Value, error) {
	start := p.i
	if p.i < len(p.data) && p.data[p.i] == '-' {
		p.i++
	}
	if p.i >= len(p.data) {
		return Null(), errSyntax
	}
	if p.data[p.i] == '0' {
		p.i++
	} else if p.data[p.i] >= '1' && p.data[p.i] <= '9' {
		for p.i < len(p.data) && p.data[p.i] >= '0' && p.data[p.i] <= '9' {
			p.i++
		}
	} else {
		return Null(), errSyntax
	}
	if p.i < len(p.data) && p.data[p.i] == '.' {
		p.i++
		if p.i >= len(p.data) || p.data[p.i] < '0' || p.data[p.i] > '9' {
			return Null(), errSyntax
		}
		for p.i < len(p.data) && p.data[p.i] >= '0' && p.data[p.i] <= '9' {
			p.i++
		}
	}
	if p.i < len(p.data) && (p.data[p.i] == 'e' || p.data[p.i] == 'E') {
		p.i++
		if p.i < len(p.data) && (p.data[p.i] == '+' || p.data[p.i] == '-') {
			p.i++
		}
		if p.i >= len(p.data) || p.data[p.i] < '0' || p.data[p.i] > '9' {
			return Null(), errSyntax
		}
		for p.i < len(p.data) && p.data[p.i] >= '0' && p.data[p.i] <= '9' {
			p.i++
		}
	}
	return Value{kind: KindNumber, text: string(p.data[start:p.i])}, nil
}

// str parses a JSON string with encoding/json semantics: invalid
// UTF-8 and lone surrogates become U+FFFD.
func (p *parser) str() (string, error) {
	if p.i >= len(p.data) || p.data[p.i] != '"' {
		return "", errSyntax
	}
	p.i++
	start := p.i
	// Fast path: no escapes, valid UTF-8, no control chars.
	for p.i < len(p.data) {
		c := p.data[p.i]
		if c == '"' {
			s := string(p.data[start:p.i])
			p.i++
			return s, nil
		}
		if c == '\\' || c < 0x20 {
			break
		}
		if c < 0x80 {
			p.i++
			continue
		}
		r, size := utf8.DecodeRune(p.data[p.i:])
		if r == utf8.RuneError && size == 1 {
			break
		}
		p.i += size
	}
	// Slow path from the opening quote content.
	p.i = start
	var buf []byte
	for {
		if p.i >= len(p.data) {
			return "", errSyntax
		}
		c := p.data[p.i]
		switch {
		case c == '"':
			p.i++
			return string(buf), nil
		case c == '\\':
			p.i++
			if p.i >= len(p.data) {
				return "", errSyntax
			}
			esc := p.data[p.i]
			p.i++
			switch esc {
			case '"', '\\', '/':
				buf = append(buf, esc)
			case 'b':
				buf = append(buf, '\b')
			case 'f':
				buf = append(buf, '\f')
			case 'n':
				buf = append(buf, '\n')
			case 'r':
				buf = append(buf, '\r')
			case 't':
				buf = append(buf, '\t')
			case 'u':
				r, err := p.hex4()
				if err != nil {
					return "", err
				}
				if utf16.IsSurrogate(r) {
					// Try a following \uXXXX low surrogate.
					save := p.i
					if p.i+1 < len(p.data) && p.data[p.i] == '\\' && p.data[p.i+1] == 'u' {
						p.i += 2
						r2, err := p.hex4()
						if err == nil {
							if combined := utf16.DecodeRune(r, r2); combined != unicodeReplacement {
								buf = utf8.AppendRune(buf, combined)
								continue
							}
						}
						p.i = save
					}
					buf = utf8.AppendRune(buf, unicodeReplacement)
					continue
				}
				buf = utf8.AppendRune(buf, r)
			default:
				return "", errSyntax
			}
		case c < 0x20:
			return "", errSyntax
		case c < 0x80:
			buf = append(buf, c)
			p.i++
		default:
			r, size := utf8.DecodeRune(p.data[p.i:])
			if r == utf8.RuneError && size == 1 {
				buf = utf8.AppendRune(buf, unicodeReplacement)
				p.i++
				continue
			}
			buf = append(buf, p.data[p.i:p.i+size]...)
			p.i += size
		}
	}
}

const unicodeReplacement = '�'

func (p *parser) hex4() (rune, error) {
	if p.i+4 > len(p.data) {
		return 0, errSyntax
	}
	var r rune
	for _, c := range p.data[p.i : p.i+4] {
		r <<= 4
		switch {
		case c >= '0' && c <= '9':
			r |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			r |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			r |= rune(c-'A') + 10
		default:
			return 0, errSyntax
		}
	}
	p.i += 4
	return r, nil
}
