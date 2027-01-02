package server

import (
	"context"
	"fmt"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/plugins/governance"
)

// governanceConfigForStartup builds the built-in governance config from the saved
// governance plugin record (nil when none is saved). Governance reads its client
// settings from the live store, so the config is otherwise empty. The free-only
// spending policy lives in that record and must not be discarded here, or a
// restart would silently remove free-only enforcement.
func governanceConfigForStartup(ctx context.Context, saved *registry.Plugin) (*governance.Config, error) {
	config := &governance.Config{}
	if saved == nil || saved.Config == nil {
		return config, nil
	}
	parsed, err := MarshalPluginConfig[governance.Config](saved.Config)
	if err != nil {
		return nil, fmt.Errorf("decode governance policy: %w", err)
	}
	if parsed != nil {
		config.OpenAIFreeOnly = parsed.OpenAIFreeOnly
	}
	if config.OpenAIFreeOnly != nil && (!saved.Enabled || ctx.Value(schemas.BifrostContextKeyIsEnterprise) != nil) {
		return nil, fmt.Errorf("free-only policy requires enabled built-in governance; refusing unguarded startup")
	}
	return config, nil
}
