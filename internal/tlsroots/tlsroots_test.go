package tlsroots

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestResolveDoHCacheHit(t *testing.T) {
	want := []net.IP{net.ParseIP("192.0.2.1")}
	dnsCache.Store("cache.test", dnsEntry{ips: want, expires: time.Now().Add(time.Minute)})
	defer dnsCache.Delete("cache.test")
	got := resolveDoH(context.Background(), "cache.test")
	if len(got) != 1 || !got[0].Equal(want[0]) {
		t.Fatalf("cache hit = %v, want %v", got, want)
	}
}

func TestRootCAsNilBeforeInstall(t *testing.T) {
	if RootCAs() != nil {
		t.Fatal("RootCAs non-nil before Install; custom transports must fall back to system roots")
	}
}
