// Package insights keeps per-account usage history for the local /insights page.
//
// Every usage record becomes one JSON line in <config dir>/usage/YYYY-MM.jsonl
// and one increment of an hourly bucket in memory. The buckets are the only
// aggregation structure; every query reads them.
package insights

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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
	lastUsed  map[string]time.Time
	providers map[string]string
	prunedAt  int64

	loading   atomic.Bool
	dropped   atomic.Int64
	events    chan event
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
		lastUsed:  make(map[string]time.Time),
		providers: make(map[string]string),
		events:    make(chan event, eventBuffer),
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
	ev, ok := eventFromRecord(record, s.now())
	if !ok {
		return
	}
	s.aggregate(ev)
	if s.dir == "" {
		return
	}
	select {
	case s.events <- ev:
	default:
		if n := s.dropped.Add(1); n == 1 || n%1000 == 0 {
			log.Warnf("insights: usage event buffer full; %d events kept in memory but not persisted", n)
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

// pruneLocked drops buckets past retention at most once per hour.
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
	w := &writer{dir: s.dir}
	defer w.close()
	for {
		select {
		case ev := <-s.events:
			w.write(ev)
		case <-s.quit:
			for {
				select {
				case ev := <-s.events:
					w.write(ev)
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
	var files, lines, bad int
	for month := monthStart(cutoff); !month.After(now); month = month.AddDate(0, 1, 0) {
		path := filepath.Join(s.dir, month.Format("2006-01")+".jsonl")
		n, skipped, err := s.loadFile(path, cutoff)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			log.Warnf("insights: failed to read usage history %s: %v", path, err)
			continue
		}
		files++
		lines += n
		bad += skipped
	}
	log.Infof("insights: loaded %d usage events from %d files in %s (skipped %d malformed lines, dir %s)",
		lines, files, time.Since(started).Round(time.Millisecond), bad, s.dir)
}

func (s *Store) loadFile(path string, cutoff time.Time) (loaded, skipped int, err error) {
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
		var ev event
		// A crash can leave a torn last line; skip it rather than fail the month.
		if errDecode := json.Unmarshal(scanner.Bytes(), &ev); errDecode != nil || ev.AuthID == "" || ev.Time.IsZero() {
			skipped++
			continue
		}
		if ev.Time.Before(cutoff) {
			continue
		}
		s.aggregate(ev)
		loaded++
	}
	return loaded, skipped, scanner.Err()
}

func monthStart(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// writer appends events to the file of the event's UTC month.
type writer struct {
	dir   string
	month string
	file  *os.File
	buf   []byte
}

func (w *writer) write(ev event) {
	month := ev.Time.UTC().Format("2006-01")
	if w.file == nil || month != w.month {
		w.close()
		if err := os.MkdirAll(w.dir, 0o700); err != nil {
			log.Errorf("insights: create usage dir %s: %v", w.dir, err)
			return
		}
		path := filepath.Join(w.dir, month+".jsonl")
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			log.Errorf("insights: open usage file %s: %v", path, err)
			return
		}
		w.file, w.month = f, month
	}
	line, err := json.Marshal(ev)
	if err != nil {
		log.Errorf("insights: encode usage event: %v", err)
		return
	}
	w.buf = append(append(w.buf[:0], line...), '\n')
	if _, err = w.file.Write(w.buf); err != nil {
		log.Errorf("insights: append usage event to %s: %v", w.month, err)
	}
}

func (w *writer) close() {
	if w.file == nil {
		return
	}
	if err := w.file.Close(); err != nil {
		log.Errorf("insights: close usage file %s: %v", w.month, err)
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
