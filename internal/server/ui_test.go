package server

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
)

func uiAssetName(t *testing.T, ext string) string {
	t.Helper()
	uiAssetsOnce.Do(loadUIAssets)
	for name := range uiAssets {
		if strings.HasPrefix(name, "assets/") && strings.HasSuffix(name, ext) {
			return name
		}
	}
	// ui-dist is built on demand (workflows / bun run build:ui); a plain
	// go test without it has no bundle to compress. CI builds it first.
	t.Skipf("no %s asset in ui-dist; run bun run build:ui", ext)
	return ""
}

func TestServeUICompression(t *testing.T) {
	s := &Server{}
	name := uiAssetName(t, ".js")
	raw := uiAssets[name].raw

	for _, tc := range []struct {
		enc    string
		decode func([]byte) ([]byte, error)
	}{
		{"br", func(b []byte) ([]byte, error) { return io.ReadAll(brotli.NewReader(bytes.NewReader(b))) }},
		{"gzip", func(b []byte) ([]byte, error) {
			r, err := gzip.NewReader(bytes.NewReader(b))
			if err != nil {
				return nil, err
			}
			return io.ReadAll(r)
		}},
	} {
		req := httptest.NewRequest("GET", "/"+name, nil)
		req.Header.Set("Accept-Encoding", tc.enc)
		rec := httptest.NewRecorder()
		s.serveUI(rec, req, "/"+name)
		if rec.Code != 200 {
			t.Fatalf("%s: status %d", tc.enc, rec.Code)
		}
		if got := rec.Header().Get("Content-Encoding"); got != tc.enc {
			t.Fatalf("%s: Content-Encoding %q", tc.enc, got)
		}
		if rec.Body.Len() >= len(raw) {
			t.Fatalf("%s: compressed %d not smaller than raw %d", tc.enc, rec.Body.Len(), len(raw))
		}
		decoded, err := tc.decode(rec.Body.Bytes())
		if err != nil || !bytes.Equal(decoded, raw) {
			t.Fatalf("%s: round-trip mismatch err=%v", tc.enc, err)
		}
		if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
			t.Fatalf("%s: Cache-Control %q", tc.enc, cc)
		}
	}

	// identity when the client accepts no encoding
	req := httptest.NewRequest("GET", "/"+name, nil)
	rec := httptest.NewRecorder()
	s.serveUI(rec, req, "/"+name)
	if rec.Header().Get("Content-Encoding") != "" || !bytes.Equal(rec.Body.Bytes(), raw) {
		t.Fatal("identity response mismatch")
	}
}

func TestServeUIETag(t *testing.T) {
	uiAssetsOnce.Do(loadUIAssets)
	if _, ok := uiAssets["index.html"]; !ok {
		t.Skip("ui-dist not built; run bun run build:ui")
	}
	s := &Server{}
	req := httptest.NewRequest("GET", "/", nil)
	rec := httptest.NewRecorder()
	s.serveUI(rec, req, "/")
	etag := rec.Header().Get("ETag")
	if rec.Code != 200 || etag == "" {
		t.Fatalf("index: status %d etag %q", rec.Code, etag)
	}
	req2 := httptest.NewRequest("GET", "/", nil)
	req2.Header.Set("If-None-Match", etag)
	rec2 := httptest.NewRecorder()
	s.serveUI(rec2, req2, "/")
	if rec2.Code != http.StatusNotModified || rec2.Body.Len() != 0 {
		t.Fatalf("etag revalidate: status %d body %d bytes", rec2.Code, rec2.Body.Len())
	}
}
