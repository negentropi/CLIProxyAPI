package insights

import (
	"strings"

	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// planSize is a plan's display name and its quota in the provider's base plan,
// so the pool can add capacity instead of counting accounts.
type planSize struct {
	Name   string
	Weight float64
}

// planSizes maps each provider's plan id to its size. Ratios are the vendors'
// published ones: Claude Max 5x/20x against Pro; Codex Pro $100 ("prolite")
// 5x and Pro $200 ("pro") 20x against Plus. Plans not listed count as one.
var planSizes = map[string]map[string]planSize{
	"claude": {
		"default_claude_ai":      {"Pro", 1},
		"default_claude_max_5x":  {"Max 5x", 5},
		"default_claude_max_20x": {"Max 20x", 20},
	},
	"codex": {
		"plus":    {"Plus", 1},
		"prolite": {"Pro 5x", 5},
		"pro":     {"Pro 20x", 20},
	},
}

// accountPlan is an account's plan and size. Claude's plan is the OAuth
// profile's rate_limit_tier; Codex's is the plan_type from its login (auth
// file or ID token), else the latest quota headers. An unknown plan keeps its
// raw id as the name and counts as one base plan.
func accountPlan(provider string, a *coreauth.Auth, quota Quota) planSize {
	var id string
	switch provider {
	case "claude":
		id, _ = a.Metadata["rate_limit_tier"].(string)
	default:
		id = a.Attributes["plan_type"]
		if id == "" {
			id = quota.Plan
		}
	}
	id = strings.ToLower(strings.TrimSpace(id))
	if size, ok := planSizes[provider][id]; ok {
		return size
	}
	if provider == "claude" {
		// Tier ids such as "default_raven" (Team seats) mean nothing to people.
		id = ""
	}
	return planSize{Name: id, Weight: 1}
}
