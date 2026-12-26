package tables

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestAModelConfigHasAScopeSomebodyRegistered checks a scope is one a model config can have once a build registers it, and
// refused before.
func TestAModelConfigHasAScopeSomebodyRegistered(t *testing.T) {
	mc := &TableModelConfig{ID: "mc", ModelName: "gpt-4o", Scope: "guild", ScopeID: new("g")}
	require.ErrorContains(t, mc.BeforeSave(nil), `invalid scope "guild"`)
	RegisterModelConfigScope("guild")
	require.NoError(t, mc.BeforeSave(nil))
}
