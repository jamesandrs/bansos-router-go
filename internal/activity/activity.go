// Package activity is the usage/activity store, ported from
// src/daemon/activity.ts in jamesandrs/bansos-router.
//
// Persistence format is unchanged: under <dir>/activity (dir is
// config.Dir(), i.e. $BANSOS_DIR or ~/.bansos) events are append-only
// month files events-YYYY-MM.jsonl (one JSON event per line, mode 0600)
// and usage is per-month day rollups usage-YYYY-MM.json
// ({"version":1,"days":{...}}, written atomically, debounced 5s).
// A legacy <dir>/activity.json is migrated on open and renamed
// activity.json.migrated. Day/month keys are local-time, as in TS.
//
// Simplifications vs TS: appends are synchronous under the store mutex
// instead of a promise chain (WhenIdle is therefore a no-op), and reverse
// month-file reads are byte-chunked so multi-byte runes split across
// chunks survive (TS mangled those). Event JSON key order follows the
// ActivityEvent interface, not record()'s spread order; the field set is
// identical.
package activity

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Event is ActivityEvent. Optional numeric fields are pointers so an
// explicit 0 (the server records cachedTokens: 0) survives JSON encoding
// while an absent field stays absent.
type Event struct {
	ID             int64  `json:"id"`
	Timestamp      int64  `json:"timestamp"`
	Kind           string `json:"kind"` // "chat" | "responses" | "anthropic"
	Model          string `json:"model"`
	RequestedModel string `json:"requestedModel"`
	Upstream       string `json:"upstream"`
	InputTokens    int64  `json:"inputTokens"`
	OutputTokens   int64  `json:"outputTokens"`
	CachedTokens   *int64 `json:"cachedTokens,omitempty"`
	DurationMs     int64  `json:"durationMs"`
	Status         string `json:"status"` // "ok" | "error"
	StatusCode     *int   `json:"statusCode,omitempty"`
	FinishReason   string `json:"finishReason,omitempty"`
	ToolCalls      *int   `json:"toolCalls,omitempty"`
	FailoverFrom   string `json:"failoverFrom,omitempty"`
	Client         string `json:"client,omitempty"`
}

// Input is ActivityInput plus the finishReason/toolCalls the server's
// streaming path records (present on Event, passed through record()).
type Input struct {
	Kind           string `json:"kind"`
	Model          string `json:"model"`
	RequestedModel string `json:"requestedModel"`
	Upstream       string `json:"upstream"`
	InputTokens    int64  `json:"inputTokens"`
	OutputTokens   int64  `json:"outputTokens"`
	CachedTokens   *int64 `json:"cachedTokens,omitempty"`
	DurationMs     int64  `json:"durationMs"`
	Status         string `json:"status"`
	StatusCode     *int   `json:"statusCode,omitempty"`
	FinishReason   string `json:"finishReason,omitempty"`
	ToolCalls      *int   `json:"toolCalls,omitempty"`
	FailoverFrom   string `json:"failoverFrom,omitempty"`
	Client         string `json:"client,omitempty"`
}

// InFlight is InFlightRequest.
type InFlight struct {
	ID             int64  `json:"id"`
	Timestamp      int64  `json:"timestamp"`
	Client         string `json:"client"`
	Model          string `json:"model"`
	RequestedModel string `json:"requestedModel"`
	Upstream       string `json:"upstream"`
}

// ModelActivity is the per-model rollup in UsageStats.
type ModelActivity struct {
	Requests     int64 `json:"requests"`
	OK           int64 `json:"ok"`
	InputTokens  int64 `json:"inputTokens"`
	OutputTokens int64 `json:"outputTokens"`
	CachedTokens int64 `json:"cachedTokens"`
}

// UpstreamActivity is the per-upstream rollup in UsageStats.
type UpstreamActivity struct {
	Requests int64 `json:"requests"`
	OK       int64 `json:"ok"`
}

// UsageStats is the getUsage() result served at /bansos-go/usage.
type UsageStats struct {
	TotalRequests     int64                        `json:"totalRequests"`
	OKRequests        int64                        `json:"okRequests"`
	ErrorRequests     int64                        `json:"errorRequests"`
	TotalInputTokens  int64                        `json:"totalInputTokens"`
	TotalOutputTokens int64                        `json:"totalOutputTokens"`
	TotalCachedTokens int64                        `json:"totalCachedTokens"`
	FailoverCount     int64                        `json:"failoverCount"`
	AvgDurationMs     int64                        `json:"avgDurationMs"`
	PerModel          map[string]*ModelActivity    `json:"perModel"`
	PerUpstream       map[string]*UpstreamActivity `json:"perUpstream"`
}

