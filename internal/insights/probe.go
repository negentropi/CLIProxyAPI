package insights

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	sdkauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// pollInterval is how often accounts with a quota probe are read in the
// background, so their lines keep drawing when no traffic goes through the
// proxy. pollDelay lets the auth manager load accounts before the first sweep.
const (
	pollInterval = 5 * time.Minute
	pollDelay    = 30 * time.Second
)

// probe reads one account's plan quota from a read-only endpoint, the one the
// vendor's own client polls, so it costs no quota.
type probe func(ctx context.Context, a *coreauth.Auth, now time.Time) (Quota, error)

func probesFor(manager *coreauth.Manager) map[string]probe {
	return map[string]probe{
		"codex": func(ctx context.Context, a *coreauth.Auth, now time.Time) (Quota, error) {
			var usage codexUsage
			if err := getCodexJSON(ctx, manager, a, "/wham/usage", &usage); err != nil {
				return Quota{}, err
			}
			return usage.quota(now), nil
		},
		"antigravity": func(ctx context.Context, a *coreauth.Auth, now time.Time) (Quota, error) {
			project, _ := a.Metadata["project_id"].(string)
			body, _ := json.Marshal(map[string]string{"project": strings.TrimSpace(project)})
			req, err := manager.NewHttpRequest(ctx, a, http.MethodPost,
				sdkauth.AntigravityModelBaseURLDaily+sdkauth.AntigravityModelsPath, body,
				http.Header{"Content-Type": {"application/json"}})
			if err != nil {
				return Quota{}, err
			}
			resp, err := manager.HttpRequest(ctx, a, req)
			if err != nil {
				return Quota{}, err
			}
			defer func() { _ = resp.Body.Close() }()
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
			if err != nil {
				return Quota{}, err
			}
			if resp.StatusCode != http.StatusOK {
				return Quota{}, fmt.Errorf("fetchAvailableModels: status %d: %s", resp.StatusCode, bytes.TrimSpace(raw[:min(len(raw), 512)]))
			}
			return antigravityQuota(raw, now)
		},
	}
}

// codexUsage is the part of /wham/usage that carries plan windows.
type codexUsage struct {
	PlanType  string          `json:"plan_type"`
	RateLimit *codexRateLimit `json:"rate_limit"`
	// Additional limits are per-model (e.g. Spark) and arrive as a list.
	Additional []struct {
		LimitName      string          `json:"limit_name"`
		MeteredFeature string          `json:"metered_feature"`
		RateLimit      *codexRateLimit `json:"rate_limit"`
	} `json:"additional_rate_limits"`
}

type codexRateLimit struct {
	Allowed      *bool             `json:"allowed"`
	LimitReached *bool             `json:"limit_reached"`
	Primary      *codexUsageWindow `json:"primary_window"`
	Secondary    *codexUsageWindow `json:"secondary_window"`
}

type codexUsageWindow struct {
	UsedPercent        float64 `json:"used_percent"`
	LimitWindowSeconds int64   `json:"limit_window_seconds"`
	ResetAfterSeconds  int64   `json:"reset_after_seconds"`
	ResetAt            int64   `json:"reset_at"`
}

// quota rewrites the usage body as the x-codex-* response headers it mirrors
// and normalizes those, so a polled window lands in the same series, under the
// same name, as one read off proxied traffic.
func (u codexUsage) quota(now time.Time) Quota {
	signals := map[string]string{}
	set := func(key, value string) { signals["x-codex-"+key] = value }
	add := func(prefix string, rl *codexRateLimit) {
		if rl == nil {
			return
		}
		for kind, w := range map[string]*codexUsageWindow{"primary": rl.Primary, "secondary": rl.Secondary} {
			if w == nil || w.LimitWindowSeconds <= 0 {
				continue
			}
			p := prefix + kind + "-"
			set(p+"used-percent", strconv.FormatFloat(w.UsedPercent, 'f', -1, 64))
			set(p+"window-minutes", strconv.FormatInt(w.LimitWindowSeconds/60, 10))
			if w.ResetAt > 0 {
				set(p+"reset-at", strconv.FormatInt(w.ResetAt, 10))
			} else {
				set(p+"reset-after-seconds", strconv.FormatInt(w.ResetAfterSeconds, 10))
			}
		}
	}
	if rl := u.RateLimit; rl != nil {
		add("", rl)
		if rl.LimitReached != nil {
			set("limit-reached", strconv.FormatBool(*rl.LimitReached))
		}
		if rl.Allowed != nil {
			set("allowed", strconv.FormatBool(*rl.Allowed))
		}
	}
	for _, extra := range u.Additional {
		ns := headerToken(extra.MeteredFeature)
		if ns == "" {
			ns = headerToken(extra.LimitName)
		}
		if ns == "" || extra.RateLimit == nil {
			continue
		}
		add(ns+"-", extra.RateLimit)
		if extra.LimitName != "" {
			set(ns+"-limit-name", extra.LimitName)
		}
	}
	if u.PlanType != "" {
		set("plan-type", u.PlanType)
	}
	return normalizeQuota("codex", coreauth.QuotaState{Signals: signals, ObservedAt: now})
}

