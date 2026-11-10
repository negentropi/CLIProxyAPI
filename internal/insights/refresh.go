package insights

import (
	"context"
	"errors"
	"sync"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

var (
	errRefreshBusy     = errors.New("a refresh for this account is already running")
	errRefreshAllBusy  = errors.New("a refresh of all accounts is already running")
	errRefreshDisabled = errors.New("account is disabled")
)

// refresher runs operator-triggered quota refreshes. verify sends one minimal
// account-pinned request; its response headers become a quota reading.
type refresher struct {
	verify func(ctx context.Context, authID string) error

	mu       sync.Mutex
	inflight map[string]bool
	errors   map[string]string
	all      bool
}

type refreshState struct {
	inflight map[string]bool
	errors   map[string]string
	all      bool
}

func newRefresher(verify func(context.Context, string) error) *refresher {
	return &refresher{verify: verify, inflight: map[string]bool{}, errors: map[string]string{}}
}

func (r *refresher) state() refreshState {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := refreshState{inflight: make(map[string]bool, len(r.inflight)), errors: make(map[string]string, len(r.errors)), all: r.all}
	for k, v := range r.inflight {
		st.inflight[k] = v
	}
	for k, v := range r.errors {
		st.errors[k] = v
	}
	return st
}

// refresh verifies one account and remembers the outcome for the table.
func (r *refresher) refresh(ctx context.Context, authID string) error {
	r.mu.Lock()
	if r.inflight[authID] {
		r.mu.Unlock()
		return errRefreshBusy
	}
	r.inflight[authID] = true
	r.mu.Unlock()

	err := r.verify(ctx, authID)

	r.mu.Lock()
	delete(r.inflight, authID)
	if err != nil {
		r.errors[authID] = err.Error()
	} else {
		delete(r.errors, authID)
	}
	r.mu.Unlock()
	return err
}

// refreshAll verifies the accounts one after another in the background. Only
// one sweep runs at a time, which is also the rate limit.
func (r *refresher) refreshAll(authIDs []string) error {
	r.mu.Lock()
	if r.all {
		r.mu.Unlock()
		return errRefreshAllBusy
	}
	r.all = true
	r.mu.Unlock()
	go func() {
		defer func() {
			r.mu.Lock()
			r.all = false
			r.mu.Unlock()
		}()
		for _, id := range authIDs {
			if err := r.refresh(context.Background(), id); err != nil {
				log.Infof("insights: quota refresh for %s failed: %v", id, err)
			}
		}
	}()
	return nil
}

// refreshOutcome judges a refresh by its purpose: a fresh quota reading.
// Claude's 1-token verification stream can end "incomplete" after the quota
// headers already arrived, so a reading observed since start wins over err.
func refreshOutcome(start time.Time, auth *coreauth.Auth, err error) error {
	if err == nil {
		return nil
	}
	if auth != nil && !auth.Quota.ObservedAt.Before(start) {
		return nil
	}
	return errors.New(coreauth.SanitizeRenewalMessage(err.Error()))
}
