package insights

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// QuotaWindow is one plan limit window in a vendor-neutral shape.
type QuotaWindow struct {
	Name          string     `json:"name"`
	UsedPercent   float64    `json:"usedPercent"`
	ResetsAt      *time.Time `json:"resetsAt,omitempty"`
	WindowMinutes int        `json:"windowMinutes,omitempty"`
	// oneModel marks a window that limits a single model, not the account.
	oneModel bool
}

// Quota is the last plan quota snapshot observed on upstream response headers.
type Quota struct {
	Windows    []QuotaWindow `json:"windows"`
	Status     QuotaStatus   `json:"status,omitempty"`
	Plan       string        `json:"plan,omitempty"`
	ObservedAt *time.Time    `json:"observedAt,omitempty"`
}

// QuotaStatus summarizes how close an account is to the limits all its models share.
type QuotaStatus string

const (
	QuotaOK      QuotaStatus = "ok"
	QuotaWarning QuotaStatus = "warning"
	QuotaLimited QuotaStatus = "limited"
)

const quotaWarnPercent = 80

const claudeUnifiedPrefix = "anthropic-ratelimit-unified-"

var codexUsedPercentHeader = regexp.MustCompile(`^x-codex-(?:(.+)-)?(primary|secondary)-used-percent$`)

