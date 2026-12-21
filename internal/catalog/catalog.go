// Package catalog is the runtime model catalog, ported from
// src/daemon/catalog.ts (RuntimeCatalog) in jamesandrs/bansos-router:
// seeded models, parallel live refresh per upstream (unreachable keeps
// last-known), strict-allowlist filtering, and per-model cooldowns.
package catalog

import (
	"context"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jamesandrs/bansos-router-go/internal/logger"
	"github.com/jamesandrs/bansos-router-go/internal/security"
	"github.com/jamesandrs/bansos-router-go/internal/upstreams"
)

const (
	defaultCooldownMs = 60_000
	maxCooldownMs     = 15 * 60_000
	// 401/403 is a policy refusal, not a burst limit: back off longer,
	// but not forever
	refusedCooldownMs = 30 * 60_000
)

// Report is RefreshReport. Dead is never incremented by the TS refresh
// (kept for shape parity). Degraded/Unreachable are never nil.
type Report struct {
	Checked     int      `json:"checked"`
	Alive       int      `json:"alive"`
	Dead        int      `json:"dead"`
	Degraded    []string `json:"degraded"`
	Unreachable []string `json:"unreachable"`
}

// Catalog is RuntimeCatalog. Safe for concurrent use.
type Catalog struct {
	mu        sync.Mutex
	byID      map[string]upstreams.ModelDef
	order     []string // byID insertion order (JS Map order)
	bySource  map[string]upstreams.Upstream
	upstreams []upstreams.Upstream
	log       *logger.Logger
	security  security.Config

	ready     bool
	coolUntil map[string]int64 // model id -> unix ms

	refreshDone   chan struct{} // non-nil while a refresh is in flight
	refreshReport Report
}

// New builds a catalog over ups. log may be nil. A zero security.Config
// is normal mode (everything allowed), like DEFAULT_SECURITY_CONFIG.
func New(ups []upstreams.Upstream, log *logger.Logger, sec security.Config) *Catalog {
	c := &Catalog{
		byID:      map[string]upstreams.ModelDef{},
		bySource:  map[string]upstreams.Upstream{},
		upstreams: ups,
		log:       log,
		security:  sec,
		coolUntil: map[string]int64{},
	}
	for _, u := range ups {
		c.bySource[u.ID()] = u
		if u.Kind() == "local-openai" {
			c.bySource["local"] = u
		}
	}
	return c
}

// UpstreamBySource returns the upstream serving a model source
// (zen/kilo/llm7/ovh/local), or nil.
func (c *Catalog) UpstreamBySource(source string) upstreams.Upstream {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bySource[source]
}

// Seed installs the pinned registry so the daemon works before any
// network call.
func (c *Catalog) Seed(models []upstreams.ModelDef) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, m := range models {
		c.setLocked(m)
	}
}

func (c *Catalog) setLocked(m upstreams.ModelDef) {
	if _, ok := c.byID[m.ID]; !ok {
		c.order = append(c.order, m.ID)
	}
	c.byID[m.ID] = m
}

func (c *Catalog) deleteLocked(id string) {
	if _, ok := c.byID[id]; !ok {
		return
	}
	delete(c.byID, id)
	for i, existing := range c.order {
		if existing == id {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
}

// Models returns all catalogued models in insertion order.
func (c *Catalog) Models() []upstreams.ModelDef {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.modelsLocked()
}

func (c *Catalog) modelsLocked() []upstreams.ModelDef {
	out := make([]upstreams.ModelDef, 0, len(c.order))
	for _, id := range c.order {
		out = append(out, c.byID[id])
	}
	return out
}

// ServableModels returns models whose upstream the security policy lets
// a request reach.
func (c *Catalog) ServableModels() []upstreams.ModelDef {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []upstreams.ModelDef{}
	for _, m := range c.modelsLocked() {
		upstreamID := m.Source
		if u := c.bySource[m.Source]; u != nil {
			upstreamID = u.ID()
		}
		if c.security.UpstreamAllowed(upstreamID) {
			out = append(out, m)
		}
	}
	return out
}

// ServableCount is len(ServableModels()) without copying the catalog:
// /health is polled constantly and only needs the number.
func (c *Catalog) ServableCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, id := range c.order {
		m := c.byID[id]
		upstreamID := m.Source
		if u := c.bySource[m.Source]; u != nil {
			upstreamID = u.ID()
		}
		if c.security.UpstreamAllowed(upstreamID) {
			n++
		}
	}
	return n
}

// Ready is false until the first live refresh finishes: before that the
// catalog is only the pinned seed.
func (c *Catalog) Ready() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ready
}

// Refreshing reports whether a refresh pass is in flight.
func (c *Catalog) Refreshing() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refreshDone != nil
}

// UpstreamIDs returns upstream ids in registry order.
func (c *Catalog) UpstreamIDs() []string {
	out := make([]string, len(c.upstreams))
	for i, u := range c.upstreams {
		out[i] = u.ID()
	}
	return out
}

