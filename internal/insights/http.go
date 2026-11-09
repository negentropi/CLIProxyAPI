package insights

import (
	_ "embed"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

//go:embed page.html
var page []byte

// Register creates the store for configFilePath, subscribes it to usage
// records, and mounts GET /insights and GET /insights/api/summary.
// The caller closes the returned store on shutdown.
func Register(r gin.IRoutes, manager *coreauth.Manager, configFilePath string) *Store {
	store := NewStore(DirFor(configFilePath))
	coreusage.RegisterNamedPlugin("insights", store)
	list := func() []*coreauth.Auth {
		if manager == nil {
			return nil
		}
		return manager.List()
	}
	mount(r, store, list, time.Now)
	return store
}

func mount(r gin.IRoutes, store *Store, list func() []*coreauth.Auth, now func() time.Time) {
	r.GET("/insights", localOnly, func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Header("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src data:")
		c.Data(http.StatusOK, "text/html; charset=utf-8", page)
	})
	r.GET("/insights/api/summary", localOnly, func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, store.Summary(c.Query("range"), list(), now()))
	})
}

// localOnly rejects anything but a same-origin request from this machine.
// The engine's CORS middleware allows every origin, so the Origin and
// Sec-Fetch-Site checks are what stop another website from reading the data
// through the user's browser, and the Host check stops DNS rebinding.
func localOnly(c *gin.Context) {
	if !isLocalRequest(c.Request) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "insights is only available from this machine"})
		return
	}
	c.Next()
}

func isLocalRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return false
	}
	if !isLoopbackHostname(hostname(r.Host)) {
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" || site == "same-site" {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, errParse := url.Parse(origin)
		if errParse != nil || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	return true
}

func hostname(hostport string) string {
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		return host
	}
	return strings.Trim(hostport, "[]")
}

func isLoopbackHostname(name string) bool {
	if strings.EqualFold(name, "localhost") {
		return true
	}
	ip := net.ParseIP(name)
	return ip != nil && ip.IsLoopback()
}
