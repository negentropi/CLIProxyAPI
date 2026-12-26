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
	manager := coreauth.NewManager(nil, nil, nil)
	if _, err := manager.Register(context.Background(), &coreauth.Auth{ID: "a", Provider: "claude", Status: coreauth.StatusActive}); err != nil {
		t.Fatal(err)
	}
	for _, result := range results {
		result.AuthID, result.Provider = "a", "claude"
		manager.MarkResult(context.Background(), result)
	}
	store := newStore("", time.Now)
	t.Cleanup(store.Close)
	now := time.Now()
	summary := store.Summary("24h", manager.List(), now)
	quota := store.QuotaView(QuotaQuery{Provider: "claude"}, manager.List(), refreshState{}, now)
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
				if len(blocks) != 1 || blocks[0].Model != "claude-fable-5-2" || !blocks[0].NeedsCredits || !blocks[0].Until.After(time.Now()) {
					t.Errorf("%s blocks = %+v, want Fable needing credits", view, blocks)
				}
			}
		})
	}
}

func TestModelLimitWithoutCreditsMessage(t *testing.T) {
	summary, _ := statusAfter(t, limited("claude-fable-5-2", "This model's weekly limit was reached.", false))
	if summary.Status != "active" || len(summary.ModelBlocks) != 1 || summary.ModelBlocks[0].NeedsCredits {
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

// A signed-out account stays an error even if one of its models was limited first.
func TestSignedOutAccountStaysErrorDespiteModelLimit(t *testing.T) {
	summary, _ := statusAfter(t,
		limited("claude-fable-5-2", "Usage credits are required for this model.", false),
		coreauth.Result{Model: "claude-opus-5-6", Error: &coreauth.Error{Code: "invalid_grant", HTTPStatus: http.StatusUnauthorized, Message: "invalid_grant"}})
	if summary.Status != "error" {
		t.Errorf("status = %q, want error", summary.Status)
	}
}
