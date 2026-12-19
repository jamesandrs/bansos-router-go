package tlsroots

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// OrderedTransport is a raw HTTP/1.1 RoundTripper that writes the
// request line and headers manually, in the exact lowercase
// insertion order Node fetch (undici) uses in the TS daemon:
//
//	content-type, user-agent, authorization, x-opencode-client,
//	x-opencode-project, x-opencode-session, x-opencode-session-id,
//	x-session-affinity, x-session-id, b3, traceparent, accept,
//	accept-encoding, host, connection, content-length
//
// Go's http.Transport sorts header names alphabetically and
// canonicalizes casing, which the Zen free-tier gate fingerprints:
// identical body/headers 429 as FreeUsageLimitError from Go while
// the TS daemon passes on the same device/IP. Header names not in
// the known list are written (lowercased, sorted) before accept;
// host/connection/content-length always close the header block,
// as undici appends them.
//
// One connection per request, no pooling, no proxy: this exists
// only for direct Zen egress. Requests for which Match returns
// false delegate to Fallback (http.DefaultTransport when nil), so
// relay egress and every other upstream keep the stock transport.
type OrderedTransport struct {
	// Match selects requests handled raw; nil matches all.
	Match func(*http.Request) bool
	// Fallback handles non-matching requests; nil uses
	// http.DefaultTransport (resolved per request, so Install's
	// replacement is honored).
	Fallback http.RoundTripper
	// DialContext dials the TCP connection; nil uses this
	// package's DNS-fallback DialContext (Termux-safe).
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	// TLSConfig is cloned per request; ServerName and RootCAs are
	// filled from the URL and RootCAs() when unset, and NextProtos
	// is forced to http/1.1.
	TLSConfig *tls.Config
}

// zenHeaderOrder is the TS/undici wire order for known headers.
// x-opencode-parent-session-id / x-parent-session-id are opencode
// passthrough headers, x-opencode-request is the catalog header;
// they sit next to their siblings.
var zenHeaderOrder = []string{
	"content-type",
	"user-agent",
	"authorization",
	"x-opencode-client",
	"x-opencode-project",
	"x-opencode-session",
	"x-opencode-session-id",
	"x-opencode-parent-session-id",
	"x-session-affinity",
	"x-session-id",
	"x-parent-session-id",
	"b3",
	"traceparent",
	"x-opencode-request",
	// unknown headers go here, sorted
	"accept",
	"accept-encoding",
	// host, connection, content-length are appended last
}

func (t *OrderedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.Match != nil && !t.Match(req) {
		fallback := t.Fallback
		if fallback == nil {
			fallback = http.DefaultTransport
		}
		return fallback.RoundTrip(req)
	}
	if req.URL == nil || req.URL.Host == "" {
		return nil, fmt.Errorf("tlsroots: ordered transport: request has no URL host")
	}
	scheme := strings.ToLower(req.URL.Scheme)
	if scheme != "https" && scheme != "http" {
		return nil, fmt.Errorf("tlsroots: ordered transport: unsupported scheme %q", req.URL.Scheme)
	}
	ctx := req.Context()

	// Resolve the body length up front: content-length closes the
	// header block, so it must be known before writing. Relay
	// always hands us a bytes.Reader with a known length; only an
	// unknown-length body is buffered.
	var buffered []byte
	contentLength := req.ContentLength
	if req.Body != nil && contentLength < 0 {
		data, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
		buffered = data
		contentLength = int64(len(data))
	}
	if contentLength < 0 {
		contentLength = 0
	}

	host := req.URL.Hostname()
	port := req.URL.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	dial := t.DialContext
	if dial == nil {
		dial = DialContext
	}
	conn, err := dial(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return nil, err
	}
	// ctx deadline bounds the whole exchange including body reads
	// (http.Client.Timeout semantics); ctx cancellation without a
	// deadline closes the connection from the watcher below.
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stopWatch := watchContext(ctx, conn)
	fail := func(err error) (*http.Response, error) {
		stopWatch()
		_ = conn.Close()
		return nil, err
	}

	var tlsState *tls.ConnectionState
	if scheme == "https" {
		cfg := &tls.Config{}
		if t.TLSConfig != nil {
			cfg = t.TLSConfig.Clone()
		}
		if cfg.ServerName == "" && net.ParseIP(host) == nil {
			cfg.ServerName = host
		}
		if cfg.RootCAs == nil {
			cfg.RootCAs = RootCAs()
		}
		cfg.NextProtos = []string{"http/1.1"}
		tlsConn := tls.Client(conn, cfg)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return fail(err)
		}
		state := tlsConn.ConnectionState()
		tlsState = &state
		conn = tlsConn
	}

	if err := writeOrderedRequest(conn, req, contentLength, buffered); err != nil {
		return fail(err)
	}

	br := bufio.NewReader(conn)
	var res *http.Response
	for {
		res, err = http.ReadResponse(br, req)
		if err != nil {
			return fail(err)
		}
		// Interim 1xx (e.g. 100 Continue): no body, read the real
		// response next, like http.Transport does.
		if res.StatusCode >= 100 && res.StatusCode < 200 && res.StatusCode != http.StatusSwitchingProtocols {
			_ = res.Body.Close()
			continue
		}
		break
	}
	res.Request = req
	res.TLS = tlsState
	// ReadResponse transparently handles chunked and
	// content-length bodies and leaves gzip to the relay layer.
	// The wrapper owns the connection: Close (or EOF) closes it
	// and stops the ctx watcher, so streaming bodies stay live
	// until the caller is done.
	res.Body = &rawBody{Reader: res.Body, conn: conn, stop: stopWatch}
	return res, nil
}

