// Package insights keeps per-account usage and quota history for the local
// /insights page.
//
// Every usage record becomes one JSON line in <config dir>/usage/YYYY-MM.jsonl
// and one increment of an hourly bucket in memory. Quota readings carried on
// the record's response headers go to usage/quota-YYYY-MM.jsonl, one line per
// change, and into a per-account, per-window time series.
package insights

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	log "github.com/sirupsen/logrus"
)

const (
	retention    = 90 * 24 * time.Hour
	eventBuffer  = 4096
	maxLineBytes = 64 * 1024
)

// event is the persisted form of one usage record.
type event struct {
	Time       time.Time `json:"time"`
	AuthID     string    `json:"authID"`
	Provider   string    `json:"provider"`
	Model      string    `json:"model"`
	Input      int64     `json:"input,omitempty"`
	Output     int64     `json:"output,omitempty"`
	Reasoning  int64     `json:"reasoning,omitempty"`
	CacheRead  int64     `json:"cacheRead,omitempty"`
	CacheWrite int64     `json:"cacheWrite,omitempty"`
	LatencyMs  int64     `json:"latencyMs,omitempty"`
	Failed     bool      `json:"failed,omitempty"`
}

// entry is what the writer persists for one usage record.
type entry struct {
	usage *event
	quota []QuotaObservation
}

type seriesKey struct {
	AuthID string
	Window string
}

type bucketKey struct {
	Hour   int64
	AuthID string
	Model  string
}

type counters struct {
	Requests   int64
	Failures   int64
	Input      int64
	Output     int64
	Reasoning  int64
	CacheRead  int64
	CacheWrite int64
	LatencyMs  int64
}

func (c *counters) add(ev event) {
	c.Requests++
	if ev.Failed {
		c.Failures++
	}
	c.Input += ev.Input
	c.Output += ev.Output
	c.Reasoning += ev.Reasoning
	c.CacheRead += ev.CacheRead
	c.CacheWrite += ev.CacheWrite
	c.LatencyMs += ev.LatencyMs
}

func (c *counters) merge(o *counters) {
	c.Requests += o.Requests
	c.Failures += o.Failures
	c.Input += o.Input
	c.Output += o.Output
	c.Reasoning += o.Reasoning
	c.CacheRead += o.CacheRead
	c.CacheWrite += o.CacheWrite
	c.LatencyMs += o.LatencyMs
}

func (c *counters) tokens() int64 {
	return c.Input + c.Output + c.Reasoning + c.CacheRead + c.CacheWrite
}

// Store aggregates usage records and appends them to monthly JSONL files.
// It implements coreusage.Plugin.
type Store struct {
	dir string
	now func() time.Time

	mu        sync.RWMutex
	buckets   map[bucketKey]*counters
	quota     map[seriesKey][]QuotaObservation
	lastUsed  map[string]time.Time
	providers map[string]string
	prunedAt  int64

	loading   atomic.Bool
	dropped   atomic.Int64
	events    chan entry
	quit      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

// NewStore loads the last 90 days from dir and starts the single writer
// goroutine. An empty dir keeps history in memory only.
func NewStore(dir string) *Store {
	return newStore(dir, time.Now)
}

func newStore(dir string, now func() time.Time) *Store {
	s := &Store{
		dir:       dir,
		now:       now,
		buckets:   make(map[bucketKey]*counters),
		quota:     make(map[seriesKey][]QuotaObservation),
		lastUsed:  make(map[string]time.Time),
		providers: make(map[string]string),
		events:    make(chan entry, eventBuffer),
		quit:      make(chan struct{}),
		done:      make(chan struct{}),
	}
	s.loading.Store(dir != "")
	go s.run()
	return s
}

// HandleUsage runs on the usage dispatcher goroutine, so it must never block.
func (s *Store) HandleUsage(_ context.Context, record coreusage.Record) {
	if s == nil {
		return
	}
	now := s.now()
	ev, ok := eventFromRecord(record, now)
	if !ok {
		return
	}
	s.aggregate(ev)
	changed := s.observe(observationsFromHeaders(ev.AuthID, ev.Provider, record.ResponseHeaders, now))
	s.persist(entry{usage: &ev, quota: changed})
}

// record keeps quota readings that did not come with a usage record.
func (s *Store) record(readings []QuotaObservation) {
	if changed := s.observe(readings); len(changed) > 0 {
		s.persist(entry{quota: changed})
	}
}

// persist hands an entry to the writer without ever blocking the caller.
func (s *Store) persist(e entry) {
	if s.dir == "" {
		return
	}
	// The usage dispatcher outlives the store at shutdown; the writer is gone,
	// so later entries stay in memory only instead of filling the buffer.
	select {
	case <-s.quit:
		return
	default:
	}
	select {
	case s.events <- e:
	default:
		if n := s.dropped.Add(1); n == 1 || n%1000 == 0 {
			log.Warnf("insights: history buffer full; %d entries kept in memory but not persisted", n)
		}
	}
}

// Close flushes queued events and stops the writer.
func (s *Store) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() { close(s.quit) })
	<-s.done
}

