package registry

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

// TestSettingsReadsLoadTheStoredValueAsTheOneRecord checks that a settings kind's Page and ByID
// reads return the stored value under SettingsID, on the first page only and only for that ID.
func TestSettingsReadsLoadTheStoredValueAsTheOneRecord(t *testing.T) {
	ctx := context.Background()
	store := newProviderDB(t, nil)
	require.NoError(t, store.UpdateClientConfig(ctx, &configstore.ClientConfig{LogRetentionDays: 7, AllowedOrigins: []string{"https://a.example"}}))

	page := SettingsPage(ReadClientSettings)
	recs, next, err := page(ctx, store.DB(), "", 10)
	require.NoError(t, err)
	require.Empty(t, next)
	require.Len(t, recs, 1)
	require.Equal(t, SettingsID, SettingsRecordID(recs[0]))
	require.Equal(t, 7, recs[0].LogRetentionDays)
	require.Equal(t, []string{"https://a.example"}, recs[0].AllowedOrigins)

	recs, _, err = page(ctx, store.DB(), SettingsID, 10)
	require.NoError(t, err)
	require.Empty(t, recs, "the one record is on the first page only")

	byID := SettingsByID(ReadClientSettings)
	recs, err = byID(ctx, store.DB(), []string{"other"})
	require.NoError(t, err)
	require.Empty(t, recs, "an ID other than SettingsID names no settings record")
	recs, err = byID(ctx, store.DB(), []string{SettingsID})
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, 7, recs[0].LogRetentionDays)
}

// TestSettingsReadsFindNoRecordWhenNothingIsStored checks that a settings kind with nothing stored
// has no record, rather than one the loader invents: the loader reads, it never writes.
func TestSettingsReadsFindNoRecordWhenNothingIsStored(t *testing.T) {
	ctx := context.Background()
	store := newProviderDB(t, nil)
	for name, recs := range map[string]func() (int, error){
		"client": func() (int, error) {
			r, err := SettingsByID(ReadClientSettings)(ctx, store.DB(), []string{SettingsID})
			return len(r), err
		},
		"framework": func() (int, error) {
			r, err := SettingsByID(ReadFrameworkSettings)(ctx, store.DB(), []string{SettingsID})
			return len(r), err
		},
		"proxy": func() (int, error) {
			r, err := SettingsByID(ReadProxySettings)(ctx, store.DB(), []string{SettingsID})
			return len(r), err
		},
		"auth": func() (int, error) {
			r, err := SettingsByID(ReadAuthSettings)(ctx, store.DB(), []string{SettingsID})
			return len(r), err
		},
		"complexity": func() (int, error) {
			r, err := SettingsByID(ReadComplexitySettings)(ctx, store.DB(), []string{SettingsID})
			return len(r), err
		},
	} {
		n, err := recs()
		require.NoError(t, err, name)
		require.Zero(t, n, name)
	}
	stored, err := store.GetClientConfig(ctx)
	require.NoError(t, err)
	require.Nil(t, stored, "reading the settings wrote no client config row")
}

// TestProxySettingsLoadAnUnreadableProxyAsNone checks that a stored proxy that does not decode loads
// as no proxy, so the load does not fail, while a refresh and the config store's own read report it.
func TestProxySettingsLoadAnUnreadableProxyAsNone(t *testing.T) {
	ctx := context.Background()
	store := newProviderDB(t, nil)
	require.NoError(t, store.UpdateConfig(ctx, &tables.TableGovernanceConfig{Key: tables.ConfigProxyKey, Value: "{not json"}))

	_, err := store.GetProxyConfig(ctx)
	require.ErrorIs(t, err, configstore.ErrConfigUnreadable)

	recs, _, err := SettingsPage(ReadProxySettings)(ctx, store.DB(), "", 1)
	require.NoError(t, err)
	require.Empty(t, recs)
	_, err = SettingsByID(ReadProxySettings)(ctx, store.DB(), []string{SettingsID})
	require.ErrorIs(t, err, configstore.ErrConfigUnreadable)
}

// TestAuthSettingsReadTheThreeRowsAsOneRecord checks that the auth settings record is built from
// the username, password and enabled rows together.
func TestAuthSettingsReadTheThreeRowsAsOneRecord(t *testing.T) {
	ctx := context.Background()
	store := newProviderDB(t, nil)
	require.NoError(t, store.UpdateAuthConfig(ctx, &configstore.AuthConfig{
		AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: schemas.NewSecretVar("hash"), IsEnabled: true,
	}))

	recs, err := SettingsByID(ReadAuthSettings)(ctx, store.DB(), []string{SettingsID})
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, "admin", recs[0].AdminUserName.GetValue())
	require.Equal(t, "hash", recs[0].AdminPassword.GetValue())
	require.True(t, recs[0].IsEnabled)
}
