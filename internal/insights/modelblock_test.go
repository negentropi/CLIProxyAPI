package insights

import (
	"context"
	"net/http"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// statusAfter runs results through the real manager and returns how both
// insights views describe the account.
func statusAfter(t *testing.T, results ...coreauth.Result) (Account, QuotaAccount) {
	t.Helper()
	return viewsOf(t, authAfter(t, results...), time.Now())
}

func authAfter(t *testing.T, results ...coreauth.Result) *coreauth.Auth {
	t.Helper()
	manager := coreauth.NewManager(nil, nil, nil)
	if _, err := manager.Register(context.Background(), &coreauth.Auth{ID: "a", Provider: "claude", Status: coreauth.StatusActive}); err != nil {
		t.Fatal(err)
	}
	for _, result := range results {
		result.AuthID, result.Provider = "a", "claude"
		manager.MarkResult(context.Background(), result)
	}
	a, _ := manager.GetByID("a")
	return a
}

func viewsOf(t *testing.T, a *coreauth.Auth, now time.Time) (Account, QuotaAccount) {
	t.Helper()
	store := newStore("", time.Now)
	t.Cleanup(store.Close)
	auths := []*coreauth.Auth{a}
	summary := store.Summary("24h", auths, now)
	quota := store.QuotaView(QuotaQuery{Provider: a.Provider}, auths, refreshState{}, now)
	if len(summary.Accounts) != 1 || len(quota.Accounts) != 1 {
		t.Fatalf("accounts = %d and %d, want one in each view", len(summary.Accounts), len(quota.Accounts))
	}
	return summary.Accounts[0], quota.Accounts[0]
}

func limited(model, message string, wholeAccount bool) coreauth.Result {
	retry := 5 * 24 * time.Hour
	return coreauth.Result{Model: model, RetryAfter: &retry, CredentialScope: wholeAccount,
		Error: &coreauth.Error{HTTPStatus: http.StatusTooManyRequests, Message: message}}
}

// One model without credits must not make the account look unusable, whether or
// not another model has been used since the proxy started.
func TestModelLimitNamesTheModelAndKeepsAccountActive(t *testing.T) {
	credits := limited("claude-fable-5-2", "Usage credits are required for this model.", false)
	for name, results := range map[string][]coreauth.Result{
		"another model works": {{Model: "claude-opus-5-6", Success: true}, credits},
		"only model tried":    {credits},
	} {
		t.Run(name, func(t *testing.T) {
			summary, quota := statusAfter(t, results...)
			if summary.Status != "active" || quota.Status != "active" {
				t.Errorf("status = %q and %q, want active", summary.Status, quota.Status)
			}
			for view, blocks := range map[string][]ModelBlock{"summary": summary.ModelBlocks, "quota": quota.ModelBlocks} {
				if len(blocks) != 1 || blocks[0].Model != "claude-fable-5-2" || blocks[0].Reason != "credits" || !blocks[0].Until.After(time.Now()) {
					t.Errorf("%s blocks = %+v, want Fable needing credits", view, blocks)
				}
			}
		})
	}
}

func TestModelLimitWithoutCreditsMessage(t *testing.T) {
	summary, _ := statusAfter(t, limited("claude-fable-5-2", "This model's weekly limit was reached.", false))
	if summary.Status != "active" || len(summary.ModelBlocks) != 1 || summary.ModelBlocks[0].Reason != "limit" {
		t.Errorf("account = %q %+v, want active with a plain Fable limit", summary.Status, summary.ModelBlocks)
	}
}

func TestAccountLimitStillShowsCooldown(t *testing.T) {
	summary, quota := statusAfter(t,
		limited("claude-fable-5-2", "Usage credits are required for this model.", false),
		limited("claude-opus-5-6", "This request would exceed your account's rate limit.", true))
	if summary.Status != "cooldown" || quota.Status != "cooldown" || summary.StatusUntil == nil {
		t.Errorf("status = %q and %q until %v, want cooldown", summary.Status, quota.Status, summary.StatusUntil)
	}
	if len(summary.ModelBlocks) != 0 {
		t.Errorf("blocks = %+v, want none while the whole account is limited", summary.ModelBlocks)
	}
}

// Once the wait is over the picker tries the model again, so nothing is wrong
// with the account even before the next request succeeds.
func TestAccountStaysActiveAfterModelLimitExpires(t *testing.T) {
	a := authAfter(t, coreauth.Result{Model: "claude-opus-5-6", Success: true}, limited("claude-fable-5-2", "Usage credits are required for this model.", false))
	summary, quota := viewsOf(t, a, time.Now().Add(6*24*time.Hour))
	if summary.Status != "active" || quota.Status != "active" || len(summary.ModelBlocks) != 0 {
		t.Errorf("status = %q and %q, blocks %+v, want active without blocks", summary.Status, quota.Status, summary.ModelBlocks)
	}
}

// A signed-out account cannot serve anything, whatever was limited before.
func TestSignedOutAccountIsAnError(t *testing.T) {
	for name, wholeAccount := range map[string]bool{"after a model limit": false, "after an account limit": true} {
		a := authAfter(t, limited("claude-fable-5-2", "Usage credits are required for this model.", wholeAccount))
		a.RequiresSignIn = true
		summary, quota := viewsOf(t, a, time.Now())
		if summary.Status != "error" || quota.Status != "error" || len(summary.ModelBlocks) != 0 {
			t.Errorf("%s: status = %q and %q, blocks %+v, want error without blocks", name, summary.Status, quota.Status, summary.ModelBlocks)
		}
	}
	rejected := authAfter(t, coreauth.Result{Model: "claude-opus-5-6", Error: &coreauth.Error{HTTPStatus: http.StatusUnauthorized, Message: "unauthorized"}})
	if summary, _ := viewsOf(t, rejected, time.Now()); summary.Status != "error" {
		t.Errorf("rejected login: status = %q, want error", summary.Status)
	}
}

// Headers about one model's own window say nothing about the shared limits.
func TestOnlySharedWindowsLimitTheAccount(t *testing.T) {
	claude := func(modelUse, weeklyUse, weeklyStatus string) map[string]string {
		return map[string]string{
			"Anthropic-Ratelimit-Unified-Status": "rejected", "Anthropic-Ratelimit-Unified-5h-Utilization": "0.23",
			"Anthropic-Ratelimit-Unified-7d-Utilization": weeklyUse, "Anthropic-Ratelimit-Unified-7d-Status": weeklyStatus,
			"Anthropic-Ratelimit-Unified-7d_oi-Utilization": modelUse, "Anthropic-Ratelimit-Unified-7d_oi-Status": "rejected",
		}
	}
	codex := func(shared string) map[string]string {
		return map[string]string{
			"X-Codex-Primary-Used-Percent": shared, "X-Codex-Primary-Window-Minutes": "10080",
			"X-Codex-Bengalfox-Primary-Used-Percent": "100", "X-Codex-Bengalfox-Primary-Window-Minutes": "10080",
		}
	}
	for name, tc := range map[string]struct {
		provider string
		signals  map[string]string
		want     string
	}{
		"claude model window":  {"claude", claude("1.02", "0.73", "allowed"), "active"},
		"claude shared window": {"claude", claude("1.02", "1.0", "rejected"), "limited"},
		"claude overage refusal": {"claude", map[string]string{
			"Anthropic-Ratelimit-Unified-Status": "rejected", "Anthropic-Ratelimit-Unified-Representative-Claim": "overage",
			"Anthropic-Ratelimit-Unified-Overage-Status": "allowed", "Anthropic-Ratelimit-Unified-Overage-Utilization": "0.11",
		}, "active"},
		"claude paid extra usage spent": {"claude", map[string]string{
			"Anthropic-Ratelimit-Unified-Status": "allowed", "Anthropic-Ratelimit-Unified-7d-Utilization": "0.4", "Anthropic-Ratelimit-Unified-Overage-Utilization": "1.0",
		}, "active"},
		"codex model window":  {"codex", codex("34"), "active"},
		"codex shared window": {"codex", codex("100"), "limited"},
	} {
		a := &coreauth.Auth{ID: "a", Provider: tc.provider, Status: coreauth.StatusActive, Quota: coreauth.QuotaState{ObservedAt: time.Now(), Signals: tc.signals}}
		if summary, quota := viewsOf(t, a, time.Now()); summary.Status != tc.want || quota.Status != tc.want {
			t.Errorf("%s: status = %q and %q, want %q", name, summary.Status, quota.Status, tc.want)
		}
	}
}

// A model the plan or upstream does not offer is that model's problem only.
func TestUnsupportedModelIsNamed(t *testing.T) {
	summary, quota := statusAfter(t, coreauth.Result{Model: "claude-opus-5-6", Success: true},
		coreauth.Result{Model: "claude-fable-5-2", Error: &coreauth.Error{HTTPStatus: http.StatusBadRequest, Message: "The requested model is not supported."}})
	if summary.Status != "active" || quota.Status != "active" || len(summary.ModelBlocks) != 1 || summary.ModelBlocks[0].Reason != "unavailable" {
		t.Errorf("status = %q and %q, blocks %+v, want active with Fable unavailable", summary.Status, quota.Status, summary.ModelBlocks)
	}
}

func TestCreditsReasonSurvivesThinkingSuffix(t *testing.T) {
	a := authAfter(t, limited("claude-fable-5-2", "Usage credits are required for this model.", false))
	a.ModelStates = map[string]*coreauth.ModelState{"claude-fable-5-2(high)": a.ModelStates["claude-fable-5-2"]}
	if summary, _ := viewsOf(t, a, time.Now()); len(summary.ModelBlocks) != 1 || summary.ModelBlocks[0].Reason != "credits" {
		t.Errorf("blocks = %+v, want Fable needing credits", summary.ModelBlocks)
	}
}

// A short pause on one model is over in a moment and is not an account error.
func TestBriefModelPauseIsNamed(t *testing.T) {
	for name, err := range map[string]*coreauth.Error{
		"turn limit":     {Code: coreauth.ErrorCodeTransientRateLimit, HTTPStatus: http.StatusTooManyRequests, Message: `{"error":{"code":"turn_rate_limit_exceeded","message":"slow down"}}`},
		"upstream error": {HTTPStatus: http.StatusServiceUnavailable, Message: "overloaded"},
	} {
		summary, quota := statusAfter(t, coreauth.Result{Model: "claude-opus-5-6", Success: true}, coreauth.Result{Model: "claude-fable-5-2", Error: err})
		if summary.Status != "active" || quota.Status != "active" || len(summary.ModelBlocks) != 1 || summary.ModelBlocks[0].Reason != "paused" {
			t.Errorf("%s: status = %q and %q, blocks %+v, want active with Fable paused", name, summary.Status, quota.Status, summary.ModelBlocks)
		}
	}
}
