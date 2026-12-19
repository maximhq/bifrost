package registry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
)

// Relay is one saved relay, keyed by its ID, as its row stores it: where it sends calls, how it
// authenticates and what it charges, with its secrets decrypted. Its name, which the gateway serves
// it under and a rename changes, is a unique index (RelayByName). Records are shared: readers never
// change them. A relay stored in a form this version cannot read (a secret that does not decrypt, a
// config, header or route that does not decode) fails every read of it with
// configstore.ErrConfigUnreadable naming it: the boot load and a refresh of the whole kind fail, and
// a refresh of it by ID fails and keeps its record.
type Relay struct {
	Config schemas.RelayConfig
}

// RelayByName is the unique index of relays by name, the segment the gateway serves a relay under.
const RelayByName = "name"

// RelayID is a relay record's primary key: the relay's ID, which a relay created again under a
// deleted relay's name does not share.
func RelayID(r *Relay) string { return r.Config.ID }

// RelayName is a relay record's key in RelayByName.
func RelayName(r *Relay) string { return r.Config.Name }

// RelaysPage reads up to limit relays whose ID sorts after the cursor, in ID order, and returns the
// next cursor, "" after the last page. A relay this version cannot read fails the read.
func RelaysPage(ctx context.Context, db *gorm.DB, after string, limit int) ([]*Relay, string, error) {
	recs, err := readRelays(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where("id > ?", after).Order("id").Limit(limit) })
	if err != nil || len(recs) < limit {
		return recs, "", err
	}
	return recs, recs[len(recs)-1].Config.ID, nil
}

// RelaysByID reads the relays with these IDs; an ID with no row is left out, and a relay this
// version cannot read fails the read, as reading it from the config store does.
func RelaysByID(ctx context.Context, db *gorm.DB, ids []string) ([]*Relay, error) {
	return readRelays(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where(queryscope.InStrings(q, "id", ids)) })
}

// readRelays reads the relays where selects, with their routes, building each record as the config
// store's GetRelay does: the row's AfterFind decrypts its secrets and decodes its headers, and
// ToConfig rebuilds the config. The rows are read without their hooks, so a relay that does not
// decrypt or decode fails the read naming it, with configstore.ErrConfigUnreadable, rather than with
// the bare error the hook would give.
func readRelays(ctx context.Context, db *gorm.DB, where func(*gorm.DB) *gorm.DB) ([]*Relay, error) {
	var rows []tables.TableRelay
	if err := where(db.WithContext(ctx).Session(&gorm.Session{SkipHooks: true})).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	ids := make([]string, len(rows))
	names := make(map[string]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
		names[rows[i].ID] = rows[i].Name
	}
	routes, err := relayRoutesOf(ctx, db, ids, names)
	if err != nil {
		return nil, err
	}
	out := make([]*Relay, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		row.Routes = routes[row.ID]
		err := row.AfterFind(nil)
		var cfg *schemas.RelayConfig
		if err == nil {
			cfg, err = row.ToConfig()
		}
		if err != nil {
			return nil, unreadableRelay(row.Name, err)
		}
		out = append(out, &Relay{Config: *cfg})
	}
	return out, nil
}

// relayRoutesOf reads the routes of the relays with these IDs, by relay ID, as the config store's
// reads do; names gives each relay's name by ID. A route row that does not decode fails the read of
// every route it is read with, so the routes are then read relay by relay to name the relay whose
// routes do not decode; any other failure fails the read with its own error.
func relayRoutesOf(ctx context.Context, db *gorm.DB, ids []string, names map[string]string) (map[string][]tables.TableRelayRoute, error) {
	routes, err := configstore.LoadRelayRoutes(db.WithContext(ctx), ids)
	if err == nil || !isDecodeError(err) {
		return routes, err
	}
	for _, id := range ids {
		if _, err := configstore.LoadRelayRoutes(db.WithContext(ctx), []string{id}); err != nil {
			if isDecodeError(err) {
				return nil, unreadableRelay(names[id], err)
			}
			return nil, err
		}
	}
	return nil, err
}