func eventFromRecord(record coreusage.Record, now time.Time) (event, bool) {
	authID := strings.TrimSpace(record.AuthID)
	if authID == "" {
		return event{}, false
	}
	at := record.RequestedAt
	if at.IsZero() {
		at = now
	}
	model := strings.TrimSpace(record.Model)
	if model == "" {
		model = "unknown"
	}
	detail := coreusage.EnsureTokenBreakdownForProvider(record.Detail, record.Provider, record.ExecutorType)
	breakdown := detail.TokenBreakdown
	ev := event{
		Time:       at.UTC(),
		AuthID:     authID,
		Provider:   strings.ToLower(strings.TrimSpace(record.Provider)),
		Model:      model,
		Input:      breakdown.Input.UncachedTokens + breakdown.UnclassifiedTokens,
		Output:     breakdown.Output.NonReasoningTokens,
		Reasoning:  breakdown.Output.ReasoningTokens,
		CacheRead:  breakdown.Input.CacheReadTokens,
		CacheWrite: breakdown.Input.CacheWriteTokens,
		LatencyMs:  record.Latency.Milliseconds(),
		Failed:     record.Failed,
	}
	// An inconsistent breakdown carries only a total; keep it visible as input.
	if ev.Input+ev.Output+ev.Reasoning+ev.CacheRead+ev.CacheWrite == 0 && detail.TotalTokens > 0 {
		ev.Input = detail.TotalTokens
	}
	return ev, true
}

func (s *Store) aggregate(ev event) {
	hour := ev.Time.Unix() / 3600 * 3600
	key := bucketKey{Hour: hour, AuthID: ev.AuthID, Model: ev.Model}
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.buckets[key]
	if c == nil {
		c = &counters{}
		s.buckets[key] = c
	}
	c.add(ev)
	if ev.Time.After(s.lastUsed[ev.AuthID]) {
		s.lastUsed[ev.AuthID] = ev.Time
	}
	if ev.Provider != "" {
		s.providers[ev.AuthID] = ev.Provider
	}
	s.pruneLocked()
}

// observationsFromHeaders reads the quota windows on one upstream response.
func observationsFromHeaders(authID, provider string, headers http.Header, now time.Time) []QuotaObservation {
	if len(headers) == 0 || !coreauth.ProviderSupportsQuotaObservation(provider) {
		return nil
	}
	signals := make(map[string]string)
	for key, values := range headers {
		lower := strings.ToLower(key)
		if len(values) > 0 && (strings.HasPrefix(lower, claudeUnifiedPrefix) || strings.HasPrefix(lower, "x-codex-")) {
			signals[lower] = values[len(values)-1]
		}
	}
	return readingsOf(authID, provider, normalizeQuota(provider, coreauth.QuotaState{Signals: signals, ObservedAt: now}), now)
}

func readingsOf(authID, provider string, quota Quota, at time.Time) []QuotaObservation {
	out := make([]QuotaObservation, 0, len(quota.Windows))
	for _, w := range quota.Windows {
		out = append(out, QuotaObservation{
			T: at.UTC(), AuthID: authID, Provider: provider, Window: w.Name,
			WindowMinutes: w.WindowMinutes, UsedPercent: w.UsedPercent, ResetsAt: w.ResetsAt,
		})
	}
	return out
}

