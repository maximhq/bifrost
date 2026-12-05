package oauth2

import (
	"context"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// TestCrossAppAccessGrantsLeaveWithTheirUser checks the Cross App Access grants row of the
// caller-keyed cache contract: removing a user's tokens, as a removal or access change of the user
// does, drops the grants held for the user on every client and keeps another user's.
func TestCrossAppAccessGrantsLeaveWithTheirUser(t *testing.T) {
	t.Run("Cross App Access grants", func(t *testing.T) {
		provider := newCachingProvider(t, newCountingConfigStore(), bifrost.NewDefaultLogger(schemas.LogLevelError))
		hold := func(key idjagGrantKey) {
			_, err := provider.idjagGrants.issue(context.Background(), key, func() (*idjagGrant, error) {
				return &idjagGrant{assertion: "assertion", expiresAt: time.Now().Add(time.Hour)}, nil
			})
			require.NoError(t, err)
		}
		hold(idjagGrantKey{userID: "alice", clientID: "mcp-1"})
		hold(idjagGrantKey{userID: "alice", clientID: "mcp-2"})
		hold(idjagGrantKey{userID: "bob", clientID: "mcp-1"})

		provider.EvictUserTokensByUser("alice")

		for _, client := range []string{"mcp-1", "mcp-2"} {
			_, held := provider.idjagGrants.load(idjagGrantKey{userID: "alice", clientID: client})
			require.False(t, held, "the removed user's grant on %s is exchanged again", client)
		}
		_, held := provider.idjagGrants.load(idjagGrantKey{userID: "bob", clientID: "mcp-1"})
		require.True(t, held, "another user's grant stays")
	})
}
