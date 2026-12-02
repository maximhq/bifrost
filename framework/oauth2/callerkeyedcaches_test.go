package oauth2

import (
	"context"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/stretchr/testify/require"
)

// TestCrossAppAccessGrantsLeaveWithTheirUser checks the Cross App Access grants row of the
// caller-keyed cache contract: the user's caller label, which a removal or access change of the user
// drops, reaches the grants held for the user on every client and keeps another user's.
func TestCrossAppAccessGrantsLeaveWithTheirUser(t *testing.T) {
	t.Run("Cross App Access grants", func(t *testing.T) {
		live := testLiveStore(t)
		provider, err := NewOAuth2Provider(newCountingConfigStore(), live, bifrost.NewDefaultLogger(schemas.LogLevelError))
		require.NoError(t, err)
		hold := func(key idjagGrantKey) {
			_, err := provider.idjagGrants.issue(context.Background(), key, func() (*idjagGrant, error) {
				return &idjagGrant{assertion: "assertion", expiresAt: time.Now().Add(time.Hour)}, nil
			})
			require.NoError(t, err)
		}
		hold(idjagGrantKey{kind: schemas.TokenExchangeTargetMCPClient, userID: "alice", id: "mcp-1"})
		hold(idjagGrantKey{kind: schemas.TokenExchangeTargetMCPClient, userID: "alice", id: "mcp-2"})
		hold(idjagGrantKey{kind: schemas.TokenExchangeTargetMCPClient, userID: "bob", id: "mcp-1"})

		live.DeleteByLabel(registry.CallerLabel(schemas.MCPAuthModeUser, "alice"))

		for _, client := range []string{"mcp-1", "mcp-2"} {
			_, held := provider.idjagGrants.load(idjagGrantKey{kind: schemas.TokenExchangeTargetMCPClient, userID: "alice", id: client})
			require.False(t, held, "the removed user's grant on %s is exchanged again", client)
		}
		_, held := provider.idjagGrants.load(idjagGrantKey{kind: schemas.TokenExchangeTargetMCPClient, userID: "bob", id: "mcp-1"})
		require.True(t, held, "another user's grant stays")
	})
}
