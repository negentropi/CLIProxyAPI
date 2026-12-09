package insights

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	// extrasTTL is how long a fetched credit balance and banked-reset list
	// stay fresh; the page polls far more often than they change.
	extrasTTL     = 10 * time.Minute
	extrasTimeout = 20 * time.Second
	codexBackend  = "https://chatgpt.com/backend-api"
)

// AccountExtras is what an account holds beyond its plan windows: paid
// credits, which never expire and are spent once a plan window is used up,
// and banked full resets, which refill the plan windows on demand and expire.
type AccountExtras struct {
	Credits      *float64      `json:"credits,omitempty"`
	BankedResets []BankedReset `json:"bankedResets"`
	FetchedAt    time.Time     `json:"fetchedAt"`
	Error        string        `json:"error,omitempty"`
}

// BankedReset is one unused full reset of an account's plan windows.
type BankedReset struct {
	Title     string     `json:"title"`
	GrantedAt time.Time  `json:"grantedAt"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

type extrasFetcher func(ctx context.Context, a *coreauth.Auth) (AccountExtras, error)

// extrasCache serves the last fetched extras per account and refetches in the
// background once they are older than extrasTTL, so the page never waits.
type extrasCache struct {
	fetch extrasFetcher
	now   func() time.Time

	mu       sync.Mutex
	entries  map[string]AccountExtras
	inflight map[string]bool
}

func newExtrasCache(fetch extrasFetcher, now func() time.Time) *extrasCache {
	return &extrasCache{fetch: fetch, now: now, entries: map[string]AccountExtras{}, inflight: map[string]bool{}}
}

// decorate fills each Codex account row from the cache and starts refetches
// for stale ones. Disabled accounts are not fetched.
func (c *extrasCache) decorate(view *QuotaView, auths []*coreauth.Auth) {
	if c == nil || c.fetch == nil || view.Provider != "codex" {
		return
	}
	byID := make(map[string]*coreauth.Auth, len(auths))
	for _, a := range auths {
		if a != nil {
			byID[a.ID] = a
		}
	}
	now := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range view.Accounts {
		row := &view.Accounts[i]
		a := byID[row.ID]
		if a == nil || row.Status == "disabled" {
			continue
		}
		entry, ok := c.entries[row.ID]
		if ok {
			e := entry
			row.Extras = &e
		}
		if (!ok || now.Sub(entry.FetchedAt) >= extrasTTL) && !c.inflight[row.ID] {
			c.inflight[row.ID] = true
			go c.refetch(a.Clone())
		}
	}
}

func (c *extrasCache) refetch(a *coreauth.Auth) {
	ctx, cancel := context.WithTimeout(context.Background(), extrasTimeout)
	defer cancel()
	extras, err := c.fetch(ctx, a)
	extras.FetchedAt = c.now()
	if err != nil {
		log.Debugf("insights: account extras for %s: %v", a.ID, err)
		c.mu.Lock()
		// Keep the last good values; only note the error.
		if prev, ok := c.entries[a.ID]; ok {
			prev.Error, prev.FetchedAt = err.Error(), extras.FetchedAt
			extras = prev
		} else {
			extras = AccountExtras{BankedResets: []BankedReset{}, FetchedAt: extras.FetchedAt, Error: err.Error()}
		}
		c.mu.Unlock()
	}
	c.mu.Lock()
	c.entries[a.ID] = extras
	delete(c.inflight, a.ID)
	c.mu.Unlock()
}

// codexExtrasFetcher reads a Codex account's credit balance (/wham/usage) and
// its banked resets (/wham/rate-limit-reset-credits), the same read-only
// endpoints the official Codex client uses, sent as that account.
func codexExtrasFetcher(manager *coreauth.Manager) extrasFetcher {
	return func(ctx context.Context, a *coreauth.Auth) (AccountExtras, error) {
		var usage struct {
			Credits *struct {
				Balance json.RawMessage `json:"balance"`
			} `json:"credits"`
		}
		if err := getCodexJSON(ctx, manager, a, "/wham/usage", &usage); err != nil {
			return AccountExtras{}, err
		}
		var resets struct {
			Credits []struct {
				Status    string     `json:"status"`
				Title     string     `json:"title"`
				GrantedAt time.Time  `json:"granted_at"`
				ExpiresAt *time.Time `json:"expires_at"`
			} `json:"credits"`
		}
		if err := getCodexJSON(ctx, manager, a, "/wham/rate-limit-reset-credits", &resets); err != nil {
			return AccountExtras{}, err
		}
		out := AccountExtras{BankedResets: []BankedReset{}}
		if usage.Credits != nil {
			// The balance arrives as a decimal string ("49265.42").
			raw := strings.Trim(string(usage.Credits.Balance), `"`)
			if balance, err := strconv.ParseFloat(raw, 64); err == nil {
				out.Credits = &balance
			}
		}
		for _, r := range resets.Credits {
			if r.Status == "available" {
				out.BankedResets = append(out.BankedResets, BankedReset{Title: r.Title, GrantedAt: r.GrantedAt, ExpiresAt: r.ExpiresAt})
			}
		}
		sortBankedResets(out.BankedResets)
		return out, nil
	}
}

// sortBankedResets puts the reset that expires first first; one that never
// expires goes last.
func sortBankedResets(resets []BankedReset) {
	sort.SliceStable(resets, func(i, j int) bool {
		ei, ej := resets[i].ExpiresAt, resets[j].ExpiresAt
		switch {
		case ei == nil:
			return false
		case ej == nil:
			return true
		}
		return ei.Before(*ej)
	})
}

func getCodexJSON(ctx context.Context, manager *coreauth.Manager, a *coreauth.Auth, path string, out any) error {
	headers := http.Header{"Accept": {"application/json"}}
	if id, _ := a.Metadata["account_id"].(string); id != "" {
		headers.Set("ChatGPT-Account-Id", id)
	}
	req, err := manager.NewHttpRequest(ctx, a, http.MethodGet, codexBackend+path, nil, headers)
	if err != nil {
		return err
	}
	resp, err := manager.HttpRequest(ctx, a, req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: status %d", path, resp.StatusCode)
	}
	return json.Unmarshal(body, out)
}
