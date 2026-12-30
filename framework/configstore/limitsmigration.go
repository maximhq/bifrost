package configstore

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/migrator"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
)

// v2LimitsPage is how many owners, places or provider jobs the conversion to limits handles at a time. Tests lower it.
var v2LimitsPage = 2000

// v2Holder is one row that held limits at a place: a model config, or a provider, key, provider config, team or
// customer with a budget or rate limit of its own.
type v2Holder struct {
	link, id, configHash string
	aligned              bool
	rateLimitID          string
	budgets              []tables.TableBudget
	rateLimit            *tables.TableRateLimit
}

// v2Placed is a place with the rows that held its limits, a model config first, and what its limit takes from them.
type v2Placed struct {
	tables.LimitPlace
	limitID string
	created time.Time
	holders []v2Holder
}

// limitConversion is one run of ConvertV2Limits, with what it did for the log.
type limitConversion struct {
	tx            *gorm.DB
	logger        schemas.Logger
	scope, owners string
	providers     []string // the configured providers, sorted
	now           time.Time

	limits, windows, raised              int
	ownerless, shadowed, capless, unread int
}

// ConvertV2Limits turns the budgets and rate limits of one scope's owners into limits, windows, usage counters and
// raised caps, once per migrationID. The scope's model configs become limits with their IDs. For "global" the limits
// on provider rows join them, for "virtual_key" those on keys and their provider configs, which a key's later limits
// left behind. For "team" and "customer" the limits are on the owners' rows alone: nothing read a model config of
// these scopes, so one is counted and left out. ownerTable is the table whose id column a scope ID names, "" for "global".
//
// It reads v2's rows and changes none of them, whatever they hold, so a cap or period a save would refuse is
// converted too and cannot stop a start. A model config whose owner or provider is gone, or that another one at its place
// shadows, limited nobody and is left out, as is one without a cap. A rate limit several owners name goes to the first
// by scope (tables.LimitPlace.Compare), scope ID, provider, model and ID, and a budget to its model config, else to the first
// owner converted. So the scopes are converted in the order of tables.LimitPlace.Compare. Provider jobs not settled yet name the new limits instead of the rows those were made from.
//
// Everything is one transaction, read and written in pages. The scopes "access_profile" and "entity_access_profile"
// are refused: a limit there is shared by many, whom its model config does not name.
func ConvertV2Limits(ctx context.Context, db *gorm.DB, logger schemas.Logger, migrationID, scope, ownerTable string) error {
	if scope == tables.ModelConfigScopeAccessProfile || scope == tables.ModelConfigScopeEntityAccessProfile {
		return fmt.Errorf("the limits of scope %q are not converted from model configs", scope)
	}
	if (ownerTable == "") != (scope == tables.ModelConfigScopeGlobal) {
		return fmt.Errorf("converting the limits of scope %q needs the table of its owners, and only the global scope has none", scope)
	}
	logger.Info("[configstore] starting migration %s", migrationID)
	defer logger.Info("[configstore] finished migration %s", migrationID)
	return RunSingleMigration(ctx, nil, db, logger, &migrator.Migration{
		ID: migrationID,
		Migrate: func(tx *gorm.DB) error {
			// Rows are read and written as v2 stored them: a hook that refuses one would stop the upgrade.
			tx = tx.WithContext(ctx).Session(&gorm.Session{SkipHooks: true})
			var converted int64
			if err := tx.Model(&tables.TableLimit{}).Where("scope = ?", scope).Limit(1).Count(&converted).Error; err != nil {
				return err
			}
			if converted > 0 {
				return nil // one transaction writes them all
			}
			c := &limitConversion{tx: tx, logger: logger, scope: scope, owners: ownerTable, now: time.Now().UTC()}
			if err := c.run(); err != nil {
				return fmt.Errorf("convert the limits of scope %s: %w", scope, err)
			}
			logger.Info("[configstore] %s: %d limits with %d windows and %d raised caps. Not converted: %d model configs without a cap, %d whose owner or provider is gone, %d shadowed by another. %d windows have a cap, period or quarter a save would refuse",
				migrationID, c.limits, c.windows, c.raised, c.capless, c.ownerless, c.shadowed, c.unread)
			return nil
		},
		// Rollback removes the rows the step wrote; v2's are as they were. Counters have no foreign key, so they go
		// first, and the limits take their windows, raised caps and v2 rows with them. A provider job the step moved
		// keeps naming the limits, so it is then settled against none.
		Rollback: func(tx *gorm.DB) error {
			tx = tx.WithContext(ctx)
			limits := tx.Model(&tables.TableLimit{}).Select("id").Where("scope = ?", scope)
			windows := tx.Model(&tables.TableLimitWindow{}).Select("id").Where("limit_id IN (?)", limits)
			if err := tx.Where("window_id IN (?)", windows).Delete(&tables.TableLimitCounter{}).Error; err != nil {
				return err
			}
			return tx.Where("scope = ?", scope).Delete(&tables.TableLimit{}).Error
		},
	})
}

// run converts every owner of the scope, then points the unsettled provider jobs at the limits.
func (c *limitConversion) run() error {
	if err := c.tx.Model(&tables.TableProvider{}).Order("name").Pluck("name", &c.providers).Error; err != nil {
		return err
	}
	slices.Sort(c.providers)
	if c.scope == tables.ModelConfigScopeGlobal {
		if err := c.convertGlobal(); err != nil {
			return err
		}
	} else if err := c.convertOwners(); err != nil {
		return err
	}
	return c.moveProviderJobs()
}

