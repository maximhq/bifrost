package registry

import (
	"context"
	"fmt"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
)

// Plugin is one saved plugin, keyed by its name, as its row stores it: whether it runs, the path of a
// custom plugin's object or where its Starlark script comes from, its config with its secrets decrypted, where it runs among the other
// plugins and its place in the order plugins were saved in. Records are shared: readers never change them. A plugin stored in a form this version
// cannot read (a config that does not decrypt or decode) fails every read of it with
// configstore.ErrConfigUnreadable naming it: the boot load and a refresh of the whole kind fail, and
// a refresh of it by name fails and keeps its record.
type Plugin struct {
	Name      string                   `json:"name"`
	Enabled   bool                     `json:"enabled"`
	Path      *string                  `json:"path,omitempty"`   // a custom plugin's object; nil for a built-in plugin
	Config    any                      `json:"config,omitempty"` // the stored config, decoded from JSON
	Placement *schemas.PluginPlacement `json:"placement,omitempty"`
	Order     *int                     `json:"order,omitempty"`
	// Position is where the plugin falls in the order plugins were saved in: its row's ID, or its
	// place in config.json's plugins, counting from 1, for a gateway without a config store. Boot
	// loads plugins in this order, so plugins with the same placement and order run in it.
	Position int64 `json:"-"`

	Type           *schemas.CustomPluginType     `json:"type,omitempty"`            // "go" (the default for a path) or "starlark"
	Source         *string                       `json:"source,omitempty"`          // a Starlark plugin's script, inline, decrypted
	SHA256         *string                       `json:"sha256,omitempty"`          // digest a Starlark script loaded from path must match
	StarlarkLimits *schemas.StarlarkPluginLimits `json:"starlark_limits,omitempty"` // per-hook-call limits of a Starlark plugin
}

// CustomSource returns where the plugin's code comes from, or nil for a built-in plugin.
func (p *Plugin) CustomSource() *schemas.PluginSource {
	if p == nil || (p.Path == nil && p.Source == nil && p.Type == nil) {
		return nil
	}
	return &schemas.PluginSource{Type: p.Type, Path: p.Path, Source: p.Source, SHA256: p.SHA256, StarlarkLimits: p.StarlarkLimits}
}

// PluginName is a plugin record's primary key: the plugin's name, which never changes.
func PluginName(p *Plugin) string { return p.Name }

// PluginFromConfig is the record config.json's entry p declares, for a gateway without a config
// store, where position is the entry's place in config.json's plugins, counting from 1.
func PluginFromConfig(p *schemas.PluginConfig, position int64) *Plugin {
	return &Plugin{Name: p.Name, Enabled: p.Enabled, Path: p.Path, Config: p.Config, Placement: p.Placement, Order: p.Order, Position: position,
		Type: p.Type, Source: p.Source, SHA256: p.SHA256, StarlarkLimits: p.StarlarkLimits}
}

// PluginsPage reads up to limit plugins named after the cursor, in name order, and returns the next
// cursor, "" after the last page. A plugin this version cannot read fails the read.
func PluginsPage(ctx context.Context, db *gorm.DB, after string, limit int) ([]*Plugin, string, error) {
	recs, err := readPlugins(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where("name > ?", after).Order("name").Limit(limit) })
	if err != nil || len(recs) < limit {
		return recs, "", err
	}
	return recs, recs[len(recs)-1].Name, nil
}

// PluginsByName reads the named plugins; a name with no row is left out, and a plugin this version
// cannot read fails the read.
func PluginsByName(ctx context.Context, db *gorm.DB, names []string) ([]*Plugin, error) {
	return readPlugins(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where(queryscope.InStrings(q, "name", names)) })
}

// readPlugins reads the plugins where selects, building each record as the config store's GetPlugin
// does: the row's AfterFind decrypts and decodes its config. The rows are read without their hooks,
// so a plugin that does not decrypt or decode fails the read naming it, with
// configstore.ErrConfigUnreadable, rather than with the bare error the hook would give.
func readPlugins(ctx context.Context, db *gorm.DB, where func(*gorm.DB) *gorm.DB) ([]*Plugin, error) {
	var rows []tables.TablePlugin
	if err := where(db.WithContext(ctx).Session(&gorm.Session{SkipHooks: true})).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*Plugin, 0, len(rows))
	for i := range rows {
		row := &rows[i]
		if err := row.AfterFind(nil); err != nil {
			return nil, fmt.Errorf("plugin %q: %w: %w", row.Name, configstore.ErrConfigUnreadable, err)
		}
		out = append(out, &Plugin{Name: row.Name, Enabled: row.Enabled, Path: row.Path, Config: row.Config, Placement: row.Placement, Order: row.Order, Position: int64(row.ID),
			Type: row.Type, Source: row.Source, SHA256: row.SHA256, StarlarkLimits: row.StarlarkLimits})
	}
	return out, nil
}
