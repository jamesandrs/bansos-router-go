//go:build android && cgo

package tlsroots

// cgo ⇒ Bionic getaddrinfo ⇒ Android netd.
const androidCgoResolver = true
