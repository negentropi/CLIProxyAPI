package auth

import (
	"context"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
)

const budgetStopEvent = "event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n\n"

// The verify probe caps output at 16 tokens. A reply cut off only by that cap
// proves the credential works and must mark it verified (which is also where
// the response's quota headers get recorded). A real failure after the cap
// must still fail.
func TestVerifyInferenceTreatsBudgetStopAsSuccess(t *testing.T) {
	cases := []struct {
		name     string
		payloads []string
		wantOK   bool
	}{
		{"budget stop", []string{budgetStopEvent}, true},
		{"budget stop then failure", []string{budgetStopEvent, "data: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\"}}\n\n"}, false},
		{"budget stop then error event", []string{budgetStopEvent, "data: {\"type\":\"error\",\"error\":{\"message\":\"overloaded\"}}\n\n"}, false},
		{"content filter", []string{"data: {\"type\":\"response.incomplete\",\"response\":{\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"content_filter\"}}}\n\n"}, false},
		{"budget stop with error attached", []string{"data: {\"type\":\"response.incomplete\",\"response\":{\"error\":{\"code\":\"x\"},\"incomplete_details\":{\"reason\":\"max_output_tokens\"}}}\n\n"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := WithSkipPersist(context.Background())
			model := "gpt-5.5"
			a := &Auth{ID: "verify-budget-" + tc.name, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"type": "codex", "access_token": "tok"}}
			executor := &unauthorizedRefreshExecutor{id: "codex"}
			for _, p := range tc.payloads {
				executor.streamPayloads = append(executor.streamPayloads, []byte(p))
			}
			m := NewManager(nil, &FillFirstSelector{}, nil)
			m.RegisterExecutor(executor)
			reg := registry.GetGlobalRegistry()
			reg.RegisterClient(a.ID, "codex", []*registry.ModelInfo{{ID: model}})
			t.Cleanup(func() { reg.UnregisterClient(a.ID) })
			if _, err := m.Register(ctx, a); err != nil {
				t.Fatalf("register: %v", err)
			}

			updated, err := m.VerifyInference(ctx, a.ID, model)
			if gotOK := err == nil; gotOK != tc.wantOK {
				t.Fatalf("VerifyInference err = %v, want ok=%v", err, tc.wantOK)
			}
			if tc.wantOK && (updated == nil || !updated.InferenceVerified) {
				t.Fatal("a budget stop must mark the credential verified")
			}
		})
	}
}

// Checking a Claude account needs a yes or no, not an answer: without a cap the
// translator asks for the model's full output allowance.
func TestVerifyInferencePayloadCapsClaudeAndCodex(t *testing.T) {
	for provider, want := range map[string]int64{"claude": 16, "codex": 16, "antigravity": 0} {
		payload := buildVerifyInferencePayload(provider, "m")
		if got := ojson.GetBytes(payload, "max_output_tokens").Int(); got != want {
			t.Errorf("%s max_output_tokens = %d, want %d", provider, got, want)
		}
	}
}

// The only Claude model without thinking is a retired one, so the general
// preference for non-thinking models made every Claude account check fail.
func TestVerifyInferenceChecksClaudeOnNewestHaiku(t *testing.T) {
	for name, prefix := range map[string]string{"plain": "", "forced prefix": "team/"} {
		t.Run(name, func(t *testing.T) {
			authID := "claude-check-model-" + prefix
			var models []*registry.ModelInfo
			for _, info := range registry.GetClaudeModels() {
				published := *info
				published.ID = prefix + info.ID
				models = append(models, &published)
			}
			registry.GetGlobalRegistry().RegisterClient(authID, "claude", models)
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
			got, err := resolveVerifyInferenceRouteModel(&Auth{ID: authID, Provider: "claude"}, "claude", "")
			if want := prefix + "claude-haiku-5-5"; err != nil || got != want {
				t.Fatalf("model = %q, %v, want %s", got, err, want)
			}
		})
	}
}
