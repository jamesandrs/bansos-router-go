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
	"time"

	utls "github.com/refraction-networking/utls"
)

// OrderedTransport is a raw HTTP/1.1 RoundTripper that writes the
// request line and headers manually in Bun fetch wire order/casing
// (the TS daemon runs under Bun; capture-verified byte-identical
// to TS except b3/traceparent values). Go's http.Transport sorts
// header names alphabetically and canonicalizes casing, which the
// Zen free-tier gate fingerprints.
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

type zenFingerprintCtxKey struct{}

type zenFingerprintCtxValue struct {
	variant int
	fresh   bool
}

// WithZenFingerprint carries a Zen TLS fingerprint variant (0-3) and
// fresh-session flag on ctx for the ordered transport. Returns ctx
// unchanged for the baseline variant without a fresh session.
func WithZenFingerprint(ctx context.Context, variant int, freshSession bool) context.Context {
	if variant == 0 && !freshSession {
		return ctx
	}
	return context.WithValue(ctx, zenFingerprintCtxKey{}, zenFingerprintCtxValue{
		variant: variant & 3,
		fresh:   freshSession,
	})
}

func zenFingerprintFromContext(ctx context.Context) (int, bool) {
	if v, ok := ctx.Value(zenFingerprintCtxKey{}).(zenFingerprintCtxValue); ok {
		return v.variant, v.fresh
	}
	return 0, false
}