// MarkRateLimited parks a 429'd model so the next request skips it.
// retryAfterMs <= 0 means "no Retry-After" (the TS optional): a minute.
// Otherwise it is clamped to [1s, 15m].
func (c *Catalog) MarkRateLimited(id string, retryAfterMs int) {
	ms := retryAfterMs
	if ms <= 0 {
		ms = defaultCooldownMs
	}
	if ms < 1_000 {
		ms = 1_000
	}
	if ms > maxCooldownMs {
		ms = maxCooldownMs
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.coolUntil[id] = time.Now().UnixMilli() + int64(ms)
}

// MarkRefused parks a model the upstream refused (401/403), usually
// about egress location, not the request: 30 minutes.
func (c *Catalog) MarkRefused(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.coolUntil[id] = time.Now().UnixMilli() + refusedCooldownMs
}

// IsCoolingDown reports whether id is parked; expired entries are dropped.
func (c *Catalog) IsCoolingDown(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.coolUntil[id]
	if !ok {
		return false
	}
	if until <= time.Now().UnixMilli() {
		delete(c.coolUntil, id)
		return false
	}
	return true
}

// CooldownRemainingMs reports how long id stays parked (0 = not parked).
func (c *Catalog) CooldownRemainingMs(id string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	until, ok := c.coolUntil[id]
	if !ok {
		return 0
	}
	remaining := until - time.Now().UnixMilli()
	if remaining <= 0 {
		delete(c.coolUntil, id)
		return 0
	}
	return remaining
}

// Resolve finds a model by exact id, with a tolerant suffix fallback:
// "laguna-xs-2.1:free" matches "poolside/laguna-xs-2.1:free".
func (c *Catalog) Resolve(id string) (upstreams.ModelDef, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m, ok := c.byID[id]; ok {
		return m, true
	}
	for _, k := range c.order {
		if strings.HasSuffix(k, "/"+id) {
			return c.byID[k], true
		}
	}
	return upstreams.ModelDef{}, false
}

// Refresh fetches every allowed upstream's live catalog in parallel and
// applies results in registry order. An unreachable upstream keeps its
// last-known models and is reported degraded+unreachable; a strict-mode
// blocked upstream is degraded only. Concurrent callers share the
// in-flight pass; a caller whose ctx is cancelled while waiting gets an
// empty report (the shared pass continues).
func (c *Catalog) Refresh(ctx context.Context) Report {
	c.mu.Lock()
	if c.refreshDone != nil {
		done := c.refreshDone
		c.mu.Unlock()
		select {
		case <-done:
			c.mu.Lock()
			defer c.mu.Unlock()
			return c.refreshReport
		case <-ctx.Done():
			return Report{Degraded: []string{}, Unreachable: []string{}}
		}
	}
	done := make(chan struct{})
	c.refreshDone = done
	c.mu.Unlock()

	report := c.runRefresh(ctx)
	debug.FreeOSMemory() // return catalog-parse heap (models.dev index) to OS

	c.mu.Lock()
	c.refreshReport = report
	c.refreshDone = nil
	close(done)
	c.mu.Unlock()
	return report
}

func (c *Catalog) runRefresh(ctx context.Context) Report {
	report := Report{Degraded: []string{}, Unreachable: []string{}}

	allowed := []upstreams.Upstream{}
	for _, upstream := range c.upstreams {
		if c.security.UpstreamAllowed(upstream.ID()) {
			allowed = append(allowed, upstream)
		} else {
			report.Degraded = append(report.Degraded, upstream.ID())
			c.log.Warn("upstream "+upstream.ID()+": blocked by strict allowlist", nil)
		}
	}

	// upstreams run independently so one slow gateway costs its own
	// latency, not the sum
	type fetched struct {
		upstream upstreams.Upstream
		models   []upstreams.ModelDef
		ok       bool
	}
	results := make([]fetched, len(allowed))
	var wg sync.WaitGroup
	for i, upstream := range allowed {
		wg.Add(1)
		go func(i int, upstream upstreams.Upstream) {
			defer wg.Done()
			models, ok := upstream.FetchCatalog(ctx)
			results[i] = fetched{upstream, models, ok}
		}(i, upstream)
	}
	wg.Wait()

	c.mu.Lock()
	// applied in registry order so the catalog does not reshuffle per pass
	for _, result := range results {
		if !result.ok {
			report.Degraded = append(report.Degraded, result.upstream.ID())
			report.Unreachable = append(report.Unreachable, result.upstream.ID())
			c.log.Warn("upstream "+result.upstream.ID()+": no live catalog - keeping last-known models", nil)
			continue
		}
		source := result.upstream.ID()
		if result.upstream.Kind() == "local-openai" {
			source = "local"
		}
		c.replaceBySourceLocked(source, result.models)
		report.Checked += len(result.models)
	}
	report.Alive = len(c.byID)
	c.ready = true
	c.mu.Unlock()

	c.log.Info("catalog refresh: "+strconv.Itoa(report.Alive)+" model(s) alive", nil)
	return report
}

func (c *Catalog) replaceBySourceLocked(source string, models []upstreams.ModelDef) {
	for _, id := range append([]string{}, c.order...) {
		if c.byID[id].Source == source {
			c.deleteLocked(id)
			// a model that is gone must not keep a cooldown for the
			// day it comes back
			delete(c.coolUntil, id)
		}
	}
	for _, m := range models {
		c.setLocked(m)
	}
}
