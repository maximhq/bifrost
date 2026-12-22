package configstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrRelayExists is returned when creating or renaming a relay to a name another relay has.
var ErrRelayExists = errors.New("relay already exists")

// LoadRelayRoutes reads the route rows of the relays with the given IDs, or of every relay when
// relayIDs is nil, grouped by relay ID in stored order. A row of the config_relays table carries no
// routes; every read of a relay sets its Routes from this before TableRelay.ToConfig.
func LoadRelayRoutes(db *gorm.DB, relayIDs []string) (map[string][]tables.TableRelayRoute, error) {
	var routes []tables.TableRelayRoute
	query := db.Order("created_at ASC, id ASC")
	if relayIDs != nil {
		query = query.Where("relay_id IN ?", relayIDs)
	}
	if err := query.Find(&routes).Error; err != nil {
		return nil, err
	}
	out := make(map[string][]tables.TableRelayRoute)
	for _, route := range routes {
		out[route.RelayID] = append(out[route.RelayID], route)
	}
	return out, nil
}

// RelayGrantTable names a table of relay grants: rows keyed by holderColumn and relay_id, with a
// routes column holding the granted route IDs.
type RelayGrantTable struct {
	Table        string
	HolderColumn string
}

// RegisterRelayGrantTable adds a grant table whose route lists a relay edit prunes, in the same
// transaction as the edit, when it removes routes. Virtual-key grants are always pruned; a build
// with other holders of relay grants registers their tables at startup.
func (s *RDBConfigStore) RegisterRelayGrantTable(table RelayGrantTable) {
	s.relayGrantTablesMu.Lock()
	defer s.relayGrantTablesMu.Unlock()
	if !slices.Contains(s.relayGrantTables, table) {
		s.relayGrantTables = append(s.relayGrantTables, table)
	}
}

// grantTables lists every relay grant table a relay edit prunes: virtual keys, then any registered.
func (s *RDBConfigStore) grantTables() []RelayGrantTable {
	s.relayGrantTablesMu.RLock()
	defer s.relayGrantTablesMu.RUnlock()
	return append([]RelayGrantTable{{Table: tables.TableVirtualKeyRelayGrant{}.TableName(), HolderColumn: "virtual_key_id"}}, s.relayGrantTables...)
}

// writeRelayRoutes replaces a relay's route rows with the routes of cfg. IDs config.json leaves out
// are matched to prev by method, path and headers first, and a route that already existed keeps its created_at,
// so its tie-break order survives the edit. New routes get increasing timestamps in the order
// sent. Grants in grantTables lose the IDs of removed routes; an edit that removes none leaves them
// alone. It writes the assigned IDs back into cfg, so the caller sees what was stored.
func writeRelayRoutes(tx *gorm.DB, cfg *schemas.RelayConfig, prev []tables.TableRelayRoute, grantTables []RelayGrantTable) error {
	prevConfigs := make([]schemas.RelayRouteConfig, len(prev))
	createdAt := make(map[string]time.Time, len(prev))
	for i := range prev {
		prevConfigs[i] = prev[i].ToConfig()
		createdAt[prev[i].ID] = prev[i].CreatedAt
	}
	schemas.MatchRelayRouteIDs(prevConfigs, cfg.Routes)
	if err := tx.Where("relay_id = ?", cfg.ID).Delete(&tables.TableRelayRoute{}).Error; err != nil {
		return err
	}
	kept := make([]string, len(cfg.Routes))
	for i, route := range cfg.Routes {
		kept[i] = route.ID
	}
	// Only an edit that removes a route touches grants, so ordinary saves never lock grant rows.
	if slices.ContainsFunc(prev, func(route tables.TableRelayRoute) bool { return !slices.Contains(kept, route.ID) }) {
		for _, grants := range grantTables {
			if _, err := PruneRelayGrantRoutes(tx, grants.Table, grants.HolderColumn, cfg.ID, kept); err != nil {
				return fmt.Errorf("prune relay grants in %s: %w", grants.Table, err)
			}
		}
	}
	if len(cfg.Routes) == 0 {
		return nil
	}
	now := time.Now().UTC()
	// New routes sort after every kept one even when this node's clock is behind the one that
	// stored them, so an added route never jumps ahead in a tie.
	base := now
	for _, at := range createdAt {
		if !at.Before(base) {
			base = at.Add(time.Microsecond)
		}
	}
	rows := make([]tables.TableRelayRoute, len(cfg.Routes))
	for i, route := range cfg.Routes {
		rows[i] = tables.NewTableRelayRoute(cfg.ID, route)
		if at, ok := createdAt[route.ID]; ok {
			rows[i].CreatedAt = at
		} else {
			rows[i].CreatedAt = base.Add(time.Duration(i) * time.Microsecond)
		}
		rows[i].UpdatedAt = now
	}
	// Batched so a relay with many routes stays under the drivers' bind-parameter limits.
	return tx.Omit(clause.Associations).CreateInBatches(&rows, 200).Error
}

