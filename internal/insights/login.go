package insights

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
)

// Login is the browser OAuth flow the page drives: add an account or sign an
// existing one in again. The server wires it to the management OAuth handlers,
// so the page reuses their sessions, callbacks, and credential saving without
// the management secret. Nil handlers leave the login routes unmounted.
type Login struct {
	Start  gin.HandlerFunc // provider, target_auth_id, is_webui in the query
	Status gin.HandlerFunc // state in the query
	Cancel gin.HandlerFunc // state in the query
}

// loginProviders are the OAuth providers the page offers, in menu order.
var loginProviders = []string{"claude", "codex", "antigravity", "kimi", "xai", "devin", "meta"}

// mountLogin exposes only provider and target account to the page. Each route
// rebuilds the request the management handler reads, so the page cannot pass
// its other options (proxy_url, extra metadata) through this unauthenticated
// surface.
func mountLogin(r gin.IRoutes, login Login) {
	if login.Start == nil || login.Status == nil || login.Cancel == nil {
		return
	}
	r.GET("/insights/api/login/providers", localOnly, func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"providers": loginProviders})
	})
	r.POST("/insights/api/login", localOnly, sameOriginJSON, func(c *gin.Context) {
		var body struct {
			Provider string `json:"provider"`
			AuthID   string `json:"authID"`
		}
		if err := json.NewDecoder(io.LimitReader(c.Request.Body, 4096)).Decode(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
			return
		}
		provider := strings.ToLower(strings.TrimSpace(body.Provider))
		if !slices.Contains(loginProviders, provider) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "provider must be one of " + strings.Join(loginProviders, ", ")})
			return
		}
		q := url.Values{"provider": {provider}, "is_webui": {"1"}}
		if id := strings.TrimSpace(body.AuthID); id != "" {
			q.Set("target_auth_id", id)
		}
		rewrite(c, q)
		login.Start(c)
	})
	r.GET("/insights/api/login/status", localOnly, func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		rewrite(c, url.Values{"state": {c.Query("state")}})
		login.Status(c)
	})
	r.POST("/insights/api/login/cancel", localOnly, sameOriginJSON, func(c *gin.Context) {
		var body struct {
			State string `json:"state"`
		}
		if err := json.NewDecoder(io.LimitReader(c.Request.Body, 4096)).Decode(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
			return
		}
		rewrite(c, url.Values{"state": {body.State}})
		login.Cancel(c)
	})
}

// rewrite replaces the request's query and empties its body.
func rewrite(c *gin.Context, q url.Values) {
	c.Request.URL.RawQuery = q.Encode()
	c.Request.Body = http.NoBody
}
