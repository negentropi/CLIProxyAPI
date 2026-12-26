package insights

import (
	"sort"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// rangeSpec describes one selectable time range: n buckets of an hour or a local day.
type rangeSpec struct {
	daily bool
	n     int
}

var ranges = map[string]rangeSpec{
	"24h": {n: 24},
	"7d":  {n: 7 * 24},
	"30d": {daily: true, n: 30},
	"90d": {daily: true, n: 90},
}

const topModelsPerAccount = 3

// Summary is the payload of GET /insights/api/summary.
type Summary struct {
	GeneratedAt   time.Time   `json:"generatedAt"`
	Range         string      `json:"range"`
	Bucket        string      `json:"bucket"`
	Buckets       []time.Time `json:"buckets"`
	Totals        Totals      `json:"totals"`
	Accounts      []Account   `json:"accounts"`
	Loading       bool        `json:"loading"`
	DroppedEvents int64       `json:"droppedEvents"`
}

type Totals struct {
	Requests       int64  `json:"requests"`
	Failures       int64  `json:"failures"`
	Tokens         Tokens `json:"tokens"`
	ActiveAccounts int    `json:"activeAccounts"`
	Accounts       int    `json:"accounts"`
}

type Tokens struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"`
	Reasoning  int64 `json:"reasoning"`
	CacheRead  int64 `json:"cacheRead"`
	CacheWrite int64 `json:"cacheWrite"`
	Total      int64 `json:"total"`
}

type Account struct {
	ID           string       `json:"id"`
	Provider     string       `json:"provider"`
	Label        string       `json:"label"`
	Status       string       `json:"status"`
	StatusDetail string       `json:"statusDetail,omitempty"`
	StatusUntil  *time.Time   `json:"statusUntil,omitempty"`
	ModelBlocks  []ModelBlock `json:"modelBlocks,omitempty"`
	Quota        Quota        `json:"quota"`
	Requests     int64        `json:"requests"`
	Failures     int64        `json:"failures"`
	Tokens       Tokens       `json:"tokens"`
	AvgLatencyMs int64        `json:"avgLatencyMs"`
	LastUsedAt   *time.Time   `json:"lastUsedAt,omitempty"`
	Series       []int64      `json:"series"`
	TopModels    []ModelUsage `json:"topModels"`
}

// ModelBlock is one model an otherwise usable account cannot serve until Until.
// Reason is "credits" (the plan needs paid credits for it), "limit" (its own
// limit is used up), "unavailable" (the account is not offered it) or "paused"
// (a brief upstream error or rate limit).
type ModelBlock struct {
	Model  string    `json:"model"`
	Until  time.Time `json:"until"`
	Reason string    `json:"reason"`
}

type ModelUsage struct {
	Model    string `json:"model"`
	Requests int64  `json:"requests"`
	Tokens   int64  `json:"tokens"`
}

type accountAgg struct {
	total  counters
	series []int64
	models map[string]*counters
}

