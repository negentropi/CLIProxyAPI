package insights

import (
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

const (
	forecastHorizon = 14 * 24 * time.Hour
	maxViewSpan     = 31 * 24 * time.Hour
)

var burnWindows = map[string]time.Duration{"1h": time.Hour, "3h": 3 * time.Hour, "6h": 6 * time.Hour}

var usageMultipliers = map[string]float64{"0.5": 0.5, "1": 1, "2": 2}

// QuotaQuery is the parsed query of GET /insights/api/quota.
type QuotaQuery struct {
	Provider string
	Window   string
	Burn     string
	Usage    string
	From, To time.Time
	Exclude  map[string]bool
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
	if from, errFrom := strconv.ParseInt(get("from"), 10, 64); errFrom == nil {
		if to, errTo := strconv.ParseInt(get("to"), 10, 64); errTo == nil && to > from {
			q.From, q.To = time.Unix(from, 0).UTC(), time.Unix(to, 0).UTC()
		}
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

// QuotaAccount is one row of the accounts table.
type QuotaAccount struct {
	ID         string          `json:"id"`
	Label      string          `json:"label"`
	Status     string          `json:"status"`
	Plan       string          `json:"plan,omitempty"`
	InPool     bool            `json:"inPool"`
	Excluded   bool            `json:"excluded"`
	ObservedAt *time.Time      `json:"observedAt,omitempty"`
	Windows    []AccountWindow `json:"windows"`
	Refreshing bool            `json:"refreshing"`
	RefreshErr string          `json:"refreshError,omitempty"`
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

// quotaProviders are the providers whose headers carry plan quota.
var quotaProviders = []string{"claude", "codex"}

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
	sort.Slice(members, func(i, j int) bool { return accountLabel(members[i]) < accountLabel(members[j]) })

	series := s.quotaSeries(view.Provider)
	view.Windows = windowKinds(series)
	view.Window, view.WindowMinutes = pickWindow(view.Windows, q.Window)

	view.From, view.To = q.From, q.To
	if view.From.IsZero() || view.To.Sub(view.From) > maxViewSpan {
		span := viewSpan(view.WindowMinutes)
		view.From, view.To = now.Add(-span*4/7).UTC(), now.Add(span*3/7).UTC()
	}

	in := ForecastInput{
		Now: now, From: view.From, To: view.To, Burn: burnWindows[q.Burn],
		Horizon: forecastHorizon, Multiplier: usageMultipliers[q.Usage],
	}
	for _, a := range members {
		quota := normalizeQuota(view.Provider, a.Quota)
		row := QuotaAccount{
			ID: a.ID, Label: accountLabel(a), Plan: quota.Plan, Windows: []AccountWindow{},
			Excluded: q.Exclude[a.ID], Refreshing: refresh.inflight[a.ID], RefreshErr: refresh.errors[a.ID],
		}
		row.Status, _, _ = accountStatus(a, quota, now)
		for _, w := range sortedWindowNames(series[a.ID]) {
			obs := series[a.ID][w]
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
			in.Accounts = append(in.Accounts, AccountSeries{ID: a.ID, Observations: series[a.ID][view.Window]})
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

// viewSpan is the default chart width: one window period, between one and seven days.
func viewSpan(windowMinutes int) time.Duration {
	span := time.Duration(windowMinutes) * time.Minute
	return min(max(span, 24*time.Hour), 7*24*time.Hour)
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
