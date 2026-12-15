package insights

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestLocalOnlyGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newStore("", fixedClock)
	defer store.Close()
	engine := gin.New()
	auths := []*coreauth.Auth{{
		ID: "claude-a.json", Provider: "claude",
		Metadata: map[string]any{"email": "a@example.com", "access_token": "sk-ant-oat-secret", "refresh_token": "rt-secret"},
	}}
	mount(engine, store, func() []*coreauth.Auth { return auths }, newRefresher(nil), nil, fixedClock)

	cases := []struct {
		name    string
		path    string
		remote  string
		host    string
		headers map[string]string
		want    int
	}{
		{name: "loopback page", path: "/insights", remote: "127.0.0.1:5000", host: "127.0.0.1:8317", want: http.StatusOK},
		{name: "loopback api", path: "/insights/api/summary?range=7d", remote: "127.0.0.1:5000", host: "localhost:8317", want: http.StatusOK},
		{name: "ipv6 loopback", path: "/insights/api/summary", remote: "[::1]:5000", host: "[::1]:8317", want: http.StatusOK},
		{name: "same origin fetch", path: "/insights/api/summary", remote: "127.0.0.1:5000", host: "127.0.0.1:8317",
			headers: map[string]string{"Origin": "http://127.0.0.1:8317", "Sec-Fetch-Site": "same-origin"}, want: http.StatusOK},
		{name: "lan client", path: "/insights/api/summary", remote: "192.168.1.20:5000", host: "192.168.1.5:8317", want: http.StatusForbidden},
		{name: "lan client page", path: "/insights", remote: "10.0.0.2:5000", host: "127.0.0.1:8317", want: http.StatusForbidden},
		{name: "forwarded header ignored", path: "/insights/api/summary", remote: "203.0.113.9:5000", host: "127.0.0.1:8317",
			headers: map[string]string{"X-Forwarded-For": "127.0.0.1"}, want: http.StatusForbidden},
		{name: "cross-site website", path: "/insights/api/summary", remote: "127.0.0.1:5000", host: "127.0.0.1:8317",
			headers: map[string]string{"Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}, want: http.StatusForbidden},
		{name: "cross origin without fetch metadata", path: "/insights/api/summary", remote: "127.0.0.1:5000", host: "127.0.0.1:8317",
			headers: map[string]string{"Origin": "http://localhost:3000"}, want: http.StatusForbidden},
		{name: "dns rebinding", path: "/insights/api/summary", remote: "127.0.0.1:5000", host: "evil.example:8317", want: http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.RemoteAddr = tc.remote
			req.Host = tc.host
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
			if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "secret") {
				t.Fatalf("response leaks credential material: %s", rec.Body.String())
			}
		})
	}
}

