package relay

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// AllowedTargets are the only upstream origins that may be reached via
// the relay (TS ALLOWED_TARGETS in src/relay/egress.ts). Each entry
// equals a keyless upstream chatUrl origin.
var AllowedTargets = []string{
	"https://opencode.ai",
	"https://api.kilo.ai",
	"https://api.llm7.io",
}

// State is the egress-relevant slice of the persisted relay state.
type State struct {
	Enabled bool
	URL     string
}

// Doer is the subset of http.Client Fetch needs.
type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

// Origin returns the JS URL.origin of raw: scheme://host with the host
// lower-cased and a default port dropped. ok is false for a relative or
// unparsable URL (JS `new URL` throws there).
func Origin(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]" // IPv6 literal
	}
	if port := u.Port(); port != "" &&
		!((u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80")) {
		host += ":" + port
	}
	return strings.ToLower(u.Scheme) + "://" + host, true
}

func allowedTarget(origin string) bool {
	for _, target := range AllowedTargets {
		if origin == target {
			return true
		}
	}
	return false
}

func do(client Doer, ctx context.Context, method, rawURL string, headers http.Header, body []byte) (*http.Response, error) {
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, err
	}
	if headers != nil {
		req.Header = headers.Clone()
	}
	if client == nil {
		client = http.DefaultClient
	}
	res, err := client.Do(req)
	if err == nil && res != nil && !res.Uncompressed {
		decodeContentEncoding(res)
	}
	return res, err
}

// Fetch is relayFetch (src/relay/egress.ts): direct when the relay is
// disabled, has no URL, relayPermitted is false (strict security, or an
// upstream whose relayAllowed is false), or the target origin is not in
// AllowedTargets. Otherwise the request goes to the relay URL with
// x-relay-target / x-relay-path naming the real destination, falling
// back to a direct request when the relay request itself errors. An
// HTTP error status from the relay is returned as-is, as in TS.
func Fetch(ctx context.Context, client Doer, state State, method, targetURL string, headers http.Header, body []byte, relayPermitted bool) (*http.Response, error) {
	if !relayPermitted || !state.Enabled || state.URL == "" {
		return do(client, ctx, method, targetURL, headers, body)
	}
	origin, ok := Origin(targetURL)
	if !ok || !allowedTarget(origin) {
		return do(client, ctx, method, targetURL, headers, body)
	}
	u, err := url.Parse(targetURL)
	if err != nil {
		return do(client, ctx, method, targetURL, headers, body)
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	if u.RawQuery != "" {
		path += "?" + u.RawQuery
	}
	relayHeaders := headers.Clone()
	if relayHeaders == nil {
		relayHeaders = http.Header{}
	}
	relayHeaders.Set("x-relay-target", origin)
	relayHeaders.Set("x-relay-path", path)
	res, err := do(client, ctx, method, state.URL, relayHeaders, body)
	if err != nil {
		return do(client, ctx, method, targetURL, headers, body)
	}
	return res, nil
}

// decodeContentEncoding undoes Content-Encoding codings we
// advertise (Bun fetch sends "gzip, deflate, br, zstd"; Go's
// transport only auto-decodes gzip it requested itself, and the
// raw zen transport requests nothing). Codings are listed in
// application order, so decode in reverse. Unknown codings are
// left untouched.
func decodeContentEncoding(res *http.Response) {
	enc := res.Header.Get("Content-Encoding")
	if enc == "" {
		return
	}
	codings := strings.Split(enc, ",")
	body := res.Body
	decoded := false
	for i := len(codings) - 1; i >= 0; i-- {
		switch strings.TrimSpace(strings.ToLower(codings[i])) {
		case "gzip", "x-gzip":
			gz, err := gzip.NewReader(body)
			if err != nil {
				return
			}
			body = gz
		case "deflate":
			body = flate.NewReader(body)
		case "br":
			body = io.NopCloser(brotli.NewReader(body))
		case "zstd":
			zr, err := zstd.NewReader(body)
			if err != nil {
				return
			}
			body = zr.IOReadCloser()
		case "identity", "":
			continue
		default:
			return
		}
		decoded = true
	}
	if !decoded {
		return
	}
	res.Body = body
	res.Header.Del("Content-Encoding")
	res.Header.Del("Content-Length")
	res.ContentLength = -1
	res.Uncompressed = true
}
