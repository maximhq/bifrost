package entitycutover

import (
	"context"
	"fmt"
	"time"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"gorm.io/gorm"
)

// Core is the contributor every build runs: teams and customers become records, a team's customer
// column becomes its primary link, and keys, budgets and rate limits get owners from the columns that
// name them today.
type Core struct{}

// Name names the contributor in reports.
func (Core) Name() string { return "core" }

// coreTeam, coreCustomer and the row types below read only the columns the cutover needs.
type coreTeam struct {
	ID, Name                string
	CustomerID, SourceID    *string
	RateLimitID             *string
	Profile, Config, Claims *string
	CalendarAligned         bool
	DisableContentLogging   *bool
	ConfigHash              string
	// CreatedByUserID is present only where a build added the column; it reads nil otherwise.
	CreatedByUserID      *string
	CreatedAt, UpdatedAt time.Time
}

type coreCustomer struct {
	ID, Name             string
	RateLimitID          *string
	CalendarAligned      bool
	ConfigHash           string
	CreatedByUserID      *string
	CreatedAt, UpdatedAt time.Time
}

type coreKey struct {
	ID                                 string
	TeamID, CustomerID, BusinessUnitID *string
	RateLimitID                        *string
	OwnerType, OwnerID                 *string
	CreatedAt                          time.Time
}

// owned reports whether the key already names an owner.
func (k coreKey) owned() bool {
	return k.OwnerType != nil && *k.OwnerType != "" && k.OwnerID != nil && *k.OwnerID != ""
}

type coreBudget struct {
	ID                                               string
	TeamID, VirtualKeyID, CustomerID, BusinessUnitID *string
	ModelConfigID                                    *string
	ProviderConfigID                                 *uint
	CreatedAt                                        time.Time
}

type coreRateLimitHolder struct {
	ID          string
	RateLimitID *string
	CreatedAt   time.Time
}

type coreProviderConfig struct {
	ID          uint
	RateLimitID *string
	CreatedAt   time.Time
}

