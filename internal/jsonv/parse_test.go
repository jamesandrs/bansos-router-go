package jsonv

import "testing"

func FuzzParseDiff(f *testing.F) {
	seeds := []string{
		`{"a":1,"b":[true,false,null,"x"],"c":{"d":-1.5e+10}}`,
		`"hello\nworld \"quoted\" \\ \/ \b\f\r\t"`,
		`"é😀"`,
		`"\ud83d\ude00"`,
		`"\ud83d lone"`,
		`"\ude00\ud83d"`,
		`[0,-0,1e-9,123456789012345678901234567890]`,
		`{"dup":1,"dup":2}`,
		`  {  "spaced" : [ ] , "empty" : { } }  `,
		`""`,
		`{"nested":{"deep":[[[{"x":"y"}]]]}}`,
		`not json`,
		`{"a":}`,
		`[1,]`,
		`01`,
		`1.`,
		`"unterminated`,
		"\"\xff\xfe invalid utf8\"",
		`"\u00zz"`,
		`truex`,
		``,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		got, gotErr := Parse(data)
		want, wantErr := parseSlow(data)
		if (gotErr == nil) != (wantErr == nil) {
			t.Fatalf("Parse(%q) err=%v, slow err=%v", data, gotErr, wantErr)
		}
		if gotErr == nil && got.String() != want.String() {
			t.Fatalf("Parse(%q) = %s, slow = %s", data, got.String(), want.String())
		}
	})
}
