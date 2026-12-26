package governance

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newStandaloneStore is a governance store over an empty live store with a database, so a test
// can add limits with putLimit.
func newStandaloneStore(tb testing.TB) *LocalGovernanceStore {
	tb.Helper()
	h := newLiveHarness(tb, nil, nil)
	store, err := NewLocalGovernanceStore(context.Background(), NewMockLogger(), nil, h.live, nil)
	require.NoError(tb, err)
	tb.Cleanup(store.Close)
	return store
}

// TestGetVirtualKeyByID exercises the ID-keyed lookup directly without taking
// the full governance snapshot path.
func TestGetVirtualKeyByID(t *testing.T) {
	vk := &configstoreTables.TableVirtualKey{ID: "vk-id", Name: "test", Value: *schemas.NewSecretVar("sk-bf-test")}
	store, err := newTestGovernanceStore(t, NewMockLogger(), &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	got, found := store.GetVirtualKeyByID(context.Background(), vk.ID)
	require.True(t, found)
	assert.Same(t, storedVirtualKey(t, store, vk.ID), got, "the lookup hands back the live record itself")
	assert.Equal(t, "test", got.Name)

	got, found = store.GetVirtualKeyByID(context.Background(), "missing")
	assert.False(t, found)
	assert.Nil(t, got)
}
