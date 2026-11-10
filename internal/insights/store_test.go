package insights

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

var testNow = time.Date(2026, 11, 9, 15, 30, 0, 0, time.UTC)

func fixedClock() time.Time { return testNow }

func claudeRecord(authID, model string, at time.Time, failed bool) coreusage.Record {
	return coreusage.Record{
		AuthID:      authID,
		Provider:    "claude",
		Model:       model,
		RequestedAt: at,
		Latency:     800 * time.Millisecond,
		Failed:      failed,
		Detail: coreusage.Detail{
			InputTokens:         100,
			OutputTokens:        50,
			CacheReadTokens:     1000,
			CacheCreationTokens: 200,
		},
	}
}

func findAccount(t *testing.T, s Summary, id string) Account {
	t.Helper()
	for _, a := range s.Accounts {
		if a.ID == id {
			return a
		}
	}
	t.Fatalf("account %q missing from summary %+v", id, s.Accounts)
	return Account{}
}

func TestSummaryAggregatesPerAccount(t *testing.T) {
	store := newStore("", fixedClock)
	defer store.Close()
	ctx := context.Background()

	store.HandleUsage(ctx, claudeRecord("claude-a.json", "claude-opus", testNow.Add(-10*time.Minute), false))
	store.HandleUsage(ctx, claudeRecord("claude-a.json", "claude-opus", testNow.Add(-2*time.Hour), true))
	store.HandleUsage(ctx, claudeRecord("claude-a.json", "claude-haiku", testNow.Add(-3*time.Hour), false))
	store.HandleUsage(ctx, claudeRecord("claude-a.json", "claude-opus", testNow.Add(-30*time.Hour), false))
	store.HandleUsage(ctx, coreusage.Record{
		AuthID: "codex-b.json", Provider: "codex", Model: "gpt-5", RequestedAt: testNow.Add(-1 * time.Hour),
		Latency: 2 * time.Second,
		Detail:  coreusage.Detail{InputTokens: 1000, CachedTokens: 800, CacheReadTokens: 800, OutputTokens: 300, ReasoningTokens: 100},
	})
	store.HandleUsage(ctx, claudeRecord("gone.json", "claude-opus", testNow.Add(-5*time.Hour), false))
	store.HandleUsage(ctx, coreusage.Record{Provider: "claude", Model: "x", RequestedAt: testNow})

	auths := []*coreauth.Auth{
		{ID: "claude-a.json", Provider: "claude", Metadata: map[string]any{"email": "a@example.com"}, Attributes: map[string]string{}},
		{ID: "codex-b.json", Provider: "codex", Label: "b"},
		{ID: "idle.json", Provider: "claude", Label: "idle"},
		{ID: "key-1", Provider: "claude", Label: "claude-apikey", Attributes: map[string]string{"api_key": "sk-secret"}},
	}
	got := store.Summary("24h", auths, testNow)

	if got.Bucket != "hour" || len(got.Buckets) != 24 || !got.Buckets[23].Equal(testNow.Truncate(time.Hour)) {
		t.Fatalf("buckets = %s x%d, last %v", got.Bucket, len(got.Buckets), got.Buckets[len(got.Buckets)-1])
	}

	a := findAccount(t, got, "claude-a.json")
	if a.Label != "a@example.com" {
		t.Errorf("label = %q, want email", a.Label)
	}
	if a.Requests != 3 || a.Failures != 1 {
		t.Errorf("requests/failures = %d/%d, want 3/1 (the 30h-old request is outside 24h)", a.Requests, a.Failures)
	}
	want := Tokens{Input: 300, Output: 150, CacheRead: 3000, CacheWrite: 600, Total: 4050}
	if a.Tokens != want {
		t.Errorf("tokens = %+v, want %+v", a.Tokens, want)
	}
	if a.AvgLatencyMs != 800 {
		t.Errorf("avg latency = %d", a.AvgLatencyMs)
	}
	if a.Series[23] != 1350 || a.Series[21] != 1350 || a.Series[20] != 1350 || a.Series[22] != 0 {
		t.Errorf("series tail = %v", a.Series[19:])
	}
	if len(a.TopModels) != 2 || a.TopModels[0].Model != "claude-opus" || a.TopModels[0].Requests != 2 {
		t.Errorf("top models = %+v", a.TopModels)
	}
	if a.LastUsedAt == nil || !a.LastUsedAt.Equal(testNow.Add(-10*time.Minute)) {
		t.Errorf("last used = %v", a.LastUsedAt)
	}

	b := findAccount(t, got, "codex-b.json")
	wantB := Tokens{Input: 200, Output: 200, Reasoning: 100, CacheRead: 800, Total: 1300}
	if b.Tokens != wantB {
		t.Errorf("codex tokens = %+v, want %+v (cached is a subset of input)", b.Tokens, wantB)
	}

	idle := findAccount(t, got, "idle.json")
	if idle.Requests != 0 || len(idle.Series) != 24 || idle.LastUsedAt != nil || idle.Status != "active" {
		t.Errorf("idle account = %+v", idle)
	}
	if key := findAccount(t, got, "key-1"); key.Label != "claude-apikey" {
		t.Errorf("api key auth label = %q; must never be the key", key.Label)
	}
	if gone := findAccount(t, got, "gone.json"); gone.Status != "removed" || gone.Requests != 1 {
		t.Errorf("removed account = %+v", gone)
	}

	if got.Accounts[0].ID != "claude-a.json" || got.Accounts[len(got.Accounts)-1].Requests != 0 {
		t.Errorf("accounts not sorted by usage: %v", ids(got.Accounts))
	}
	if got.Totals.Requests != 5 || got.Totals.ActiveAccounts != 3 || got.Totals.Accounts != 5 {
		t.Errorf("totals = %+v", got.Totals)
	}
	if got.Totals.Tokens.Total != 4050+1300+1350 {
		t.Errorf("total tokens = %d", got.Totals.Tokens.Total)
	}
}