// ListRelays loads every endpoint, oldest first, so startup reload and API output are
// stable.
func (s *RDBConfigStore) ListRelays(ctx context.Context) ([]*schemas.RelayConfig, error) {
	db := s.DB().WithContext(ctx)
	var rows []tables.TableRelay
	if err := db.Order("created_at ASC, id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	routes, err := LoadRelayRoutes(db, nil)
	if err != nil {
		return nil, err
	}
	out := make([]*schemas.RelayConfig, 0, len(rows))
	for i := range rows {
		rows[i].Routes = routes[rows[i].ID]
		cfg, err := rows[i].ToConfig()
		if err != nil {
			return nil, err
		}
		out = append(out, cfg)
	}
	return out, nil
}

// GetRelay loads the relay with this ID, ErrNotFound when it does not exist.
func (s *RDBConfigStore) GetRelay(ctx context.Context, id string) (*schemas.RelayConfig, error) {
	db := s.DB().WithContext(ctx)
	var row tables.TableRelay
	if err := db.First(&row, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	routes, err := LoadRelayRoutes(db, []string{row.ID})
	if err != nil {
		return nil, err
	}
	row.Routes = routes[row.ID]
	return row.ToConfig()
}

// CreateRelay persists a new endpoint and its routes under a new ID, whatever ID cfg carries, and
// gives each route without an ID a new one; both are written back into cfg. configHash is set by the
// config.json sync and empty for API writes. A name already taken is ErrRelayExists, also when
// another create takes it after the check, which the database's unique name refuses.
func (s *RDBConfigStore) CreateRelay(ctx context.Context, cfg *schemas.RelayConfig, configHash string) error {
	cfg.ID = uuid.NewString()
	row, err := tables.NewTableRelay(cfg)
	if err != nil {
		return err
	}
	row.ConfigHash = configHash
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&tables.TableRelay{}).Where("name = ?", cfg.Name).Count(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			return fmt.Errorf("%w: %s", ErrRelayExists, cfg.Name)
		}
		if err := tx.Omit(clause.Associations).Create(row).Error; err != nil {
			if errors.Is(s.parseGormError(err), ErrAlreadyExists) {
				return fmt.Errorf("%w: %s", ErrRelayExists, cfg.Name)
			}
			return err
		}
		return writeRelayRoutes(tx, cfg, nil, nil)
	})
}