// zenHeaderOrder is the Bun fetch wire order/casing captured from
// the TS daemon (it runs under Bun, not Node): canonical names for
// standard headers, lowercase for x-* and trace headers.
var zenHeaderOrder = []struct{ lower, wire string }{
	{"authorization", "Authorization"},
	{"content-type", "Content-Type"},
	{"user-agent", "User-Agent"},
	{"b3", "b3"},
	{"traceparent", "traceparent"},
	{"x-opencode-client", "x-opencode-client"},
	{"x-opencode-project", "x-opencode-project"},
	{"x-opencode-session", "x-opencode-session"},
	{"x-opencode-session-id", "x-opencode-session-id"},
	{"x-opencode-parent-session-id", "x-opencode-parent-session-id"},
	{"x-session-affinity", "x-session-affinity"},
	{"x-session-id", "x-session-id"},
	{"x-parent-session-id", "x-parent-session-id"},
	{"x-opencode-request", "x-opencode-request"},
	// unknown headers go here, sorted; then Connection, Accept,
	// Host, Accept-Encoding, Content-Length (Bun tail order)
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
	} else {
		// Bound dial->response-head so a stalled handshake/head
		// errors visibly instead of hanging silently; cleared
		// once the head is read so streaming bodies stay live.
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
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
		variant, freshSession := zenFingerprintFromContext(ctx)
		var sessionCache utls.ClientSessionCache = zenUTLSSessionCache
		if freshSession {
			sessionCache = nil
		}
		uconn := utls.UClient(conn, &utls.Config{
			ServerName:         cfg.ServerName,
			RootCAs:            cfg.RootCAs,
			InsecureSkipVerify: cfg.InsecureSkipVerify,
			NextProtos:         []string{"http/1.1"},
			MinVersion:         utls.VersionTLS12,
			// Session cache lets TLS1.2 tickets resume; TLS1.3
			// PSK resumption is skipped (no psk extension in the
			// Bun first-connection hello we replicate).
			ClientSessionCache:                 sessionCache,
			PreferSkipResumptionOnNilExtension: true,
		}, utls.HelloCustom)
		if err := uconn.ApplyPreset(bunHelloSpec(cfg.ServerName, variant)); err != nil {
			return fail(err)
		}
		if err := uconn.HandshakeContext(ctx); err != nil {
			return fail(err)
		}
		us := uconn.ConnectionState()
		tlsState = &tls.ConnectionState{
			Version:            us.Version,
			HandshakeComplete:  us.HandshakeComplete,
			DidResume:          us.DidResume,
			CipherSuite:        us.CipherSuite,
			NegotiatedProtocol: us.NegotiatedProtocol,
			ServerName:         us.ServerName,
			PeerCertificates:   us.PeerCertificates,
			VerifiedChains:     us.VerifiedChains,
		}
		conn = uconn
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
	if _, ok := ctx.Deadline(); !ok {
		_ = conn.SetDeadline(time.Time{})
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
	known := make(map[string]bool, len(zenHeaderOrder)+2)
	for _, h := range zenHeaderOrder {
		known[h.lower] = true
	}
	known["accept"] = true
	known["accept-encoding"] = true
	for _, h := range zenHeaderOrder {
		for _, v := range headers[h.lower] {
			if err := writeHeader(h.wire, v); err != nil {
				return err
			}
		}
	}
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
	// Bun tail: Connection, Accept, Host, Accept-Encoding, Content-Length
	connection := "keep-alive"
	if values := headers["connection"]; len(values) > 0 {
		connection = values[0]
	}
	if err := writeHeader("Connection", connection); err != nil {
		return err
	}
	accept := "*/*"
	if values := headers["accept"]; len(values) > 0 {
		accept = values[0]
	}
	if err := writeHeader("Accept", accept); err != nil {
		return err
	}
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	if err := writeHeader("Host", host); err != nil {
		return err
	}
	acceptEncoding := "gzip, deflate"
	if values := headers["accept-encoding"]; len(values) > 0 {
		acceptEncoding = values[0]
	}
	if err := writeHeader("Accept-Encoding", acceptEncoding); err != nil {
		return err
	}
	if contentLength > 0 || req.Body != nil || method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch {
		if err := writeHeader("Content-Length", strconv.FormatInt(contentLength, 10)); err != nil {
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

// zenUTLSSessionCache is shared so repeat zen connections may
// resume TLS1.2 sessions like Bun.
var zenUTLSSessionCache = utls.NewLRUClientSessionCache(0)

// bunHelloSpec is the exact Bun 1.4.4 (BoringSSL) ClientHello,
// captured from bun fetch against a raw listener 2026-12-19:
// ciphers TLS1.3 first then ECDHE/RSA incl. CBC, extensions
// [sni] 0017 ff01 000a 000b 0023 0010 0005 000d 0012 0033 002d
// 002b, groups 11ec/001d/0017/0018 with MLKEM768+x25519 key
// shares, sigalgs as listed, ALPN http/1.1 only, no GREASE, no
// sigalgs_cert. JA3 1523504b38f0fae0d881d4b6554aac1b (with SNI).
func bunHelloSpec(serverName string, variant int) *utls.ClientHelloSpec {
	variant &= 3
	curves := []utls.CurveID{utls.X25519, utls.CurveP256, utls.CurveP384}
	keyShares := []utls.KeyShare{{Group: utls.X25519}}
	if variant&1 == 0 {
		curves = append([]utls.CurveID{utls.X25519MLKEM768}, curves...)
		keyShares = append([]utls.KeyShare{{Group: utls.X25519MLKEM768}}, keyShares...)
	}
	exts := []utls.TLSExtension{}
	if serverName != "" {
		exts = append(exts, &utls.SNIExtension{ServerName: serverName})
	}
	exts = append(exts,
		&utls.ExtendedMasterSecretExtension{},
		&utls.RenegotiationInfoExtension{Renegotiation: utls.RenegotiateOnceAsClient},
		&utls.SupportedCurvesExtension{Curves: curves},
		&utls.SupportedPointsExtension{SupportedPoints: []byte{0}},
	)
	if variant&2 == 0 {
		exts = append(exts, &utls.SessionTicketExtension{})
	}
	exts = append(exts,
		&utls.ALPNExtension{AlpnProtocols: []string{"http/1.1"}},
		&utls.StatusRequestExtension{},
		&utls.SignatureAlgorithmsExtension{SupportedSignatureAlgorithms: []utls.SignatureScheme{
			utls.ECDSAWithP256AndSHA256, // 0403
			utls.PSSWithSHA256,          // 0804
			utls.PKCS1WithSHA256,        // 0401
			utls.ECDSAWithP384AndSHA384, // 0503
			utls.PSSWithSHA384,          // 0805
			utls.PKCS1WithSHA384,        // 0501
			utls.PSSWithSHA512,          // 0806
			utls.PKCS1WithSHA512,        // 0601
			0x0807,                      // ed25519
			0x0603,                      // ecdsa_secp521r1_sha512
			utls.PKCS1WithSHA1,          // 0201
		}},
		&utls.SCTExtension{},
		&utls.KeyShareExtension{KeyShares: keyShares},
		&utls.PSKKeyExchangeModesExtension{Modes: []uint8{utls.PskModeDHE}},
		&utls.SupportedVersionsExtension{Versions: []uint16{
			utls.VersionTLS13, utls.VersionTLS12,
		}},
	)
	return &utls.ClientHelloSpec{
		TLSVersMin: utls.VersionTLS12,
		TLSVersMax: utls.VersionTLS13,
		CipherSuites: []uint16{
			utls.TLS_AES_128_GCM_SHA256,
			utls.TLS_AES_256_GCM_SHA384,
			utls.TLS_CHACHA20_POLY1305_SHA256,
			utls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			utls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
			utls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
			utls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
			utls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305,
			utls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305,
			utls.TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA,
			utls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA,
			utls.TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA,
			utls.TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA,
			utls.TLS_RSA_WITH_AES_128_GCM_SHA256,
			utls.TLS_RSA_WITH_AES_256_GCM_SHA384,
			utls.TLS_RSA_WITH_AES_128_CBC_SHA,
			utls.TLS_RSA_WITH_AES_256_CBC_SHA,
		},
		CompressionMethods: []byte{0},
		Extensions:         exts,
	}
}
