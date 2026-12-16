package server

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/stretchr/testify/require"
)

func TestGovernanceStartupRejectsUnguardedFreeOnlyPolicy(t *testing.T) {
	for _, name := range []string{"disabled", "enterprise", "malformed"} {
		t.Run(name, func(t *testing.T) {
			policy := &registry.Plugin{Name: governance.PluginName, Enabled: true, Config: map[string]any{"openai_free_only": map[string]any{"enrollment_verified": true}}}
			ctx := context.Context(t.Context())
			switch name {
			case "disabled":
				policy.Enabled = false
			case "enterprise":
				ctx = context.WithValue(ctx, schemas.BifrostContextKeyIsEnterprise, true)
			case "malformed":
				policy.Config = map[string]any{"openai_free_only": "invalid policy"}
			}
			config, err := governanceConfigForStartup(ctx, policy)
			require.Error(t, err)
			require.Nil(t, config, "startup must not produce an unguarded governance configuration")
		})
	}
}

// Without an explicit openai_free_only block, startup builds the same empty
// governance config as before: the guard stays off and nothing becomes fatal.
func TestGovernanceStartupDefaultLeavesFreeOnlyOff(t *testing.T) {
	for name, saved := range map[string]*registry.Plugin{
		"no saved record":       nil,
		"record without policy": {Name: governance.PluginName, Enabled: true, Config: map[string]any{"is_enterprise": false}},
		"disabled record":       {Name: governance.PluginName, Enabled: false},
	} {
		t.Run(name, func(t *testing.T) {
			config, err := governanceConfigForStartup(t.Context(), saved)
			require.NoError(t, err)
			require.Equal(t, &governance.Config{}, config)
		})
	}
}
