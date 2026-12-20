package server

import (
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
)

// Dashboard: Preact UI from web/, built with Bun into ui-dist/ and
// embedded here (bun run build:ui). ui-dist is committed so `go build`
// works without Bun; CI rebuilds it before compiling releases.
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

func (s *Server) serveUI(w http.ResponseWriter, r *http.Request, clean string) {
	name := strings.TrimPrefix(path.Clean("/"+clean), "/")
	if name == "" || name == "." {
		name = "index.html"
	}
	data, err := fs.ReadFile(uiFS, name)
	if err != nil {
		if strings.HasPrefix(clean, "/assets/") || strings.HasPrefix(clean, "/fonts/") ||
			strings.HasPrefix(clean, "/harnesses/") {
			s.sendJSON(w, r, 404, errBody("asset not found"), nil)
			return
		}
		// SPA fallback
		name = "index.html"
		data, err = fs.ReadFile(uiFS, name)
		if err != nil {
			s.sendJSON(w, r, 404, errBody("asset not found"), nil)
			return
		}
	}
	ctype := mime.TypeByExtension(path.Ext(name))
	if ctype == "" {
		ctype = http.DetectContentType(data)
	}
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Length", strconv.Itoa(len(data)))
	if strings.HasPrefix(clean, "/assets/") {
		// content-hashed by Vite
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "no-cache")
	}
	securityHeaders(h)
	for k, v := range corsHeadersForOrigin(r.Header.Get("Origin")) {
		h.Set(k, v)
	}
	w.WriteHeader(200)
	_, _ = w.Write(data)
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
