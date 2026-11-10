package insights

import (
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestNormalizeQuotaClaude(t *testing.T) {
	observed := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	quota := normalizeQuota("claude", coreauth.QuotaState{
		ObservedAt: observed,
		Signals: map[string]string{
			"Anthropic-Ratelimit-Unified-Status":               "allowed_warning",
			"Anthropic-Ratelimit-Unified-7d-Utilization":       "0.69",
			"Anthropic-Ratelimit-Unified-7d-Reset":             "1763200000",
			"Anthropic-Ratelimit-Unified-5h-Utilization":       "0.12",
			"Anthropic-Ratelimit-Unified-5h-Reset":             "1762700000",
			"Anthropic-Ratelimit-Unified-7d_oi-Utilization":    "0.4",
			"Anthropic-Ratelimit-Unified-Representative-Claim": "five_hour",
		},
	})

	if quota.Status != QuotaWarning {
		t.Errorf("status = %q, want warning from allowed_warning", quota.Status)
	}
	if quota.ObservedAt == nil || !quota.ObservedAt.Equal(observed) {
		t.Errorf("observedAt = %v", quota.ObservedAt)
	}
	names := windowNames(quota.Windows)
	if len(names) != 3 || names[0] != "5h" || names[1] != "weekly" || names[2] != "weekly fable" {
		t.Fatalf("windows = %v", names)
	}
	five := quota.Windows[0]
	if five.UsedPercent != 12 || five.ResetsAt == nil || five.ResetsAt.Unix() != 1762700000 {
		t.Errorf("5h window = %+v", five)
	}
	if weekly := quota.Windows[1]; weekly.UsedPercent != 69 || weekly.ResetsAt.Unix() != 1763200000 {
		t.Errorf("weekly window = %+v", weekly)
	}

	rejected := normalizeQuota("claude", coreauth.QuotaState{Signals: map[string]string{
		"Anthropic-Ratelimit-Unified-Status":         "rejected",
		"Anthropic-Ratelimit-Unified-5h-Utilization": "1.0",
	}})
	if rejected.Status != QuotaLimited || rejected.Windows[0].UsedPercent != 100 {
		t.Errorf("rejected quota = %+v", rejected)
	}
}

func TestNormalizeQuotaCodex(t *testing.T) {
	observed := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	quota := normalizeQuota("codex", coreauth.QuotaState{
		ObservedAt: observed,
		Signals: map[string]string{
			"X-Codex-Plan-Type":                            "pro",
			"X-Codex-Primary-Used-Percent":                 "51",
			"X-Codex-Primary-Window-Minutes":               "300",
			"X-Codex-Primary-Reset-After-Seconds":          "3600",
			"X-Codex-Secondary-Used-Percent":               "85",
			"X-Codex-Secondary-Window-Minutes":             "10080",
			"X-Codex-Secondary-Reset-At":                   "1763200000",
			"X-Codex-Bengalfox-Primary-Used-Percent":       "2",
			"X-Codex-Bengalfox-Primary-Window-Minutes":     "10080",
			"X-Codex-Bengalfox-Limit-Name":                 "GPT-5.3-Codex-Spark",
			"X-Codex-Primary-Over-Secondary-Limit-Percent": "0",
		},
	})

	if quota.Plan != "pro" {
		t.Errorf("plan = %q", quota.Plan)
	}
	if quota.Status != QuotaWarning {
		t.Errorf("status = %q, want warning at 85%%", quota.Status)
	}
	names := windowNames(quota.Windows)
	if len(names) != 3 || names[0] != "5h" || names[1] != "GPT-5.3-Codex-Spark weekly" || names[2] != "weekly" {
		t.Fatalf("windows = %v", names)
	}
	five := quota.Windows[0]
	if five.UsedPercent != 51 || five.ResetsAt == nil || !five.ResetsAt.Equal(observed.Add(time.Hour)) {
		t.Errorf("5h window = %+v; reset-after-seconds is relative to observation", five)
	}
	if weekly := quota.Windows[2]; weekly.UsedPercent != 85 || weekly.ResetsAt.Unix() != 1763200000 {
		t.Errorf("weekly window = %+v", weekly)
	}

	limited := normalizeQuota("codex", coreauth.QuotaState{Signals: map[string]string{
		"X-Codex-Limit-Reached":        "true",
		"X-Codex-Primary-Used-Percent": "40",
	}})
	if limited.Status != QuotaLimited || limited.Windows[0].Name != "primary" {
		t.Errorf("limited quota = %+v", limited)
	}
}

// Model-specific weekly claims other than the known ones still count as weekly
// windows, so they get a column and can be pooled.
func TestNormalizeQuotaClaudeModelWeeklyClaim(t *testing.T) {
	quota := normalizeQuota("claude", coreauth.QuotaState{Signals: map[string]string{
		"Anthropic-Ratelimit-Unified-7d_sonnet_4-Utilization": "0.25",
	}})
	if len(quota.Windows) != 1 || quota.Windows[0].Name != "weekly sonnet 4" || quota.Windows[0].WindowMinutes != week {
		t.Fatalf("windows = %+v, want one 7-day \"weekly sonnet 4\" window", quota.Windows)
	}
}

func TestNormalizeQuotaWithoutSignals(t *testing.T) {
	quota := normalizeQuota("claude", coreauth.QuotaState{})
	if quota.Windows == nil || len(quota.Windows) != 0 || quota.Status != "" || quota.ObservedAt != nil {
		t.Errorf("empty quota = %+v; windows must be a non-nil empty list for the page", quota)
	}
}

func windowNames(windows []QuotaWindow) []string {
	out := make([]string, len(windows))
	for i, w := range windows {
		out[i] = w.Name
	}
	return out
}

// Codex Pro now reports the weekly limit in the primary slot and sends an
// empty secondary slot (0%, 0 minutes, reset-after 0). The official client
// drops such a slot, and so must we, or the page shows a phantom "secondary 0%".
func TestNormalizeQuotaCodexDropsEmptySlot(t *testing.T) {
	observed := time.Date(2026, 11, 9, 18, 54, 14, 0, time.UTC)
	quota := normalizeQuota("codex", coreauth.QuotaState{
		ObservedAt: observed,
		Signals: map[string]string{
			"X-Codex-Plan-Type":                     "pro",
			"X-Codex-Primary-Used-Percent":          "2",
			"X-Codex-Primary-Window-Minutes":        "10080",
			"X-Codex-Primary-Reset-After-Seconds":   "145263",
			"X-Codex-Primary-Reset-At":              "1794395717",
			"X-Codex-Secondary-Used-Percent":        "0",
			"X-Codex-Secondary-Window-Minutes":      "0",
			"X-Codex-Secondary-Reset-After-Seconds": "0",
		},
	})
	if names := windowNames(quota.Windows); len(names) != 1 || names[0] != "weekly" {
		t.Fatalf("windows = %+v, want only weekly", quota.Windows)
	}
}
