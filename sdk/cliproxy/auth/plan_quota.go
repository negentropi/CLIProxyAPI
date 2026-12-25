package auth

import (
	"math"
	"strconv"
	"strings"
	"time"
)

// creditsReservePriorityOffset moves an account whose plan quota is spent
// below every configured priority, so it is picked only when nothing with
// plan quota left can serve the request. It is as large as a 32-bit int allows
// without overflowing for ordinary priorities.
const creditsReservePriorityOffset = 1 << 30

// planQuotaSpentUntil reports when an account's plan quota comes back, if the
// last observed headers show an account-wide window fully used that has not
// reset yet. Codex keeps serving such an account by spending its paid credits,
// and Claude by spending extra usage, both of which outlive the plan window,
// so routing should drain other accounts' plan quota first.
//
// Model-specific windows (Codex additional limits, Claude 7d_<model>) are
// ignored: they block one model, not the account. A window without a known
// reset is ignored too, so an account can never stay demoted forever.
func planQuotaSpentUntil(auth *Auth, now time.Time) time.Time {
	if auth == nil || len(auth.Quota.Signals) == 0 {
		return time.Time{}
	}
	signals := make(map[string]string, len(auth.Quota.Signals))
	for key, value := range auth.Quota.Signals {
		signals[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
	}
	var until time.Time
	spent := func(used, full float64, reset time.Time) {
		if used >= full && reset.After(now) && reset.After(until) {
			until = reset
		}
	}
	switch strings.ToLower(strings.TrimSpace(auth.Provider)) {
	case "codex":
		for _, kind := range []string{"primary", "secondary"} {
			prefix := "x-codex-" + kind + "-"
			used, ok := parseSignalFloat(signals[prefix+"used-percent"])
			if !ok {
				continue
			}
			reset, ok := parseSignalEpoch(signals[prefix+"reset-at"])
			if !ok {
				if seconds, okSeconds := parseSignalFloat(signals[prefix+"reset-after-seconds"]); okSeconds && !auth.Quota.ObservedAt.IsZero() {
					reset, ok = auth.Quota.ObservedAt.Add(time.Duration(seconds*float64(time.Second))), true
				}
			}
			if ok {
				spent(used, 100, reset)
			}
		}
	case "claude":
		for _, claim := range []string{"5h", "7d"} {
			prefix := "anthropic-ratelimit-unified-" + claim + "-"
			used, okUsed := parseSignalFloat(signals[prefix+"utilization"])
			reset, okReset := parseSignalEpoch(signals[prefix+"reset"])
			if okUsed && okReset {
				spent(used, 1, reset)
			}
		}
	}
	return until
}

// selectionPriority is the priority routing ranks an account by: its
// configured priority, moved below every configured tier while its plan
// quota is spent.
func selectionPriority(auth *Auth, now time.Time) int {
	priority := authPriority(auth)
	if planQuotaSpentUntil(auth, now).After(now) {
		priority -= creditsReservePriorityOffset
	}
	return priority
}

func parseSignalFloat(raw string) (float64, bool) {
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(value) {
		return 0, false
	}
	return value, true
}

// parseSignalEpoch reads Unix seconds, tolerating milliseconds.
func parseSignalEpoch(raw string) (time.Time, bool) {
	value, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || value <= 0 {
		return time.Time{}, false
	}
	if value > 1e12 {
		return time.UnixMilli(value), true
	}
	return time.Unix(value, 0), true
}