// unreadableRelay is the error a read fails with for a relay stored in a form this version cannot
// read, naming it.
func unreadableRelay(name string, err error) error {
	return fmt.Errorf("relay %q: %w: %w", name, configstore.ErrConfigUnreadable, err)
}

// isDecodeError reports whether err is a stored JSON value that does not decode, which the database
// answering again does not change, rather than a failed read.
func isDecodeError(err error) bool {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	return errors.As(err, &syntaxErr) || errors.As(err, &typeErr)
}

// RelayRoute is one route of a saved relay, as its config_relay_routes row names it: the ID of the
// relay it belongs to and its own ID. The relay's record holds the route itself (Relay.Config.Routes); this record
// is what a grant naming the route links to, so an edit that drops the route, which prunes it from
// those grants, re-reads their holders.
type RelayRoute struct {
	Relay string // the parent's ID: config_relay_routes.relay_id
	ID    string // config_relay_routes.id, unique within its relay
}

// RelayRouteKey is the primary key of the route id of the relay relayID: the table's key is the
// pair, since a route ID is unique only within its relay.
func RelayRouteKey(relayID, id string) string { return relayID + "\x00" + id }

// RelayRouteID is a relay route record's primary key (RelayRouteKey).
func RelayRouteID(r *RelayRoute) string { return RelayRouteKey(r.Relay, r.ID) }

// RelayRouteRelay is the ID of the relay a route belongs to, its parent.
func RelayRouteRelay(r *RelayRoute) string { return r.Relay }

// RelayRoutesPage reads up to limit routes whose key sorts after the cursor, in relay and ID
// order, and returns the next cursor, "" after the last page.
func RelayRoutesPage(ctx context.Context, db *gorm.DB, after string, limit int) ([]*RelayRoute, string, error) {
	relay, id, _ := strings.Cut(after, "\x00")
	recs, err := readRelayRoutes(ctx, db, func(q *gorm.DB) *gorm.DB {
		return q.Where("relay_id > ? OR (relay_id = ? AND id > ?)", relay, relay, id).Order("relay_id").Order("id").Limit(limit)
	})
	if err != nil || len(recs) < limit {
		return recs, "", err
	}
	return recs, RelayRouteID(recs[len(recs)-1]), nil
}

// RelayRoutesByID reads the routes with these keys (RelayRouteKey); a key with no row is left
// out. It reads every route of the relays the keys name and keeps the ones asked for.
func RelayRoutesByID(ctx context.Context, db *gorm.DB, keys []string) ([]*RelayRoute, error) {
	want := make(map[string]struct{}, len(keys))
	relays := make([]string, 0, len(keys))
	for _, key := range keys {
		relay, _, ok := strings.Cut(key, "\x00")
		if !ok {
			continue
		}
		want[key] = struct{}{}
		relays = append(relays, relay)
	}
	if len(relays) == 0 {
		return nil, nil
	}
	recs, err := RelayRoutesByRelays(ctx, db, relays)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(recs, func(r *RelayRoute) bool {
		_, ok := want[RelayRouteID(r)]
		return !ok
	}), nil
}

// RelayRoutesByRelays reads every route of the relays with these IDs.
func RelayRoutesByRelays(ctx context.Context, db *gorm.DB, relays []string) ([]*RelayRoute, error) {
	return readRelayRoutes(ctx, db, func(q *gorm.DB) *gorm.DB {
		return q.Where(queryscope.InStrings(q, "relay_id", relays)).Order("relay_id").Order("id")
	})
}

// readRelayRoutes reads the relay ID and route ID of the route rows where selects.
func readRelayRoutes(ctx context.Context, db *gorm.DB, where func(*gorm.DB) *gorm.DB) ([]*RelayRoute, error) {
	var rows []tables.TableRelayRoute
	if err := where(db.WithContext(ctx).Model(&tables.TableRelayRoute{}).Select("relay_id", "id")).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*RelayRoute, len(rows))
	for i := range rows {
		out[i] = &RelayRoute{Relay: rows[i].RelayID, ID: rows[i].ID}
	}
	return out, nil
}
