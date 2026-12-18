package activity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func int64Ptr(n int64) *int64 { return &n }

func recordOK(s *Store, model string) {
	s.Record(Input{
		Kind: "chat", Model: model, RequestedModel: model, Upstream: "zen",
		InputTokens: 100, OutputTokens: 50, CachedTokens: int64Ptr(0),
		DurationMs: 200, Status: "ok", Client: "omp",
	})
}

func TestRecordEventsAndStats(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	recordOK(s, "big-pickle")
	s.Record(Input{
		Kind: "chat", Model: "other:free", RequestedModel: "big-pickle",
		Upstream: "kilo", DurationMs: 100, Status: "error",
		StatusCode:   func() *int { n := 429; return &n }(),
		FailoverFrom: "big-pickle",
	})
	s.Flush()

	events := s.GetEvents(100, "all")
	if len(events) != 2 {
		t.Fatalf("events = %d, want 2", len(events))
	}
	if events[0].Model != "other:free" || events[1].Model != "big-pickle" {
		t.Errorf("newest-first order broken: %+v", events)
	}
	if events[1].ID != 1 || events[0].ID != 2 {
		t.Errorf("ids = %d,%d", events[1].ID, events[0].ID)
	}

	stats := s.Stats("today")
	if stats.TotalRequests != 2 || stats.OKRequests != 1 || stats.ErrorRequests != 1 {
		t.Errorf("stats = %+v", stats)
	}
	if stats.TotalInputTokens != 100 || stats.TotalOutputTokens != 50 {
		t.Errorf("tokens = %+v", stats)
	}
	if stats.FailoverCount != 1 || stats.AvgDurationMs != 150 {
		t.Errorf("failover/avg = %+v", stats)
	}
	if stats.PerModel["big-pickle"].Requests != 1 || stats.PerUpstream["kilo"].OK != 0 {
		t.Errorf("per-model/upstream = %+v / %+v", stats.PerModel, stats.PerUpstream)
	}

	// persistence format: month JSONL + rollup under dir/activity
	month := time.Now().Format("2006-01")
	eventsFile := filepath.Join(dir, "activity", "events-"+month+".jsonl")
	data, err := os.ReadFile(eventsFile)
	if err != nil {
		t.Fatalf("events file: %v", err)
	}
	if lines := strings.Count(strings.TrimSpace(string(data)), "\n") + 1; lines != 2 {
		t.Errorf("jsonl lines = %d: %s", lines, data)
	}
	if !strings.Contains(string(data), `"cachedTokens":0`) {
		t.Errorf("explicit cachedTokens 0 lost: %s", data)
	}
	rollup, err := os.ReadFile(filepath.Join(dir, "activity", "usage-"+month+".json"))
	if err != nil {
		t.Fatalf("rollup file: %v", err)
	}
	if !strings.Contains(string(rollup), `"version": 1`) {
		t.Errorf("rollup = %s", rollup)
	}

	// reopen: recent ring, rollups and id sequence survive
	s2 := New(dir)
	if got := s2.GetEvents(100, "all"); len(got) != 2 {
		t.Fatalf("reopened events = %d", len(got))
	}
	if got := s2.Stats("all"); got.TotalRequests != 2 {
		t.Errorf("reopened stats = %+v", got)
	}
	recordOK(s2, "big-pickle")
	if events := s2.GetEvents(1, "all"); events[0].ID != 3 {
		t.Errorf("next id after reopen = %d, want 3", events[0].ID)
	}
}

func TestInFlight(t *testing.T) {
	s := New(t.TempDir())
	id := s.StartRequest(InFlight{
		Timestamp: time.Now().UnixMilli(), Client: "omp",
		Model: "big-pickle", RequestedModel: "big-pickle", Upstream: "zen",
	})
	end := s.Begin(InFlight{
		Timestamp: time.Now().UnixMilli() - 200_000, Client: "omp",
		Model: "stale", RequestedModel: "stale", Upstream: "zen",
	})
	_ = end
	flight := s.GetInFlight()
	if len(flight) != 1 || flight[0].ID != id {
		t.Fatalf("inFlight = %+v, want only id %d (stale pruned)", flight, id)
	}
	s.EndRequest(id)
	if got := s.GetInFlight(); len(got) != 0 {
		t.Errorf("inFlight after end = %+v", got)
	}
}

func TestImportExportClear(t *testing.T) {
	dir := t.TempDir()
	s := New(dir)
	recordOK(s, "big-pickle")
	exported := s.Export()
	if len(exported) != 1 {
		t.Fatalf("exported = %d", len(exported))
	}

	other := New(t.TempDir())
	if n := other.ImportEvents(exported, false); n != 1 {
		t.Fatalf("imported = %d, want 1", n)
	}
	if n := other.ImportEvents(exported, false); n != 0 {
		t.Errorf("re-import = %d, want 0 (dedupe by id)", n)
	}
	if got := other.Stats("all"); got.TotalRequests != 1 {
		t.Errorf("stats after import = %+v", got)
	}
	if n := other.ImportEvents(exported, true); n != 1 {
		t.Errorf("replace import = %d, want 1", n)
	}

	if err := other.Clear(); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if got := other.GetEvents(100, "all"); len(got) != 0 {
		t.Errorf("events after clear = %+v", got)
	}
	if got := other.Stats("all"); got.TotalRequests != 0 {
		t.Errorf("stats after clear = %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "activity")); err != nil {
		t.Errorf("clear removed the wrong store: %v", err)
	}
}

func TestLegacyMigration(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"events":[{"id":7,"timestamp":` +
		itoa(time.Now().UnixMilli()) +
		`,"kind":"chat","model":"big-pickle","requestedModel":"big-pickle",` +
		`"upstream":"zen","inputTokens":10,"outputTokens":5,"durationMs":50,"status":"ok"}]}`
	if err := os.WriteFile(filepath.Join(dir, "activity.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(dir)
	if got := s.GetEvents(100, "all"); len(got) != 1 || got[0].ID != 7 {
		t.Fatalf("migrated events = %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "activity.json.migrated")); err != nil {
		t.Errorf("legacy file not renamed: %v", err)
	}
	recordOK(s, "big-pickle")
	if events := s.GetEvents(1, "all"); events[0].ID != 8 {
		t.Errorf("id after migration = %d, want 8", events[0].ID)
	}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	digits := []byte{}
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}
