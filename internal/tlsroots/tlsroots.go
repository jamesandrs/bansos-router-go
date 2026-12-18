// Package tlsroots makes HTTPS work in Termux/Android, where Go's
// default root pool often finds no CA bundle (no /etc/ssl/certs),
// so every provider connection fails x509 verification. It loads
// the Termux/Android CA bundles when present and installs them on
// http.DefaultTransport.
package tlsroots

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"os"
	"path/filepath"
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
	if !loaded {
		return
	}
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return
	}
	clone := transport.Clone()
	if clone.TLSClientConfig == nil {
		clone.TLSClientConfig = &tls.Config{}
	}
	clone.TLSClientConfig.RootCAs = pool
	http.DefaultTransport = clone
}
