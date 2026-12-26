package insights

import (
	"cmp"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	forecastHorizon = 14 * 24 * time.Hour
	// maxViewOffset bounds how many chart spans the page can page back or ahead.
	maxViewOffset = 104
)

var burnWindows = map[string]time.Duration{"1h": time.Hour, "3h": 3 * time.Hour, "6h": 6 * time.Hour}

var usageMultipliers = map[string]float64{"0.5": 0.5, "1": 1, "2": 2}

// QuotaQuery is the parsed query of GET /insights/api/quota.
type QuotaQuery struct {
	Provider string
	Window   string
	Burn     string
	Usage    string
	// Offset pages the chart by whole spans of this pool's window: -1 is the
	// span before the default view. Pools on the same window share a range.
	Offset  int
	Exclude map[string]bool
}

// parseQuotaQuery falls back to defaults for anything missing or unknown.
func parseQuotaQuery(get func(string) string) QuotaQuery {
	q := QuotaQuery{
		Provider: strings.ToLower(strings.TrimSpace(get("provider"))),
		Window:   strings.TrimSpace(get("window")),
		Burn:     get("burn"),
		Usage:    get("usage"),
		Exclude:  map[string]bool{},
	}
	if _, ok := burnWindows[q.Burn]; !ok {
		q.Burn = "3h"
	}
	if _, ok := usageMultipliers[q.Usage]; !ok {
		q.Usage = "1"
	}
	if offset, err := strconv.Atoi(get("offset")); err == nil {
		q.Offset = min(max(offset, -maxViewOffset), maxViewOffset)
	}
	for _, id := range strings.Split(get("exclude"), ",") {
		if id = strings.TrimSpace(id); id != "" {
			q.Exclude[id] = true
		}
	}
	return q
}

// QuotaView is the payload of GET /insights/api/quota: one provider's pool for
// one window kind, plus every account of that provider.
type QuotaView struct {
	GeneratedAt   time.Time       `json:"generatedAt"`
	Provider      string          `json:"provider"`
	Providers     []ProviderCount `json:"providers"`
	Window        string          `json:"window"`
	WindowMinutes int             `json:"windowMinutes"`
	Windows       []WindowKind    `json:"windows"`
	Burn          string          `json:"burn"`
	Usage         string          `json:"usage"`
	Offset        int             `json:"offset"`
	From          time.Time       `json:"from"`
	To            time.Time       `json:"to"`
	Forecast      PoolForecast    `json:"forecast"`
	Accounts      []QuotaAccount  `json:"accounts"`
	RefreshingAll bool            `json:"refreshingAll"`
}

type ProviderCount struct {
	Name     string `json:"name"`
	Accounts int    `json:"accounts"`
}

type WindowKind struct {
	Name          string `json:"name"`
	WindowMinutes int    `json:"windowMinutes"`
	Accounts      int    `json:"accounts"`
}

// QuotaAccount is one row of the accounts table. DisplayLabel is the label the
// operator gave the account, else its email (the page masks emails), else its ID.
// Errors carry a short readable message plus the raw text as detail.
type QuotaAccount struct {
	ID                 string          `json:"id"`
	DisplayLabel       string          `json:"displayLabel"`
	Email              string          `json:"email,omitempty"`
	Status             string          `json:"status"`
	StatusDetail       string          `json:"statusDetail,omitempty"`
	StatusDetailRaw    string          `json:"statusDetailRaw,omitempty"`
	ModelBlocks        []ModelBlock    `json:"modelBlocks,omitempty"`
	Plan               string          `json:"plan,omitempty"`
	InPool             bool            `json:"inPool"`
	Excluded           bool            `json:"excluded"`
	ObservedAt         *time.Time      `json:"observedAt,omitempty"`
	Windows            []AccountWindow `json:"windows"`
	Runway             *Runway         `json:"runway,omitempty"`
	Refreshing         bool            `json:"refreshing"`
	RefreshError       string          `json:"refreshError,omitempty"`
	RefreshErrorDetail string          `json:"refreshErrorDetail,omitempty"`
	// Extras is the account's credit balance and banked resets, when the
	// provider has them (Codex) and they have been fetched.
	Extras *AccountExtras `json:"extras,omitempty"`
}

// Runway is when an account first runs out in any of its windows, so a 5h
// view still warns when the weekly limit binds first. Measured is false when
// any window's readings do not cover the burn window yet.
type Runway struct {
	EmptyAt  *time.Time `json:"emptyAt,omitempty"`
	Window   string     `json:"window,omitempty"`
	Measured bool       `json:"measured"`
}