// Summary aggregates the buckets inside rangeName for every known account plus
// any removed account that still has usage in the range.
func (s *Store) Summary(rangeName string, auths []*coreauth.Auth, now time.Time) Summary {
	spec, ok := ranges[rangeName]
	if !ok {
		rangeName, spec = "24h", ranges["24h"]
	}
	starts := bucketStarts(spec, now)
	aggs, lastUsed, providers := s.snapshot(starts)

	out := Summary{
		GeneratedAt:   now.UTC(),
		Range:         rangeName,
		Bucket:        "hour",
		Buckets:       starts,
		Accounts:      []Account{},
		Loading:       s.loading.Load(),
		DroppedEvents: s.dropped.Load(),
	}
	if spec.daily {
		out.Bucket = "day"
	}

	seen := make(map[string]bool, len(auths))
	for _, a := range auths {
		if a == nil || a.ID == "" {
			continue
		}
		seen[a.ID] = true
		provider := strings.ToLower(strings.TrimSpace(a.Provider))
		quota := normalizeQuota(provider, a.Quota)
		account := Account{ID: a.ID, Provider: provider, Label: accountLabel(a), Quota: quota}
		account.Status, account.StatusDetail, account.StatusUntil, account.ModelBlocks = accountStatus(a, quota, now)
		out.Accounts = append(out.Accounts, account)
	}
	for id, agg := range aggs {
		if !seen[id] && agg.total.Requests > 0 {
			out.Accounts = append(out.Accounts, Account{
				ID: id, Provider: providers[id], Label: id, Status: "removed",
				Quota: Quota{Windows: []QuotaWindow{}},
			})
		}
	}

	for i := range out.Accounts {
		account := &out.Accounts[i]
		if t, ok := lastUsed[account.ID]; ok {
			account.LastUsedAt = &t
		}
		agg := aggs[account.ID]
		if agg == nil {
			account.Series = make([]int64, len(starts))
			account.TopModels = []ModelUsage{}
			continue
		}
		account.Requests = agg.total.Requests
		account.Failures = agg.total.Failures
		account.Tokens = tokensOf(&agg.total)
		if agg.total.Requests > 0 {
			account.AvgLatencyMs = agg.total.LatencyMs / agg.total.Requests
		}
		account.Series = agg.series
		account.TopModels = topModels(agg.models)

		out.Totals.Requests += agg.total.Requests
		out.Totals.Failures += agg.total.Failures
		addTokens(&out.Totals.Tokens, account.Tokens)
		if agg.total.Requests > 0 {
			out.Totals.ActiveAccounts++
		}
	}
	out.Totals.Accounts = len(out.Accounts)

	sort.SliceStable(out.Accounts, func(i, j int) bool {
		a, b := out.Accounts[i], out.Accounts[j]
		if a.Tokens.Total != b.Tokens.Total {
			return a.Tokens.Total > b.Tokens.Total
		}
		if a.Requests != b.Requests {
			return a.Requests > b.Requests
		}
		return a.Label < b.Label
	})
	return out
}

func (s *Store) snapshot(starts []time.Time) (map[string]*accountAgg, map[string]time.Time, map[string]string) {
	aggs := make(map[string]*accountAgg)
	first := starts[0].Unix()
	s.mu.RLock()
	defer s.mu.RUnlock()
	for key, c := range s.buckets {
		if key.Hour < first {
			continue
		}
		idx := sort.Search(len(starts), func(i int) bool { return starts[i].Unix() > key.Hour }) - 1
		if idx < 0 {
			continue
		}
		agg := aggs[key.AuthID]
		if agg == nil {
			agg = &accountAgg{series: make([]int64, len(starts)), models: make(map[string]*counters)}
			aggs[key.AuthID] = agg
		}
		agg.total.merge(c)
		agg.series[idx] += c.tokens()
		m := agg.models[key.Model]
		if m == nil {
			m = &counters{}
			agg.models[key.Model] = m
		}
		m.merge(c)
	}
	lastUsed := make(map[string]time.Time, len(s.lastUsed))
	for id, t := range s.lastUsed {
		lastUsed[id] = t
	}
	providers := make(map[string]string, len(s.providers))
	for id, p := range s.providers {
		providers[id] = p
	}
	return aggs, lastUsed, providers
}

// bucketStarts returns ascending bucket start times; the last bucket contains now.
func bucketStarts(spec rangeSpec, now time.Time) []time.Time {
	starts := make([]time.Time, spec.n)
	if spec.daily {
		local := now.In(time.Local)
		y, m, d := local.Date()
		for i := range spec.n {
			starts[i] = time.Date(y, m, d-(spec.n-1-i), 0, 0, 0, 0, time.Local).UTC()
		}
		return starts
	}
	last := now.UTC().Truncate(time.Hour)
	for i := range spec.n {
		starts[i] = last.Add(-time.Duration(spec.n-1-i) * time.Hour)
	}
	return starts
}

func topModels(models map[string]*counters) []ModelUsage {
	out := make([]ModelUsage, 0, len(models))
	for name, c := range models {
		out = append(out, ModelUsage{Model: name, Requests: c.Requests, Tokens: c.tokens()})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Tokens != out[j].Tokens {
			return out[i].Tokens > out[j].Tokens
		}
		return out[i].Model < out[j].Model
	})
	if len(out) > topModelsPerAccount {
		out = out[:topModelsPerAccount]
	}
	return out
}

func tokensOf(c *counters) Tokens {
	return Tokens{
		Input: c.Input, Output: c.Output, Reasoning: c.Reasoning,
		CacheRead: c.CacheRead, CacheWrite: c.CacheWrite, Total: c.tokens(),
	}
}

