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
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var rootPool *x509.CertPool

// RootCAs returns the loaded CA pool, or nil when no bundle was
// found (callers then get Go system roots). For custom transports
// that would otherwise bypass Install.
func RootCAs() *x509.CertPool { return rootPool }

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
	seen := map[string]bool{}
	for _, f := range candidateFiles() {
		if seen[f] {
			continue // $PREFIX/... and the hardcoded Termux path are one file
		}
		seen[f] = true
		if pem, err := os.ReadFile(f); err == nil && pool.AppendCertsFromPEM(pem) {
			loaded = true
			break // candidate bundles are the same Mozilla set; first wins
		}
	}
	// Android system store: directory of hashed PEM files. Fallback only:
	// ~140 files x 2 dirs re-parsed (and duplicated in the pool) even when
	// a Termux bundle already loaded.
	androidDirs := []string{"/system/etc/security/cacerts", "/apex/com.android.conscrypt/cacerts", os.Getenv("SSL_CERT_DIR")}
	if loaded {
		androidDirs = []string{os.Getenv("SSL_CERT_DIR")}
	}
	for _, dir := range androidDirs {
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
	if loaded {
		rootPool = pool
	}
	clone.DialContext = DialContext
	// Default pool is 2 idle conns/host with 90s timeout: parallel
	// subagent bursts and >90s gaps paid full re-dial+TLS per request.
	clone.MaxIdleConns = 64
	clone.MaxIdleConnsPerHost = 16
	clone.IdleConnTimeout = 5 * time.Minute
	// Node fetch (TS daemon) speaks HTTP/1.1; Go's HTTP/2 fingerprint
	// trips the Zen free-tier gate into FreeUsageLimitError 429s.
	clone.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if clone.TLSClientConfig == nil {
		clone.TLSClientConfig = &tls.Config{}
	}
	clone.TLSClientConfig.NextProtos = []string{"http/1.1"}
	if loaded {
		clone.TLSClientConfig.RootCAs = pool
	}
	http.DefaultTransport = clone
}

// --- DNS fallback ---
// Pure-Go (CGO_ENABLED=0) binaries in Termux have no /etc/resolv.conf,
// so the built-in resolver fails every lookup in ~ms (502 upstream).
// Fall back to public resolvers when the system lookup fails.
// Android cgo builds resolve via netd and reach this fallback only
// after a system-dial failure.

var publicResolvers = []string{"1.1.1.1:53", "8.8.8.8:53", "9.9.9.9:53"}

func isTermux() bool {
	if os.Getenv("PREFIX") != "" {
		return true
	}
	_, err := os.Stat("/data/data/com.termux/files/usr")
	return err == nil
}

type dnsEntry struct {
	ips     []net.IP
	expires time.Time
}

var dnsCache sync.Map // host -> dnsEntry

// resolveDoH queries DNS-over-HTTPS by IP (no DNS needed for the
// resolver itself), Cloudflare then Google.
func resolveDoH(ctx context.Context, host string) []net.IP {
	if cached, ok := dnsCache.Load(host); ok {
		if e := cached.(dnsEntry); time.Now().Before(e.expires) {
			return e.ips
		}
		dnsCache.Delete(host)
	}
	endpoints := []struct{ ip, name, path string }{
		{"1.1.1.1", "cloudflare-dns.com", "/dns-query"},
		{"8.8.8.8", "dns.google", "/resolve"},
		{"223.5.5.5", "dns.alidns.com", "/resolve"}, // Quad9 is RFC8484-only, no JSON API
		{"94.140.14.14", "dns.adguard-dns.com", "/resolve"},
	}
	for _, ep := range endpoints {
		for _, qtype := range []string{"A", "AAAA"} {
			url := fmt.Sprintf("https://%s%s?name=%s&type=%s", ep.ip, ep.path, host, qtype)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			if err != nil {
				continue
			}
			req.Host = ep.name
			req.Header.Set("accept", "application/dns-json")
			transport := &http.Transport{
				DialContext:     (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
				TLSClientConfig: &tls.Config{ServerName: ep.name, RootCAs: rootPool},
			}
			client := &http.Client{Transport: transport, Timeout: 8 * time.Second}
			res, err := client.Do(req)
			if err != nil {
				if os.Getenv("BANSOS_DEBUG") != "" {
					log.Printf("tlsroots: DoH %s %s %s: %v", ep.ip, host, qtype, err)
				}
				continue
			}
			data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
			_ = res.Body.Close()
			if res.StatusCode != http.StatusOK {
				continue
			}
			var body struct {
				Answer []struct {
					Type int    `json:"type"`
					Data string `json:"data"`
				} `json:"Answer"`
			}
			if json.Unmarshal(data, &body) != nil {
				continue
			}
			ips := []net.IP{}
			for _, a := range body.Answer {
				if ip := net.ParseIP(a.Data); ip != nil {
					ips = append(ips, ip)
				}
			}
			if len(ips) > 0 {
				dnsCache.Store(host, dnsEntry{ips: ips, expires: time.Now().Add(5 * time.Minute)})
				return ips
			}
		}
	}
	return nil
}

func dialResolved(ctx context.Context, network, host, port string) (net.Conn, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	var lastErr error
	for _, ip := range resolveDoH(ctx, host) {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	// public UDP DNS as second fallback
	for _, server := range publicResolvers {
		resolver := &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				d := &net.Dialer{Timeout: 3 * time.Second}
				return d.DialContext(ctx, "udp", server)
			},
		}
		ips, err := resolver.LookupIP(ctx, "ip", host)
		if err != nil {
			continue
		}
		for _, ip := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("dns: no addresses for %s", host)
}

// DialContext is the DNS-fallback dialer for custom transports.
func DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, splitErr := net.SplitHostPort(addr)
	if splitErr != nil || net.ParseIP(host) != nil {
		dialer := &net.Dialer{Timeout: 10 * time.Second}
		return dialer.DialContext(ctx, network, addr)
	}
	if isTermux() && !androidCgoResolver {
		// system resolver points at [::1]:53 and refuses; skip it
		return dialResolved(ctx, network, host, port)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, network, addr)
	if err == nil {
		return conn, nil
	}
	if conn2, err2 := dialResolved(ctx, network, host, port); err2 == nil {
		return conn2, nil
	}
	return nil, err
}