// watchContext closes conn when ctx is cancelled. The returned
// stop func ends the watcher; call it exactly once when the
// exchange is over.
func watchContext(ctx context.Context, conn net.Conn) func() {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}

type rawBody struct {
	io.Reader
	conn net.Conn
	stop func()
	once sync.Once
}

func (b *rawBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		b.Close()
	}
	return n, err
}

func (b *rawBody) Close() error {
	var err error
	b.once.Do(func() {
		b.stop()
		if closer, ok := b.Reader.(io.Closer); ok {
			err = closer.Close()
		}
		if cerr := b.conn.Close(); err == nil {
			err = cerr
		}
	})
	return err
}

func writeOrderedRequest(conn net.Conn, req *http.Request, contentLength int64, buffered []byte) error {
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	uri := req.URL.RequestURI()
	if uri == "" {
		uri = "/"
	}
	headers := flattenHeaders(req.Header)

	w := bufio.NewWriter(conn)
	if _, err := fmt.Fprintf(w, "%s %s HTTP/1.1\r\n", method, uri); err != nil {
		return err
	}
	writeHeader := func(name, value string) error {
		if strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("tlsroots: ordered transport: invalid header value for %q", name)
		}
		_, err := fmt.Fprintf(w, "%s: %s\r\n", name, value)
		return err
	}
	known := make(map[string]bool, len(zenHeaderOrder))
	for _, name := range zenHeaderOrder {
		known[name] = true
	}
	for _, name := range zenHeaderOrder {
		if name == "accept" {
			// Unknown headers sit between the opencode block and
			// accept, sorted for determinism.
			unknown := make([]string, 0)
			for k := range headers {
				if !known[k] {
					unknown = append(unknown, k)
				}
			}
			sort.Strings(unknown)
			for _, k := range unknown {
				for _, v := range headers[k] {
					if err := writeHeader(k, v); err != nil {
						return err
					}
				}
			}
		}
		values, ok := headers[name]
		if !ok {
			// Node fetch defaults; chat.go sets both explicitly,
			// this keeps direct users byte-compatible too.
			switch name {
			case "accept":
				values, ok = []string{"*/*"}, true
			case "accept-encoding":
				values, ok = []string{"gzip, deflate"}, true
			}
		}
		if !ok {
			continue
		}
		for _, v := range values {
			if err := writeHeader(name, v); err != nil {
				return err
			}
		}
	}
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	if err := writeHeader("host", host); err != nil {
		return err
	}
	connection := "keep-alive"
	if values := headers["connection"]; len(values) > 0 {
		connection = values[0]
	}
	if err := writeHeader("connection", connection); err != nil {
		return err
	}
	if contentLength > 0 || req.Body != nil || method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
		if err := writeHeader("content-length", strconv.FormatInt(contentLength, 10)); err != nil {
			return err
		}
	}
	if _, err := io.WriteString(w, "\r\n"); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if buffered != nil {
		if _, err := conn.Write(buffered); err != nil {
			return err
		}
	} else if req.Body != nil {
		defer func() { _ = req.Body.Close() }()
		if _, err := io.Copy(conn, req.Body); err != nil {
			return err
		}
	}
	return nil
}

// flattenHeaders lowercases header names and drops the ones the
// writer emits itself. If a name appears both canonicalized and
// lowercase (the identity-rotation duplicate bug), the lowercase
// entry wins so exactly one line goes on the wire.
func flattenHeaders(header http.Header) map[string][]string {
	out := make(map[string][]string, len(header))
	for name, values := range header {
		lower := strings.ToLower(name)
		switch lower {
		case "host", "connection", "content-length", "transfer-encoding":
			if lower == "connection" {
				out[lower] = values
			}
			continue
		}
		if name == lower {
			out[lower] = values
		} else if _, exists := out[lower]; !exists {
			out[lower] = values
		}
	}
	return out
}
