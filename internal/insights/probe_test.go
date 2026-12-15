package insights

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// A polled /wham/usage body must land in the same series, under the same
// window name, as the response headers of proxied traffic for that account.
func TestCodexUsageMatchesHeaderSeries(t *testing.T) {
	now := time.Date(2026, 12, 15, 5, 50, 0, 0, time.UTC)
	body := `{"plan_type":"pro","rate_limit":{"allowed":true,"limit_reached":false,
		"primary_window":{"used_percent":12,"limit_window_seconds":604800,"reset_after_seconds":579991,"reset_at":1797893818},
		"secondary_window":null},"additional_rate_limits":null,"credits":{"balance":"49046.18"}}`
	var usage codexUsage
	if err := json.Unmarshal([]byte(body), &usage); err != nil {
		t.Fatal(err)
	}
	polled := usage.quota(now)

	headers := http.Header{}
	headers.Set("X-Codex-Primary-Used-Percent", "12")
	headers.Set("X-Codex-Primary-Window-Minutes", "10080")
	headers.Set("X-Codex-Primary-Reset-At", "1797893818")
	fromTraffic := observationsFromHeaders("a", "codex", headers, now)

	got := readingsOf("a", "codex", polled, now)
	if len(got) != 1 || len(fromTraffic) != 1 {
		t.Fatalf("polled %+v, traffic %+v", got, fromTraffic)
	}
	if got[0].Window != "weekly" || got[0].Window != fromTraffic[0].Window || !sameReading(got[0], fromTraffic[0]) {
		t.Fatalf("polled %+v differs from traffic %+v", got[0], fromTraffic[0])
	}
	if polled.Plan != "pro" || polled.Status != QuotaOK {
		t.Fatalf("plan %q status %q", polled.Plan, polled.Status)
	}
}

func TestCodexUsageAdditionalLimit(t *testing.T) {
	now := time.Unix(1797300000, 0).UTC()
	body := `{"rate_limit":{"primary_window":{"used_percent":5,"limit_window_seconds":18000,"reset_at":1797310000}},
		"additional_rate_limits":[{"limit_name":"GPT-5.3-Codex-Spark","metered_feature":"codex_bengalfox",
		"rate_limit":{"primary_window":{"used_percent":40,"limit_window_seconds":18000,"reset_at":1797310000}}}]}`
	var usage codexUsage
	if err := json.Unmarshal([]byte(body), &usage); err != nil {
		t.Fatal(err)
	}
	names := map[string]float64{}
	for _, w := range usage.quota(now).Windows {
		names[w.Name] = w.UsedPercent
	}
	if names["5h"] != 5 || names["GPT-5.3-Codex-Spark 5h"] != 40 || len(names) != 2 {
		t.Fatalf("windows %v", names)
	}
}

func TestAntigravityQuotaPerFamily(t *testing.T) {
	now := time.Date(2026, 12, 15, 5, 50, 0, 0, time.UTC)
	body := `{"models":{
		"tab_flash_lite_preview":{"quotaInfo":{"remainingFraction":1}},
		"gemini-3-flash":{"quotaInfo":{"remainingFraction":0.25,"resetTime":"2026-12-15T07:23:38Z"}},
		"gemini-3.1-flash-image":{"quotaInfo":{"remainingFraction":0.75,"resetTime":"2026-12-15T07:23:38Z"}},
		"claude-opus-5-5-high":{"quotaInfo":{"resetTime":"2026-12-15T10:50:27Z"}},
		"claude-sonnet-5-5-low":{"quotaInfo":{"remainingFraction":1,"resetTime":"2026-12-15T10:50:27Z"}}}}`
	quota, err := antigravityQuota([]byte(body), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(quota.Windows) != 2 {
		t.Fatalf("windows %+v", quota.Windows)
	}
	claude, gemini := quota.Windows[0], quota.Windows[1]
	// An omitted remainingFraction is proto3's zero: the bucket is empty.
	if claude.Name != "claude" || claude.UsedPercent != 100 || claude.WindowMinutes != 300 {
		t.Fatalf("claude %+v", claude)
	}
	if gemini.Name != "gemini" || gemini.UsedPercent != 75 || gemini.WindowMinutes != 300 {
		t.Fatalf("gemini %+v", gemini)
	}
	if quota.Status != QuotaLimited {
		t.Fatalf("status %q", quota.Status)
	}
}

func TestPollTargetsSkipsDisabledAndUnprobed(t *testing.T) {
	read := func(context.Context, *coreauth.Auth, time.Time) (Quota, error) { return Quota{}, nil }
	probes := map[string]probe{"codex": read, "antigravity": read}
	got := pollTargets([]*coreauth.Auth{
		{ID: "c1", Provider: "codex"},
		{ID: "c2", Provider: "Codex", Disabled: true},
		{ID: "a1", Provider: "antigravity"},
		{ID: "k1", Provider: "claude"},
	}, probes)
	if len(got) != 2 || len(got["codex"]) != 1 || got["codex"][0] != "c1" || len(got["antigravity"]) != 1 {
		t.Fatalf("targets %v", got)
	}
}

// An unused Antigravity bucket reports its reset as "now + 5h" on every poll;
// that must not become a new reading each time.
func TestUnusedWindowWithSlidingResetIsOneReading(t *testing.T) {
	store := newStore("", fixedClock)
	defer store.Close()
	at := testNow
	for i := 0; i < 3; i++ {
		reset := at.Add(5 * time.Hour)
		store.record([]QuotaObservation{{T: at, AuthID: "ag", Provider: "antigravity", Window: "claude", WindowMinutes: 300, ResetsAt: &reset}})
		at = at.Add(pollInterval)
	}
	if n := len(store.quotaSeries("antigravity")["ag"]["claude"]); n != 1 {
		t.Fatalf("readings = %d, want 1", n)
	}
}