// AccountWindow is the latest reading of one window. ResetPassed means the
// reading predates its reset, so the account is full again until the next reading.
type AccountWindow struct {
	Name          string     `json:"name"`
	WindowMinutes int        `json:"windowMinutes"`
	UsedPercent   float64    `json:"usedPercent"`
	ResetsAt      *time.Time `json:"resetsAt,omitempty"`
	ObservedAt    time.Time  `json:"observedAt"`
	ResetPassed   bool       `json:"resetPassed"`
}

// quotaProviders are the providers with plan quota: read off response
// headers, polled from a read-only endpoint, or both.
var quotaProviders = []string{"claude", "codex", "antigravity"}

// QuotaView assembles the pool forecast and account rows for one provider.
func (s *Store) QuotaView(q QuotaQuery, auths []*coreauth.Auth, refresh refreshState, now time.Time) QuotaView {
	byProvider := map[string][]*coreauth.Auth{}
	for _, a := range auths {
		if a == nil || a.ID == "" {
			continue
		}
		p := strings.ToLower(strings.TrimSpace(a.Provider))
		byProvider[p] = append(byProvider[p], a)
	}
	view := QuotaView{GeneratedAt: now.UTC(), Burn: q.Burn, Usage: q.Usage, Accounts: []QuotaAccount{}}
	for _, p := range quotaProviders {
		view.Providers = append(view.Providers, ProviderCount{Name: p, Accounts: len(byProvider[p])})
	}
	// An unknown provider falls back to Claude; a known one with no accounts
	// stays itself, so the page never files Claude's pool under Codex.
	view.Provider = q.Provider
	if !slices.Contains(quotaProviders, view.Provider) {
		view.Provider = "claude"
	}
	view.RefreshingAll = refresh.sweeping[view.Provider]
	members := byProvider[view.Provider]
	sort.Slice(members, func(i, j int) bool { return displayLabel(members[i]) < displayLabel(members[j]) })

	series := s.quotaSeries(view.Provider)
	view.Windows = windowKinds(series)
	view.Window, view.WindowMinutes = pickWindow(view.Windows, q.Window)

	span, past := viewSpan(view.WindowMinutes)
	view.Offset = q.Offset
	view.From = now.Add(-past + time.Duration(q.Offset)*span).UTC()
	view.To = view.From.Add(span)

	in := ForecastInput{
		Now: now, From: view.From, To: view.To, Burn: burnWindows[q.Burn],
		Horizon: forecastHorizon, Multiplier: usageMultipliers[q.Usage],
	}
	for _, a := range members {
		quota := normalizeQuota(view.Provider, a.Quota)
		plan := accountPlan(view.Provider, a, quota)
		row := QuotaAccount{
			ID: a.ID, DisplayLabel: displayLabel(a), Plan: plan.Name, Windows: []AccountWindow{},
			Excluded: q.Exclude[a.ID], Refreshing: refresh.inflight[a.ID],
		}
		if kind, email := a.AccountInfo(); kind == "oauth" {
			row.Email = email
		}
		var detail string
		row.Status, detail, _, row.ModelBlocks = accountStatus(a, quota, now)
		if row.Status == "error" {
			row.StatusDetail, row.StatusDetailRaw = readableError(detail), detail
		}
		if raw := refresh.errors[a.ID]; raw != "" {
			row.RefreshError, row.RefreshErrorDetail = readableError(raw), raw
		}
		for _, w := range sortedWindowNames(series[a.ID]) {
			obs := series[a.ID][w]
			emptyAt, measured := accountRunway(AccountSeries{ID: a.ID, Observations: obs}, in)
			if row.Runway == nil {
				row.Runway = &Runway{Measured: true}
			}
			row.Runway.Measured = row.Runway.Measured && measured
			if emptyAt != nil && (row.Runway.EmptyAt == nil || emptyAt.Before(*row.Runway.EmptyAt)) {
				row.Runway.EmptyAt, row.Runway.Window = emptyAt, w
			}
			last := obs[len(obs)-1]
			row.Windows = append(row.Windows, AccountWindow{
				Name: last.Window, WindowMinutes: last.WindowMinutes, UsedPercent: last.UsedPercent,
				ResetsAt: last.ResetsAt, ObservedAt: last.T,
				ResetPassed: last.ResetsAt != nil && !now.Before(*last.ResetsAt),
			})
			if row.ObservedAt == nil || last.T.After(*row.ObservedAt) {
				t := last.T
				row.ObservedAt = &t
			}
		}
		if row.Status != "disabled" && !row.Excluded {
			row.InPool = len(series[a.ID][view.Window]) > 0
			in.Accounts = append(in.Accounts, AccountSeries{ID: a.ID, Weight: plan.Weight, Observations: series[a.ID][view.Window]})
		}
		view.Accounts = append(view.Accounts, row)
	}
	view.Forecast = Forecast(in)
	return view
}

