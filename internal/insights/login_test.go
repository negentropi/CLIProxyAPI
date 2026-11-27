package insights

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// echo stands in for a management handler and reports what it was handed.
func echo(c *gin.Context) {
	body := "-"
	if c.Request.Body != http.NoBody {
		body = "body"
	}
	c.String(http.StatusOK, c.Request.URL.RawQuery+" "+body)
}

func TestLoginRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	mountLogin(engine, Login{Start: echo, Status: echo, Cancel: echo})

	page := map[string]string{"Origin": "http://127.0.0.1:8318", "Content-Type": "application/json"}
	cases := []struct {
		name    string
		method  string
		path    string
		body    string
		headers map[string]string
		want    int
		handed  string
	}{
		{name: "add account", method: http.MethodPost, path: "/insights/api/login", body: `{"provider":"Antigravity"}`, headers: page,
			want: http.StatusOK, handed: "is_webui=1&provider=antigravity -"},
		{name: "re-login keeps only provider and target", method: http.MethodPost,
			path: "/insights/api/login?proxy_url=http://evil&target_auth_id=other.json",
			body: `{"provider":"claude","authID":"claude-a.json","proxy_url":"http://evil","verify":true}`, headers: page,
			want: http.StatusOK, handed: "is_webui=1&provider=claude&target_auth_id=claude-a.json -"},
		{name: "unknown provider", method: http.MethodPost, path: "/insights/api/login", body: `{"provider":"vertex"}`, headers: page,
			want: http.StatusBadRequest},
		{name: "cross-site form post", method: http.MethodPost, path: "/insights/api/login", body: `{"provider":"claude"}`,
			headers: map[string]string{"Origin": "https://evil.example", "Content-Type": "text/plain"}, want: http.StatusForbidden},
		{name: "status", method: http.MethodGet, path: "/insights/api/login/status?state=abc&proxy_url=x",
			want: http.StatusOK, handed: "state=abc -"},
		{name: "cancel", method: http.MethodPost, path: "/insights/api/login/cancel", body: `{"state":"abc"}`, headers: page,
			want: http.StatusOK, handed: "state=abc -"},
		{name: "providers", method: http.MethodGet, path: "/insights/api/login/providers",
			want: http.StatusOK, handed: `{"providers":["claude","codex","antigravity","kimi","xai","devin","meta"]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.RemoteAddr = "127.0.0.1:5000"
			req.Host = "127.0.0.1:8318"
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
			if tc.handed != "" && rec.Body.String() != tc.handed {
				t.Fatalf("handler got %q, want %q", rec.Body.String(), tc.handed)
			}
		})
	}
}

func TestLoginUnmountedWithoutHandlers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	mountLogin(engine, Login{})
	req := httptest.NewRequest(http.MethodGet, "/insights/api/login/providers", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	req.Host = "127.0.0.1:8318"
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}