func TestSummaryDailyRangeUsesLocalDays(t *testing.T) {
	store := newStore("", fixedClock)
	defer store.Close()
	store.HandleUsage(context.Background(), claudeRecord("a", "m", testNow.Add(-24*time.Hour), false))
	store.HandleUsage(context.Background(), claudeRecord("a", "m", testNow.Add(-29*24*time.Hour), false))
	store.HandleUsage(context.Background(), claudeRecord("a", "m", testNow.Add(-40*24*time.Hour), false))

	got := store.Summary("30d", nil, testNow)
	if got.Bucket != "day" || len(got.Buckets) != 30 {
		t.Fatalf("bucket %s x%d", got.Bucket, len(got.Buckets))
	}
	a := findAccount(t, got, "a")
	if a.Requests != 2 || a.Series[28] != 1350 || a.Series[0] != 1350 {
		t.Errorf("30d account = requests %d series %v", a.Requests, a.Series)
	}
	if all := store.Summary("90d", nil, testNow); findAccount(t, all, "a").Requests != 3 {
		t.Errorf("90d should include the 40-day-old request")
	}
	if fallback := store.Summary("bogus", nil, testNow); fallback.Range != "24h" {
		t.Errorf("unknown range = %q, want 24h", fallback.Range)
	}
}

