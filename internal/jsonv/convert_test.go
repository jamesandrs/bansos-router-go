package jsonv

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
)

func TestFromAnyMatchesRoundTrip(t *testing.T) {
	samples := []any{
		nil, true, false, "text <env> & \"quotes\"",
		0.0, 1.0, -1.5, 1000000.0, 1e21, 1e-7, 123456789.123456789,
		[]any{1.0, "two", nil, []any{}},
		map[string]any{"b": 1.0, "a": map[string]any{"z": []any{true}}, "m": "x"},
		map[string]any{},
	}
	for _, sample := range samples {
		data, err := json.Marshal(sample)
		if err != nil {
			t.Fatal(err)
		}
		roundTrip, err := Parse(data)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := FromAny(sample).String(), roundTrip.String(); got != want {
			t.Errorf("FromAny(%#v) = %s, round trip %s", sample, got, want)
		}
	}
}

func TestToAnyMatchesUnmarshal(t *testing.T) {
	docs := []string{
		`null`, `true`, `"s"`, `1.5e3`, `[1,"a",null]`,
		`{"a":1,"a":2,"b":{"c":[true]}}`, `{}`,
	}
	for _, doc := range docs {
		v, err := Parse([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		var want any
		if err := json.Unmarshal([]byte(doc), &want); err != nil {
			t.Fatal(err)
		}
		if got := v.ToAny(); !reflect.DeepEqual(got, want) {
			t.Errorf("ToAny(%s) = %#v, want %#v", doc, got, want)
		}
	}
}

func BenchmarkFromAnyLarge(b *testing.B) {
	history := make([]any, 160)
	for i := range history {
		history[i] = map[string]any{"role": "user", "content": "lorem ipsum dolor sit amet"}
	}
	body := map[string]any{"model": "m", "messages": history}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = FromAny(body)
	}
}

func FuzzAppendString(f *testing.F) {
	f.Add("plain")
	f.Add("quote \" backslash \\ newline \n tab \t")
	f.Add("<env> & html")
	f.Add("  ")
	f.Add("\x00\x01\x1f\x7f")
	f.Add("\xff\xfe invalid utf8")
	f.Add("emoji 🚀 ünïcode")
	f.Fuzz(func(t *testing.T, s string) {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(s); err != nil {
			t.Fatal(err)
		}
		want := buf.Bytes()
		want = want[:len(want)-1]
		if got := appendString(nil, s); !bytes.Equal(got, want) {
			t.Errorf("appendString(%q) = %s, want %s", s, got, want)
		}
	})
}
