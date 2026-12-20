package server

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"
)

// Dashboard: Preact UI from web/, built with Vite+ (Bun runtime) into
// ui-dist/ and
// embedded here (bun run build:ui). ui-dist is NOT committed (only
// .gitkeep, so the embed compiles): CI and release workflows build the
// dashboard on demand before vet/test/GoReleaser. A binary built with
// plain `go build` serves a placeholder page until build:ui has run.
//
//go:embed all:ui-dist
var uiDist embed.FS

var uiFS, _ = fs.Sub(uiDist, "ui-dist")

const notFoundHTML = `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>Page Not Found | Bansos Router</title>
</head>
<body style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;background:#111113;color:#f4f4f6;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0;padding:1.5rem;box-sizing:border-box;">
  <div style="max-width:400px;width:100%;text-align:center;background:#16161a;border:1px solid #23232a;border-radius:1rem;padding:2.5rem 2rem;">
    <h1 style="font-size:1.125rem;font-weight:700;margin:0 0 0.5rem 0;color:#ffffff;">Page Not Found</h1>
    <p style="font-size:0.8125rem;color:#9393a0;margin:0 0 1.5rem 0;line-height:1.5;">This page does not exist.</p>
    <a href="/" style="color:#60a5fa;font-weight:600;font-size:0.8125rem;text-decoration:none;">&larr; Back to Dashboard</a>
  </div>
</body>
</html>`

func securityHeaders(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy",
		"default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
}

func isStaticPath(clean, path string) bool {
	switch path {
	case "", "/index.html", "/favicon.ico", "/favicon.svg", "/favicon.png",
		"/apple-touch-icon.png", "/manifest.json", "/robots.txt":
		return true
	}
	return strings.HasPrefix(clean, "/assets/") ||
		strings.HasPrefix(clean, "/fonts/") ||
		strings.HasPrefix(clean, "/harnesses/")
}

// Text assets are precompressed once, on first UI request (not at daemon
// startup, which is benchmarked to /health): the dashboard bundle is
// ~340 kB raw, ~75 kB brotli, and it is served to phones over LAN.
type uiAsset struct {
	raw  []byte
	br   []byte
	gz   []byte
	etag string
}

var (
	uiAssetsOnce sync.Once
	uiAssets     map[string]*uiAsset
)

func loadUIAssets() {
	uiAssets = map[string]*uiAsset{}
	_ = fs.WalkDir(uiFS, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(uiFS, name)
		if err != nil {
			return nil
		}
		a := &uiAsset{raw: data}
		sum := sha256.Sum256(data)
		a.etag = `"` + hex.EncodeToString(sum[:8]) + `"`
		switch path.Ext(name) {
		case ".js", ".css", ".html", ".svg", ".json", ".txt":
			if strings.HasPrefix(name, "harnesses/") {
				break
			}
			var brBuf, gzBuf bytes.Buffer
			bw := brotli.NewWriterLevel(&brBuf, 7) // quality 11 measured 1.7s first-hit, 9 0.5s; 7 keeps most of the win
			_, _ = bw.Write(data)
			_ = bw.Close()
			gw, _ := gzip.NewWriterLevel(&gzBuf, gzip.BestCompression)
			_, _ = gw.Write(data)
			_ = gw.Close()
			// only keep a compressed form that actually wins
			if brBuf.Len() < len(data) {
				a.br = brBuf.Bytes()
			}
			if gzBuf.Len() < len(data) {
				a.gz = gzBuf.Bytes()
			}
		}
		uiAssets[name] = a
		return nil
	})
}

func acceptsEncoding(r *http.Request, enc string) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		name, _, _ := strings.Cut(strings.TrimSpace(part), ";")
		if name == enc || name == "*" {
			return true
		}
	}
	return false
}

const uiNotBuiltHTML = `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>Dashboard Not Built | Bansos Router</title>
</head>
<body style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;background:#111113;color:#f4f4f6;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0;padding:1.5rem;box-sizing:border-box;">
  <div style="max-width:480px;width:100%;text-align:center;background:#16161a;border:1px solid #23232a;border-radius:1rem;padding:2.5rem 2rem;">
    <h1 style="font-size:1.125rem;font-weight:700;margin:0 0 0.5rem 0;color:#ffffff;">Dashboard Not Built</h1>
    <p style="font-size:0.8125rem;color:#9393a0;margin:0;line-height:1.5;">This binary was built without the web dashboard. Build it with <code>bun run build:ui</code> and rebuild bansos-go, or use a release binary. The API is running normally.</p>
  </div>
</body>
</html>`

func (s *Server) serveUI(w http.ResponseWriter, r *http.Request, clean string) {
	name := strings.TrimPrefix(path.Clean("/"+clean), "/")
	if name == "" || name == "." {
		name = "index.html"
	}
	uiAssetsOnce.Do(loadUIAssets)
	asset, ok := uiAssets[name]
	if !ok {
		if strings.HasPrefix(clean, "/assets/") || strings.HasPrefix(clean, "/fonts/") ||
			strings.HasPrefix(clean, "/harnesses/") {
			s.sendJSON(w, r, 404, errBody("asset not found"), nil)
			return
		}
		// SPA fallback
		name = "index.html"
		asset, ok = uiAssets[name]
		if !ok {
			// ui-dist not built into this binary (plain go build)
			h := w.Header()
			h.Set("Content-Type", "text/html; charset=utf-8")
			h.Set("Content-Length", strconv.Itoa(len(uiNotBuiltHTML)))
			h.Set("Cache-Control", "no-cache")
			securityHeaders(h)
			w.WriteHeader(200)
			_, _ = w.Write([]byte(uiNotBuiltHTML))
			return
		}
	}
	data := asset.raw
	ctype := mime.TypeByExtension(path.Ext(name))
	if ctype == "" {
		ctype = http.DetectContentType(data)
	}
	h := w.Header()
	h.Set("Content-Type", ctype)
	if strings.HasPrefix(clean, "/assets/") {
		// content-hashed by Vite+
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "no-cache")
		h.Set("ETag", asset.etag)
		if r.Header.Get("If-None-Match") == asset.etag {
			securityHeaders(h)
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	// negotiate precompressed form; identity stays the fallback
	body := data
	if asset.br != nil && acceptsEncoding(r, "br") {
		body = asset.br
		h.Set("Content-Encoding", "br")
	} else if asset.gz != nil && acceptsEncoding(r, "gzip") {
		body = asset.gz
		h.Set("Content-Encoding", "gzip")
	}
	if asset.br != nil || asset.gz != nil {
		h.Set("Vary", "Accept-Encoding")
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	securityHeaders(h)
	for k, v := range corsHeadersForOrigin(r.Header.Get("Origin")) {
		h.Set(k, v)
	}
	w.WriteHeader(200)
	_, _ = w.Write(body)
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	// SPA fallback for browser navigations outside the API surface
	if r.Method == "GET" && strings.Contains(r.Header.Get("Accept"), "text/html") &&
		!strings.HasPrefix(r.URL.Path, "/v1/") && !strings.HasPrefix(r.URL.Path, "/bansos-go/") {
		s.serveUI(w, r, "/index.html")
		return
	}
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		h := w.Header()
		h.Set("Content-Type", "text/html; charset=utf-8")
		h.Set("Content-Length", strconv.Itoa(len(notFoundHTML)))
		for k, v := range corsHeadersForOrigin(r.Header.Get("Origin")) {
			h.Set(k, v)
		}
		w.WriteHeader(404)
		_, _ = w.Write([]byte(notFoundHTML))
		return
	}
	s.sendJSON(w, r, 404, errBody("not found"), nil)
}
