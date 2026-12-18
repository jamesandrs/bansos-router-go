package server

import (
	"net/http"
	"strconv"
	"strings"
)

// The dashboard is the existing Preact UI, built with Bun and embedded
// via go:embed (see PORTING.md). Until that build lands, serve the same
// "daemon is online" placeholder the TS daemon serves without a bundle.
const placeholderHTML = `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>bansos-router</title>
</head>
<body style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',Roboto,Helvetica,Arial,sans-serif;background:#111113;color:#f4f4f6;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0;padding:1.5rem;box-sizing:border-box;">
  <div style="max-width:460px;width:100%;text-align:center;background:#16161a;border:1px solid #23232a;border-radius:1rem;padding:2.5rem 2rem;box-shadow:0 20px 25px -5px rgba(0,0,0,0.5);">
    <h1 style="font-size:1.25rem;font-weight:700;margin:0 0 0.5rem 0;color:#ffffff;letter-spacing:-0.025em;">bansos-router daemon is online</h1>
    <p style="font-size:0.875rem;color:#9393a0;margin:0 0 1.5rem 0;line-height:1.5;">Web UI bundle is not built yet. The Bun UI build (embedded via go:embed) is pending; the daemon API is fully live.</p>
    <div style="font-size:0.75rem;color:#71717a;border-top:1px solid #23232a;padding-top:1rem;line-height:1.6;">
      API live at <span style="font-family:monospace;color:#a1a1aa;">/v1/chat/completions</span> &amp; <span style="font-family:monospace;color:#a1a1aa;">/v1/models</span>
    </div>
  </div>
</body>
</html>`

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
	// no embedded bundle yet: icons get a quiet 204, bundle assets 404,
	// everything else the placeholder (SPA routes included)
	switch clean {
	case "/favicon.ico", "/favicon.svg", "/favicon.png", "/apple-touch-icon.png":
		w.WriteHeader(204)
		return
	}
	if strings.HasPrefix(clean, "/assets/") || strings.HasPrefix(clean, "/fonts/") ||
		strings.HasPrefix(clean, "/harnesses/") {
		s.sendJSON(w, r, 404, errBody("asset not found"), nil)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(placeholderHTML)))
	h.Set("Cache-Control", "no-cache")
	securityHeaders(h)
	for k, v := range corsHeadersForOrigin(r.Header.Get("Origin")) {
		h.Set(k, v)
	}
	w.WriteHeader(200)
	_, _ = w.Write([]byte(placeholderHTML))
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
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
