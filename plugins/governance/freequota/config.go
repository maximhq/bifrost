// Package freequota implements strict, opt-in OpenAI complimentary-token admission.
package freequota

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

type Model struct {
	Pool string `json:"pool"`
	// This must bound the model's entire accepted input, not a desired client
	// limit. It is used only for Chat, which has no exact preflight counter.
	ChatInputCeiling int64 `json:"verified_chat_input_ceiling_tokens,omitempty"`
}

type Config struct {
	// UsageTier is the organization's verified OpenAI usage tier: "build",
	// "launch" or "grow". Omitted is conservatively treated as "build", never
	// the larger Launch/Grow offer.
	UsageTier          string           `json:"usage_tier,omitempty"`
	EnrollmentVerified bool             `json:"enrollment_verified"`
	ExclusiveTraffic   bool             `json:"exclusive_organization_traffic"`
	OrganizationID     string           `json:"organization_id"`
	ProjectID          string           `json:"project_id,omitempty"`
	AllowedKeyIDs      []string         `json:"allowed_key_ids"`
	DatabasePath       string           `json:"database_path"`
	StartAtUTC         time.Time        `json:"start_at_utc"`
	LargeDailyTokens   int64            `json:"large_daily_tokens"`
	SmallDailyTokens   int64            `json:"small_daily_tokens"`
	MaxOutputTokens    int64            `json:"max_output_tokens"`
	SafetyTokens       int64            `json:"safety_tokens"`
	Models             map[string]Model `json:"models"`
}

func (c Config) validate() error {
	if !c.EnrollmentVerified {
		return fmt.Errorf("free-only requires verified enrollment")
	}
	if !c.ExclusiveTraffic {
		return fmt.Errorf("free-only requires exclusive organization traffic")
	}
	if strings.TrimSpace(c.OrganizationID) == "" || !filepath.IsAbs(c.DatabasePath) {
		return fmt.Errorf("free-only requires organization_id and an absolute database_path")
	}
	if len(c.AllowedKeyIDs) == 0 || len(c.Models) == 0 {
		return fmt.Errorf("free-only requires explicit key and model allowlists")
	}
	keys := map[string]bool{}
	for _, k := range c.AllowedKeyIDs {
		if k == "" || k == "*" || keys[k] {
			return fmt.Errorf("invalid free-only key allowlist")
		}
		keys[k] = true
	}
	if c.StartAtUTC.IsZero() || !c.StartAtUTC.Equal(c.StartAtUTC.UTC().Truncate(24*time.Hour)) {
		return fmt.Errorf("free-only start_at_utc must be a UTC midnight")
	}
	// Build: 250K / 2.5M daily tokens. Launch and Grow: 1M / 10M.
	largeMax, smallMax := int64(250000), int64(2500000)
	switch c.UsageTier {
	case "", "build":
	case "launch", "grow":
		largeMax, smallMax = 1000000, 10000000
	default:
		return fmt.Errorf("invalid verified usage tier %q", c.UsageTier)
	}
	if c.LargeDailyTokens <= 0 || c.LargeDailyTokens > largeMax || c.SmallDailyTokens <= 0 || c.SmallDailyTokens > smallMax {
		return fmt.Errorf("invalid complimentary token limits")
	}
	if c.MaxOutputTokens <= 0 || c.MaxOutputTokens > 1000000 || c.SafetyTokens < 0 || c.SafetyTokens > 1000000 {
		return fmt.Errorf("invalid free-only output limit or safety reserve")
	}
	for id, m := range c.Models {
		pool, eligible := modelPool(id)
		if !eligible || pool != m.Pool {
			return fmt.Errorf("unverified, retired or incorrectly grouped free-only model %q", id)
		}
		if strings.TrimSpace(id) == "" || strings.ContainsAny(id, "*/") || (m.Pool != "large" && m.Pool != "small") || m.ChatInputCeiling < 0 || m.ChatInputCeiling > 100000000 {
			return fmt.Errorf("invalid free-only model policy for %q", id)
		}
	}
	return nil
}