// observe adds readings that differ from the latest one of their series and
// returns those, so only changes are persisted.
func (s *Store) observe(readings []QuotaObservation) []QuotaObservation {
	if len(readings) == 0 {
		return nil
	}
	var changed []QuotaObservation
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range readings {
		key := seriesKey{AuthID: o.AuthID, Window: o.Window}
		series := s.quota[key]
		// Loading history can interleave with live readings, so insert in time order.
		i := sort.Search(len(series), func(i int) bool { return series[i].T.After(o.T) })
		// The auth snapshot and the usage record see the same response a few
		// milliseconds apart, so a neighbour on either side counts as a repeat.
		if (i > 0 && sameReading(series[i-1], o)) || (i < len(series) && sameReading(series[i], o) && series[i].T.Sub(o.T) < time.Minute) {
			continue
		}
		series = append(series, QuotaObservation{})
		copy(series[i+1:], series[i:])
		series[i] = o
		s.quota[key] = series
		changed = append(changed, o)
		if o.Provider != "" {
			s.providers[o.AuthID] = o.Provider
		}
	}
	return changed
}

func sameReading(a, b QuotaObservation) bool {
	// An untouched window's reset slides with the clock (Antigravity reports
	// "now + 5h"), so two unused readings are the same whatever their resets say.
	if a.UsedPercent == 0 && b.UsedPercent == 0 {
		return true
	}
	if a.UsedPercent != b.UsedPercent || (a.ResetsAt == nil) != (b.ResetsAt == nil) {
		return false
	}
	return a.ResetsAt == nil || absDuration(a.ResetsAt.Sub(*b.ResetsAt)) < resetTolerance
}

// quotaSeries copies every series of provider, keyed by account then window.
func (s *Store) quotaSeries(provider string) map[string]map[string][]QuotaObservation {
	out := make(map[string]map[string][]QuotaObservation)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for key, series := range s.quota {
		if len(series) == 0 || (provider != "" && series[0].Provider != provider) {
			continue
		}
		if out[key.AuthID] == nil {
			out[key.AuthID] = make(map[string][]QuotaObservation)
		}
		out[key.AuthID][key.Window] = append([]QuotaObservation(nil), series...)
	}
	return out
}

// pruneLocked drops buckets and quota readings past retention at most once per hour.
func (s *Store) pruneLocked() {
	nowHour := s.now().Unix() / 3600
	if nowHour == s.prunedAt {
		return
	}
	s.prunedAt = nowHour
	cutoff := s.now().Add(-retention).Unix()
	for key := range s.buckets {
		if key.Hour < cutoff {
			delete(s.buckets, key)
		}
	}
	cutoffTime := time.Unix(cutoff, 0)
	for key, series := range s.quota {
		i := sort.Search(len(series), func(i int) bool { return !series[i].T.Before(cutoffTime) })
		if i == len(series) {
			delete(s.quota, key)
		} else if i > 0 {
			s.quota[key] = append([]QuotaObservation(nil), series[i:]...)
		}
	}
}

// run loads history first and only then starts appending, so a line written
// by this process can never be read back and counted twice.
func (s *Store) run() {
	defer close(s.done)
	if s.dir == "" {
		<-s.quit
		return
	}
	s.load()
	s.loading.Store(false)
	usage := &writer{dir: s.dir}
	quota := &writer{dir: s.dir, prefix: "quota-"}
	defer usage.close()
	defer quota.close()
	write := func(e entry) {
		if e.usage != nil {
			usage.write(e.usage.Time, e.usage)
		}
		for _, o := range e.quota {
			quota.write(o.T, o)
		}
	}
	for {
		select {
		case e := <-s.events:
			write(e)
		case <-s.quit:
			for {
				select {
				case e := <-s.events:
					write(e)
				default:
					return
				}
			}
		}
	}
}

func (s *Store) load() {
	started := time.Now()
	now := s.now()
	cutoff := now.Add(-retention)
	var files, usageLines, quotaLines, bad int
	for month := monthStart(cutoff); !month.After(now); month = month.AddDate(0, 1, 0) {
		for _, kind := range []struct {
			prefix string
			lines  *int
			apply  func([]byte, time.Time) bool
		}{{"", &usageLines, s.loadUsageLine}, {"quota-", &quotaLines, s.loadQuotaLine}} {
			path := filepath.Join(s.dir, kind.prefix+month.Format("2006-01")+".jsonl")
			n, skipped, err := loadFile(path, cutoff, kind.apply)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				log.Warnf("insights: failed to read history %s: %v", path, err)
				continue
			}
			files++
			*kind.lines += n
			bad += skipped
		}
	}
	log.Infof("insights: loaded %d usage events and %d quota readings from %d files in %s (skipped %d malformed lines, dir %s)",
		usageLines, quotaLines, files, time.Since(started).Round(time.Millisecond), bad, s.dir)
}