// Plan copies teams and customers and collects the owners of keys, budgets and rate limits. A record
// stored already and a key that has an owner are left as they are.
func (c Core) Plan(ctx context.Context, tx *gorm.DB, plan *Plan) error {
	var teams []coreTeam
	if err := tx.Table("governance_teams").Order("created_at, id").Find(&teams).Error; err != nil {
		return err
	}
	var customers []coreCustomer
	if err := tx.Table("governance_customers").Order("created_at, id").Find(&customers).Error; err != nil {
		return err
	}
	customerIDs := map[string]bool{}
	for _, cu := range customers {
		customerIDs[cu.ID] = true
		if plan.Stored(tables.EntityTypeCustomer, cu.ID) {
			continue
		}
		plan.Entities = append(plan.Entities, tables.TableEntity{
			EntityType: tables.EntityTypeCustomer, ID: cu.ID, Name: cu.Name,
			CalendarAligned: cu.CalendarAligned, ConfigHash: cu.ConfigHash, CreatedByUserID: cu.CreatedByUserID, CreatedAt: cu.CreatedAt, UpdatedAt: cu.UpdatedAt,
		})
	}
	rateLimits := ClaimsFor(plan, "governance_rate_limits")
	for _, t := range teams {
		if t.RateLimitID != nil {
			rateLimits.Add(*t.RateLimitID, tables.EntityTypeTeam, t.ID, t.CreatedAt)
		}
		if !plan.Stored(tables.EntityTypeTeam, t.ID) {
			plan.Entities = append(plan.Entities, tables.TableEntity{
				EntityType: tables.EntityTypeTeam, ID: t.ID, Name: t.Name, SourceID: t.SourceID,
				Profile: t.Profile, Config: t.Config, Claims: t.Claims, DisableContentLogging: t.DisableContentLogging,
				CalendarAligned: t.CalendarAligned, ConfigHash: t.ConfigHash, CreatedByUserID: t.CreatedByUserID, CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt,
			})
		}
		if t.CustomerID != nil && *t.CustomerID != "" {
			if !customerIDs[*t.CustomerID] {
				plan.Add(SeverityStop, "missing_customer", "team %s names customer %s, which does not exist", t.ID, *t.CustomerID)
			} else {
				AddLink(plan, tables.EntityTypeTeam, t.ID, tables.EntityTypeCustomer, *t.CustomerID, true)
			}
		}
	}
	for _, cu := range customers {
		if cu.RateLimitID != nil {
			rateLimits.Add(*cu.RateLimitID, tables.EntityTypeCustomer, cu.ID, cu.CreatedAt)
		}
	}

	var keys []coreKey
	if err := tx.Table("governance_virtual_keys").Find(&keys).Error; err != nil {
		return err
	}
	for _, k := range keys {
		switch {
		case k.owned():
		case k.TeamID != nil && *k.TeamID != "":
			SetKeyOwner(plan, k.ID, tables.EntityTypeTeam, *k.TeamID)
		case k.CustomerID != nil && *k.CustomerID != "":
			SetKeyOwner(plan, k.ID, tables.EntityTypeCustomer, *k.CustomerID)
		case k.BusinessUnitID != nil && *k.BusinessUnitID != "":
			SetKeyOwner(plan, k.ID, "business_unit", *k.BusinessUnitID)
		}
		if k.RateLimitID != nil {
			rateLimits.Add(*k.RateLimitID, OwnerVirtualKey, k.ID, k.CreatedAt)
		}
	}

	var providerConfigs []coreProviderConfig
	if err := tx.Table("governance_virtual_key_provider_configs").Find(&providerConfigs).Error; err != nil {
		return err
	}
	for _, pc := range providerConfigs {
		if pc.RateLimitID != nil {
			rateLimits.Add(*pc.RateLimitID, OwnerProviderConfig, uintID(pc.ID), pc.CreatedAt)
		}
	}
	var modelConfigs []coreRateLimitHolder
	if err := tx.Table("governance_model_configs").Find(&modelConfigs).Error; err != nil {
		return err
	}
	for _, mc := range modelConfigs {
		if mc.RateLimitID != nil {
			rateLimits.Add(*mc.RateLimitID, OwnerModelConfig, mc.ID, mc.CreatedAt)
		}
	}
	type providerRow struct {
		Name        string
		RateLimitID *string
		CreatedAt   time.Time
	}
	var providers []providerRow
	if err := tx.Table("config_providers").Find(&providers).Error; err != nil {
		return err
	}
	for _, pr := range providers {
		if pr.RateLimitID != nil {
			rateLimits.Add(*pr.RateLimitID, OwnerProvider, pr.Name, pr.CreatedAt)
		}
	}

	var budgets []coreBudget
	if err := tx.Table("governance_budgets").Find(&budgets).Error; err != nil {
		return err
	}
	budgetClaims := ClaimsFor(plan, "governance_budgets")
	for _, b := range budgets {
		claim := func(ownerType string, id *string) {
			if id != nil && *id != "" {
				budgetClaims.Add(b.ID, ownerType, *id, b.CreatedAt)
			}
		}
		claim(tables.EntityTypeTeam, b.TeamID)
		claim(OwnerVirtualKey, b.VirtualKeyID)
		claim(tables.EntityTypeCustomer, b.CustomerID)
		claim("business_unit", b.BusinessUnitID)
		claim(OwnerModelConfig, b.ModelConfigID)
		if b.ProviderConfigID != nil {
			budgetClaims.Add(b.ID, OwnerProviderConfig, uintID(*b.ProviderConfigID), b.CreatedAt)
		}
	}
	return nil
}