// UpdateRelay replaces the name, settings and routes of the relay cfg.ID names; ErrNotFound when no
// relay has that ID, and ErrRelayExists when another relay has cfg's name. A route keeps its ID and
// created_at when it is sent back with its ID or matches a stored route's method, path and headers;
// the routes' IDs are written back into cfg. The stored config hash is written only when the caller
// supplies one (the config.json sync); an API edit keeps the stored checkpoint so split-mode
// reconciliation can tell the file has not changed.
func (s *RDBConfigStore) UpdateRelay(ctx context.Context, cfg *schemas.RelayConfig, configHash string) error {
	row, err := tables.NewTableRelay(cfg)
	if err != nil {
		return err
	}
	row.ConfigHash = configHash
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var existing tables.TableRelay
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&existing, "id = ?", cfg.ID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if cfg.Name != existing.Name {
			var count int64
			if err := tx.Model(&tables.TableRelay{}).Where("name = ? AND id <> ?", cfg.Name, existing.ID).Count(&count).Error; err != nil {
				return err
			}
			if count > 0 {
				return fmt.Errorf("%w: %s", ErrRelayExists, cfg.Name)
			}
		}
		row.CreatedAt = existing.CreatedAt
		fields := []string{"name", "description", "config_json", "credential_value", "aws_access_key", "aws_secret_key", "aws_session_token", "aws_region", "aws_role_arn", "aws_external_id", "aws_session_name", "has_aws_credential", "extra_headers_json", "proxy_type", "proxy_url", "proxy_username", "proxy_password", "proxy_ca_cert_pem", "encryption_status", "updated_at"}
		if configHash != "" {
			fields = append(fields, "config_hash")
		}
		if err := tx.Model(row).Select(fields).Updates(row).Error; err != nil {
			if errors.Is(s.parseGormError(err), ErrAlreadyExists) {
				return fmt.Errorf("%w: %s", ErrRelayExists, cfg.Name)
			}
			return err
		}
		prev, err := LoadRelayRoutes(tx, []string{existing.ID})
		if err != nil {
			return err
		}
		return writeRelayRoutes(tx, cfg, prev[existing.ID], s.grantTables())
	})
}

// DeleteRelay removes the relay with this ID, its routes, its grants and its vault-owned secrets;
// ErrNotFound when it does not exist.
func (s *RDBConfigStore) DeleteRelay(ctx context.Context, id string) error {
	return s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// The relay row is locked before its children, in the same order UpdateRelay takes, so the two
		// cannot deadlock. Loading it also lets the vault remove callback see the secrets it owns.
		var row tables.TableRelay
		if err := dbForUpdate(tx).First(&row, "id = ?", id).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if err := tx.Where("relay_id = ?", row.ID).Delete(&tables.TableVirtualKeyRelayGrant{}).Error; err != nil {
			return err
		}
		if err := tx.Where("relay_id = ?", row.ID).Delete(&tables.TableRelayRoute{}).Error; err != nil {
			return err
		}
		return tx.Delete(&row).Error
	})
}

// RelayConfigHash is a stored relay's ID and the config.json hash its row carries.
type RelayConfigHash struct {
	ID   string
	Hash string
}

// GetRelayConfigHashes returns the ID and stored config.json hash of every relay by name, the way
// config.json names relays.
func (s *RDBConfigStore) GetRelayConfigHashes(ctx context.Context) (map[string]RelayConfigHash, error) {
	var rows []tables.TableRelay
	if err := s.DB().WithContext(ctx).Select("id, name, config_hash").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]RelayConfigHash, len(rows))
	for _, row := range rows {
		out[row.Name] = RelayConfigHash{ID: row.ID, Hash: row.ConfigHash}
	}
	return out, nil
}