const (
	recentCap    = 2000
	readChunk    = 64 * 1024
	rollupSaveMs = 5000
	inFlightTTL  = 120_000 // ms; getInFlight prunes older entries
)

type dayBucket struct {
	Requests     int64                        `json:"requests"`
	OK           int64                        `json:"ok"`
	Error        int64                        `json:"error"`
	Failover     int64                        `json:"failover"`
	InputTokens  int64                        `json:"inputTokens"`
	OutputTokens int64                        `json:"outputTokens"`
	CachedTokens int64                        `json:"cachedTokens"`
	DurationMs   int64                        `json:"durationMs"`
	PerModel     map[string]*ModelActivity    `json:"perModel"`
	PerUpstream  map[string]*UpstreamActivity `json:"perUpstream"`
}

type monthRollup struct {
	Version int                   `json:"version"`
	Days    map[string]*dayBucket `json:"days"`
}

func emptyBucket() *dayBucket {
	return &dayBucket{
		PerModel:    map[string]*ModelActivity{},
		PerUpstream: map[string]*UpstreamActivity{},
	}
}

func pad2(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

func monthKeyOf(ts int64) string {
	d := time.UnixMilli(ts).Local()
	return strconv.Itoa(d.Year()) + "-" + pad2(int(d.Month()))
}

func dayKeyOf(ts int64) string {
	d := time.UnixMilli(ts).Local()
	return monthKeyOf(ts) + "-" + pad2(d.Day())
}

func dayStartOf(ts int64) int64 {
	d := time.UnixMilli(ts).Local()
	return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, d.Location()).UnixMilli()
}

// windowStart mirrors windowStart(): "all" is 0, "today" local midnight,
// "7d"/"30d" that many local days including today, anything else 60d
// (the TS else-branch; the server defaults a missing window to "all").
func windowStart(window string, now int64) int64 {
	switch window {
	case "all":
		return 0
	case "today":
		return dayStartOf(now)
	}
	days := int64(60)
	if window == "7d" {
		days = 7
	} else if window == "30d" {
		days = 30
	}
	return dayStartOf(now - (days-1)*24*60*60*1000)
}

// Store is ActivityStore. Safe for concurrent use.
type Store struct {
	mu           sync.Mutex
	dir          string // bansos-go dir (config.Dir())
	activityDir  string // dir/activity
	recent       []Event
	days         map[string]*dayBucket
	dirtyMonths  map[string]bool
	inFlight     map[int64]InFlight
	inFlightSeq  []int64 // insertion order, for getInFlight
	nextID       int64
	nextFlightID int64
	rollupTimer  *time.Timer
	appendFile   *os.File // cached events-<month>.jsonl append handle
	appendMonth  string
}

// New opens the store rooted at dir (config.Dir()): ensures the directory,
// loads rollups, migrates a legacy activity.json, and loads the recent
// ring. An empty dir falls back to $BANSOS_DIR or ~/.bansos.
func New(dir string) *Store {
	if dir == "" {
		dir = os.Getenv("BANSOS_DIR")
	}
	if dir == "" {
		if home, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(home, ".bansos")
		} else {
			dir = ".bansos"
		}
	}
	s := &Store{
		dir:          dir,
		activityDir:  filepath.Join(dir, "activity"),
		days:         map[string]*dayBucket{},
		dirtyMonths:  map[string]bool{},
		inFlight:     map[int64]InFlight{},
		nextID:       1,
		nextFlightID: 1,
	}
	_ = os.MkdirAll(s.dir, 0o755)
	s.loadRollups()
	s.migrateLegacyFile()
	s.loadRecent()
	return s
}

func (s *Store) eventsFile(month string) string {
	return filepath.Join(s.activityDir, "events-"+month+".jsonl")
}

func (s *Store) rollupFile(month string) string {
	return filepath.Join(s.activityDir, "usage-"+month+".json")
}

func (s *Store) listFiles(prefix, suffix string) []string {
	entries, err := os.ReadDir(s.activityDir)
	if err != nil {
		return nil
	}
	names := []string{}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, suffix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = filepath.Join(s.activityDir, name)
	}
	return out
}