// windowKinds lists the windows seen for a provider, shortest first.
func windowKinds(series map[string]map[string][]QuotaObservation) []WindowKind {
	byName := map[string]*WindowKind{}
	for _, windows := range series {
		for name, obs := range windows {
			k := byName[name]
			if k == nil {
				k = &WindowKind{Name: name}
				byName[name] = k
			}
			k.WindowMinutes = max(k.WindowMinutes, obs[len(obs)-1].WindowMinutes)
			k.Accounts++
		}
	}
	out := make([]WindowKind, 0, len(byName))
	for _, k := range byName {
		out = append(out, *k)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].WindowMinutes != out[j].WindowMinutes {
			return out[i].WindowMinutes < out[j].WindowMinutes
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// pickWindow honours the requested window, else defaults to "weekly", else the longest.
func pickWindow(kinds []WindowKind, requested string) (string, int) {
	if len(kinds) == 0 {
		return "weekly", 7 * 24 * 60
	}
	for _, want := range []string{requested, "weekly"} {
		for _, k := range kinds {
			if k.Name == want {
				return k.Name, k.WindowMinutes
			}
		}
	}
	last := kinds[len(kinds)-1]
	return last.Name, last.WindowMinutes
}

func sortedWindowNames(windows map[string][]QuotaObservation) []string {
	ws := make([]QuotaWindow, 0, len(windows))
	for name, obs := range windows {
		ws = append(ws, QuotaWindow{Name: name, WindowMinutes: obs[len(obs)-1].WindowMinutes})
	}
	sortWindows(ws)
	names := make([]string, len(ws))
	for i, w := range ws {
		names[i] = w.Name
	}
	return names
}

// viewSpan is the default chart: its width and how much of it lies before now.
// A day-scale window shows 14 days with now 3 days in, so the chart is mostly
// forecast and several resets fit; a shorter window shows 2 days, now at 25%.
func viewSpan(windowMinutes int) (span, past time.Duration) {
	if time.Duration(windowMinutes)*time.Minute >= 24*time.Hour {
		return 14 * 24 * time.Hour, 3 * 24 * time.Hour
	}
	return 48 * time.Hour, 12 * time.Hour
}

// seedFromAuth records the quota snapshot an auth already holds, so accounts
// observed before the history existed, or just refreshed, appear at once.
func (s *Store) seedFromAuth(auths []*coreauth.Auth) {
	for _, a := range auths {
		if a == nil || a.Quota.ObservedAt.IsZero() {
			continue
		}
		provider := strings.ToLower(strings.TrimSpace(a.Provider))
		readings := readingsOf(a.ID, provider, normalizeQuota(provider, a.Quota), a.Quota.ObservedAt)
		s.record(readings)
	}
}

// errorKinds maps an upstream error type or code to what the operator should do.
var errorKinds = map[string]string{
	"authentication_error": "Login expired — re-login",
	"invalid_grant":        "Login expired — re-login",
	"invalid_token":        "Login expired — re-login",
	"token_expired":        "Login expired — re-login",
	"expired_token":        "Login expired — re-login",
	"unauthorized":         "Login expired — re-login",
	"permission_error":     "No access — check the account's plan",
	"rate_limit_error":     "Rate limited — try again later",
	"overloaded_error":     "Upstream overloaded — try again later",
}

// readableError turns a raw upstream error, often "...: {json envelope}", into a
// short message. Anthropic ({"error":{"type","message"}}), OAuth
// ({"error":"invalid_grant","error_description"}) and OpenAI-style envelopes
// are understood; anything else comes back trimmed as is.
func readableError(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var kind, message string
	if i := strings.IndexByte(raw, '{'); i >= 0 {
		var env struct {
			Error       json.RawMessage `json:"error"`
			Description string          `json:"error_description"`
			Message     string          `json:"message"`
			Detail      string          `json:"detail"`
		}
		if json.NewDecoder(strings.NewReader(raw[i:])).Decode(&env) == nil {
			var inner struct {
				Type    string `json:"type"`
				Code    string `json:"code"`
				Message string `json:"message"`
			}
			if json.Unmarshal(env.Error, &kind) != nil && json.Unmarshal(env.Error, &inner) == nil {
				kind, message = inner.Type, inner.Message
				if kind == "" {
					kind = inner.Code
				}
			}
			message = cmp.Or(message, env.Description, env.Message, env.Detail)
		}
	}
	if friendly, ok := errorKinds[strings.ToLower(kind)]; ok {
		return friendly
	}
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "status 401") || containsAny(lower, "invalid_grant", "invalid grant", "token expired", "expired token", "token_expired", "token has expired") {
		return errorKinds["authentication_error"]
	}
	if message != "" {
		return truncate(message)
	}
	return truncate(raw)
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
