// Package tlsroots makes HTTPS work in Termux/Android, where Go's
// default root pool often finds no CA bundle (no /etc/ssl/certs),
// so every provider connection fails x509 verification. It loads
// the Termux/Android CA bundles when present and installs them on
// http.DefaultTransport.
package tlsroots

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

func candidateFiles() []string {
	files := []string{}
	if f := os.Getenv("SSL_CERT_FILE"); f != "" {
		files = append(files, f)
	}
	if prefix := os.Getenv("PREFIX"); prefix != "" {
		files = append(files,
			filepath.Join(prefix, "etc/tls/cert.pem"),
			filepath.Join(prefix, "etc/ssl/certs/ca-certificates.crt"),
		)
	}
	files = append(files,
		"/data/data/com.termux/files/usr/etc/tls/cert.pem",
		"/data/data/com.termux/files/usr/etc/ssl/certs/ca-certificates.crt",
	)
	return files
}

// Install loads any available CA bundle and sets it as the root pool
// for the default transport. No-op when none is found (desktop Go
// finds system roots itself).
func Install() {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	loaded := false
	for _, f := range candidateFiles() {
		if pem, err := os.ReadFile(f); err == nil && pool.AppendCertsFromPEM(pem) {
			loaded = true
		}
	}
	// Android system store: directory of hashed PEM files.
	for _, dir := range []string{"/system/etc/security/cacerts", os.Getenv("SSL_CERT_DIR")} {
		if dir == "" {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if pem, err := os.ReadFile(filepath.Join(dir, e.Name())); err == nil && pool.AppendCertsFromPEM(pem) {
				loaded = true
			}
		}
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return
	}
	clone := transport.Clone()
	clone.DialContext = DialContext
	if loaded {
		if clone.TLSClientConfig == nil {
			clone.TLSClientConfig = &tls.Config{}
		}
		clone.TLSClientConfig.RootCAs = pool
	}
	http.DefaultTransport = clone
}

// --- DNS fallback ---
// Pure-Go (CGO_ENABLED=0) binaries in Termux have no /etc/resolv.conf,
// so the built-in resolver fails every lookup in ~ms (502 upstream).
// Fall back to public resolvers when the system lookup fails.

var publicResolvers = []string{"1.1.1.1:53", "8.8.8.8:53", "9.9.9.9:53"}

// DialContext is the DNS-fallback dialer for custom transports.
func DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, network, addr)
	if err == nil {
		return conn, nil
	}
	host, port, splitErr := net.SplitHostPort(addr)
	if splitErr != nil || net.ParseIP(host) != nil {
		return nil, err
	}
	for _, server := range publicResolvers {
		resolver := &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				d := &net.Dialer{Timeout: 5 * time.Second}
				return d.DialContext(ctx, "udp", server)
			},
		}
		ips, lookupErr := resolver.LookupIP(ctx, "ip", host)
		if lookupErr != nil || len(ips) == 0 {
			continue
		}
		for _, ip := range ips {
			if conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port)); dialErr == nil {
				return conn, nil
			}
		}
	}
	return nil, err
}
