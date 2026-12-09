package insights

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// The page never waits on the upstream: the first view starts a fetch, later
// views show its result, and a stale entry is refetched in the background.
// A failed refetch keeps the last good balance and resets.
func TestExtrasCacheServesAndRefreshes(t *testing.T) {
	clock := testNow
	balance := 49265.42
	expires := testNow.Add(3 * 24 * time.Hour)
	var calls atomic.Int32
	fail := false
	cache := newExtrasCache(func(context.Context, *coreauth.Auth) (AccountExtras, error) {
		calls.Add(1)
		if fail {
			return AccountExtras{}, errors.New("status 502")
		}
		return AccountExtras{Credits: &balance, BankedResets: []BankedReset{{Title: "Full reset", ExpiresAt: &expires}}}, nil
	}, func() time.Time { return clock })
	auths := []*coreauth.Auth{{ID: "pro.json", Provider: "codex"}, {ID: "off.json", Provider: "codex", Disabled: true}}
	view := func() QuotaView {
		v := QuotaView{Provider: "codex", Accounts: []QuotaAccount{{ID: "pro.json", Status: "active"}, {ID: "off.json", Status: "disabled"}}}
		cache.decorate(&v, auths)
		return v
	}
	settle := func() {
		for i := 0; i < 100; i++ {
			cache.mu.Lock()
			busy := len(cache.inflight) > 0
			cache.mu.Unlock()
			if !busy {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("fetch did not finish")
	}

	if v := view(); v.Accounts[0].Extras != nil {
		t.Fatalf("first view = %+v, want no extras yet", v.Accounts[0].Extras)
	}
	settle()
	v := view()
	if e := v.Accounts[0].Extras; e == nil || *e.Credits != balance || len(e.BankedResets) != 1 {
		t.Fatalf("extras = %+v, want balance and one banked reset", e)
	}
	if v.Accounts[1].Extras != nil || calls.Load() != 1 {
		t.Fatalf("disabled extras %+v, fetches %d: want none and 1", v.Accounts[1].Extras, calls.Load())
	}

	clock, fail = clock.Add(extrasTTL), true
	view()
	settle()
	if e := view().Accounts[0].Extras; calls.Load() != 2 || e.Error == "" || *e.Credits != balance {
		t.Fatalf("after failed refetch: %+v (fetches %d), want last good balance kept with the error", e, calls.Load())
	}
}

func TestSortBankedResetsExpiringFirst(t *testing.T) {
	late, early := testNow.Add(48*time.Hour), testNow.Add(time.Hour)
	resets := []BankedReset{{Title: "never"}, {Title: "late", ExpiresAt: &late}, {Title: "early", ExpiresAt: &early}}
	sortBankedResets(resets)
	if resets[0].Title != "early" || resets[1].Title != "late" || resets[2].Title != "never" {
		t.Errorf("order = %v, %v, %v", resets[0].Title, resets[1].Title, resets[2].Title)
	}
}