// headerToken lowercases s and keeps only characters a header name segment
// can hold, so codexWindows' pattern can split namespace from window kind.
func headerToken(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "_"):
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_")
}

// antigravityFiveHour is the refill period of Antigravity's paid plans. An
// untouched bucket reports a reset about five hours out, a touched one sooner;
// a reset more than a day out is the free tier's weekly refill.
const antigravityFiveHour = 5 * time.Hour

// antigravityQuota turns fetchAvailableModels into one window per model
// family ("claude", "gemini"). Models of a family share one quota bucket, so
// the family takes its least-remaining model. Models with no reset time
// (tab completion) are unmetered and skipped.
func antigravityQuota(raw []byte, now time.Time) (Quota, error) {
	var body struct {
		Models map[string]struct {
			QuotaInfo *struct {
				// The API is proto3 JSON: an exhausted bucket omits remainingFraction.
				RemainingFraction *float64 `json:"remainingFraction"`
				ResetTime         string   `json:"resetTime"`
			} `json:"quotaInfo"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return Quota{}, fmt.Errorf("fetchAvailableModels: %w", err)
	}
	families := map[string]QuotaWindow{}
	for id, m := range body.Models {
		if m.QuotaInfo == nil || m.QuotaInfo.ResetTime == "" {
			continue
		}
		reset, err := time.Parse(time.RFC3339, m.QuotaInfo.ResetTime)
		if err != nil {
			continue
		}
		remaining := 0.0
		if m.QuotaInfo.RemainingFraction != nil {
			remaining = *m.QuotaInfo.RemainingFraction
		}
		family, _, _ := strings.Cut(strings.ToLower(id), "-")
		w := QuotaWindow{UsedPercent: clampPercent((1 - remaining) * 100), ResetsAt: &reset}
		if prev, ok := families[family]; ok && prev.UsedPercent >= w.UsedPercent {
			continue
		}
		families[family] = w
	}
	quota := Quota{Windows: []QuotaWindow{}}
	for family, w := range families {
		// The API does not say the period; infer it from how far off the reset
		// is. The name stays the bare family so a guess near a weekly reset
		// cannot split one series in two.
		w.Name, w.WindowMinutes = family, 7*24*60
		if w.ResetsAt.Sub(now) <= 24*time.Hour {
			w.WindowMinutes = int(antigravityFiveHour / time.Minute)
		}
		quota.Windows = append(quota.Windows, w)
	}
	sort.Slice(quota.Windows, func(i, j int) bool { return quota.Windows[i].Name < quota.Windows[j].Name })
	if len(quota.Windows) > 0 {
		quota.Status = statusFromWindows(quota.Windows)
		quota.ObservedAt = &now
	}
	return quota, nil
}

// pollTargets lists the enabled accounts of each provider that has a probe.
func pollTargets(auths []*coreauth.Auth, probes map[string]probe) map[string][]string {
	out := map[string][]string{}
	for _, a := range auths {
		if a == nil || isDisabled(a) {
			continue
		}
		if p := strings.ToLower(strings.TrimSpace(a.Provider)); probes[p] != nil {
			out[p] = append(out[p], a.ID)
		}
	}
	return out
}
