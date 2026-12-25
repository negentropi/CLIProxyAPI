package auth

import (
	"context"
	"strconv"
	"testing"
	"time"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// codexAuth is a Codex account whose last response reported its weekly
// (primary) window used at usedPercent, resetting resetAfter from now.
func codexAuth(id string, usedPercent int, resetAfter time.Duration) *Auth {
	return &Auth{ID: id, Provider: "codex", Quota: QuotaState{
		ObservedAt: time.Now(),
		Signals: map[string]string{
			"X-Codex-Primary-Used-Percent":        strconv.Itoa(usedPercent),
			"X-Codex-Primary-Reset-After-Seconds": strconv.FormatFloat(resetAfter.Seconds(), 'f', 3, 64),
		},
	}}
}

func pickIDs(t *testing.T, scheduler *authScheduler, n int) map[string]int {
	t.Helper()
	counts := map[string]int{}
	for i := 0; i < n; i++ {
		got, err := scheduler.pickSingle(context.Background(), "codex", "", cliproxyexecutor.Options{}, nil)
		if err != nil || got == nil {
			t.Fatalf("pickSingle() #%d = %v, %v", i, got, err)
		}
		counts[got.ID]++
	}
	return counts
}

// A Codex account past its plan limit still serves requests by spending paid
// credits, which outlive the weekly window. Accounts with plan quota left go first.
func TestSchedulerPrefersPlanQuotaOverCredits(t *testing.T) {
	t.Parallel()
	scheduler := newSchedulerForTest(&RoundRobinSelector{},
		codexAuth("pro-spent", 100, 20*time.Hour),
		codexAuth("plus-fresh", 0, 7*24*time.Hour),
	)
	if counts := pickIDs(t, scheduler, 6); counts["plus-fresh"] != 6 {
		t.Fatalf("picks = %v, want every pick on plus-fresh while pro-spent would spend credits", counts)
	}
}

// With no plan quota anywhere, credits are still used rather than failing.
func TestSchedulerUsesCreditsAsLastResort(t *testing.T) {
	t.Parallel()
	scheduler := newSchedulerForTest(&RoundRobinSelector{}, codexAuth("pro-spent", 100, 20*time.Hour))
	if counts := pickIDs(t, scheduler, 2); counts["pro-spent"] != 2 {
		t.Fatalf("picks = %v, want pro-spent", counts)
	}
}

// Once the spent window resets, the account rejoins rotation without needing
// a new response first.
func TestSchedulerReturnsAccountAfterPlanReset(t *testing.T) {
	t.Parallel()
	scheduler := newSchedulerForTest(&RoundRobinSelector{},
		codexAuth("pro-spent", 100, 80*time.Millisecond),
		codexAuth("plus-fresh", 0, 7*24*time.Hour),
	)
	if counts := pickIDs(t, scheduler, 2); counts["plus-fresh"] != 2 {
		t.Fatalf("before reset picks = %v, want plus-fresh only", counts)
	}
	time.Sleep(150 * time.Millisecond)
	if counts := pickIDs(t, scheduler, 4); counts["pro-spent"] != 2 || counts["plus-fresh"] != 2 {
		t.Fatalf("after reset picks = %v, want round-robin across both", counts)
	}
}

// Model-specific windows and windows without a known reset never demote.
func TestPlanQuotaSpentUntilIgnoresModelWindowsAndUnknownResets(t *testing.T) {
	now := time.Now()
	for name, signals := range map[string]map[string]string{
		"codex model limit": {"X-Codex-Bengalfox-Primary-Used-Percent": "100", "X-Codex-Bengalfox-Primary-Reset-After-Seconds": "3600"},
		"no reset":          {"X-Codex-Primary-Used-Percent": "100"},
		"below full":        {"X-Codex-Primary-Used-Percent": "99", "X-Codex-Primary-Reset-After-Seconds": "3600"},
	} {
		a := &Auth{Provider: "codex", Quota: QuotaState{ObservedAt: now, Signals: signals}}
		if until := planQuotaSpentUntil(a, now); !until.IsZero() {
			t.Errorf("%s: spent until %v, want not spent", name, until)
		}
	}
	reset := now.Add(time.Hour).Unix()
	claude := &Auth{Provider: "claude", Quota: QuotaState{ObservedAt: now, Signals: map[string]string{
		"Anthropic-Ratelimit-Unified-7d-Utilization":    "1.0",
		"Anthropic-Ratelimit-Unified-7d-Reset":          strconv.FormatInt(reset, 10),
		"Anthropic-Ratelimit-Unified-7d_oi-Utilization": "1.0",
	}}}
	if until := planQuotaSpentUntil(claude, now); until.Unix() != reset {
		t.Errorf("claude weekly spent until %v, want %v", until, time.Unix(reset, 0))
	}
}

// A request pinned to a spent account still runs on it: the reserve only
// reorders free choices. Weighted routing looks the account up by its bucket.
func TestSchedulerPinnedSpentAccountStaysUsable(t *testing.T) {
	t.Parallel()
	for name, selector := range map[string]Selector{"weighted": &WeightedRoundRobinSelector{}, "round-robin": &RoundRobinSelector{}} {
		scheduler := newSchedulerForTest(selector,
			codexAuth("pro-spent", 100, 20*time.Hour),
			&Auth{ID: "claude-fresh", Provider: "claude"},
		)
		opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: "pro-spent"}}
		got, _, err := scheduler.pickMixed(context.Background(), []string{"codex", "claude"}, "", opts, nil)
		if err != nil || got == nil || got.ID != "pro-spent" {
			t.Errorf("%s: pinned pick = %v, %v, want pro-spent", name, got, err)
		}
	}
}