func TestSummaryEndpointShape(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newStore("", fixedClock)
	defer store.Close()
	engine := gin.New()
	auths := []*coreauth.Auth{{
		ID: "codex-a.json", Provider: "codex", Label: "a",
		Quota: coreauth.QuotaState{ObservedAt: testNow.Add(-12 * time.Minute), Signals: map[string]string{
			"X-Codex-Primary-Used-Percent": "30", "X-Codex-Primary-Window-Minutes": "300",
		}},
	}}
	mount(engine, store, func() []*coreauth.Auth { return auths }, newRefresher(nil), nil, fixedClock)

	req := httptest.NewRequest(http.MethodGet, "/insights/api/summary?range=30d", nil)
	req.RemoteAddr = "127.0.0.1:1"
	req.Host = "127.0.0.1:8317"
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	var body struct {
		Range    string `json:"range"`
		Bucket   string `json:"bucket"`
		Buckets  []string
		Accounts []struct {
			ID     string  `json:"id"`
			Series []int64 `json:"series"`
			Quota  struct {
				Windows []struct {
					Name        string  `json:"name"`
					UsedPercent float64 `json:"usedPercent"`
				} `json:"windows"`
				ObservedAt string `json:"observedAt"`
			} `json:"quota"`
		} `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if body.Range != "30d" || body.Bucket != "day" || len(body.Buckets) != 30 || len(body.Accounts) != 1 {
		t.Fatalf("summary = %s", rec.Body.String())
	}
	a := body.Accounts[0]
	if len(a.Series) != 30 || len(a.Quota.Windows) != 1 || a.Quota.Windows[0].Name != "5h" || a.Quota.Windows[0].UsedPercent != 30 || a.Quota.ObservedAt == "" {
		t.Errorf("account = %+v", a)
	}
}

func TestRefreshEndpoint(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newStore("", fixedClock)
	defer store.Close()
	auths := []*coreauth.Auth{
		{ID: "claude-a.json", Provider: "claude"},
		{ID: "claude-off.json", Provider: "claude", Disabled: true},
		{ID: "claude-broken.json", Provider: "claude"},
	}
	var verified []string
	refresher := newRefresher(func(_ context.Context, id string) error {
		verified = append(verified, id)
		if id == "claude-broken.json" {
			return errors.New("upstream returned 401")
		}
		return nil
	})
	engine := gin.New()
	mount(engine, store, func() []*coreauth.Auth { return auths }, refresher, nil, fixedClock)

	post := func(body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/insights/api/refresh", strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1"
		req.Host = "127.0.0.1:8317"
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		return rec
	}
	page := map[string]string{"Content-Type": "application/json", "Origin": "http://127.0.0.1:8317"}
	single := `{"authID":"claude-a.json"}`

	for name, headers := range map[string]map[string]string{
		"form post":    {"Content-Type": "application/x-www-form-urlencoded", "Origin": "http://127.0.0.1:8317"},
		"no origin":    {"Content-Type": "application/json"},
		"other origin": {"Content-Type": "application/json", "Origin": "https://evil.example"},
	} {
		if rec := post(single, headers); rec.Code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", name, rec.Code)
		}
	}
	if len(verified) != 0 {
		t.Fatalf("rejected requests reached upstream: %v", verified)
	}

	if rec := post(single, page); rec.Code != http.StatusOK {
		t.Errorf("same-origin refresh: %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(`{"authID":"claude-off.json"}`, page); rec.Code != http.StatusConflict {
		t.Errorf("disabled account: %d, want 409", rec.Code)
	}
	rec := post(`{"authID":"claude-broken.json"}`, page)
	if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "401") {
		t.Errorf("failed refresh: %d %s, want 502 with the reason", rec.Code, rec.Body.String())
	}
	if got := refresher.state().errors["claude-broken.json"]; got == "" {
		t.Errorf("failed refresh not remembered for the table")
	}
	if strings.Join(verified, ",") != "claude-a.json,claude-broken.json" {
		t.Errorf("verified = %v, want the enabled accounts only", verified)
	}
}

func TestQuotaEndpointSeedsFromAuthSnapshot(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newStore("", fixedClock)
	defer store.Close()
	auths := []*coreauth.Auth{
		{ID: "codex-a.json", Provider: "codex", Quota: coreauth.QuotaState{ObservedAt: testNow.Add(-14 * time.Minute), Signals: map[string]string{
			"X-Codex-Primary-Used-Percent": "30", "X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Reset-At": "1794395717",
		}}},
		{ID: "codex-new.json", Provider: "codex"},
		{ID: "claude-a.json", Provider: "claude"},
	}
	engine := gin.New()
	mount(engine, store, func() []*coreauth.Auth { return auths }, newRefresher(nil), nil, fixedClock)

	req := httptest.NewRequest(http.MethodGet, "/insights/api/quota?provider=codex&burn=1h&usage=2", nil)
	req.RemoteAddr = "127.0.0.1:1"
	req.Host = "127.0.0.1:8317"
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)

	var view QuotaView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	if view.Provider != "codex" || view.Window != "weekly" || view.Burn != "1h" || view.Usage != "2" {
		t.Fatalf("view = %s/%s burn %s usage %s", view.Provider, view.Window, view.Burn, view.Usage)
	}
	f := view.Forecast
	if f.Capacity != 100 || f.Remaining != 70 || len(f.Unknown) != 1 || f.Unknown[0] != "codex-new.json" {
		t.Errorf("forecast capacity %v remaining %v unknown %v", f.Capacity, f.Remaining, f.Unknown)
	}
	if len(view.Accounts) != 2 || len(view.Providers) != len(quotaProviders) {
		t.Fatalf("accounts %d providers %v", len(view.Accounts), view.Providers)
	}
	for _, a := range view.Accounts {
		if a.ID == "codex-a.json" && (!a.InPool || len(a.Windows) != 1 || a.Windows[0].UsedPercent != 30) {
			t.Errorf("seeded account = %+v", a)
		}
	}
}

// A stalled upstream must not pin a sweep forever: closing the service cancels
// it, and a sweep is scoped to its provider.
func TestRefreshSweepIsPerProviderAndStopsOnClose(t *testing.T) {
	started := make(chan string, 4)
	r := newRefresher(func(ctx context.Context, id string) error {
		started <- id
		<-ctx.Done() // upstream never answers
		return ctx.Err()
	})
	if err := r.refreshAll("claude", []string{"claude-a.json", "claude-b.json"}); err != nil {
		t.Fatal(err)
	}
	<-started
	if err := r.refreshAll("claude", nil); !errors.Is(err, errRefreshAllBusy) {
		t.Errorf("second claude sweep: %v, want busy", err)
	}
	if st := r.state(); !st.sweeping["claude"] || st.sweeping["codex"] {
		t.Errorf("sweeping = %v, want claude only", st.sweeping)
	}

	closed := make(chan struct{})
	go func() { r.close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("close did not stop the stalled sweep")
	}
	if len(started) != 0 {
		t.Errorf("sweep kept contacting accounts after close")
	}
	if st := r.state(); st.sweeping["claude"] {
		t.Errorf("sweep flag still set after close")
	}
	if err := r.refreshAll("codex", []string{"codex-a.json"}); err == nil {
		t.Errorf("sweep started after close")
	}
}

func TestRefreshAllNeedsAQuotaProvider(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store := newStore("", fixedClock)
	defer store.Close()
	var verified []string
	refresher := newRefresher(func(_ context.Context, id string) error { verified = append(verified, id); return nil })
	defer refresher.close()
	auths := []*coreauth.Auth{{ID: "devin-a.json", Provider: "devin"}}
	engine := gin.New()
	mount(engine, store, func() []*coreauth.Auth { return auths }, refresher, nil, fixedClock)
	for _, body := range []string{`{"all":true}`, `{"all":true,"provider":"devin"}`} {
		req := httptest.NewRequest(http.MethodPost, "/insights/api/refresh", strings.NewReader(body))
		req.RemoteAddr, req.Host = "127.0.0.1:1", "127.0.0.1:8317"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://127.0.0.1:8317")
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", body, rec.Code)
		}
	}
	if len(verified) != 0 {
		t.Errorf("verified %v; providers without plan quota must not be swept", verified)
	}
}

// With no Codex accounts, a Codex request must still answer as Codex, or the
// page files Claude's pool under the Codex tab.
func TestQuotaViewKeepsAnEmptyKnownProvider(t *testing.T) {
	store := newStore("", fixedClock)
	defer store.Close()
	auths := []*coreauth.Auth{{ID: "claude-a.json", Provider: "claude"}}
	if v := store.QuotaView(QuotaQuery{Provider: "codex"}, auths, refreshState{}, testNow); v.Provider != "codex" || len(v.Accounts) != 0 {
		t.Errorf("codex view = provider %q with %d accounts, want codex with none", v.Provider, len(v.Accounts))
	}
	if v := store.QuotaView(QuotaQuery{Provider: "devin"}, auths, refreshState{}, testNow); v.Provider != "claude" {
		t.Errorf("unknown provider view = %q, want claude", v.Provider)
	}
}
