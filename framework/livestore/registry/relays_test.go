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

// createRelays creates a stored relay for each name and returns each relay's ID by name.
func createRelays(t *testing.T, store configstore.ConfigStore, names ...string) map[string]string {
	t.Helper()
	ids := make(map[string]string, len(names))
	for _, name := range names {
		relay := storedRelay(name)
		require.NoError(t, store.CreateRelay(context.Background(), relay, ""))
		require.NotEmpty(t, relay.ID, "a created relay has an ID")
		ids[name] = relay.ID
	}
	return ids
}

// TestRelaysPageAndByID checks that relay pages walk every relay once in ID order, that a record is
// keyed by the relay's ID and carries the relay as the config store reads it, credential and headers
// included, and that an ID with no row is left out.
func TestRelaysPageAndByID(t *testing.T) {
	ctx := context.Background()
	store := newProviderDB(t, nil)
	ids := createRelays(t, store, "gamma", "alpha", "beta")

	var seen []string
	after := ""
	for {
		rows, next, err := RelaysPage(ctx, store.DB(), after, 2)
		require.NoError(t, err)
		for _, r := range rows {
			require.Equal(t, ids[RelayName(r)], RelayID(r), "the record is keyed by the relay's ID")
			seen = append(seen, RelayID(r))
		}
		if next == "" {
			break
		}
		after = next
	}
	require.IsIncreasing(t, seen, "pages walk the relays in ID order")
	require.ElementsMatch(t, []string{ids["alpha"], ids["beta"], ids["gamma"]}, seen)

	rows, err := RelaysByID(ctx, store.DB(), []string{ids["beta"], "gone"})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	stored, err := store.GetRelay(ctx, ids["beta"])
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
	ids := map[string]string{}
	for _, name := range []string{"alpha", "beta", "gamma"} {
		relay := storedRelay(name)
		relay.Routes = []schemas.RelayRouteConfig{{Method: "POST", Path: "/search"}}
		require.NoError(t, store.CreateRelay(ctx, relay, ""))
		ids[name] = relay.ID
	}
	require.NoError(t, store.DB().Model(&tables.TableRelayRoute{}).Where("relay_id = ?", ids["beta"]).UpdateColumn("usage", gorm.Expr("?", "not json")).Error)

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
	_, err := RelaysByID(ctx, store.DB(), []string{ids["alpha"], ids["beta"]})
	requireUnreadable(t, err, "beta")

	rows, err := RelaysByID(ctx, store.DB(), []string{ids["alpha"], ids["gamma"]})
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
	_, err = RelaysByID(ctx, store.DB(), []string{ids["alpha"], ids["beta"]})
	require.ErrorIs(t, err, failing, "a route read the database cannot answer fails the read with its error")
	require.NotErrorIs(t, err, configstore.ErrConfigUnreadable)
	_, _, err = RelaysPage(ctx, store.DB(), "", 10)
	require.ErrorIs(t, err, failing, "a route read the database cannot answer fails the page with its error")
}

// TestARelayStoredUnreadableFailsEveryReadOfIt checks that a relay whose stored config does not
// decode and one whose stored headers do not decode each fail every page and by-ID read that
// reaches them with configstore.ErrConfigUnreadable naming them, while a read that reaches neither
// loads.
func TestARelayStoredUnreadableFailsEveryReadOfIt(t *testing.T) {
	ctx := context.Background()
	store := newProviderDB(t, nil)
	ids := createRelays(t, store, "alpha", "beta", "delta", "gamma")
	require.NoError(t, store.DB().Model(&tables.TableRelay{}).Where("name = ?", "beta").UpdateColumn("config_json", "not json").Error)
	require.NoError(t, store.DB().Model(&tables.TableRelay{}).Where("name = ?", "delta").UpdateColumn("extra_headers_json", "not json").Error)

	for _, name := range []string{"beta", "delta"} {
		// A page that starts just before the relay reaches it first.
		_, _, err := RelaysPage(ctx, store.DB(), "", 10)
		require.ErrorIs(t, err, configstore.ErrConfigUnreadable)
		before := ids[name][:len(ids[name])-1]
		_, _, err = RelaysPage(ctx, store.DB(), before, 1)
		requireUnreadable(t, err, name)
		_, err = RelaysByID(ctx, store.DB(), []string{ids["alpha"], ids[name]})
		requireUnreadable(t, err, name)
	}

	rows, err := RelaysByID(ctx, store.DB(), []string{ids["alpha"], ids["gamma"]})
	require.NoError(t, err, "a read that reaches no unreadable relay loads")
	require.Len(t, rows, 2)
}