func TestStorePersistsAndReloads(t *testing.T) {
	dir := t.TempDir()
	first := newStore(dir, fixedClock)
	first.HandleUsage(context.Background(), claudeRecord("a", "claude-opus", testNow.Add(-time.Hour), false))
	first.HandleUsage(context.Background(), claudeRecord("a", "claude-opus", testNow.Add(-20*24*time.Hour), true))
	first.Close()

	octFile := filepath.Join(dir, "2026-10.jsonl")
	f, err := os.OpenFile(octFile, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("expected October file written by the old record: %v", err)
	}
	if _, err = f.WriteString(`{"time":"2026-10-21T00:00:00Z","authID":"a","provi`); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	ancient := `{"time":"2026-07-01T00:00:00Z","authID":"a","provider":"claude","model":"m","input":5}` + "\n"
	if err = os.WriteFile(filepath.Join(dir, "2026-08.jsonl"), []byte(ancient), 0o600); err != nil {
		t.Fatal(err)
	}

	second := newStore(dir, fixedClock)
	second.Close()
	got := second.Summary("90d", nil, testNow)
	a := findAccount(t, got, "a")
	if a.Requests != 2 || a.Failures != 1 || a.Tokens.Total != 2700 {
		t.Errorf("reloaded = requests %d failures %d tokens %d, want 2/1/2700", a.Requests, a.Failures, a.Tokens.Total)
	}
	if got.Loading {
		t.Errorf("loading still true after load finished")
	}

	nov, err := os.ReadFile(filepath.Join(dir, "2026-11.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(nov), "\n"); lines != 1 {
		t.Errorf("November file has %d lines; reload must not re-append history", lines)
	}
}

func TestStoreDoesNotPersistWithoutDir(t *testing.T) {
	if DirFor("") != "" {
		t.Fatalf("empty config path must disable persistence")
	}
	if got := DirFor("/tmp/cpa/config.yaml"); got != filepath.Join("/tmp/cpa", "usage") {
		t.Errorf("DirFor = %q", got)
	}
}

func ids(accounts []Account) []string {
	out := make([]string, len(accounts))
	for i, a := range accounts {
		out[i] = a.ID
	}
	return out
}

func claudeQuotaRecord(authID string, at time.Time, fiveHour, weekly string) coreusage.Record {
	r := claudeRecord(authID, "claude-opus", at, false)
	r.ResponseHeaders = http.Header{
		"Anthropic-Ratelimit-Unified-5h-Utilization": {fiveHour},
		"Anthropic-Ratelimit-Unified-5h-Reset":       {"1794240000"},
		"Anthropic-Ratelimit-Unified-7d-Utilization": {weekly},
		"Anthropic-Ratelimit-Unified-7d-Reset":       {"1794600000"},
		"X-Request-Id":                               {"req-1"},
	}
	return r
}

func TestStoreRecordsQuotaChangesAndReloads(t *testing.T) {
	dir := t.TempDir()
	var clock atomic.Int64
	clock.Store(testNow.UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	tick := func() { clock.Add(int64(time.Minute)) }
	first := newStore(dir, now)
	ctx := context.Background()
	first.HandleUsage(ctx, claudeQuotaRecord("a", now(), "0.10", "0.40"))
	tick()
	first.HandleUsage(ctx, claudeQuotaRecord("a", now(), "0.10", "0.40"))
	tick()
	first.HandleUsage(ctx, claudeQuotaRecord("a", now(), "0.12", "0.40"))
	first.HandleUsage(ctx, claudeRecord("a", "claude-opus", now(), false))
	first.Close()

	raw, err := os.ReadFile(filepath.Join(dir, "quota-2026-11.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	// Two windows on the first reading, then only the 5h window changed.
	if lines := strings.Count(string(raw), "\n"); lines != 3 {
		t.Fatalf("quota file has %d lines, want 3 (unchanged readings are not appended):\n%s", lines, raw)
	}

	second := newStore(dir, now)
	second.Close()
	series := second.quotaSeries("claude")["a"]
	five, weekly := series["5h"], series["weekly"]
	if len(five) != 2 || five[1].UsedPercent != 12 || len(weekly) != 1 || weekly[0].WindowMinutes != week {
		t.Fatalf("reloaded series = %+v", series)
	}
	if five[0].ResetsAt == nil || five[0].ResetsAt.Unix() != 1794240000 {
		t.Errorf("reset not kept: %+v", five[0])
	}
}

// A crash can leave the last line without its newline. The next record must
// start a fresh line, or it is glued onto the fragment and lost on reload.
func TestStoreAppendAfterTornLineKeepsNewRecord(t *testing.T) {
	dir := t.TempDir()
	torn := `{"time":"2026-11-09T10:00:00Z","authID":"a","provi`
	if err := os.WriteFile(filepath.Join(dir, "2026-11.jsonl"), []byte(torn), 0o600); err != nil {
		t.Fatal(err)
	}
	first := newStore(dir, fixedClock)
	first.HandleUsage(context.Background(), claudeRecord("a", "claude-opus", testNow.Add(-time.Hour), false))
	first.Close()

	second := newStore(dir, fixedClock)
	second.Close()
	if a := findAccount(t, second.Summary("7d", nil, testNow), "a"); a.Requests != 1 {
		t.Errorf("reloaded requests = %d, want 1 (the record after the torn line)", a.Requests)
	}
}
