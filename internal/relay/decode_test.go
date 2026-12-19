package relay

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"io"
	"net/http"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

func TestDecodeContentEncoding(t *testing.T) {
	plain := []byte("data: {\"id\":\"x\"}\n\ndata: [DONE]\n\n")
	encoders := map[string]func() []byte{
		"gzip": func() []byte {
			var b bytes.Buffer
			w := gzip.NewWriter(&b)
			_, _ = w.Write(plain)
			_ = w.Close()
			return b.Bytes()
		},
		"deflate": func() []byte {
			var b bytes.Buffer
			w, _ := flate.NewWriter(&b, flate.DefaultCompression)
			_, _ = w.Write(plain)
			_ = w.Close()
			return b.Bytes()
		},
		"br": func() []byte {
			var b bytes.Buffer
			w := brotli.NewWriter(&b)
			_, _ = w.Write(plain)
			_ = w.Close()
			return b.Bytes()
		},
		"zstd": func() []byte {
			var b bytes.Buffer
			w, _ := zstd.NewWriter(&b)
			_, _ = w.Write(plain)
			_ = w.Close()
			return b.Bytes()
		},
	}
	for enc, encode := range encoders {
		res := &http.Response{
			Header: http.Header{"Content-Encoding": {enc}},
			Body:   io.NopCloser(bytes.NewReader(encode())),
		}
		decodeContentEncoding(res)
		got, err := io.ReadAll(res.Body)
		if err != nil || !bytes.Equal(got, plain) {
			t.Errorf("%s: got %q err %v", enc, got, err)
		}
		if res.Header.Get("Content-Encoding") != "" || !res.Uncompressed {
			t.Errorf("%s: headers not cleaned", enc)
		}
	}
}
