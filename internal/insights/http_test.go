package insights

import (
	"encoding/json"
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
	mount(engine, store, func() []*coreauth.Auth { return auths }, fixedClock)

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
	mount(engine, store, func() []*coreauth.Auth { return auths }, fixedClock)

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