// convertGlobal converts the global model configs and the limits on provider rows, which are limits on every model
// of the provider.
func (c *limitConversion) convertGlobal() error {
	var configs []tables.TableModelConfig
	if err := c.tx.Where("scope IN ?", []string{tables.ModelConfigScopeGlobal, ""}).Order("id").Find(&configs).Error; err != nil {
		return err
	}
	places := c.placesOf(configs)
	var rows []struct{ Name, BudgetID, RateLimitID string }
	if err := c.tx.Model(&tables.TableProvider{}).Select("name, budget_id, rate_limit_id").Where("budget_id IS NOT NULL OR rate_limit_id IS NOT NULL").
		Order("name").Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		holder := v2Holder{link: tables.V2LinkConfigProvider, id: row.Name, rateLimitID: row.RateLimitID}
		if row.BudgetID != "" {
			if err := c.tx.Where("id = ?", row.BudgetID).Find(&holder.budgets).Error; err != nil {
				return err
			}
		}
		places = c.addHolder(places, tables.LimitPlace{Scope: c.scope, Provider: row.Name, Model: tables.ModelConfigAllModels}, holder)
	}
	for page := range slices.Chunk(places, v2LimitsPage) {
		if err := c.convert(page); err != nil {
			return err
		}
	}
	return c.logUnheldBudgets()
}

// onOwnersAlone reports whether a scope's limits are on the rows of its owners and none on model configs.
func onOwnersAlone(scope string) bool {
	return scope == tables.LimitScopeTeam || scope == tables.LimitScopeCustomer
}

// convertOwners converts the owners of a scope other than the global one, a page of them at a time.
func (c *limitConversion) convertOwners() error {
	var visited int64
	for after := ""; ; {
		var ids []string
		if err := c.tx.Table(c.owners).Where("id > ?", after).Order("id").Limit(v2LimitsPage).Pluck("id", &ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			break
		}
		after = ids[len(ids)-1]
		var places []*v2Placed
		if onOwnersAlone(c.scope) {
			owners, err := c.ownerHolders(ids)
			if err != nil {
				return err
			}
			for _, owner := range owners {
				place := tables.LimitPlace{Scope: c.scope, ScopeID: owner.id, Model: tables.ModelConfigAllModels}
				places = append(places, &v2Placed{LimitPlace: place, limitID: place.DerivedLimitID(), holders: []v2Holder{owner}})
			}
		} else {
			var configs []tables.TableModelConfig
			if err := c.tx.Where("scope = ?", c.scope).Where(queryscope.InStrings(c.tx, "scope_id", ids)).Order("id").Find(&configs).Error; err != nil {
				return err
			}
			visited += int64(len(configs))
			places = c.placesOf(configs)
			if c.scope == tables.ModelConfigScopeVirtualKey {
				var err error
				if places, err = c.addKeyHolders(places, ids); err != nil {
					return err
				}
			}
		}
		if err := c.convert(places); err != nil {
			return err
		}
	}
	var all int64
	if err := c.tx.Model(&tables.TableModelConfig{}).Where("scope = ?", c.scope).Count(&all).Error; err != nil {
		return err
	}
	if onOwnersAlone(c.scope) {
		if all > 0 {
			c.logger.Warn("[configstore] %d model configs of scope %s limited nobody and are not converted", all, c.scope)
		}
		return nil
	}
	c.ownerless += int(all - visited)
	return nil
}

// ownerHolders returns the teams or customers ids that have a budget or rate limit, in the order of their IDs. A
// budget that names another owner too is listed here, for readBudgets to say who keeps it.
func (c *limitConversion) ownerHolders(ids []string) ([]v2Holder, error) {
	column, ownerOf := "team_id", func(b *tables.TableBudget) string { return derefStr(b.TeamID) }
	if c.scope == tables.LimitScopeCustomer {
		column, ownerOf = "customer_id", func(b *tables.TableBudget) string { return derefStr(b.CustomerID) }
	}
	var budgets []tables.TableBudget
	if err := c.tx.Where(queryscope.InStrings(c.tx, column, ids)).Order("id").Find(&budgets).Error; err != nil {
		return nil, err
	}
	budgetsOf := make(map[string][]tables.TableBudget)
	for _, b := range budgets {
		budgetsOf[ownerOf(&b)] = append(budgetsOf[ownerOf(&b)], b)
	}
	var owners []struct {
		ID, RateLimitID string
		CalendarAligned bool
	}
	if err := c.tx.Table(c.owners).Select("id, rate_limit_id, calendar_aligned").Where(queryscope.InStrings(c.tx, "id", ids)).Order("id").Find(&owners).Error; err != nil {
		return nil, err
	}
	var holders []v2Holder
	for _, o := range owners {
		if o.RateLimitID != "" || len(budgetsOf[o.ID]) > 0 {
			// Each scope's link has the scope's name.
			holders = append(holders, v2Holder{link: c.scope, id: o.ID, aligned: o.CalendarAligned, rateLimitID: o.RateLimitID, budgets: budgetsOf[o.ID]})
		}
	}
	return holders, nil
}

// placesOf returns the places of model configs given in ID order. A config on a provider that is not configured is
// left out. Of two configs at one place, which the unique index lets through when a column of it is NULL, the
// later answers for the place, as it does in memory.
func (c *limitConversion) placesOf(configs []tables.TableModelConfig) []*v2Placed {
	places := make([]*v2Placed, 0, len(configs))
	at := make(map[tables.LimitPlace]*v2Placed, len(configs))
	for i := range configs {
		mc := &configs[i]
		place := tables.LimitPlace{Scope: c.scope, Provider: derefStr(mc.Provider), Model: mc.ModelName}
		if c.scope != tables.ModelConfigScopeGlobal {
			place.ScopeID = derefStr(mc.ScopeID)
		}
		if mc.Provider != nil && !c.configured(*mc.Provider) {
			c.ownerless++
			c.logger.Warn("[configstore] model config %s (%s) is not converted to a limit, because provider %s is not configured. Create it again once the provider is", mc.ID, place, *mc.Provider)
			continue
		}
		p := at[place]
		if p == nil {
			p = &v2Placed{LimitPlace: place}
			at[place], places = p, append(places, p)
		} else {
			c.shadowed++
			c.logger.Warn("[configstore] model config %s limits nothing and is not converted: %s has model config %s", p.limitID, place, mc.ID)
		}
		p.limitID, p.created = mc.ID, mc.CreatedAt
		p.holders = []v2Holder{{link: tables.V2LinkModelConfig, id: mc.ID, configHash: mc.ConfigHash, aligned: mc.CalendarAligned, rateLimitID: derefStr(mc.RateLimitID)}}
	}
	return places
}

// configured reports whether a provider of this name has a row.
func (c *limitConversion) configured(provider string) bool {
	_, ok := slices.BinarySearch(c.providers, provider)
	return ok
}