func parseEventLine(line string) (Event, bool) {
	if line == "" {
		return Event{}, false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &raw); err != nil || raw == nil {
		return Event{}, false
	}
	var e Event
	if err := json.Unmarshal([]byte(line), &e); err != nil {
		return Event{}, false
	}
	// typeof checks from parseEventLine: timestamp number, model/upstream
	// strings, status ok|error. A JSON number that does not fit int64 or a
	// quoted number fails the typed decode above / these presence checks.
	if _, ok := raw["timestamp"]; !ok {
		return Event{}, false
	}
	var ts float64
	if err := json.Unmarshal(raw["timestamp"], &ts); err != nil {
		return Event{}, false
	}
	var model, upstream string
	if err := json.Unmarshal(raw["model"], &model); err != nil {
		return Event{}, false
	}
	if err := json.Unmarshal(raw["upstream"], &upstream); err != nil {
		return Event{}, false
	}
	if e.Status != "ok" && e.Status != "error" {
		return Event{}, false
	}
	return e, true
}

// reverseLines yields a file's non-empty lines newest-first, reading in
// chunks from the end so an old query never reads a whole month file.
func reverseLines(file string, yield func(string) bool) {
	f, err := os.Open(file)
	if err != nil {
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return
	}
	pos := info.Size()
	var carry []byte
	buf := make([]byte, readChunk)
	for pos > 0 {
		read := int64(readChunk)
		if read > pos {
			read = pos
		}
		pos -= read
		n, err := f.ReadAt(buf[:read], pos)
		if n == 0 || err != nil && n == 0 {
			break
		}
		text := append(append([]byte{}, carry...), buf[:n]...)
		lines := strings.Split(string(text), "\n")
		carry = []byte(lines[0])
		for i := len(lines) - 1; i >= 1; i-- {
			if lines[i] != "" && !yield(lines[i]) {
				return
			}
		}
	}
	if len(carry) > 0 {
		yield(string(carry))
	}
}

func readMonthEvents(file string) []Event {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	out := []Event{}
	for _, line := range strings.Split(string(data), "\n") {
		if e, ok := parseEventLine(line); ok {
			out = append(out, e)
		}
	}
	return out
}

func (s *Store) loadRollups() {
	for _, file := range s.listFiles("usage-", ".json") {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var parsed monthRollup
		if err := json.Unmarshal(data, &parsed); err != nil || parsed.Days == nil {
			continue // a corrupt rollup only costs the fast path
		}
		for day, bucket := range parsed.Days {
			if bucket != nil {
				s.days[day] = normalizeBucket(bucket)
			}
		}
	}
}

func normalizeBucket(raw *dayBucket) *dayBucket {
	bucket := emptyBucket()
	bucket.Requests = raw.Requests
	bucket.OK = raw.OK
	bucket.Error = raw.Error
	bucket.Failover = raw.Failover
	bucket.InputTokens = raw.InputTokens
	bucket.OutputTokens = raw.OutputTokens
	bucket.CachedTokens = raw.CachedTokens
	bucket.DurationMs = raw.DurationMs
	for model, stats := range raw.PerModel {
		if stats != nil {
			cp := *stats
			bucket.PerModel[model] = &cp
		}
	}
	for upstream, stats := range raw.PerUpstream {
		if stats != nil {
			cp := *stats
			bucket.PerUpstream[upstream] = &cp
		}
	}
	return bucket
}

