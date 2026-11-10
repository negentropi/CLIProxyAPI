package insights

import (
	"errors"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestRefreshOutcomeQuotaReadingBeatsIncompleteStream(t *testing.T) {
	start := time.Date(2026, 11, 10, 5, 30, 0, 0, time.UTC)
	incomplete := errors.New("incomplete_response: verification stream ended without a completed response")
	withReading := func(at time.Time) *coreauth.Auth {
		return &coreauth.Auth{Quota: coreauth.QuotaState{ObservedAt: at}}
	}

	if err := refreshOutcome(start, withReading(start.Add(2*time.Second)), incomplete); err != nil {
		t.Fatalf("quota observed during refresh must count as success, got %v", err)
	}
	if err := refreshOutcome(start, withReading(start.Add(-time.Hour)), incomplete); err == nil {
		t.Fatal("a stale reading must not hide the verification error")
	}
	if err := refreshOutcome(start, nil, incomplete); err == nil {
		t.Fatal("missing auth must surface the verification error")
	}
	if err := refreshOutcome(start, nil, nil); err != nil {
		t.Fatalf("clean verification is success, got %v", err)
	}
}
