package insights

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

//go:embed page.html
var page []byte

// Service is the mounted insights feature.
type Service struct {
	store     *Store
	refresher *refresher
}

// Close stops refresh sweeps first, so their readings still reach the store,
// then flushes history.
func (s *Service) Close() {
	if s == nil {
		return
	}
	s.refresher.close()
	s.store.Close()
}

// Register creates the store for configFilePath, subscribes it to usage
// records, and mounts the page, its read APIs, the quota refresh action, and
// account login. The caller closes the returned service on shutdown.
func Register(r gin.IRoutes, manager *coreauth.Manager, configFilePath string, login Login) *Service {
	store := NewStore(DirFor(configFilePath))
	coreusage.RegisterNamedPlugin("insights", store)
	list := func() []*coreauth.Auth {
		if manager == nil {
			return nil
		}
		return manager.List()
	}
	// Refresh reads a provider's read-only quota endpoint when it has one, and
	// records the result. Otherwise it reuses the operator verification path:
	// an isolated session and a minimal prompt pinned to one account, whose
	// response headers update the auth's quota snapshot.
	probes := probesFor(manager)
	verify := func(ctx context.Context, authID string) error {
		if manager == nil {
			return errors.New("auth manager is not available")
		}
		a, ok := manager.GetByID(authID)
		if !ok {
			return errors.New("account not found")
		}
		provider := strings.ToLower(strings.TrimSpace(a.Provider))
		if read := probes[provider]; read != nil {
			now := time.Now()
			quota, err := read(ctx, a, now)
			if err != nil {
				return errors.New(coreauth.SanitizeRenewalMessage(err.Error()))
			}
			store.record(readingsOf(a.ID, provider, quota, now))
			return nil
		}
		updated, err := manager.VerifyInference(ctx, authID, "")
		if updated != nil {
			store.seedFromAuth([]*coreauth.Auth{updated})
		}
		if err != nil {
			return errors.New(coreauth.SanitizeRenewalMessage(err.Error()))
		}
		return nil
	}
	refresher := newRefresher(verify)
	var extras *extrasCache
	if manager != nil {
		extras = newExtrasCache(codexExtrasFetcher(manager), time.Now)
	}
	mount(r, store, list, refresher, extras, time.Now)
	if manager != nil {
		go refresher.poll(pollDelay, pollInterval, func() map[string][]string { return pollTargets(list(), probes) })
	}
	mountLogin(r, login)
	return &Service{store: store, refresher: refresher}
}

func mount(r gin.IRoutes, store *Store, list func() []*coreauth.Auth, refresher *refresher, extras *extrasCache, now func() time.Time) {
	r.GET("/insights", localOnly, func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Header("Content-Security-Policy", "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src data:")
		c.Data(http.StatusOK, "text/html; charset=utf-8", page)
	})
	r.GET("/insights/api/summary", localOnly, func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, store.Summary(c.Query("range"), list(), now()))
	})
	r.GET("/insights/api/quota", localOnly, func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		auths := list()
		store.seedFromAuth(auths)
		view := store.QuotaView(parseQuotaQuery(c.Query), auths, refresher.state(), now())
		extras.decorate(&view, auths)
		c.JSON(http.StatusOK, view)
	})
	r.POST("/insights/api/refresh", localOnly, sameOriginJSON, func(c *gin.Context) {
		var body struct {
			AuthID   string `json:"authID"`
			All      bool   `json:"all"`
			Provider string `json:"provider"`
		}
		if err := json.NewDecoder(io.LimitReader(c.Request.Body, 4096)).Decode(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid JSON body"})
			return
		}
		auths := list()
		if body.All {
			provider := strings.ToLower(strings.TrimSpace(body.Provider))
			if !slices.Contains(quotaProviders, provider) {
				c.JSON(http.StatusBadRequest, gin.H{"error": "provider must be one of " + strings.Join(quotaProviders, ", ")})
				return
			}
			var ids []string
			for _, a := range auths {
				if strings.ToLower(strings.TrimSpace(a.Provider)) == provider && !isDisabled(a) {
					ids = append(ids, a.ID)
				}
			}
			if err := refresher.refreshAll(provider, ids); err != nil {
				c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
				return
			}
			c.JSON(http.StatusAccepted, gin.H{"queued": len(ids)})
			return
		}
		var target *coreauth.Auth
		for _, a := range auths {
			if a.ID == body.AuthID {
				target = a
				break
			}
		}
		switch {
		case target == nil:
			c.JSON(http.StatusNotFound, gin.H{"error": "account not found"})
			return
		case isDisabled(target):
			c.JSON(http.StatusConflict, gin.H{"error": errRefreshDisabled.Error()})
			return
		}
		if err := refresher.refresh(c.Request.Context(), target.ID); err != nil {
			status := http.StatusBadGateway
			if errors.Is(err, errRefreshBusy) {
				status = http.StatusConflict
			}
			c.JSON(status, gin.H{"error": err.Error()})
			return
		}
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
}

func isDisabled(a *coreauth.Auth) bool {
	return a.Disabled || a.Status == coreauth.StatusDisabled
}

// sameOriginJSON lets a state-changing request through only when the page
// itself sent it: a cross-site form cannot send a JSON content type, and
// browsers always attach Origin to a POST, which localOnly has matched to Host.
func sameOriginJSON(c *gin.Context) {
	mediaType, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || mediaType != "application/json" || c.GetHeader("Origin") == "" {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "refresh must come from the insights page"})
		return
	}
	c.Next()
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
