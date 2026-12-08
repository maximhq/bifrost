package mcp

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// heldRecord returns the record the manager's entry for id was built from, or nil when it holds none.
func heldRecord(m *MCPManager, id string) *schemas.MCPClientConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if entry, ok := m.clientMap[id]; ok {
		return entry.dialed
	}
	return nil
}

// TestReloadClient_FollowsTheAccount pins that ReloadClient adds a client the manager does not hold,
// edits a held one, removes a held one the account no longer serves, and leaves alone one neither
// held nor served. The client is disabled, so it is held without a connection.
func TestReloadClient_FollowsTheAccount(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, nil, nil)
	record := &schemas.MCPClientConfig{
		ID:               "docs-id",
		Name:             "docs",
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://127.0.0.1:0/mcp"),
		Disabled:         true,
	}
	accountOf(m).set(record)
	require.NoError(t, m.ReloadClient(context.Background(), "docs-id"))
	require.NotNil(t, heldRecord(m, "docs-id"), "a served client the manager did not hold is added")

	edited := *record
	edited.Name = "docsrenamed"
	accountOf(m).set(&edited)
	require.NoError(t, m.ReloadClient(context.Background(), "docs-id"))
	assert.Equal(t, "docsrenamed", heldRecord(m, "docs-id").Name, "a held client is edited to the record the account serves")

	accountOf(m).remove("docs-id")
	require.NoError(t, m.ReloadClient(context.Background(), "docs-id"))
	assert.Nil(t, heldRecord(m, "docs-id"), "a held client the account no longer serves is removed")

	require.NoError(t, m.ReloadClient(context.Background(), "docs-id"), "a client neither held nor served is left alone")
}

// TestReloadClient_KeepsAClientReAddedAfterItsReadMissed pins that a reload whose read found no
// record leaves a client that another reload added between that read and the manager's lock: the
// record is read again under the lock, and the client the account serves again stays.
func TestReloadClient_KeepsAClientReAddedAfterItsReadMissed(t *testing.T) {
	ctx := context.Background()
	m := NewMCPManager(ctx, schemas.MCPConfig{}, newTestAccount(), nil, nil, nil)
	record := &schemas.MCPClientConfig{
		ID:               "docs-id",
		Name:             "docs",
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://127.0.0.1:0/mcp"),
		Disabled:         true,
	}
	account := accountOf(m)
	require.NoError(t, addClient(ctx, m, record))
	account.remove("docs-id")
	var fired atomic.Bool
	account.setAfterRead(func(string) {
		if fired.CompareAndSwap(false, true) {
			// The first reload's read has missed; the record is created again and its own
			// reload runs to the end before the first reload goes on.
			account.set(record)
			require.NoError(t, m.ReloadClient(ctx, "docs-id"))
		}
	})
	require.NoError(t, m.ReloadClient(ctx, "docs-id"))
	assert.NotNil(t, heldRecord(m, "docs-id"), "the client the account serves again is kept")
}

// TestUpdateClient_ARecordAddClientRefusesKeepsTheHeldClient pins that an edit is held to the check
// AddClient runs: a per_user_headers client whose record loses its per-user header keys is refused,
// and the client keeps the record it was built from.
func TestUpdateClient_ARecordAddClientRefusesKeepsTheHeldClient(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, nil, nil)
	record := &schemas.MCPClientConfig{
		ID:                "per-user-id",
		Name:              "peruser",
		AuthType:          schemas.MCPAuthTypePerUserHeaders,
		ConnectionType:    schemas.MCPConnectionTypeHTTP,
		ConnectionString:  schemas.NewSecretVar("http://127.0.0.1:0/mcp"),
		PerUserHeaderKeys: []string{"x-api-key"},
		Disabled:          true,
	}
	require.NoError(t, addClient(context.Background(), m, record))

	err := editClient(m, "per-user-id", func(c *schemas.MCPClientConfig) {
		c.PerUserHeaderKeys = nil
		c.Name = "peruseredited"
	})
	require.ErrorContains(t, err, "per_user_header_keys is required")
	held := heldRecord(m, "per-user-id")
	require.NotNil(t, held)
	assert.Equal(t, "peruser", held.Name, "a refused edit keeps the client's previous record")
	assert.Equal(t, []string{"x-api-key"}, held.PerUserHeaderKeys)
}