func (s *Store) loadUsageLine(line []byte, cutoff time.Time) bool {
	var ev event
	if json.Unmarshal(line, &ev) != nil || ev.AuthID == "" || ev.Time.IsZero() {
		return false
	}
	if !ev.Time.Before(cutoff) {
		s.aggregate(ev)
	}
	return true
}

func (s *Store) loadQuotaLine(line []byte, cutoff time.Time) bool {
	var o QuotaObservation
	if json.Unmarshal(line, &o) != nil || o.AuthID == "" || o.Window == "" || o.T.IsZero() {
		return false
	}
	if !o.T.Before(cutoff) {
		s.observe([]QuotaObservation{o})
	}
	return true
}

// loadFile feeds each line to apply, which reports whether the line was well formed.
func loadFile(path string, cutoff time.Time, apply func([]byte, time.Time) bool) (loaded, skipped int, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		if errClose := f.Close(); errClose != nil {
			log.Debugf("insights: close history file %s: %v", path, errClose)
		}
	}()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 4096), maxLineBytes)
	for scanner.Scan() {
		// A crash can leave a torn last line; skip it rather than fail the month.
		if !apply(scanner.Bytes(), cutoff) {
			skipped++
			continue
		}
		loaded++
	}
	return loaded, skipped, scanner.Err()
}

func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// writer appends JSON lines to <prefix>YYYY-MM.jsonl for each line's UTC month.
type writer struct {
	dir    string
	prefix string
	month  string
	file   *os.File
	buf    []byte
}

func (w *writer) write(at time.Time, v any) {
	month := at.UTC().Format("2006-01")
	if w.file == nil || month != w.month {
		w.close()
		if err := os.MkdirAll(w.dir, 0o700); err != nil {
			log.Errorf("insights: create usage dir %s: %v", w.dir, err)
			return
		}
		path := filepath.Join(w.dir, w.prefix+month+".jsonl")
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
		if err != nil {
			log.Errorf("insights: open usage file %s: %v", path, err)
			return
		}
		terminateTornLine(f, path)
		w.file, w.month = f, month
	}
	line, err := json.Marshal(v)
	if err != nil {
		log.Errorf("insights: encode %shistory line: %v", w.prefix, err)
		return
	}
	w.buf = append(append(w.buf[:0], line...), '\n')
	if _, err = w.file.Write(w.buf); err != nil {
		log.Errorf("insights: append to %s%s: %v", w.prefix, w.month, err)
	}
}

// terminateTornLine ends a last line a crash left without its newline, so the
// next record starts on its own line instead of being glued onto the fragment
// and discarded with it on the next load.
func terminateTornLine(f *os.File, path string) {
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return
	}
	last := make([]byte, 1)
	if _, err = f.ReadAt(last, info.Size()-1); err != nil {
		log.Warnf("insights: read tail of %s: %v", path, err)
		return
	}
	if last[0] != '\n' {
		if _, err = f.Write([]byte{'\n'}); err != nil {
			log.Warnf("insights: terminate torn line in %s: %v", path, err)
		}
	}
}

func (w *writer) close() {
	if w.file == nil {
		return
	}
	if err := w.file.Close(); err != nil {
		log.Errorf("insights: close history file %s%s: %v", w.prefix, w.month, err)
	}
	w.file = nil
}

// DirFor returns the usage directory next to the loaded config file, or ""
// when no config path is known.
func DirFor(configFilePath string) string {
	configFilePath = strings.TrimSpace(configFilePath)
	if configFilePath == "" {
		return ""
	}
	abs, err := filepath.Abs(configFilePath)
	if err != nil {
		log.Warnf("insights: resolve config path: %v", err)
		return ""
	}
	return filepath.Join(filepath.Dir(abs), "usage")
}
