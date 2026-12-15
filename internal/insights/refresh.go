package insights

import (
	"context"
	"errors"
	"sync"
	"time"

	log "github.com/sirupsen/logrus"
)

var (
	errRefreshBusy     = errors.New("a refresh for this account is already running")
	errRefreshAllBusy  = errors.New("a refresh of all accounts is already running")
	errRefreshDisabled = errors.New("account is disabled")
)

// refreshTimeout bounds one account's verify request, so a stalled upstream
// cannot pin a sweep (and its busy flag) forever.
const refreshTimeout = 90 * time.Second

// refresher runs operator-triggered quota refreshes. verify sends one minimal
// account-pinned request; its response headers become a quota reading.
type refresher struct {
	verify func(ctx context.Context, authID string) error

	// ctx is cancelled by close; sweeps run under it and close waits for them.
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	inflight map[string]bool
	errors   map[string]string
	sweeping map[string]bool // by provider
}

type refreshState struct {
	inflight map[string]bool
	errors   map[string]string
	sweeping map[string]bool
}

func newRefresher(verify func(context.Context, string) error) *refresher {
	ctx, cancel := context.WithCancel(context.Background())
	return &refresher{verify: verify, ctx: ctx, cancel: cancel, inflight: map[string]bool{}, errors: map[string]string{}, sweeping: map[string]bool{}}
}

func (r *refresher) state() refreshState {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := refreshState{inflight: make(map[string]bool, len(r.inflight)), errors: make(map[string]string, len(r.errors)), sweeping: make(map[string]bool, len(r.sweeping))}
	for k, v := range r.inflight {
		st.inflight[k] = v
	}
	for k, v := range r.errors {
		st.errors[k] = v
	}
	for k, v := range r.sweeping {
		st.sweeping[k] = v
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

	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	err := r.verify(ctx, authID)
	cancel()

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

// refreshAll verifies one provider's accounts one after another in the
// background. One sweep per provider at a time, which is also the rate limit.
func (r *refresher) refreshAll(provider string, authIDs []string) error {
	r.mu.Lock()
	if r.ctx.Err() != nil {
		r.mu.Unlock()
		return r.ctx.Err()
	}
	if r.sweeping[provider] {
		r.mu.Unlock()
		return errRefreshAllBusy
	}
	r.sweeping[provider] = true
	r.wg.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.wg.Done()
		defer func() {
			r.mu.Lock()
			delete(r.sweeping, provider)
			r.mu.Unlock()
		}()
		for _, id := range authIDs {
			if r.ctx.Err() != nil {
				return
			}
			if err := r.refresh(r.ctx, id); err != nil {
				log.Infof("insights: quota refresh for %s failed: %v", id, err)
			}
		}
	}()
	return nil
}

// close cancels running sweeps and waits for them, so no upstream request
// outlives the server.
func (r *refresher) close() {
	// Cancel under mu so refreshAll cannot wg.Add after Wait has started.
	r.mu.Lock()
	r.cancel()
	r.mu.Unlock()
	r.wg.Wait()
}

// poll sweeps targets (account IDs by provider) after delay and then every
// interval until close, so quota history keeps growing with no page open and
// no traffic through the proxy. A provider still sweeping is skipped.
func (r *refresher) poll(delay, interval time.Duration, targets func() map[string][]string) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-timer.C:
		}
		for provider, ids := range targets() {
			if err := r.refreshAll(provider, ids); err != nil && !errors.Is(err, errRefreshAllBusy) {
				return
			}
		}
		timer.Reset(interval)
	}
}
