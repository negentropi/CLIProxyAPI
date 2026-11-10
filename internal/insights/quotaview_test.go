package insights

import (
	"strconv"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The default chart is mostly forecast: a weekly pool shows 14 days with now
// 3 days in, a 5h pool 2 days with now at 25%. Offset pages by whole spans.
// A 5h pool laid out with a weekly viewWindow shares the weekly pool's range.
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
		window     string
		offset     string
		from, to   time.Duration
		viewWindow int
	}{
		{"weekly", "", -3 * day, 11 * day, 0},
		{"weekly", "-1", -17 * day, -3 * day, 0},
		{"5h", "", -12 * time.Hour, 36 * time.Hour, 0},
		{"5h", "1", 36 * time.Hour, 84 * time.Hour, 0},
		{"5h", "", -3 * day, 11 * day, week},
		{"weekly", "", -3 * day, 11 * day, 300},
		{"weekly", "9999", -3*day + maxViewOffset*14*day, 11*day + maxViewOffset*14*day, 0},
	} {
		q := parseQuotaQuery(func(k string) string {
			return map[string]string{"provider": "claude", "window": tc.window, "offset": tc.offset, "viewWindow": strconv.Itoa(tc.viewWindow)}[k]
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
