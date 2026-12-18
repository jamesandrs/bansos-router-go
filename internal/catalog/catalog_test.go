package catalog

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/jamesandrs/bansos-router-go/internal/security"
	"github.com/jamesandrs/bansos-router-go/internal/upstreams"
)

type fakeUpstream struct {
	id     string
	kind   string
	models []upstreams.ModelDef
	ok     bool
	delay  time.Duration
	calls  int
}

func (f *fakeUpstream) ID() string           { return f.id }
func (f *fakeUpstream) Kind() string         { return f.kind }
func (f *fakeUpstream) RelayAllowed() bool   { return true }
func (f *fakeUpstream) ChatURL() string      { return "http://example.invalid/chat" }
func (f *fakeUpstream) ResponsesURL() string { return "" }
func (f *fakeUpstream) FetchCatalog(ctx context.Context) ([]upstreams.ModelDef, bool) {
	f.calls++
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, false
		}
	}
	return f.models, f.ok
}
func (f *fakeUpstream) RequestHeaders(*upstreams.ModelDef, http.Header) map[string]string {
	return map[string]string{}
}
func (f *fakeUpstream) TransformRequestBody(body map[string]any, _ upstreams.ModelDef) map[string]any {
	return body
}
func (f *fakeUpstream) RetryShape(map[string]any, upstreams.ModelDef) map[string]any { return nil }
func (f *fakeUpstream) Pace(context.Context, upstreams.ModelDef) error               { return nil }

func model(id, source string) upstreams.ModelDef {
	return upstreams.ModelDef{ID: id, Name: id, Source: source, Input: []string{"text"}}
}

func TestSeedResolveCooldown(t *testing.T) {
	c := New(nil, nil, security.Config{})
	c.Seed([]upstreams.ModelDef{
		model("poolside/laguna-xs-2.1:free", "kilo"),
		model("big-pickle", "zen"),
	})
	if c.Ready() {
		t.Error("ready before first refresh")
	}
	if m, ok := c.Resolve("laguna-xs-2.1:free"); !ok || m.ID != "poolside/laguna-xs-2.1:free" {
		t.Errorf("suffix resolve = %+v, %v", m, ok)
	}
	if _, ok := c.Resolve("nope"); ok {
		t.Error("resolve unknown succeeded")
	}

	c.MarkRateLimited("big-pickle", 0) // default a minute
	if !c.IsCoolingDown("big-pickle") {
		t.Error("not cooling down after markRateLimited")
	}
	c.MarkRateLimited("big-pickle", 1) // clamped to 1s, still cooling
	if !c.IsCoolingDown("big-pickle") {
		t.Error("clamp broke cooldown")
	}
	c.MarkRefused("poolside/laguna-xs-2.1:free")
	if !c.IsCoolingDown("poolside/laguna-xs-2.1:free") {
		t.Error("not cooling down after markRefused")
	}
	if c.IsCoolingDown("never-marked") {
		t.Error("unmarked model cooling down")
	}
}