// addHolder adds a row that is no model config to the place whose limits it held.
func (c *limitConversion) addHolder(places []*v2Placed, place tables.LimitPlace, holder v2Holder) []*v2Placed {
	c.logger.Info("[configstore] %s has a budget or rate limit outside its model configs (%s %s), which joins its limit", place, holder.link, holder.id)
	i := slices.IndexFunc(places, func(p *v2Placed) bool { return p.LimitPlace == place })
	if i < 0 {
		places, i = append(places, &v2Placed{LimitPlace: place, limitID: place.DerivedLimitID()}), len(places)
	}
	places[i].holders = append(places[i].holders, holder)
	return places
}

// addKeyHolders adds the budgets and rate limits on the virtual keys keyIDs and on their provider configs.
func (c *limitConversion) addKeyHolders(places []*v2Placed, keyIDs []string) ([]*v2Placed, error) {
	// A budget that names a model config is that config's, whatever else it names.
	const noModelConfig = "model_config_id IS NULL"
	var keyBudgets []tables.TableBudget
	if err := c.tx.Where(queryscope.InStrings(c.tx, "virtual_key_id", keyIDs)).Where(noModelConfig).Order("id").Find(&keyBudgets).Error; err != nil {
		return nil, err
	}
	budgetsOfKey := make(map[string][]tables.TableBudget)
	for _, b := range keyBudgets {
		budgetsOfKey[*b.VirtualKeyID] = append(budgetsOfKey[*b.VirtualKeyID], b)
	}
	var keys []struct {
		ID, RateLimitID string
		CalendarAligned bool
	}
	if err := c.tx.Model(&tables.TableVirtualKey{}).Select("id, rate_limit_id, calendar_aligned").Where(queryscope.InStrings(c.tx, "id", keyIDs)).Order("id").Find(&keys).Error; err != nil {
		return nil, err
	}
	aligned := make(map[string]bool, len(keys))
	for _, key := range keys {
		aligned[key.ID] = key.CalendarAligned
		if key.RateLimitID != "" || len(budgetsOfKey[key.ID]) > 0 {
			places = c.addHolder(places, tables.LimitPlace{Scope: c.scope, ScopeID: key.ID, Model: tables.ModelConfigAllModels},
				v2Holder{link: tables.V2LinkVirtualKey, id: key.ID, aligned: key.CalendarAligned, rateLimitID: key.RateLimitID, budgets: budgetsOfKey[key.ID]})
		}
	}
	var configs []struct {
		ID                                  uint
		VirtualKeyID, Provider, RateLimitID string
	}
	// The budgets of these configs are looked up one by one: a list of all would be read again for every page of keys.
	held := c.tx.Model(&tables.TableBudget{}).Select("1").Where("provider_config_id = governance_virtual_key_provider_configs.id").Where(noModelConfig)
	if err := c.tx.Model(&tables.TableVirtualKeyProviderConfig{}).Select("id, virtual_key_id, provider, rate_limit_id").
		Where(queryscope.InStrings(c.tx, "virtual_key_id", keyIDs)).Where("rate_limit_id IS NOT NULL OR EXISTS (?)", held).Order("id").Find(&configs).Error; err != nil {
		return nil, err
	}
	for _, pc := range configs {
		if !c.configured(pc.Provider) {
			c.logger.Warn("[configstore] the limits on provider config %d of virtual key %s are not converted: provider %s is gone", pc.ID, pc.VirtualKeyID, pc.Provider)
			continue
		}
		holder := v2Holder{link: tables.V2LinkVirtualKeyProvider, id: strconv.FormatUint(uint64(pc.ID), 10), aligned: aligned[pc.VirtualKeyID], rateLimitID: pc.RateLimitID}
		if err := c.tx.Where("provider_config_id = ?", pc.ID).Where(noModelConfig).Order("id").Find(&holder.budgets).Error; err != nil {
			return nil, err
		}
		places = c.addHolder(places, tables.LimitPlace{Scope: c.scope, ScopeID: pc.VirtualKeyID, Provider: pc.Provider, Model: tables.ModelConfigAllModels}, holder)
	}
	return places, nil
}

// convert reads the budgets and rate limits of a page of places and writes their limits.
func (c *limitConversion) convert(places []*v2Placed) error {
	if err := c.readBudgets(places); err != nil {
		return fmt.Errorf("read budgets: %w", err)
	}
	if err := c.readRateLimits(places); err != nil {
		return fmt.Errorf("read rate limits: %w", err)
	}
	var out convertedRows
	for _, p := range places {
		c.convertPlace(p, &out)
	}
	c.limits, c.windows, c.raised = c.limits+len(out.limits), c.windows+len(out.windows), c.raised+len(out.overrides)
	return out.create(c.tx)
}

