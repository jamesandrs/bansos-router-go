package ratelimit

import "testing"

func TestCheckLimitAndRetry(t *testing.T) {
	r := New(3, 60_000)
	for i := 0; i < 3; i++ {
		if !r.Check("k") {
			t.Fatalf("hit %d should pass", i)
		}
	}
	if r.Check("k") {
		t.Fatal("4th hit should be limited")
	}
	if ms := r.RetryAfterMs("k"); ms <= 0 || ms > 60_000 {
		t.Fatalf("retry-after out of range: %d", ms)
	}
	if !r.Check("other") {
		t.Fatal("other key should pass")
	}
	r.Reset()
	if !r.Check("k") {
		t.Fatal("after reset should pass")
	}
}

func TestCheckDisabled(t *testing.T) {
	r := New(0, 60_000)
	for i := 0; i < 100; i++ {
		if !r.Check("k") {
			t.Fatal("disabled limiter must always pass")
		}
	}
	if r.RetryAfterMs("k") != 0 {
		t.Fatal("disabled limiter retry-after must be 0")
	}
}

func BenchmarkCheckFullWindow(b *testing.B) {
	r := New(1_000_000, 60_000)
	for i := 0; i < 10_000; i++ {
		r.Check("k")
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r.Check("k")
	}
}
