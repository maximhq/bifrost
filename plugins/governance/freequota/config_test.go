package freequota

import (
	"encoding/json"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestConfigRejectsWrongPoolAndIneligibleModels(t *testing.T) {
	for _, tc := range []struct{ model, pool string }{
		{"gpt-6-luna", "small"}, {"gpt-6-astra", "small"},
		{"gpt-5.6-luna", "large"}, {"gpt-5.6-terra", "large"},
		{"ft:gpt-4o-mini-2024-07-18:org:custom:123", "small"},
		{"gpt-future-unverified", "small"},
		{"gpt-4.5-preview-2025-02-27", "large"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			c := ledgerConfig(t)
			c.Models = map[string]Model{tc.model: {Pool: tc.pool}}
			require.Error(t, c.validate(), "misassigned, unverified, fine-tuned or retired models must fail closed")
		})
	}
}

func TestConfigPinsAllSuppliedEligibleModels(t *testing.T) {
	groups := map[string][]string{
		"large": {"gpt-6.1-sol", "gpt-6-astra", "gpt-6-sol", "gpt-6-luna", "gpt-5.6-sol", "gpt-5.5-2026-04-23", "gpt-5.4-2026-03-05", "gpt-5.2-2025-12-11", "gpt-5.1-2025-11-13", "gpt-5.1-codex", "gpt-5-codex", "gpt-5-2025-08-07", "gpt-5-chat-latest", "gpt-4.1-2025-04-14", "gpt-4o-2024-05-13", "gpt-4o-2024-08-06", "gpt-4o-2024-11-20", "o3-2025-04-16", "o1-preview-2024-09-12", "o1-2024-12-17"},
		"small": {"gpt-5.6-terra", "gpt-5.6-luna", "gpt-5.4-mini-2026-03-17", "gpt-5.4-nano-2026-03-17", "gpt-5.1-codex-mini", "gpt-5-mini-2025-08-07", "gpt-5-nano-2025-08-07", "gpt-4.1-mini-2025-04-14", "gpt-4.1-nano-2025-04-14", "gpt-4o-mini-2024-07-18", "o4-mini-2025-04-16", "o1-mini-2024-09-12", "codex-mini-latest"},
	}
	for pool, models := range groups {
		for _, model := range models {
			t.Run(model, func(t *testing.T) {
				c := ledgerConfig(t)
				c.Models = map[string]Model{model: {Pool: pool}}
				require.NoError(t, c.validate())
				other := "large"
				if pool == "large" {
					other = "small"
				}
				c.Models[model] = Model{Pool: other}
				require.Error(t, c.validate(), "model group must not be operator-remappable")
			})
		}
	}
}

func TestConfigUsageTierCaps(t *testing.T) {
	for _, tier := range []string{"", "build", "launch", "grow", "Grow", "free", "3"} {
		t.Run("tier="+tier, func(t *testing.T) {
			c := ledgerConfig(t)
			raw, err := json.Marshal(map[string]any{"usage_tier": tier})
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &c))
			c.LargeDailyTokens, c.SmallDailyTokens = 1000000, 10000000
			if tier == "launch" || tier == "grow" {
				require.NoError(t, c.validate())
			} else {
				require.Error(t, c.validate(), "Build, omitted or unknown tiers must not receive the larger allowances")
			}
			if tier == "" || tier == "build" {
				c.LargeDailyTokens, c.SmallDailyTokens = 250000, 2500000
				require.NoError(t, c.validate())
			}
		})
	}
}