// readBudgets reads the budgets of the places' model configs, and takes from every holder the budgets another place has.
func (c *limitConversion) readBudgets(places []*v2Placed) error {
	at := make(map[string]*v2Holder, len(places))
	configIDs := make([]string, 0, len(places))
	for _, p := range places {
		if p.holders[0].link == tables.V2LinkModelConfig {
			at[p.holders[0].id] = &p.holders[0]
			configIDs = append(configIDs, p.holders[0].id)
		}
	}
	var budgets []tables.TableBudget
	if len(configIDs) > 0 {
		if err := c.tx.Where(queryscope.InStrings(c.tx, "model_config_id", configIDs)).Order("id").Find(&budgets).Error; err != nil {
			return err
		}
	}
	for _, b := range budgets {
		h := at[*b.ModelConfigID]
		h.budgets = append(h.budgets, b)
	}
	var ids, taken []string
	for _, p := range places {
		for i := range p.holders {
			for j := range p.holders[i].budgets {
				ids = append(ids, p.holders[i].budgets[j].ID)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	if err := c.tx.Model(&tables.TableLimitWindow{}).Where(queryscope.InStrings(c.tx, "id", ids)).Pluck("id", &taken).Error; err != nil {
		return err
	}
	var merged []string
	if err := c.tx.Model(&tables.TableLimitV2Row{}).Where("kind = ?", tables.V2KindBudget).Where(queryscope.InStrings(c.tx, "v2_id", ids)).Pluck("v2_id", &merged).Error; err != nil {
		return err
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range append(taken, merged...) {
		seen[id] = true
	}
	for _, p := range places {
		for i := range p.holders {
			h := &p.holders[i]
			h.budgets = slices.DeleteFunc(h.budgets, func(b tables.TableBudget) bool {
				if h.link != tables.V2LinkModelConfig && b.ModelConfigID != nil {
					if *b.ModelConfigID != p.limitID {
						c.logger.Warn("[configstore] budget %s is named by more than one owner: model config %s keeps it; no budget from it for %s", b.ID, *b.ModelConfigID, p)
					}
					return true
				}
				if seen[b.ID] {
					c.logger.Warn("[configstore] budget %s is named by more than one owner: no budget from it for %s", b.ID, p)
					return true
				}
				seen[b.ID] = true
				return false
			})
		}
	}
	return nil
}

// rateLimitClaim is a row that names a rate limit, and the place it names it for.
type rateLimitClaim struct{ RateLimitID, Scope, ScopeID, Provider, Model, ID string }

// place is the place the claim is for.
func (r rateLimitClaim) place() tables.LimitPlace {
	return tables.LimitPlace{Scope: r.Scope, ScopeID: r.ScopeID, Provider: r.Provider, Model: r.Model}
}

// readRateLimits reads the rate limits the places' holders name, each for the one place that keeps it.
func (c *limitConversion) readRateLimits(places []*v2Placed) error {
	var ids []string
	for _, p := range places {
		for i := range p.holders {
			if id := p.holders[i].rateLimitID; id != "" {
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var rows []tables.TableRateLimit
	if err := c.tx.Where(queryscope.InStrings(c.tx, "id", ids)).Find(&rows).Error; err != nil {
		return err
	}
	byID := make(map[string]*tables.TableRateLimit, len(rows))
	for i := range rows {
		byID[rows[i].ID] = &rows[i]
	}
	owners, err := c.rateLimitOwners(ids)
	if err != nil {
		return err
	}
	var taken []string
	if err := c.tx.Model(&tables.TableLimitV2Row{}).Where("kind = ?", tables.V2KindRateLimit).Where(queryscope.InStrings(c.tx, "v2_id", ids)).Pluck("v2_id", &taken).Error; err != nil {
		return err
	}
	for _, id := range taken {
		delete(byID, id)
	}
	for _, p := range places {
		for i := range p.holders {
			h := &p.holders[i]
			named, row := owners[h.rateLimitID], byID[h.rateLimitID]
			if row == nil || len(named) == 0 || named[0] != p.LimitPlace {
				continue
			}
			h.rateLimit = row
			delete(byID, h.rateLimitID) // two holders of one place can name it
			if len(named) > 1 {
				others := make([]string, 0, len(named)-1)
				for _, other := range named[1:] {
					others = append(others, other.String())
				}
				c.logger.Warn("[configstore] rate limit %s is named by more than one owner: %s keeps it; no rate limit from it for %s", row.ID, p, strings.Join(others, ", "))
			}
		}
	}
	return nil
}

// rateLimitOwners returns the places that name each of the rate limits ids. The first keeps it.
func (c *limitConversion) rateLimitOwners(ids []string) (map[string][]tables.LimitPlace, error) {
	claims := make(map[string][]rateLimitClaim, len(ids))
	const everyModel = ", '" + tables.ModelConfigAllModels + "' AS model"
	for _, source := range []struct {
		model   any
		columns string
	}{
		{&tables.TableModelConfig{}, "scope, scope_id, provider, model_name AS model, id"},
		{&tables.TableProvider{}, "'" + tables.ModelConfigScopeGlobal + "' AS scope, name AS provider" + everyModel},
		{&tables.TableVirtualKey{}, "'" + tables.ModelConfigScopeVirtualKey + "' AS scope, id AS scope_id" + everyModel},
		{&tables.TableVirtualKeyProviderConfig{}, "'" + tables.ModelConfigScopeVirtualKey + "' AS scope, virtual_key_id AS scope_id, provider" + everyModel},
		{&tables.TableTeam{}, "'" + tables.LimitScopeTeam + "' AS scope, id AS scope_id" + everyModel},
		{&tables.TableCustomer{}, "'" + tables.LimitScopeCustomer + "' AS scope, id AS scope_id" + everyModel},
	} {
		var rows []rateLimitClaim
		if err := c.tx.Model(source.model).Select("rate_limit_id, " + source.columns).Where(queryscope.InStrings(c.tx, "rate_limit_id", ids)).Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			if r.Scope == tables.ModelConfigScopeAccessProfile || r.Scope == tables.ModelConfigScopeEntityAccessProfile {
				continue
			}
			if r.ID != "" && onOwnersAlone(r.Scope) {
				continue // a model config that is not converted
			}
			if r.Scope == "" {
				r.Scope = tables.ModelConfigScopeGlobal
			}
			if r.Scope == tables.ModelConfigScopeGlobal {
				r.ScopeID = ""
			}
			claims[r.RateLimitID] = append(claims[r.RateLimitID], r)
		}
	}
	owners := make(map[string][]tables.LimitPlace, len(claims))
	for id, rows := range claims {
		slices.SortFunc(rows, func(a, b rateLimitClaim) int {
			return cmp.Or(a.place().Compare(b.place()), strings.Compare(a.ID, b.ID))
		})
		if len(rows) > 1 {
			var err error
			if rows, err = c.living(rows); err != nil {
				return nil, err
			}
		}
		for _, r := range rows {
			if n := len(owners[id]); n == 0 || owners[id][n-1] != r.place() {
				owners[id] = append(owners[id], r.place())
			}
		}
	}
	return owners, nil
}

// living returns the claims that limited requests: those whose provider and owner exist, as far as this step knows
// the owners' tables, and which no later model config at their place shadows.
func (c *limitConversion) living(claims []rateLimitClaim) ([]rateLimitClaim, error) {
	var out []rateLimitClaim
	for _, r := range claims {
		if r.Provider != "" && !c.configured(r.Provider) {
			continue
		}
		var table string
		switch r.Scope {
		case tables.ModelConfigScopeVirtualKey:
			table = tables.TableVirtualKey{}.TableName()
		case c.scope:
			table = c.owners
		}
		if table != "" {
			var found int64
			if err := c.tx.Table(table).Where("id = ?", r.ScopeID).Count(&found).Error; err != nil {
				return nil, err
			}
			if found == 0 {
				continue
			}
		}
		if r.ID != "" {
			scopes := []string{r.Scope}
			if r.Scope == tables.ModelConfigScopeGlobal {
				scopes = append(scopes, "")
			}
			later := c.tx.Model(&tables.TableModelConfig{}).Where("scope IN ? AND model_name = ? AND id > ?", scopes, r.Model, r.ID).
				Where("COALESCE(provider, '') = ?", r.Provider)
			if r.Scope != tables.ModelConfigScopeGlobal {
				later = later.Where("scope_id = ?", r.ScopeID)
			}
			var shadowing int64
			if err := later.Count(&shadowing).Error; err != nil {
				return nil, err
			}
			if shadowing > 0 {
				continue
			}
		}
		out = append(out, r)
	}
	return out, nil
}

// convertedRows are the rows a page of places became.
type convertedRows struct {
	limits    []tables.TableLimit
	windows   []tables.TableLimitWindow
	counters  []tables.TableLimitCounter
	overrides []tables.TableLimitOverride
	v2Rows    []tables.TableLimitV2Row
}

// create inserts the rows, what a foreign key names first.
func (r *convertedRows) create(tx *gorm.DB) error {
	if err := createInBatches(tx, r.limits); err != nil {
		return err
	}
	if err := createInBatches(tx, r.windows); err != nil {
		return err
	}
	if err := createInBatches(tx, r.counters); err != nil {
		return err
	}
	if err := createInBatches(tx, r.overrides); err != nil {
		return err
	}
	return createInBatches(tx, r.v2Rows)
}

// createInBatches inserts rows a batch at a time, and nothing for none.
func createInBatches[T any](tx *gorm.DB, rows []T) error {
	if len(rows) == 0 {
		return nil
	}
	return tx.CreateInBatches(&rows, 1000).Error
}

// convertingWindow is a window being made, with the usage it takes over and the budget whose raised cap it keeps.
type convertingWindow struct {
	tables.TableLimitWindow
	usage  []v2Usage
	raised *tables.TableBudget
}

// convertPlace adds the limit at p to out: a window per reset period, which the cost, token and request caps on that
// period share, the lowest of each. A window takes the ID, creation time and quarter of its first budget. One without a budget
// gets an ID made from the limit's and counts its periods from its rate limit's creation. Nothing is added for a
// place without a cap.
func (c *limitConversion) convertPlace(p *v2Placed, out *convertedRows) {
	limit := tables.TableLimit{ID: p.limitID, Scope: p.Scope, Model: p.Model, CalendarAligned: p.holders[0].aligned, CreatedAt: p.created, UpdatedAt: c.now}
	if p.ScopeID != "" {
		limit.ScopeID = &p.ScopeID
	}
	if p.Provider != "" {
		limit.Provider = &p.Provider
	}
	sources := make([]tables.V2LimitSource, len(p.holders))
	for i := range p.holders {
		h := &p.holders[i]
		for j := range h.budgets {
			b := &h.budgets[j]
			var err error
			if b.ResetConfig, err = decodeResetConfig(b.ResetConfigJSON); err != nil {
				c.unread++
				c.logger.Warn("[configstore] the reset config of budget %s does not decode and is left out: %v", b.ID, err)
			}
		}
		sources[i] = tables.V2LimitSource{CalendarAligned: h.aligned, Budgets: h.budgets, RateLimit: h.rateLimit}
	}
	config := tables.LimitFromV2(sources...)
	limit.CalendarAligned, limit.ExcludeCachedReadTokens = config.CalendarAligned, config.ExcludeCachedReadTokens
	windows := make([]*convertingWindow, len(config.Windows))
	for i, w := range config.Windows {
		windows[i] = &convertingWindow{TableLimitWindow: tables.TableLimitWindow{ID: cmp.Or(w.ID, tables.DerivedWindowID(limit.ID, w.Reset)), LimitID: limit.ID,
			ResetPeriod: w.Reset, ResetConfig: w.ResetConfig, MaxCost: w.Cost, MaxTokens: w.Tokens, MaxRequests: w.Requests}}
	}
	find := func(period string) *convertingWindow {
		if i := slices.IndexFunc(windows, func(w *convertingWindow) bool { return w.ResetPeriod == period }); i >= 0 {
			return windows[i]
		}
		return nil
	}
	// began gives a window its creation time, from the first row to have a cap on it.
	began := func(w *convertingWindow, created, lastReset time.Time) {
		if w.CreatedAt.IsZero() {
			w.CreatedAt = firstTime(created, lastReset, c.now)
		}
	}
	var v2Rows []tables.TableLimitV2Row
	on := map[*convertingWindow]int{} // how many budgets are on each window
	for _, source := range sources {
		for i := range source.Budgets {
			on[find(periodOf(&source.Budgets[i].ResetDuration))]++
		}
	}
	for i := range p.holders {
		h := &p.holders[i]
		for j := range h.budgets {
			b := &h.budgets[j]
			w := find(periodOf(&b.ResetDuration))
			began(w, b.CreatedAt, b.LastReset)
			if b.OverrideMode != tables.BudgetOverrideModeNone && (w.raised == nil || b.UpdatedAt.After(w.raised.UpdatedAt)) {
				w.raised = b
			}
			w.usage = append(w.usage, v2Usage{budgetID: b.ID, cost: b.CurrentUsage, last: b.LastReset, created: b.CreatedAt, aligned: h.aligned, quarter: b.ResetConfig.QuarterStart()})
			// A model config's budget that has its window to itself, and no hash of config.json, is the window's ID.
			if on[w] > 1 || b.ConfigHash != "" || h.link != tables.V2LinkModelConfig {
				v2Rows = append(v2Rows, tables.TableLimitV2Row{Kind: tables.V2KindBudget, V2ID: b.ID, LimitID: limit.ID, WindowID: &w.ID, Link: h.link, ConfigHash: notEmpty(b.ConfigHash)})
			}
		}
	}
	for i := range p.holders {
		h, r := &p.holders[i], p.holders[i].rateLimit
		if r == nil {
			continue
		}
		row := tables.TableLimitV2Row{Kind: tables.V2KindRateLimit, V2ID: r.ID, LimitID: limit.ID, Link: h.link, ConfigHash: notEmpty(r.ConfigHash)}
		if !r.CreatedAt.IsZero() {
			row.CreatedAt = &r.CreatedAt
		}
		if r.TokenMaxLimit != nil {
			w := find(periodOf(r.TokenResetDuration))
			began(w, r.CreatedAt, r.TokenLastReset)
			row.TokenWindowID = &w.ID
		}
		if r.RequestMaxLimit != nil {
			w := find(periodOf(r.RequestResetDuration))
			began(w, r.CreatedAt, r.RequestLastReset)
			row.RequestWindowID = &w.ID
		}
		side := v2Usage{rateLimitID: r.ID, created: r.CreatedAt, aligned: h.aligned, quarter: tables.QuarterStartNotApplicable}
		if w := find(periodOf(r.TokenResetDuration)); w != nil && (r.TokenMaxLimit != nil || r.TokenResetDuration != nil) {
			tokens := side
			tokens.tokens, tokens.last = r.TokenCurrentUsage, r.TokenLastReset
			w.usage = append(w.usage, tokens)
		}
		if w := find(periodOf(r.RequestResetDuration)); w != nil && (r.RequestMaxLimit != nil || r.RequestResetDuration != nil) {
			requests := side
			requests.requests, requests.last = r.RequestCurrentUsage, r.RequestLastReset
			w.usage = append(w.usage, requests)
		}
		v2Rows = append(v2Rows, row)
	}
	mc := &p.holders[0]
	if len(windows) == 0 {
		if mc.link == tables.V2LinkModelConfig {
			c.capless++
		}
		return
	}
	if mc.link == tables.V2LinkModelConfig && mc.configHash != "" {
		v2Rows = append(v2Rows, tables.TableLimitV2Row{Kind: tables.V2KindModelConfig, V2ID: mc.id, LimitID: limit.ID, Link: mc.link, ConfigHash: &mc.configHash})
	}
	limit.CreatedAt = firstTime(limit.CreatedAt, windows[0].CreatedAt)
	out.limits, out.v2Rows = append(out.limits, limit), append(out.v2Rows, v2Rows...)
	for _, w := range windows {
		if err := w.BeforeSave(nil); err != nil {
			c.unread++
			c.logger.Warn("[configstore] window %s of %s is converted as it was, though a save would refuse it: %v", w.ID, p, err)
		}
		out.windows = append(out.windows, w.TableLimitWindow)
		out.counters = append(out.counters, w.counter(limit.CalendarAligned, c.now))
		if b := w.raised; b != nil {
			out.overrides = append(out.overrides, tables.TableLimitOverride{WindowID: w.ID, Amount: b.OverrideAmount, Mode: b.OverrideMode,
				CyclesRemaining: b.OverrideCyclesRemaining, CyclesTotal: b.OverrideCyclesTotal, AnchorReset: b.OverrideAnchorReset})
		}
	}
}

// v2Usage is what one budget, or one side of a rate limit, counted in its period.
type v2Usage struct {
	budgetID, rateLimitID string // one of them
	cost                  float64
	tokens, requests      int64
	last, created         time.Time
	aligned               bool
	quarter               time.Month
}

// counter makes the owner's counter of w from the usage it takes over. One counter has one period, the first
// budget's, else the latest of the others. A row whose period is over counts nothing while another's still runs, as v2
// would reset it alone. When all are over the counter is left over too, for the first check or sweep to reset. Two rows of one unit keep
// the larger usage. The usage counts from the period's start, or from a reset by hand inside it. The IDs of the rows whose
// usage is kept go on the counter: request logs written before the upgrade name them.
func (w *convertingWindow) counter(aligned bool, now time.Time) tables.TableLimitCounter {
	out := tables.TableLimitCounter{WindowID: w.ID}
	type period struct {
		start, current time.Time
		over           bool
	}
	periods := make([]period, len(w.usage))
	running, followed := false, 0
	for i := range w.usage {
		u, p := &w.usage[i], &periods[i]
		p.start, p.current, p.over = v2Period(w.ResetPeriod, u.aligned, u.quarter, u.created, u.last, now)
		running = running || !p.over
	}
	var cost, rate *v2Usage // the rows whose usage is kept
	for i := range w.usage {
		u := &w.usage[i]
		if running && periods[i].over {
			periods[i].start = periods[i].current
			u.cost, u.tokens, u.requests = 0, 0, 0
		}
		out.Cost, out.Tokens, out.Requests = max(out.Cost, u.cost), max(out.Tokens, u.tokens), max(out.Requests, u.requests)
		if u.budgetID != "" {
			if cost == nil || u.cost > cost.cost {
				cost = u
			}
		} else if rate == nil || cmp.Or(cmp.Compare(u.tokens, rate.tokens), cmp.Compare(u.requests, rate.requests)) > 0 {
			rate = u
		}
		if w.usage[followed].budgetID == "" && periods[i].start.After(periods[followed].start) {
			followed = i
		}
	}
	if cost != nil {
		out.V2BudgetID = &cost.budgetID
	}
	if rate != nil {
		out.V2RateLimitID = &rate.rateLimitID
	}
	// The window counts by its own rules from now on, which differ from the followed row's when the two
	// disagree on the calendar. A running period keeps its usage and an ended one loses it either way.
	start := periods[followed].start
	_, current, over := v2Period(w.ResetPeriod, aligned, w.ResetConfig.QuarterStart(), w.CreatedAt, start, now)
	if running && over {
		start = current
	}
	if !running && !over {
		start, out.Cost, out.Tokens, out.Requests = current, 0, 0, 0
	}
	start = start.UTC()
	cleared := start
	if last := w.usage[followed].last; last.After(start) && !last.After(now) {
		cleared = last.UTC()
	}
	out.WindowStart, out.UsageResetAt = &start, &cleared
	return out
}

// v2Period returns when the period a row last reset at last counts in began, when the period of now began, and
// whether the first is over, by the rules budgets and rate limits reset by. A reset by hand does not move a rolling
// schedule, so there the start is a point on the schedule and not the last reset.
func v2Period(duration string, aligned bool, quarter time.Month, created, last, now time.Time) (start, current time.Time, over bool) {
	last = firstTime(last, created)
	if aligned && tables.IsCalendarAlignableDuration(duration) {
		current = tables.GetCalendarPeriodStart(duration, now, quarter)
		return last, current, current.After(last)
	}
	length := tables.ResetLength(duration)
	if length <= 0 || tables.IsNeverResetDuration(duration) {
		return last, last, false
	}
	anchor := firstTime(created, last)
	current = tables.RollingWindowStart(anchor, length, now)
	return tables.RollingWindowStart(anchor, length, last), current, tables.RollingResetDue(anchor, last, current, length)
}

// moveProviderJobs points the provider jobs not settled yet at the limits their budgets and rate limits became.
// A job stops naming the rows, which are still there and would be charged beside the limits.
func (c *limitConversion) moveProviderJobs() error {
	for after := ""; ; {
		var jobs []tables.TableProviderJob
		if err := c.tx.Select("id", "budget_ids", "rate_limit_ids", "limit_refs").Where("id > ? AND accounting_status <> ?", after, tables.ProviderJobAccountingStatusAccounted).
			Where("budget_ids IS NOT NULL OR rate_limit_ids IS NOT NULL").Order("id").Limit(v2LimitsPage).Find(&jobs).Error; err != nil {
			return fmt.Errorf("read unsettled provider jobs: %w", err)
		}
		if len(jobs) == 0 {
			return nil
		}
		after = jobs[len(jobs)-1].ID
		var budgetIDs, rateLimitIDs []string
		for i := range jobs {
			budgetIDs, rateLimitIDs = append(budgetIDs, idsIn(jobs[i].BudgetIDs)...), append(rateLimitIDs, idsIn(jobs[i].RateLimitIDs)...)
		}
		budgets, err := c.limitsMadeFrom(tables.V2KindBudget, budgetIDs)
		if err != nil {
			return err
		}
		rateLimits, err := c.limitsMadeFrom(tables.V2KindRateLimit, rateLimitIDs)
		if err != nil {
			return err
		}
		for i := range jobs {
			job := &jobs[i]
			if !namesAny(job.BudgetIDs, budgets) && !namesAny(job.RateLimitIDs, rateLimits) {
				continue
			}
			refs := job.LimitRefs
			// left returns the IDs of a column that name no limit of the scope, and adds the limits of the rest to refs.
			left := func(column *string, limits map[string]string) (any, error) {
				var ids []string
				for _, id := range idsIn(column) {
					limitID, moved := limits[id]
					if !moved {
						ids = append(ids, id)
					} else if ref := (schemas.LimitRef{ID: limitID}); !slices.Contains(refs, ref) {
						refs = append(refs, ref)
					}
				}
				if len(ids) == 0 {
					return nil, nil
				}
				text, err := json.Marshal(ids)
				return string(text), err
			}
			budgetsLeft, err := left(job.BudgetIDs, budgets)
			if err != nil {
				return err
			}
			rateLimitsLeft, err := left(job.RateLimitIDs, rateLimits)
			if err != nil {
				return err
			}
			if err := c.tx.Model(&tables.TableProviderJob{}).Where("id = ?", job.ID).
				UpdateColumns(map[string]any{"limit_refs": refs, "budget_ids": budgetsLeft, "rate_limit_ids": rateLimitsLeft}).Error; err != nil {
				return fmt.Errorf("move the limits of provider job %s: %w", job.ID, err)
			}
		}
	}
}

// limitsMadeFrom returns the limits of the scope that v2 rows of kind became, by the rows' IDs. A budget with no
// v2 row is the window with its ID.
func (c *limitConversion) limitsMadeFrom(kind string, ids []string) (map[string]string, error) {
	out := make(map[string]string)
	if len(ids) == 0 {
		return out, nil
	}
	scope := c.tx.Model(&tables.TableLimit{}).Select("id").Where("scope = ?", c.scope)
	var rows []struct{ ID, LimitID string }
	if kind == tables.V2KindBudget {
		if err := c.tx.Model(&tables.TableLimitWindow{}).Select("id, limit_id").Where(queryscope.InStrings(c.tx, "id", ids)).Where("limit_id IN (?)", scope).Find(&rows).Error; err != nil {
			return nil, err
		}
	}
	var merged []struct{ ID, LimitID string }
	if err := c.tx.Model(&tables.TableLimitV2Row{}).Select("v2_id AS id, limit_id").Where("kind = ? AND consumer_id = ''", kind).
		Where(queryscope.InStrings(c.tx, "v2_id", ids)).Where("limit_id IN (?)", scope).Find(&merged).Error; err != nil {
		return nil, err
	}
	for _, row := range append(rows, merged...) {
		out[row.ID] = row.LimitID
	}
	return out, nil
}

// logUnheldBudgets logs how many budgets name no owner and are named by no provider. They stay as they are.
func (c *limitConversion) logUnheldBudgets() error {
	var unheld int64
	named := c.tx.Model(&tables.TableProvider{}).Select("budget_id").Where("budget_id IS NOT NULL")
	if err := c.tx.Model(&tables.TableBudget{}).Where("virtual_key_id IS NULL AND provider_config_id IS NULL AND model_config_id IS NULL").
		Where("team_id IS NULL AND customer_id IS NULL AND business_unit_id IS NULL").Where("id NOT IN (?)", named).Count(&unheld).Error; err != nil {
		return err
	}
	if unheld > 0 {
		c.logger.Info("[configstore] %d budgets name no owner themselves and are not converted here", unheld)
	}
	return nil
}

// v2LimitKeys are the columns that tied a scope's budgets and rate limits to their owners, by scope: a budget names
// its owner, and an owner its rate limit.
var v2LimitKeys = []struct {
	scope, table string
	columns      []string
}{
	{tables.ModelConfigScopeGlobal, "governance_budgets", []string{"model_config_id"}},
	{tables.ModelConfigScopeGlobal, "governance_model_configs", []string{"budget_id", "rate_limit_id"}},
	{tables.ModelConfigScopeGlobal, "config_providers", []string{"budget_id", "rate_limit_id"}},
	{tables.ModelConfigScopeVirtualKey, "governance_budgets", []string{"virtual_key_id", "provider_config_id"}},
	{tables.ModelConfigScopeVirtualKey, "governance_virtual_keys", []string{"budget_id", "rate_limit_id"}},
	{tables.ModelConfigScopeVirtualKey, "governance_virtual_key_provider_configs", []string{"budget_id", "rate_limit_id"}},
	{tables.LimitScopeTeam, "governance_budgets", []string{"team_id"}},
	{tables.LimitScopeTeam, "governance_teams", []string{"budget_id", "rate_limit_id"}},
	{tables.LimitScopeCustomer, "governance_budgets", []string{"customer_id"}},
	{tables.LimitScopeCustomer, "governance_customers", []string{"budget_id", "rate_limit_id"}},
}

// dropV2LimitKeys takes the foreign keys off the columns through which a converted scope's owners held budgets and
// rate limits, so that a kept row refuses no save or delete of its former owner and goes with none. Columns and rows
// stay as they are. The keys of model configs go with the global scope, whichever scope a config has: a delete of a
// model config removes its budgets and rate limit itself.
func dropV2LimitKeys(ctx context.Context, db *gorm.DB, logger schemas.Logger, migrationID, scope string) error {
	return migrator.WithoutSQLiteForeignKeys(db, func() error {
		return RunSingleMigration(ctx, nil, db, logger, &migrator.Migration{
			ID: migrationID,
			Migrate: func(tx *gorm.DB) error {
				tx = tx.WithContext(ctx)
				if tx.Dialector.Name() == "postgres" {
					// A waiting ALTER holds up every later query on its table. A timeout is retried with the step.
					if err := tx.Exec("SET LOCAL lock_timeout = '5s'").Error; err != nil {
						return err
					}
				}
				for _, key := range v2LimitKeys {
					if key.scope != scope {
						continue
					}
					if err := migrator.DropForeignKeys(tx, key.table, key.columns...); err != nil {
						return fmt.Errorf("drop the foreign keys of %s: %w", key.table, err)
					}
				}
				return nil
			},
			// The keys are not added again: by then kept rows may name rows deleted since, which a foreign key refuses.
			Rollback: func(*gorm.DB) error { return nil },
		})
	})
}

// migrationConvertGlobalModelConfigsToLimits turns the limits of the global scope into limits with windows.
func migrationConvertGlobalModelConfigsToLimits(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	return ConvertV2Limits(ctx, db, logger, "convert_global_model_configs_to_limits", tables.ModelConfigScopeGlobal, "")
}

// migrationDropGlobalModelConfigLimitKeys takes the foreign keys off the rows the step before it converted.
func migrationDropGlobalModelConfigLimitKeys(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	return dropV2LimitKeys(ctx, db, logger, "drop_global_model_config_limit_keys", tables.ModelConfigScopeGlobal)
}

// migrationConvertVirtualKeyModelConfigsToLimits turns the limits of virtual keys into limits with windows.
func migrationConvertVirtualKeyModelConfigsToLimits(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	return ConvertV2Limits(ctx, db, logger, "convert_virtual_key_model_configs_to_limits", tables.ModelConfigScopeVirtualKey, tables.TableVirtualKey{}.TableName())
}

// migrationDropVirtualKeyLimitKeys takes the foreign keys off the rows the step before it converted.
func migrationDropVirtualKeyLimitKeys(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	return dropV2LimitKeys(ctx, db, logger, "drop_virtual_key_limit_keys", tables.ModelConfigScopeVirtualKey)
}

// migrationConvertTeamLimits turns the budgets and rate limits of teams into limits with windows.
func migrationConvertTeamLimits(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	return ConvertV2Limits(ctx, db, logger, "convert_team_limits", tables.LimitScopeTeam, tables.TableTeam{}.TableName())
}

// migrationDropTeamLimitKeys takes the foreign keys off the rows the step before it converted.
func migrationDropTeamLimitKeys(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	return dropV2LimitKeys(ctx, db, logger, "drop_team_limit_keys", tables.LimitScopeTeam)
}

// migrationConvertCustomerLimits turns the budgets and rate limits of customers into limits with windows.
func migrationConvertCustomerLimits(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	return ConvertV2Limits(ctx, db, logger, "convert_customer_limits", tables.LimitScopeCustomer, tables.TableCustomer{}.TableName())
}

// migrationDropCustomerLimitKeys takes the foreign keys off the rows the step before it converted.
func migrationDropCustomerLimitKeys(ctx context.Context, db *gorm.DB, logger schemas.Logger) error {
	return dropV2LimitKeys(ctx, db, logger, "drop_customer_limit_keys", tables.LimitScopeCustomer)
}

// decodeResetConfig decodes a budget's quarter definition, nil when it has none.
func decodeResetConfig(text string) (*tables.BudgetResetConfig, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	var config tables.BudgetResetConfig
	if err := json.Unmarshal([]byte(text), &config); err != nil {
		return nil, err
	}
	return &config, nil
}

// periodOf is the reset period of a window made from a v2 duration. A cap without one was enforced and never
// reset, which is what "never" says.
func periodOf(duration *string) string {
	if derefStr(duration) == "" {
		return tables.ResetDurationNever
	}
	return *duration
}

// idsIn decodes the list of IDs a provider job column holds; text that is no list names none.
func idsIn(column *string) []string {
	var ids []string
	if column == nil || json.Unmarshal([]byte(*column), &ids) != nil {
		return nil
	}
	return ids
}

// namesAny reports whether the list a provider job column holds has an ID of limits.
func namesAny(column *string, limits map[string]string) bool {
	return slices.ContainsFunc(idsIn(column), func(id string) bool { return limits[id] != "" })
}

// firstTime returns the first of times that is set, the zero time when none is.
func firstTime(times ...time.Time) time.Time {
	for _, t := range times {
		if !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}

// notEmpty returns s, nil when it is empty.
func notEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
