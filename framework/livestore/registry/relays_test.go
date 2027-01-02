package registry

import (
	"context"
	"errors"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// storedRelay is a relay with a bearer credential and an extra header, named name.
func storedRelay(name string) *schemas.RelayConfig {
	return &schemas.RelayConfig{
		Name: name, BaseURL: "https://" + name + ".example.com",
		Auth:         schemas.RelayAuthConfig{Type: schemas.RelayAuthBearer},
		Credential:   &schemas.RelayCredential{Value: schemas.NewSecretVar("sk-" + name)},
		ExtraHeaders: map[string]schemas.SecretVar{"X-Tenant": *schemas.NewSecretVar("tenant-" + name)},
	}
}

// TestRelaysPageAndByName checks that relay pages walk every relay in name order whatever order
// they were created in, that a record carries the relay as the config store reads it, credential
// and headers included, and that a name with no row is left out.
func TestRelaysPageAndByName(t *testing.T) {
	ctx := context.Background()
	store := newProviderDB(t, nil)
	for _, name := range []string{"gamma", "alpha", "beta"} {
		require.NoError(t, store.CreateRelay(ctx, storedRelay(name), ""))
	}

	var names []string
	after := ""
	for {
		rows, next, err := RelaysPage(ctx, store.DB(), after, 2)
		require.NoError(t, err)
		for _, r := range rows {
			names = append(names, RelayName(r))
		}
		if next == "" {
			break
		}
		after = next
	}
	require.Equal(t, []string{"alpha", "beta", "gamma"}, names)

	rows, err := RelaysByName(ctx, store.DB(), []string{"beta", "gone"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	stored, err := store.GetRelay(ctx, "beta")
	require.NoError(t, err)
	require.Equal(t, *stored, rows[0].Config, "the record is the relay the config store reads")
	require.Equal(t, "sk-beta", rows[0].Config.Credential.Value.GetValue())
	header := rows[0].Config.ExtraHeaders["X-Tenant"]
	require.Equal(t, "tenant-beta", header.GetValue())
}

// requireUnreadable checks that err fails a read because the named relay is stored in a form this
// version cannot read, naming it.
func requireUnreadable(t *testing.T, err error, name string) {
	t.Helper()
	require.ErrorIs(t, err, configstore.ErrConfigUnreadable)
	require.Contains(t, err.Error(), `"`+name+`"`, "the error names the relay")
}

// TestARelayWhoseRoutesDoNotDecodeFailsEveryReadOfIt checks that a relay one of whose route rows
// does not decode fails every page and by-name read that reaches it with
// configstore.ErrConfigUnreadable naming it, as an MCP client, model router or webhook this version
// cannot read does, so a refresh keeps the record it holds; a read that does not reach it loads its
// relays with their routes, and a route read that fails for any other reason fails with that error.
func TestARelayWhoseRoutesDoNotDecodeFailsEveryReadOfIt(t *testing.T) {
	ctx := context.Background()
	store := newProviderDB(t, nil)
	for _, name := range []string{"alpha", "beta", "gamma"} {
		relay := storedRelay(name)
		relay.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/search"}}
		require.NoError(t, store.CreateRelay(ctx, relay, ""))
	}
	require.NoError(t, store.DB().Model(&tables.TableRelayRoute{}).Where("relay_name = ?", "beta").UpdateColumn("usage", gorm.Expr("?", "not json")).Error)

	for _, limit := range []int{1, 2, 10} {
		after := ""
		var err error
		for {
			var rows []*Relay
			var next string
			rows, next, err = RelaysPage(ctx, store.DB(), after, limit)
			if err != nil || next == "" || len(rows) == 0 {
				break
			}
			after = next
		}
		requireUnreadable(t, err, "beta")
	}
	_, err := RelaysByName(ctx, store.DB(), []string{"alpha", "beta"})
	requireUnreadable(t, err, "beta")

	rows, err := RelaysByName(ctx, store.DB(), []string{"alpha", "gamma"})
	require.NoError(t, err, "a read that does not reach the relay loads the others")
	require.Len(t, rows, 2)
	for _, r := range rows {
		require.Len(t, r.Config.Routes, 1, "%s keeps its routes", RelayName(r))
	}

	failing := errors.New("database is closed")
	require.NoError(t, store.DB().Callback().Query().Before("gorm:query").Register("test:route_reads_fail", func(tx *gorm.DB) {
		if tx.Statement.Table == "config_relay_routes" {
			_ = tx.AddError(failing)
		}
	}))
	_, err = RelaysByName(ctx, store.DB(), []string{"alpha", "beta"})
	require.ErrorIs(t, err, failing, "a route read the database cannot answer fails the read with its error")
	require.NotErrorIs(t, err, configstore.ErrConfigUnreadable)
	_, _, err = RelaysPage(ctx, store.DB(), "", 10)
	require.ErrorIs(t, err, failing, "a route read the database cannot answer fails the page with its error")
}

// TestARelayStoredUnreadableFailsEveryReadOfIt checks that a relay whose stored config does not
// decode and one whose stored headers do not decode each fail every page and by-name read that
// reaches them with configstore.ErrConfigUnreadable naming them, while a read that reaches neither
// loads.
func TestARelayStoredUnreadableFailsEveryReadOfIt(t *testing.T) {
	ctx := context.Background()
	store := newProviderDB(t, nil)
	for _, name := range []string{"alpha", "beta", "delta", "gamma"} {
		require.NoError(t, store.CreateRelay(ctx, storedRelay(name), ""))
	}
	require.NoError(t, store.DB().Model(&tables.TableRelay{}).Where("name = ?", "beta").UpdateColumn("config_json", "not json").Error)
	require.NoError(t, store.DB().Model(&tables.TableRelay{}).Where("name = ?", "delta").UpdateColumn("extra_headers_json", "not json").Error)

	_, _, err := RelaysPage(ctx, store.DB(), "", 10)
	requireUnreadable(t, err, "beta")
	_, _, err = RelaysPage(ctx, store.DB(), "beta", 10)
	requireUnreadable(t, err, "delta")
	_, err = RelaysByName(ctx, store.DB(), []string{"alpha", "delta"})
	requireUnreadable(t, err, "delta")

	rows, err := RelaysByName(ctx, store.DB(), []string{"alpha", "gamma"})
	require.NoError(t, err, "a read that reaches no unreadable relay loads")
	require.Len(t, rows, 2)
}