func TestRefreshReplaceAndUnreachable(t *testing.T) {
	zen := &fakeUpstream{id: "zen", kind: "remote-keyless", ok: true,
		models: []upstreams.ModelDef{model("big-pickle", "zen"), model("new-free", "zen")}}
	kilo := &fakeUpstream{id: "kilo", kind: "remote-keyless", ok: false}
	c := New([]upstreams.Upstream{zen, kilo}, nil, security.Config{})
	c.Seed([]upstreams.ModelDef{
		model("big-pickle", "zen"),
		model("gone-free", "zen"),
		model("kilo-model:free", "kilo"),
	})
	c.MarkRateLimited("gone-free", 60_000)

	report := c.Refresh(context.Background())
	if report.Checked != 2 || report.Alive != 3 || report.Dead != 0 {
		t.Errorf("report = %+v", report)
	}
	if len(report.Unreachable) != 1 || report.Unreachable[0] != "kilo" {
		t.Errorf("unreachable = %v", report.Unreachable)
	}
	if len(report.Degraded) != 1 || report.Degraded[0] != "kilo" {
		t.Errorf("degraded = %v", report.Degraded)
	}
	if !c.Ready() || c.Refreshing() {
		t.Error("ready/refreshing wrong after refresh")
	}
	// zen replaced (gone-free dropped, cooldown cleared), kilo kept
	if _, ok := c.Resolve("gone-free"); ok {
		t.Error("stale zen model kept")
	}
	if c.IsCoolingDown("gone-free") {
		t.Error("cooldown kept for removed model")
	}
	if _, ok := c.Resolve("kilo-model:free"); !ok {
		t.Error("unreachable upstream lost last-known models")
	}
	if _, ok := c.Resolve("new-free"); !ok {
		t.Error("live model missing")
	}
	if ids := c.UpstreamIDs(); len(ids) != 2 || ids[0] != "zen" || ids[1] != "kilo" {
		t.Errorf("upstream ids = %v", ids)
	}
	if c.UpstreamBySource("kilo") == nil || c.UpstreamBySource("ovh") != nil {
		t.Error("upstreamBySource wrong")
	}
}

func TestRefreshStrictAllowlist(t *testing.T) {
	zen := &fakeUpstream{id: "zen", kind: "remote-keyless", ok: true,
		models: []upstreams.ModelDef{model("big-pickle", "zen")}}
	kilo := &fakeUpstream{id: "kilo", kind: "remote-keyless", ok: true,
		models: []upstreams.ModelDef{model("kilo-model:free", "kilo")}}
	sec := security.Config{Mode: "strict", AllowedUpstreams: []string{"zen"}, DLP: "redact"}
	c := New([]upstreams.Upstream{zen, kilo}, nil, sec)
	c.Seed([]upstreams.ModelDef{model("kilo-model:free", "kilo")})

	report := c.Refresh(context.Background())
	if kilo.calls != 0 {
		t.Error("blocked upstream was fetched")
	}
	if len(report.Degraded) != 1 || report.Degraded[0] != "kilo" || len(report.Unreachable) != 0 {
		t.Errorf("report = %+v", report)
	}
	servable := c.ServableModels()
	if len(servable) != 1 || servable[0].ID != "big-pickle" {
		t.Errorf("servable = %+v", servable)
	}
	// catalog still holds the blocked model, it just is not servable
	if len(c.Models()) != 2 {
		t.Errorf("models = %+v", c.Models())
	}
}

func TestRefreshSharesInFlight(t *testing.T) {
	zen := &fakeUpstream{id: "zen", kind: "remote-keyless", ok: true, delay: 100 * time.Millisecond,
		models: []upstreams.ModelDef{model("big-pickle", "zen")}}
	c := New([]upstreams.Upstream{zen}, nil, security.Config{})

	done := make(chan Report, 2)
	go func() { done <- c.Refresh(context.Background()) }()
	// let the first pass start, then join it
	deadline := time.Now().Add(2 * time.Second)
	for !c.Refreshing() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	go func() { done <- c.Refresh(context.Background()) }()
	first, second := <-done, <-done
	if zen.calls != 1 {
		t.Errorf("fetch calls = %d, want 1 shared pass", zen.calls)
	}
	if first.Alive != 1 || second.Alive != 1 {
		t.Errorf("reports = %+v / %+v", first, second)
	}
}

func TestLocalUpstreamBySource(t *testing.T) {
	local := &fakeUpstream{id: "local:freebuff", kind: "local-openai", ok: false}
	c := New([]upstreams.Upstream{local}, nil, security.Config{})
	if c.UpstreamBySource("local") == nil {
		t.Error("local source not mapped")
	}
	if c.UpstreamBySource("local:freebuff") == nil {
		t.Error("local id not mapped")
	}
}
