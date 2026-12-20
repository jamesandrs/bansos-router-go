// Package ratelimit is a sliding-window per-key rate limiter.
//
// Native implementation: timestamps are int64 milliseconds in a slice
// pruned from the front (amortized O(1) per check). The previous
// go-anything port stored JS values and rebuilt the whole hits slice
// on every request under the mutex, which collapsed throughput
// quadratically once the window filled (measured: 367 rps, 122ms
// median at 50 workers vs the original's ~3000 rps).
package ratelimit

import (
	"sort"
	"sync"
	"time"
)

type RateLimiter struct {
	mu       sync.Mutex
	limit    int
	windowMs int64
	hits     map[string][]int64
}

func New(limit int, windowMs int64) *RateLimiter {
	return &RateLimiter{limit: limit, windowMs: windowMs, hits: map[string][]int64{}}
}

// prune drops timestamps at or before windowStart, in place.
func prune(hits []int64, windowStart int64) []int64 {
	i := sort.Search(len(hits), func(i int) bool { return hits[i] > windowStart })
	if i == 0 {
		return hits
	}
	return append(hits[:0], hits[i:]...)
}

// Check records a hit for key and reports whether it is within limit.
func (r *RateLimiter) Check(key string) bool {
	if r.limit <= 0 {
		return true
	}
	now := time.Now().UnixMilli()
	r.mu.Lock()
	defer r.mu.Unlock()
	hits := prune(r.hits[key], now-r.windowMs)
	if len(hits) >= r.limit {
		r.hits[key] = hits
		return false
	}
	r.hits[key] = append(hits, now)
	return true
}

// RetryAfterMs returns how long until the oldest in-window hit expires.
func (r *RateLimiter) RetryAfterMs(key string) int64 {
	if r.limit <= 0 {
		return 0
	}
	now := time.Now().UnixMilli()
	r.mu.Lock()
	defer r.mu.Unlock()
	hits := prune(r.hits[key], now-r.windowMs)
	r.hits[key] = hits
	if len(hits) < r.limit {
		return 0
	}
	oldest := hits[len(hits)-r.limit]
	if d := oldest + r.windowMs - now; d > 0 {
		return d
	}
	return 0
}

func (r *RateLimiter) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hits = map[string][]int64{}
}