// ReplaceVirtualKeyRelayGrants sets the exact list of relays a virtual key may call, each with
// the routes it may call, naming each relay by ID. It joins the caller's transaction when given
// one, so a virtual-key create or update commits its grants atomically. Grants are checked for empty
// or duplicate relay IDs, unknown relays, and route IDs that are not routes of their relay before
// any write; an empty list clears the grants. A relay the key keeps keeps its row and only its routes change, as a key's MCP
// configs are updated in place: re-inserting it would wait on a relay row that a concurrent relay
// edit or delete has locked, while that edit or delete waits on this key's grant row.
func (s *RDBConfigStore) ReplaceVirtualKeyRelayGrants(ctx context.Context, virtualKeyID string, grants []tables.TableVirtualKeyRelayGrant, tx ...*gorm.DB) error {
	if len(tx) == 0 || tx[0] == nil {
		return s.DB().WithContext(ctx).Transaction(func(transaction *gorm.DB) error {
			return s.ReplaceVirtualKeyRelayGrants(ctx, virtualKeyID, grants, transaction)
		})
	}
	txDB := tx[0].WithContext(ctx)
	var virtualKey tables.TableVirtualKey
	if err := dbForUpdate(txDB).Select("id").First(&virtualKey, "id = ?", virtualKeyID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	}
	sorted := slices.Clone(grants)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].RelayID < sorted[j].RelayID })
	if err := ValidateRelayGrants(txDB, sorted); err != nil {
		return err
	}
	var held []string
	if err := txDB.Model(&tables.TableVirtualKeyRelayGrant{}).Where("virtual_key_id = ?", virtualKeyID).Pluck("relay_id", &held).Error; err != nil {
		return err
	}
	kept := make([]string, len(sorted))
	for i := range sorted {
		kept[i] = sorted[i].RelayID
	}
	removed := txDB.Where("virtual_key_id = ?", virtualKeyID)
	if len(kept) > 0 {
		removed = removed.Where("relay_id NOT IN ?", kept)
	}
	if err := removed.Delete(&tables.TableVirtualKeyRelayGrant{}).Error; err != nil {
		return err
	}
	now := time.Now().UTC()
	for _, g := range sorted {
		if slices.Contains(held, g.RelayID) {
			encoded, err := sonic.MarshalString(g.Routes)
			if err != nil {
				return err
			}
			updated := txDB.Table(tables.TableVirtualKeyRelayGrant{}.TableName()).Where("virtual_key_id = ? AND relay_id = ?", virtualKeyID, g.RelayID).Update("routes", encoded)
			if updated.Error != nil {
				return updated.Error
			}
			// A relay edit can prune the row after it was read; the grant is then inserted below.
			if updated.RowsAffected > 0 {
				continue
			}
		}
		row := tables.TableVirtualKeyRelayGrant{VirtualKeyID: virtualKeyID, RelayID: g.RelayID, Routes: slices.Clone(g.Routes), CreatedAt: now}
		if err := txDB.Create(&row).Error; err != nil {
			return err
		}
	}
	return nil
}

// ValidateRelayGrants checks a holder's relay grants, which name each relay by ID, against the
// store: every relay is named once and exists, and every route ID is a route of its relay. Errors
// wrap ErrInvalidRelayGrant, so a handler can answer 400. Any holder's grants can be checked, since
// they share these rules.
func ValidateRelayGrants[G tables.RelayGrant](db *gorm.DB, grants []G) error {
	ids := make([]string, 0, len(grants))
	seen := make(map[string]bool, len(grants))
	for _, g := range grants {
		id := g.GetRelayID()
		if id == "" {
			return fmt.Errorf("%w: relay_id cannot be empty", ErrInvalidRelayGrant)
		}
		if seen[id] {
			return fmt.Errorf("%w: duplicate relay_id: %s", ErrInvalidRelayGrant, id)
		}
		seen[id] = true
		if err := tables.ValidateRelayGrantRoutes(g.GetRoutes()); err != nil {
			return fmt.Errorf("%w: relay %s: %w", ErrInvalidRelayGrant, id, err)
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil
	}
	sort.Strings(ids)
	// A plain read, as provider and MCP references are checked: an ID a concurrent edit removes
	// matches nothing.
	var found []string
	if err := db.Model(&tables.TableRelay{}).Where("id IN ?", ids).Order("id").Pluck("id", &found).Error; err != nil {
		return err
	}
	if len(found) != len(ids) {
		return fmt.Errorf("%w: relays were not found: %s", ErrInvalidRelayGrant, strings.Join(missingFrom(ids, found), ", "))
	}
	routeIDs, err := relayRouteIDs(db, ids)
	if err != nil {
		return err
	}
	for _, g := range grants {
		if g.GetRoutes().IsUnrestricted() {
			continue
		}
		for _, route := range g.GetRoutes() {
			if !slices.Contains(routeIDs[g.GetRelayID()], route) {
				return fmt.Errorf("%w: relay %s has no route %s", ErrInvalidRelayGrant, g.GetRelayID(), route)
			}
		}
	}
	return nil
}

// relayRouteIDs returns the route IDs of each relay in relayIDs, by relay ID.
func relayRouteIDs(db *gorm.DB, relayIDs []string) (map[string][]string, error) {
	var rows []tables.TableRelayRoute
	if err := db.Select("relay_id, id").Where("relay_id IN ?", relayIDs).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string][]string, len(relayIDs))
	for _, row := range rows {
		out[row.RelayID] = append(out[row.RelayID], row.ID)
	}
	return out, nil
}