// Verify checks every team and customer became one record with the same name, and every team's
// customer column became its primary link. A team stored before the cutover may have changed since, so
// it is not compared.
func (c Core) Verify(ctx context.Context, tx *gorm.DB, plan *Plan) error {
	var teams []coreTeam
	if err := tx.Table("governance_teams").Find(&teams).Error; err != nil {
		return err
	}
	byKey := map[[2]string]tables.TableEntity{}
	for _, e := range plan.Entities {
		byKey[[2]string{e.EntityType, e.ID}] = e
	}
	primary := map[string]string{}
	for _, l := range plan.Links {
		if l.ChildType == tables.EntityTypeTeam && l.ParentType == tables.EntityTypeCustomer && l.IsPrimary {
			primary[l.ChildID] = l.ParentID
		}
	}
	for _, t := range teams {
		if plan.Stored(tables.EntityTypeTeam, t.ID) {
			continue
		}
		e, ok := byKey[[2]string{tables.EntityTypeTeam, t.ID}]
		if !ok || e.Name != t.Name {
			plan.Add(SeverityStop, "team_not_copied", "team %s did not become a record with the same name", t.ID)
		}
		if t.CustomerID != nil && *t.CustomerID != "" && primary[t.ID] != *t.CustomerID {
			plan.Add(SeverityStop, "primary_customer_changed", "team %s's customer %s is not its primary link", t.ID, *t.CustomerID)
		}
	}
	var customers []coreCustomer
	if err := tx.Table("governance_customers").Find(&customers).Error; err != nil {
		return err
	}
	for _, cu := range customers {
		if plan.Stored(tables.EntityTypeCustomer, cu.ID) {
			continue
		}
		if e, ok := byKey[[2]string{tables.EntityTypeCustomer, cu.ID}]; !ok || e.Name != cu.Name {
			plan.Add(SeverityStop, "customer_not_copied", "customer %s did not become a record with the same name", cu.ID)
		}
	}
	return nil
}

// Apply clears the old rows' rate limit pointers once the limits name their owner. Nothing reads them
// again, and their foreign key would refuse deleting a copied record's rate limit.
func (Core) Apply(ctx context.Context, tx *gorm.DB, _ *Plan) error {
	for _, table := range []string{"governance_teams", "governance_customers"} {
		if err := ReleaseRateLimits(ctx, tx, table); err != nil {
			return err
		}
	}
	return nil
}

// ReleaseRateLimits clears rate_limit_id on every row of a retired table.
func ReleaseRateLimits(ctx context.Context, tx *gorm.DB, table string) error {
	if err := tx.WithContext(ctx).Table(table).Where("rate_limit_id IS NOT NULL").UpdateColumn("rate_limit_id", nil).Error; err != nil {
		return fmt.Errorf("release the rate limits of %s: %w", table, err)
	}
	return nil
}

// AddLink plans a link, keeping one link per child and parent; a repeat that marks it primary makes
// it primary. A child's first parent of a type is primary unless one is already marked. A link that is
// stored already is left as it is, and a stored primary parent stays the primary one.
func AddLink(plan *Plan, childType, childID, parentType, parentID string, primary bool) {
	hasPrimary := false
	for _, l := range plan.storedLinks {
		if l.ChildType != childType || l.ChildID != childID || l.ParentType != parentType {
			continue
		}
		if l.ParentID == parentID {
			return
		}
		hasPrimary = hasPrimary || l.IsPrimary
	}
	if hasPrimary {
		primary = false
	}
	for i := range plan.Links {
		l := &plan.Links[i]
		if l.ChildType != childType || l.ChildID != childID || l.ParentType != parentType {
			continue
		}
		if l.ParentID == parentID {
			l.IsPrimary = l.IsPrimary || (primary && !hasPrimaryOther(plan, childType, childID, parentType, parentID))
			return
		}
		hasPrimary = hasPrimary || l.IsPrimary
	}
	plan.Links = append(plan.Links, tables.TableEntityLink{
		ChildType: childType, ChildID: childID, ParentType: parentType, ParentID: parentID,
		IsPrimary: primary || !hasPrimary, Source: tables.EntityLinkSourceManual, CreatedAt: time.Now(),
	})
}

// hasPrimaryOther reports whether the plan already gives the child a different primary parent of the type.
func hasPrimaryOther(plan *Plan, childType, childID, parentType, parentID string) bool {
	for _, l := range plan.Links {
		if l.ChildType == childType && l.ChildID == childID && l.ParentType == parentType && l.ParentID != parentID && l.IsPrimary {
			return true
		}
	}
	return false
}
