package insights

import (
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The default chart is mostly forecast: a weekly pool shows 14 days with now
// 3 days in, a 5h pool 2 days with now at 25%. Offset pages by whole spans of
// the pool's own window; a stray viewWindow parameter no longer widens a 5h pool.
func TestQuotaViewSpanAndOffset(t *testing.T) {
	store := newStore("", fixedClock)
	defer store.Close()
	reset := testNow.Add(48 * time.Hour)
	store.record([]QuotaObservation{
		{T: testNow.Add(-time.Hour), AuthID: "a.json", Provider: "claude", Window: "weekly", WindowMinutes: week, UsedPercent: 10, ResetsAt: &reset},
		{T: testNow.Add(-time.Hour), AuthID: "a.json", Provider: "claude", Window: "5h", WindowMinutes: 300, UsedPercent: 10, ResetsAt: &reset},
	})
	auths := []*coreauth.Auth{{ID: "a.json", Provider: "claude"}}
	day := 24 * time.Hour
	for _, tc := range []struct {
		window   string
		offset   string
		from, to time.Duration
	}{
		{"weekly", "", -3 * day, 11 * day},
		{"weekly", "-1", -17 * day, -3 * day},
		{"5h", "", -12 * time.Hour, 36 * time.Hour},
		{"5h", "1", 36 * time.Hour, 84 * time.Hour},
		{"weekly", "9999", -3*day + maxViewOffset*14*day, 11*day + maxViewOffset*14*day},
	} {
		q := parseQuotaQuery(func(k string) string {
			return map[string]string{"provider": "claude", "window": tc.window, "offset": tc.offset, "viewWindow": "10080"}[k]
		})
		v := store.QuotaView(q, auths, refreshState{}, testNow)
		if !v.From.Equal(testNow.Add(tc.from)) || !v.To.Equal(testNow.Add(tc.to)) {
			t.Errorf("%s offset %q: view %v..%v, want now%+v..now%+v", tc.window, tc.offset, v.From, v.To, tc.from, tc.to)
		}
	}
}

func TestQuotaAccountLabelsAndErrors(t *testing.T) {
	store := newStore("", fixedClock)
	defer store.Close()
	auths := []*coreauth.Auth{
		{ID: "claude-felix1@example.com.json", Provider: "claude", Label: "felix1@example.com", Metadata: map[string]any{"email": "felix1@example.com", "label": "work"}},
		{ID: "claude-b@example.com.json", Provider: "claude", Label: "b@example.com", Metadata: map[string]any{"email": "b@example.com"}},
		{ID: "claude-c.json", Provider: "claude", Label: "claude", Status: coreauth.StatusError,
			StatusMessage: `token refresh failed with status 400: {"error": "invalid_grant", "error_description": "Refresh token not found or invalid"}`},
	}
	refresh := refreshState{errors: map[string]string{
		"claude-b@example.com.json": `upstream 401: {"type":"error","error":{"type":"authentication_error","message":"OAuth token has expired."}}`,
	}}
	v := store.QuotaView(QuotaQuery{Provider: "claude"}, auths, refresh, testNow)
	got := map[string]QuotaAccount{}
	for _, a := range v.Accounts {
		got[a.ID] = a
	}
	if a := got["claude-felix1@example.com.json"]; a.DisplayLabel != "work" || a.Email != "felix1@example.com" {
		t.Errorf("custom label row = %q / %q, want the operator's label plus the email", a.DisplayLabel, a.Email)
	}
	if a := got["claude-b@example.com.json"]; a.DisplayLabel != "b@example.com" {
		t.Errorf("email label row = %q, want the email", a.DisplayLabel)
	}
	if a := got["claude-b@example.com.json"]; a.RefreshError != "Login expired — re-login" || a.RefreshErrorDetail == "" {
		t.Errorf("refresh error = %q (raw %q)", a.RefreshError, a.RefreshErrorDetail)
	}
	if a := got["claude-c.json"]; a.DisplayLabel != "claude-c.json" || a.Status != "error" || a.StatusDetail != "Login expired — re-login" {
		t.Errorf("file-named error row = %+v", a)
	}
}

func TestReadableError(t *testing.T) {
	for raw, want := range map[string]string{
		`{"type":"error","error":{"type":"permission_error","message":"nope"}}`:       "No access — check the account's plan",
		`{"error":{"message":"You exceeded your quota","code":"insufficient_quota"}}`: "You exceeded your quota",
		`status 401: unauthorized`:      "Login expired — re-login",
		`invalid grant (retrying)`:      "Login expired — re-login",
		`refresh failed: token expired`: "Login expired — re-login",
		`upstream: expired token`:       "Login expired — re-login",
		`{"error":{"code":"token_expired","message":"Provided authentication token is expired."}}`: "Login expired — re-login",
		`dial tcp: connection refused`: "dial tcp: connection refused",
		``:                             "",
	} {
		if got := readableError(raw); got != want {
			t.Errorf("readableError(%q) = %q, want %q", raw, got, want)
		}
	}
}

// In a 5h view the weekly limit can still run out first: runway is the
// earliest empty time across every window, not just the pool's.
func TestQuotaAccountRunwayUsesEveryWindow(t *testing.T) {
	store := newStore("", fixedClock)
	defer store.Close()
	fiveReset, weekReset := testNow.Add(2*time.Hour), testNow.Add(5*24*time.Hour)
	store.record([]QuotaObservation{
		// 5h: idle at 10% used, so it never empties.
		{T: testNow.Add(-4 * time.Hour), AuthID: "a.json", Provider: "claude", Window: "5h", WindowMinutes: 300, UsedPercent: 10, ResetsAt: &fiveReset},
		// weekly: 40% -> 46% used over 3h is 2%/h, so 54% left lasts 27h.
		{T: testNow.Add(-4 * time.Hour), AuthID: "a.json", Provider: "claude", Window: "weekly", WindowMinutes: week, UsedPercent: 40, ResetsAt: &weekReset},
		{T: testNow.Add(-time.Minute), AuthID: "a.json", Provider: "claude", Window: "weekly", WindowMinutes: week, UsedPercent: 46, ResetsAt: &weekReset},
	})
	auths := []*coreauth.Auth{{ID: "a.json", Provider: "claude"}}
	v := store.QuotaView(QuotaQuery{Provider: "claude", Window: "5h", Burn: "3h", Usage: "1"}, auths, refreshState{}, testNow)
	if len(v.Forecast.Accounts) != 1 || v.Forecast.Accounts[0].EmptyAt != nil {
		t.Fatalf("5h pool forecast = %+v, want the account never empty on its 5h window", v.Forecast.Accounts)
	}
	rw := v.Accounts[0].Runway
	if rw == nil || rw.Window != "weekly" || !sameTime(rw.EmptyAt, testNow.Add(27*time.Hour)) || !rw.Measured {
		t.Errorf("runway = %+v, want the weekly limit empty at now+27h", rw)
	}
}

// Each provider's plan names the row and weights the pool by its size.
func TestQuotaViewWeightsCodexPlans(t *testing.T) {
	store := newStore("", fixedClock)
	defer store.Close()
	reset := testNow.Add(48 * time.Hour)
	var obs []QuotaObservation
	for _, id := range []string{"plus.json", "lite.json", "pro.json"} {
		obs = append(obs, QuotaObservation{T: testNow.Add(-time.Hour), AuthID: id, Provider: "codex", Window: "weekly", WindowMinutes: week, UsedPercent: 50, ResetsAt: &reset})
	}
	store.record(obs)
	auths := []*coreauth.Auth{
		{ID: "plus.json", Provider: "codex", Attributes: map[string]string{"plan_type": "plus"}},
		{ID: "lite.json", Provider: "codex", Attributes: map[string]string{"plan_type": "prolite"}},
		{ID: "pro.json", Provider: "codex", Attributes: map[string]string{"plan_type": "pro"}},
	}
	v := store.QuotaView(parseQuotaQuery(func(k string) string { return map[string]string{"provider": "codex"}[k] }), auths, refreshState{}, testNow)

	if v.Forecast.Capacity != 2600 || v.Forecast.Remaining != 1300 {
		t.Errorf("pool %v of %v, want 1300 of 2600", v.Forecast.Remaining, v.Forecast.Capacity)
	}
	for _, a := range v.Accounts {
		if want := map[string]string{"plus.json": "Plus", "lite.json": "Pro 5x", "pro.json": "Pro 20x"}[a.ID]; a.Plan != want {
			t.Errorf("%s plan = %q, want %q", a.ID, a.Plan, want)
		}
	}
}

// The Claude plan tier from the OAuth profile names the row and weights the pool.
func TestQuotaViewWeightsClaudePlans(t *testing.T) {
	store := newStore("", fixedClock)
	defer store.Close()
	reset := testNow.Add(48 * time.Hour)
	store.record([]QuotaObservation{
		{T: testNow.Add(-time.Hour), AuthID: "pro.json", Provider: "claude", Window: "weekly", WindowMinutes: week, UsedPercent: 50, ResetsAt: &reset},
		{T: testNow.Add(-time.Hour), AuthID: "max.json", Provider: "claude", Window: "weekly", WindowMinutes: week, UsedPercent: 20, ResetsAt: &reset},
		{T: testNow.Add(-time.Hour), AuthID: "team.json", Provider: "claude", Window: "weekly", WindowMinutes: week, UsedPercent: 0, ResetsAt: &reset},
	})
	auths := []*coreauth.Auth{
		{ID: "pro.json", Provider: "claude", Metadata: map[string]any{"rate_limit_tier": "default_claude_ai"}},
		{ID: "max.json", Provider: "claude", Metadata: map[string]any{"rate_limit_tier": "default_claude_max_5x"}},
		{ID: "team.json", Provider: "claude"},
	}
	v := store.QuotaView(parseQuotaQuery(func(k string) string { return map[string]string{"provider": "claude"}[k] }), auths, refreshState{}, testNow)

	if v.Forecast.Capacity != 700 || v.Forecast.Remaining != 50+400+100 {
		t.Errorf("pool %v of %v, want 550 of 700", v.Forecast.Remaining, v.Forecast.Capacity)
	}
	plans := map[string]string{}
	for _, a := range v.Accounts {
		plans[a.ID] = a.Plan
	}
	if plans["max.json"] != "Max 5x" || plans["pro.json"] != "Pro" || plans["team.json"] != "" {
		t.Errorf("plans = %v, want Max 5x, Pro, and none for an unknown tier", plans)
	}
}