// GetRelayRouteIDs returns the route IDs of each relay in relayIDs, by relay ID, for checking grants
// that name routes.
func (s *RDBConfigStore) GetRelayRouteIDs(ctx context.Context, relayIDs []string) (map[string][]string, error) {
	if len(relayIDs) == 0 {
		return map[string][]string{}, nil
	}
	return relayRouteIDs(s.DB().WithContext(ctx), relayIDs)
}

// GetRelayIDsByName returns the ID of each named relay that exists, by name, for resolving the
// relays config.json names.
func (s *RDBConfigStore) GetRelayIDsByName(ctx context.Context, names []string) (map[string]string, error) {
	out := make(map[string]string, len(names))
	if len(names) == 0 {
		return out, nil
	}
	var rows []tables.TableRelay
	if err := s.DB().WithContext(ctx).Select("name, id").Where("name IN ?", names).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.Name] = row.ID
	}
	return out, nil
}

// PruneRelayGrantRoutes removes routes that no longer exist from the grants of the relay relayID in
// a grant table: table is its name and holderColumn the column naming the holder, which with
// relay_id keys a row. A grant left naming no route is deleted, since it would grant nothing; all-routes
// grants are untouched. It runs in the relay save's transaction, so stored grants never name a
// deleted route. It returns the holders whose grants changed.
func PruneRelayGrantRoutes(tx *gorm.DB, table, holderColumn, relayID string, kept []string) ([]string, error) {
	type grantRow struct {
		Holder string
		Routes string
	}
	var rows []grantRow
	// Locked as read, so a grant saved after this read is never overwritten from a stale copy.
	if err := dbForUpdate(tx.Table(table)).Select(holderColumn+" AS holder, routes").Where("relay_id = ?", relayID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	var changed []string
	for _, row := range rows {
		var routes schemas.WhiteList
		if row.Routes != "" && row.Routes != "null" {
			if err := sonic.UnmarshalString(row.Routes, &routes); err != nil {
				return nil, fmt.Errorf("decode %s routes of %s: %w", table, row.Holder, err)
			}
		}
		if routes == nil || routes.IsUnrestricted() {
			continue
		}
		next := slices.DeleteFunc(slices.Clone(routes), func(id string) bool { return !slices.Contains(kept, id) })
		if len(next) == len(routes) {
			continue
		}
		changed = append(changed, row.Holder)
		match := tx.Table(table).Where(holderColumn+" = ? AND relay_id = ?", row.Holder, relayID)
		if len(next) == 0 {
			if err := match.Delete(nil).Error; err != nil {
				return nil, err
			}
			continue
		}
		encoded, err := sonic.MarshalString(next)
		if err != nil {
			return nil, err
		}
		if err := match.Update("routes", encoded).Error; err != nil {
			return nil, err
		}
	}
	return changed, nil
}