func (s *Store) migrateLegacyFile() {
	legacy := filepath.Join(s.dir, "activity.json")
	data, err := os.ReadFile(legacy)
	if err != nil {
		return
	}
	var raw struct {
		Events []Event `json:"events"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return // a corrupt old file is left in place for a manual look
	}
	if raw.Events != nil {
		s.importEventsLocked(raw.Events, false)
	}
	_ = os.Rename(legacy, legacy+".migrated")
}

func (s *Store) loadRecent() {
	tail := s.readFromDisk(recentCap, 0, math.MaxInt64)
	// readFromDisk is newest-first; recent is oldest-first
	for i, j := 0, len(tail)-1; i < j; i, j = i+1, j-1 {
		tail[i], tail[j] = tail[j], tail[i]
	}
	s.recent = tail
	if len(tail) > 0 && tail[len(tail)-1].ID+1 > s.nextID {
		s.nextID = tail[len(tail)-1].ID + 1
	}
}

func (s *Store) appendEvent(event Event) {
	line, err := json.Marshal(event)
	if err != nil {
		return
	}
	// a failed append only loses history detail; the rollup has the event.
	// Cache the append handle per month: MkdirAll+Open+Close per event
	// serialized every chat request behind 3-5 syscalls under s.mu.
	month := monthKeyOf(event.Timestamp)
	if s.appendFile == nil || s.appendMonth != month {
		if s.appendFile != nil {
			_ = s.appendFile.Close()
			s.appendFile = nil
		}
		if err := os.MkdirAll(s.activityDir, 0o755); err != nil {
			return
		}
		f, err := os.OpenFile(s.eventsFile(month),
			os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		s.appendFile, s.appendMonth = f, month
	}
	if _, err := s.appendFile.Write(append(line, '\n')); err != nil {
		_ = s.appendFile.Close()
		s.appendFile = nil
	}
}

func (s *Store) addToRollup(event Event) {
	day := dayKeyOf(event.Timestamp)
	bucket := s.days[day]
	if bucket == nil {
		bucket = emptyBucket()
		s.days[day] = bucket
	}
	bucket.Requests++
	if event.Status == "ok" {
		bucket.OK++
	} else {
		bucket.Error++
	}
	if event.FailoverFrom != "" {
		bucket.Failover++
	}
	var cached int64
	if event.CachedTokens != nil {
		cached = *event.CachedTokens
	}
	bucket.InputTokens += event.InputTokens
	bucket.OutputTokens += event.OutputTokens
	bucket.CachedTokens += cached
	bucket.DurationMs += event.DurationMs

	model := bucket.PerModel[event.Model]
	if model == nil {
		model = &ModelActivity{}
		bucket.PerModel[event.Model] = model
	}
	model.Requests++
	if event.Status == "ok" {
		model.OK++
	}
	model.InputTokens += event.InputTokens
	model.OutputTokens += event.OutputTokens
	model.CachedTokens += cached

	upstream := bucket.PerUpstream[event.Upstream]
	if upstream == nil {
		upstream = &UpstreamActivity{}
		bucket.PerUpstream[event.Upstream] = upstream
	}
	upstream.Requests++
	if event.Status == "ok" {
		upstream.OK++
	}

	s.dirtyMonths[monthKeyOf(event.Timestamp)] = true
}

func (s *Store) scheduleRollupSave() {
	if s.rollupTimer != nil {
		return
	}
	s.rollupTimer = time.AfterFunc(rollupSaveMs*time.Millisecond, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.rollupTimer = nil
		s.saveRollupsLocked()
	})
}

func (s *Store) saveRollupsLocked() {
	if len(s.dirtyMonths) == 0 {
		return
	}
	months := make([]string, 0, len(s.dirtyMonths))
	for m := range s.dirtyMonths {
		months = append(months, m)
	}
	s.dirtyMonths = map[string]bool{}
	for _, month := range months {
		days := map[string]*dayBucket{}
		for day, bucket := range s.days {
			if strings.HasPrefix(day, month) {
				days[day] = bucket
			}
		}
		if err := writeJSONAtomic(s.rollupFile(month), monthRollup{Version: 1, Days: days}); err != nil {
			s.dirtyMonths[month] = true
		}
	}
}

// writeJSONAtomic mirrors writeJsonAtomic: indented JSON, temp + rename,
// mode 0600.
func writeJSONAtomic(file string, data any) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	body, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	tmp := file + "." + strconv.Itoa(os.Getpid()) + ".tmp"
	if err := os.WriteFile(tmp, append(body, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// Flush writes pending rollups now; called on shutdown.
func (s *Store) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rollupTimer != nil {
		s.rollupTimer.Stop()
		s.rollupTimer = nil
	}
	s.saveRollupsLocked()
}

// WhenIdle resolves once queued appends hit disk; appends here are
// synchronous, so it is already idle.
func (s *Store) WhenIdle() {}

// Record stores one completed request; the store owns id and timestamp.
func (s *Store) Record(input Input) {
	s.mu.Lock()
	defer s.mu.Unlock()
	event := Event{
		ID:             s.nextID,
		Timestamp:      time.Now().UnixMilli(),
		Kind:           input.Kind,
		Model:          input.Model,
		RequestedModel: input.RequestedModel,
		Upstream:       input.Upstream,
		InputTokens:    input.InputTokens,
		OutputTokens:   input.OutputTokens,
		CachedTokens:   input.CachedTokens,
		DurationMs:     input.DurationMs,
		Status:         input.Status,
		StatusCode:     input.StatusCode,
		FinishReason:   input.FinishReason,
		ToolCalls:      input.ToolCalls,
		FailoverFrom:   input.FailoverFrom,
		Client:         input.Client,
	}
	s.nextID++
	s.recent = append(s.recent, event)
	if len(s.recent) > 2*recentCap {
		// amortized trim: copying the whole ring per Record once full
		// was the largest per-request allocation (~368KB)
		s.recent = append([]Event{}, s.recent[len(s.recent)-recentCap:]...)
	}
	s.addToRollup(event)
	s.appendEvent(event)
	s.scheduleRollupSave()
}

// readFromDisk returns up to limit events newest-first with
// timestamp >= start and id < belowID, stopping at the first older event.
func (s *Store) readFromDisk(limit int, start, belowID int64) []Event {
	out := []Event{}
	if limit <= 0 {
		return out
	}
	months := s.listFiles("events-", ".jsonl")
	for i := len(months) - 1; i >= 0; i-- {
		stop := false
		reverseLines(months[i], func(line string) bool {
			event, ok := parseEventLine(line)
			if !ok || event.ID >= belowID {
				return true
			}
			if event.Timestamp < start {
				stop = true
				return false
			}
			out = append(out, event)
			if len(out) >= limit {
				stop = true
				return false
			}
			return true
		})
		if stop {
			return out
		}
	}
	return out
}

// GetEvents returns up to limit events in window, newest first.
func (s *Store) GetEvents(limit int, window string) []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	start := windowStart(window, time.Now().UnixMilli())
	if limit <= 0 {
		return []Event{}
	}
	// newest-first, copying at most limit events (was: copy whole ring)
	local := []Event{}
	for i := len(s.recent) - 1; i >= 0 && len(local) < limit; i-- {
		if s.recent[i].Timestamp >= start {
			local = append(local, s.recent[i])
		}
	}
	if len(local) >= limit || len(s.recent) < recentCap {
		return local
	}
	// the window reaches past the ring: fill the rest from the month files
	oldest := s.recent[0]
	rest := s.readFromDisk(limit-len(local), start, oldest.ID)
	return append(rest, local...)
}

// GetAllEvents returns every persisted event, oldest first (backup export).
func (s *Store) GetAllEvents() []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.getAllEventsLocked()
}

func (s *Store) getAllEventsLocked() []Event {
	all := []Event{}
	for _, file := range s.listFiles("events-", ".jsonl") {
		all = append(all, readMonthEvents(file)...)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	return all
}

// Export is GetAllEvents, for backup callers.
func (s *Store) Export() []Event { return s.GetAllEvents() }

// StartRequest registers an in-flight request (req.ID is ignored) and
// returns its id for EndRequest. Mirrors startRequest().
func (s *Store) StartRequest(req InFlight) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.nextFlightID
	s.nextFlightID++
	req.ID = id
	s.inFlight[id] = req
	s.inFlightSeq = append(s.inFlightSeq, id)
	return id
}

// EndRequest removes an in-flight request. Mirrors endRequest().
func (s *Store) EndRequest(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.inFlight, id)
}

// Begin is StartRequest returning its end func.
func (s *Store) Begin(req InFlight) func() {
	id := s.StartRequest(req)
	return func() { s.EndRequest(id) }
}

// GetInFlight returns live in-flight requests, pruning entries older
// than 120s.
func (s *Store) GetInFlight() []InFlight {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UnixMilli()
	out := []InFlight{}
	seq := s.inFlightSeq[:0]
	for _, id := range s.inFlightSeq {
		req, ok := s.inFlight[id]
		if !ok {
			continue
		}
		if now-req.Timestamp > inFlightTTL {
			delete(s.inFlight, id)
			continue
		}
		seq = append(seq, id)
		out = append(out, req)
	}
	s.inFlightSeq = seq
	return out
}

// Clear wipes all activity (memory and disk) and resets the id sequence.
// In-flight requests are kept, as in TS.
func (s *Store) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clearLocked()
}

func (s *Store) clearLocked() error {
	if s.rollupTimer != nil {
		s.rollupTimer.Stop()
		s.rollupTimer = nil
	}
	s.recent = nil
	s.days = map[string]*dayBucket{}
	s.dirtyMonths = map[string]bool{}
	s.nextID = 1
	err := os.RemoveAll(s.activityDir)
	_ = os.MkdirAll(s.dir, 0o755)
	return err
}

// ImportEvents merges backup events, deduping by id (a merge twice from
// the same backup changes nothing); replace wipes first. Returns how many
// were accepted. Mirrors importEvents().
func (s *Store) ImportEvents(incoming []Event, replace bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.importEventsLocked(incoming, replace)
}

func (s *Store) importEventsLocked(incoming []Event, replace bool) int {
	valid := []Event{}
	for _, e := range incoming {
		// TS validation: timestamp number, model/upstream strings,
		// status ok|error. Typed decoding already enforced the types;
		// the status check drops non-event entries.
		if e.Status != "ok" && e.Status != "error" {
			continue
		}
		valid = append(valid, e)
	}
	if replace {
		_ = s.clearLocked()
	}
	seen := map[int64]bool{}
	for _, e := range s.getAllEventsLocked() {
		seen[e.ID] = true
	}
	byMonth := map[string][]string{}
	accepted := []Event{}
	for _, event := range valid {
		id := event.ID
		if id == 0 {
			// TS assigns nextId when id is not a number; a decoded 0 is
			// indistinguishable from absent, and ids start at 1.
			id = s.nextID
			s.nextID++
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		materialized := event
		materialized.ID = id
		if materialized.CachedTokens != nil && *materialized.CachedTokens == 0 {
			materialized.CachedTokens = nil // Number(...) || undefined
		}
		accepted = append(accepted, materialized)
		month := monthKeyOf(materialized.Timestamp)
		if line, err := json.Marshal(materialized); err == nil {
			byMonth[month] = append(byMonth[month], string(line)+"\n")
		}
		s.addToRollup(materialized)
		if materialized.ID >= s.nextID {
			s.nextID = materialized.ID + 1
		}
	}
	for month, lines := range byMonth {
		// keep the in-memory view working when the disk write fails
		if err := os.MkdirAll(s.activityDir, 0o755); err != nil {
			continue
		}
		f, err := os.OpenFile(s.eventsFile(month), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			continue
		}
		_, _ = f.WriteString(strings.Join(lines, ""))
		_ = f.Close()
	}
	if len(accepted) > 0 {
		s.recent = append(s.recent, accepted...)
		sort.SliceStable(s.recent, func(i, j int) bool { return s.recent[i].ID < s.recent[j].ID })
		if len(s.recent) > recentCap {
			s.recent = append([]Event{}, s.recent[len(s.recent)-recentCap:]...)
		}
		if s.rollupTimer != nil {
			s.rollupTimer.Stop()
			s.rollupTimer = nil
		}
		s.saveRollupsLocked()
	}
	return len(accepted)
}

// Stats is getUsage(): rollup totals for the window.
func (s *Store) Stats(window string) UsageStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	start := windowStart(window, time.Now().UnixMilli())
	stats := UsageStats{
		PerModel:    map[string]*ModelActivity{},
		PerUpstream: map[string]*UpstreamActivity{},
	}
	var durationMs int64
	for day, bucket := range s.days {
		dayStart, ok := parseDayStart(day)
		if ok {
			if dayStart < start {
				continue
			}
		} else if start > 0 {
			continue
		}
		stats.TotalRequests += bucket.Requests
		stats.OKRequests += bucket.OK
		stats.ErrorRequests += bucket.Error
		stats.TotalInputTokens += bucket.InputTokens
		stats.TotalOutputTokens += bucket.OutputTokens
		stats.TotalCachedTokens += bucket.CachedTokens
		stats.FailoverCount += bucket.Failover
		durationMs += bucket.DurationMs
		for model, m := range bucket.PerModel {
			target := stats.PerModel[model]
			if target == nil {
				target = &ModelActivity{}
				stats.PerModel[model] = target
			}
			target.Requests += m.Requests
			target.OK += m.OK
			target.InputTokens += m.InputTokens
			target.OutputTokens += m.OutputTokens
			target.CachedTokens += m.CachedTokens
		}
		for upstream, u := range bucket.PerUpstream {
			target := stats.PerUpstream[upstream]
			if target == nil {
				target = &UpstreamActivity{}
				stats.PerUpstream[upstream] = target
			}
			target.Requests += u.Requests
			target.OK += u.OK
		}
	}
	if stats.TotalRequests > 0 {
		stats.AvgDurationMs = int64(math.Round(float64(durationMs) / float64(stats.TotalRequests)))
	}
	return stats
}

// GetUsage is Stats, under its TS name.
func (s *Store) GetUsage(window string) UsageStats { return s.Stats(window) }

func parseDayStart(day string) (int64, bool) {
	d, err := time.ParseInLocation("2006-01-02", day, time.Local)
	if err != nil {
		return 0, false
	}
	return d.UnixMilli(), true
}
