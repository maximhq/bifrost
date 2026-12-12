package bifrost

import (
	_ "embed"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

//go:embed version
var coreVersion string

// runtimeVersion returns the hosting application's version or the core library version.
func runtimeVersion(ctx *schemas.BifrostContext) string {
	if ctx != nil {
		if version, ok := ctx.Value(schemas.BifrostContextKeyRuntimeVersion).(string); ok && strings.TrimSpace(version) != "" {
			return version
		}
	}
	return strings.TrimSpace(coreVersion)
}