func addTokens(dst *Tokens, src Tokens) {
	dst.Input += src.Input
	dst.Output += src.Output
	dst.Reasoning += src.Reasoning
	dst.CacheRead += src.CacheRead
	dst.CacheWrite += src.CacheWrite
	dst.Total += src.Total
}

// accountLabel prefers the OAuth email. API-key auths never expose the key.
func accountLabel(a *coreauth.Auth) string {
	if kind, email := a.AccountInfo(); kind == "oauth" && email != "" {
		return email
	}
	if label := strings.TrimSpace(a.Label); label != "" {
		return label
	}
	return a.ID
}

// displayLabel is the name the quota table shows: a label the operator set,
// else the OAuth email, else the auth ID. The file watcher fills Auth.Label
// with the email or provider name and drops the auth file's "label" field, so
// that field is read from metadata first. Labels that only repeat the email,
// file name, or provider are not the operator's own.
func displayLabel(a *coreauth.Auth) string {
	metaLabel, _ := a.Metadata["label"].(string)
	for _, label := range []string{metaLabel, a.Label} {
		label = strings.TrimSpace(label)
		if label == "" || strings.Contains(label, "@") || strings.HasSuffix(strings.ToLower(label), ".json") ||
			label == a.ID || label == a.FileName || strings.EqualFold(label, a.Provider) {
			continue
		}
		return label
	}
	if kind, email := a.AccountInfo(); kind == "oauth" && email != "" {
		return email
	}
	return a.ID
}

const maxStatusDetail = 160

// accountStatus describes the account as a whole, plus any single models it
// cannot serve. The engine copies a model's failure onto the account's own
// fields and leaves it there after the wait is over, so once models have records
// those fields alone cannot say whether the account itself is stopped.
func accountStatus(a *coreauth.Auth, quota Quota, now time.Time) (status, detail string, until *time.Time, blocks []ModelBlock) {
	if a.Disabled || a.Status == coreauth.StatusDisabled {
		return "disabled", "", nil, nil
	}
	// Asking the picker about a model with no record of its own leaves only what
	// blocks the whole account.
	blocked, reason, next := coreauth.ModelAvailability(a, "insights-unrecorded-model", now)
	markedFailing := a.Status == coreauth.StatusError || a.Unavailable
	failing := a.RequiresSignIn || (blocked && reason != "cooldown" && markedFailing) || (len(a.ModelStates) == 0 && !blocked && markedFailing)
	for _, c := range coreauth.CooldownSnapshotForAuth(a, now) {
		switch {
		case c.Scope != "model" || c.Reason == "credential_quota":
			// The account's own limit, or the copy of it kept on each model.
		case c.Reason == "quota":
			why := "limit"
			if needsCredits(a, c.ModelKey) {
				why = "credits"
			}
			blocks = append(blocks, ModelBlock{Model: c.ModelKey, Until: c.RetryAt, Reason: why})
		case c.Reason == "model_not_supported" || c.Reason == "not_found":
			blocks = append(blocks, ModelBlock{Model: c.ModelKey, Until: c.RetryAt, Reason: "unavailable"})
		case strings.HasPrefix(c.Reason, "transient_"):
			blocks = append(blocks, ModelBlock{Model: c.ModelKey, Until: c.RetryAt, Reason: "paused"})
		default:
			failing = failing || markedFailing
		}
	}
	switch {
	case failing:
		if a.NextRetryAfter.After(now) {
			t := a.NextRetryAfter
			until = &t
		}
		return "error", truncate(a.StatusMessage), until, nil
	case blocked && reason == "cooldown":
		return "cooldown", truncate(a.Quota.Reason), &next, nil
	case quota.Status == QuotaLimited:
		return "limited", "", nil, blocks
	default:
		return "active", "", nil, blocks
	}
}

// needsCredits reports whether the model was refused because the plan does not
// include it, rather than because a limit was used up. Records may be keyed
// with a thinking suffix, as in "model(high)".
func needsCredits(a *coreauth.Auth, model string) bool {
	for key, state := range a.ModelStates {
		if name, _, _ := strings.Cut(key, "("); name != model || state == nil || state.LastError == nil {
			continue
		}
		if strings.Contains(strings.ToLower(state.LastError.Message), "credits are required") {
			return true
		}
	}
	return false
}

func truncate(s string) string {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) > maxStatusDetail {
		return string(runes[:maxStatusDetail]) + "…"
	}
	return string(runes)
}
