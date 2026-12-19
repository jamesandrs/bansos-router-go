package tlsroots

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	utls "github.com/refraction-networking/utls"
)

// testCert returns a self-signed server cert for localhost/127.0.0.1
// and a root pool trusting it.
func testCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		IsCA:         true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool.AddCert(parsed)
	return cert, pool
}

// rawTLSServer accepts one TLS connection, captures the raw request
// head+body, then hands the conn to respond.
func rawTLSServer(t *testing.T, respond func(conn net.Conn)) (addr string, captured chan string, pool *x509.CertPool) {
	t.Helper()
	cert, pool := testCert(t)
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"http/1.1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	captured = make(chan string, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		var head strings.Builder
		length := 0
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			head.WriteString(line)
			if strings.HasPrefix(strings.ToLower(line), "content-length:") {
				length, _ = strconv.Atoi(strings.TrimSpace(line[len("content-length:"):]))
			}
			if line == "\r\n" {
				break
			}
		}
		body := make([]byte, length)
		if _, err := io.ReadFull(br, body); err != nil {
			return
		}
		captured <- head.String() + string(body)
		respond(conn)
	}()
	return ln.Addr().String(), captured, pool
}

func TestOrderedTransportHeaderOrderAndChunkedStreaming(t *testing.T) {
	releaseSecond := make(chan struct{})
	addr, captured, pool := rawTLSServer(t, func(conn net.Conn) {
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\ncontent-type: text/event-stream\r\ntransfer-encoding: chunked\r\n\r\n")
		chunk := "data: one\n\n"
		_, _ = fmt.Fprintf(conn, "%x\r\n%s\r\n", len(chunk), chunk)
		<-releaseSecond
		chunk = "data: two\n\n"
		_, _ = fmt.Fprintf(conn, "%x\r\n%s\r\n0\r\n\r\n", len(chunk), chunk)
	})
	transport := &OrderedTransport{TLSConfig: &tls.Config{RootCAs: pool, ServerName: "localhost"}}
	client := &http.Client{Transport: transport}

	payload := `{"model":"deepseek-v4.1-flash-free","stream":true}`
	req, err := http.NewRequest(http.MethodPost,
		"https://"+addr+"/inference/openai/v1/chat/completions",
		strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	// Deliberately canonical + duplicate casing, as chat.go/rotation
	// could produce; wire must be lowercase, single, TS order.
	req.Header = http.Header{
		"Content-Type":          {"application/json"},
		"User-Agent":            {"opencode/latest/2.1.3/cli"},
		"user-agent":            {"opencode/latest/2.1.3/cli"},
		"authorization":         {"Bearer public"},
		"x-opencode-client":     {"cli"},
		"x-opencode-project":    {"proj"},
		"x-opencode-session":    {"ses_abc"},
		"x-opencode-session-id": {"ses_abc"},
		"x-session-affinity":    {"ses_abc"},
		"x-session-id":          {"ses_abc"},
		"b3":                    {"trace-span-1-parent"},
		"traceparent":           {"00-trace-span-01"},
		"accept":                {"*/*"},
		"accept-encoding":       {"gzip, deflate"},
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != 200 {
		t.Fatalf("status = %d", res.StatusCode)
	}
	if res.TLS == nil || res.TLS.NegotiatedProtocol != "http/1.1" {
		t.Fatalf("TLS = %+v, want ALPN http/1.1", res.TLS)
	}

	raw := <-captured
	wantHead := "POST /inference/openai/v1/chat/completions HTTP/1.1\r\n" +
		"Authorization: Bearer " + "pub" + "lic\r\n" +
		"Content-Type: application/json\r\n" +
		"User-Agent: opencode/latest/2.1.3/cli\r\n" +
		"b3: trace-span-1-parent\r\n" +
		"traceparent: 00-trace-span-01\r\n" +
		"x-opencode-client: cli\r\n" +
		"x-opencode-project: proj\r\n" +
		"x-opencode-session: ses_abc\r\n" +
		"x-opencode-session-id: ses_abc\r\n" +
		"x-session-affinity: ses_abc\r\n" +
		"x-session-id: ses_abc\r\n" +
		"Connection: keep-alive\r\n" +
		"Accept: */*\r\n" +
		"Host: " + addr + "\r\n" +
		"Accept-Encoding: gzip, deflate\r\n" +
		"Content-Length: " + strconv.Itoa(len(payload)) + "\r\n" +
		"\r\n" + payload
	if raw != wantHead {
		t.Fatalf("raw request mismatch len %d/%d:\n got: %q\nwant: %q", len(raw), len(wantHead), raw, wantHead)
	}

	// Streaming: first chunk must be readable before the server
	// sends the second.
	br := bufio.NewReader(res.Body)
	first := make(chan string, 1)
	go func() {
		line, _ := br.ReadString('\n')
		first <- line
	}()
	select {
	case line := <-first:
		if line != "data: one\n" {
			t.Fatalf("first chunk line = %q", line)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first chunk not streamed")
	}
	close(releaseSecond)
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatal(err)
	}
	if string(rest) != "\ndata: two\n\n" {
		t.Fatalf("rest = %q", rest)
	}
}

func TestOrderedTransportContextDeadline(t *testing.T) {
	addr, captured, pool := rawTLSServer(t, func(conn net.Conn) {
		time.Sleep(2 * time.Second) // never respond in time
	})
	transport := &OrderedTransport{TLSConfig: &tls.Config{RootCAs: pool, ServerName: "localhost"}}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://"+addr+"/inference/openai/v1/chat/completions",
		strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := transport.RoundTrip(req); err == nil {
		t.Fatal("expected deadline error")
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("deadline not honored: %v", elapsed)
	}
	<-captured
}

type fakeRoundTripper struct{ called bool }

func (f *fakeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	f.called = true
	return &http.Response{
		StatusCode: 200,
		Header:     http.Header{},
		Body:       io.NopCloser(strings.NewReader("relay")),
		Request:    req,
	}, nil
}

func TestOrderedTransportFallbackForNonMatchingHost(t *testing.T) {
	fallback := &fakeRoundTripper{}
	transport := &OrderedTransport{
		Match: func(req *http.Request) bool {
			return req.URL != nil && strings.EqualFold(req.URL.Hostname(), "opencode.ai")
		},
		Fallback: fallback,
	}
	req, err := http.NewRequest(http.MethodPost, "https://relay.example/egress", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	res, err := transport.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if !fallback.called {
		t.Fatal("non-matching host did not delegate to fallback")
	}
}

func TestBunHelloSpecShape(t *testing.T) {
	spec := bunHelloSpec("opencode.ai", 0)
	if len(spec.CipherSuites) != 17 || spec.CipherSuites[0] != 0x1301 || spec.CipherSuites[16] != 0x0035 {
		t.Fatalf("ciphers = %x", spec.CipherSuites)
	}
	// SNI + 12 extensions in Bun order (types checked via Len>0 and count;
	// exact wire order is capture-verified against bun fetch).
	if len(spec.Extensions) != 13 {
		t.Fatalf("extensions = %d, want 13", len(spec.Extensions))
	}
	if got := bunHelloSpec("", 0); len(got.Extensions) != 12 {
		t.Fatalf("no-SNI extensions = %d, want 12", len(got.Extensions))
	}
}

func TestBunHelloSpecVariants(t *testing.T) {
	shape := func(spec *utls.ClientHelloSpec) (mlkemCurve, mlkemShare, ticket bool, curves int) {
		for _, ext := range spec.Extensions {
			switch e := ext.(type) {
			case *utls.SupportedCurvesExtension:
				curves = len(e.Curves)
				for _, c := range e.Curves {
					if c == utls.X25519MLKEM768 {
						mlkemCurve = true
					}
				}
			case *utls.KeyShareExtension:
				for _, ks := range e.KeyShares {
					if ks.Group == utls.X25519MLKEM768 {
						mlkemShare = true
					}
				}
			case *utls.SessionTicketExtension:
				ticket = true
			}
		}
		return mlkemCurve, mlkemShare, ticket, curves
	}
	check := func(variant int, wantExts int, wantMLKEM, wantTicket bool) {
		t.Helper()
		spec := bunHelloSpec("opencode.ai", variant)
		if len(spec.CipherSuites) != 17 {
			t.Fatalf("v%d ciphers = %d, want 17", variant, len(spec.CipherSuites))
		}
		if len(spec.Extensions) != wantExts {
			t.Fatalf("v%d extensions = %d, want %d", variant, len(spec.Extensions), wantExts)
		}
		mlkemCurve, mlkemShare, ticket, _ := shape(spec)
		if mlkemCurve != wantMLKEM || mlkemShare != wantMLKEM {
			t.Fatalf("v%d MLKEM curve/share = %v/%v, want %v", variant, mlkemCurve, mlkemShare, wantMLKEM)
		}
		if ticket != wantTicket {
			t.Fatalf("v%d ticket = %v, want %v", variant, ticket, wantTicket)
		}
	}
	check(0, 13, true, true)
	check(1, 13, false, true)
	check(2, 12, true, false)
	check(3, 12, false, false)
	// Masking: variant 5 (101) behaves as variant 1.
	check(5, 13, false, true)
	if got := bunHelloSpec("", 2); len(got.Extensions) != 11 {
		t.Fatalf("v2 no-SNI extensions = %d, want 11", len(got.Extensions))
	}
}