// normalizeQuota turns the raw header snapshot kept on an auth into windows the
// page can render without knowing any vendor header names.
func normalizeQuota(provider string, state coreauth.QuotaState) Quota {
	quota := Quota{Windows: []QuotaWindow{}}
	if len(state.Signals) == 0 {
		return quota
	}
	signals := make(map[string]string, len(state.Signals))
	for key, value := range state.Signals {
		signals[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
	}
	observedAt := state.ObservedAt
	if !observedAt.IsZero() {
		quota.ObservedAt = &observedAt
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "claude":
		quota.Windows, quota.Status = claudeWindows(signals)
	case "codex":
		quota.Windows, quota.Status = codexWindows(signals, observedAt)
		quota.Plan = signals["x-codex-plan-type"]
	}
	if quota.Status == "" && len(quota.Windows) > 0 {
		quota.Status = statusFromWindows(quota.Windows)
	}
	return quota
}

func claudeWindows(signals map[string]string) ([]QuotaWindow, QuotaStatus) {
	windows := []QuotaWindow{}
	for key, value := range signals {
		claim, ok := strings.CutPrefix(key, claudeUnifiedPrefix)
		if !ok {
			continue
		}
		claim, ok = strings.CutSuffix(claim, "-utilization")
		if !ok || claim == "" {
			continue
		}
		utilization, ok := parseFloat(value)
		if !ok {
			continue
		}
		window := QuotaWindow{Name: claudeClaimName(claim), UsedPercent: clampPercent(utilization * 100)}
		if reset, ok := parseEpoch(signals[claudeUnifiedPrefix+claim+"-reset"]); ok {
			window.ResetsAt = &reset
		}
		switch {
		case claim == "5h":
			window.WindowMinutes = 300
		case claim == "7d":
			window.WindowMinutes = 7 * 24 * 60
		case strings.HasPrefix(claim, "7d_"):
			window.WindowMinutes = 7 * 24 * 60
			window.oneModel = true
		}
		windows = append(windows, window)
	}
	sortWindows(windows)
	var status QuotaStatus
	switch signals[claudeUnifiedPrefix+"status"] {
	case "allowed":
		status = statusFromWindows(windows)
	case "allowed_warning":
		status = QuotaWarning
	case "rejected":
		status = QuotaLimited
		// The overall verdict covers the request's own model too.
		if claudeRejectedOneModel(signals) {
			status = statusFromWindows(windows)
		}
	}
	return windows, status
}

// claudeRejectedOneModel reports whether a model's own weekly claim was
// rejected while neither shared claim was.
func claudeRejectedOneModel(signals map[string]string) bool {
	one := false
	for key, value := range signals {
		claim, ok := strings.CutPrefix(key, claudeUnifiedPrefix)
		if !ok || value != "rejected" {
			continue
		}
		if claim == "5h-status" || claim == "7d-status" {
			return false
		}
		one = one || (strings.HasPrefix(claim, "7d_") && strings.HasSuffix(claim, "-status"))
	}
	return one
}

// claudeClaimName names a unified-ratelimit claim. Names are persisted with each
// reading, so they stay stable; the page turns them into display labels.
// Model-specific weekly claims ("7d_<model>") become "weekly <model>".
func claudeClaimName(claim string) string {
	switch claim {
	case "5h":
		return "5h"
	case "7d":
		return "weekly"
	case "7d_oi":
		return "weekly fable"
	}
	if model, ok := strings.CutPrefix(claim, "7d_"); ok && model != "" {
		return "weekly " + strings.ReplaceAll(model, "_", " ")
	}
	return claim
}

func codexWindows(signals map[string]string, observedAt time.Time) ([]QuotaWindow, QuotaStatus) {
	windows := []QuotaWindow{}
	for key, value := range signals {
		match := codexUsedPercentHeader.FindStringSubmatch(key)
		if match == nil {
			continue
		}
		used, ok := parseFloat(value)
		if !ok {
			continue
		}
		namespace, kind := match[1], match[2]
		prefix := "x-codex-" + kind + "-"
		if namespace != "" {
			prefix = "x-codex-" + namespace + "-" + kind + "-"
		}
		window := QuotaWindow{UsedPercent: clampPercent(used)}
		if minutes, okMinutes := strconv.Atoi(signals[prefix+"window-minutes"]); okMinutes == nil && minutes > 0 {
			window.WindowMinutes = minutes
		}
		resetAt, hasResetAt := parseEpoch(signals[prefix+"reset-at"])
		// Codex fills an unused slot with 0%, 0 minutes, and reset-after 0.
		// Same rule as the official client: such a slot is not a window.
		if used == 0 && window.WindowMinutes == 0 && !hasResetAt {
			continue
		}
		if hasResetAt {
			window.ResetsAt = &resetAt
		} else if seconds, okSeconds := parseFloat(signals[prefix+"reset-after-seconds"]); okSeconds && !observedAt.IsZero() {
			reset := observedAt.Add(time.Duration(seconds * float64(time.Second)))
			window.ResetsAt = &reset
		}
		window.Name = windowName(window.WindowMinutes, kind)
		if namespace != "" {
			label := signals["x-codex-"+namespace+"-limit-name"]
			if label == "" {
				label = strings.TrimPrefix(namespace, "additional-")
			}
			window.Name = label + " " + window.Name
			window.oneModel = true
		}
		windows = append(windows, window)
	}
	sortWindows(windows)
	var status QuotaStatus
	if signals["x-codex-limit-reached"] == "true" || signals["x-codex-allowed"] == "false" {
		status = QuotaLimited
	}
	return windows, status
}

func windowName(minutes int, fallback string) string {
	switch {
	case minutes == 300:
		return "5h"
	case minutes == 7*24*60:
		return "weekly"
	case minutes > 0 && minutes%(24*60) == 0:
		return fmt.Sprintf("%dd", minutes/(24*60))
	case minutes > 0 && minutes%60 == 0:
		return fmt.Sprintf("%dh", minutes/60)
	case minutes > 0:
		return fmt.Sprintf("%dm", minutes)
	default:
		return fallback
	}
}

// sortWindows orders shorter windows first so "5h" always precedes "weekly".
func sortWindows(windows []QuotaWindow) {
	sort.SliceStable(windows, func(i, j int) bool {
		wi, wj := windows[i].WindowMinutes, windows[j].WindowMinutes
		if wi == 0 {
			wi = 1 << 30
		}
		if wj == 0 {
			wj = 1 << 30
		}
		if wi != wj {
			return wi < wj
		}
		return windows[i].Name < windows[j].Name
	})
}

func statusFromWindows(windows []QuotaWindow) QuotaStatus {
	status := QuotaOK
	for _, window := range windows {
		if window.oneModel {
			continue
		}
		if window.UsedPercent >= 100 {
			return QuotaLimited
		}
		if window.UsedPercent >= quotaWarnPercent {
			status = QuotaWarning
		}
	}
	return status
}

func parseFloat(raw string) (float64, bool) {
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || value != value {
		return 0, false
	}
	return value, true
}

// parseEpoch accepts Unix seconds, tolerating milliseconds from future header revisions.
func parseEpoch(raw string) (time.Time, bool) {
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || value <= 0 {
		return time.Time{}, false
	}
	if value > 1e12 {
		return time.UnixMilli(value).UTC(), true
	}
	return time.Unix(value, 0).UTC(), true
}

func clampPercent(value float64) float64 {
	return min(max(value, 0), 100)
}
