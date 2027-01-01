// Package entitycutover copies the organization from its per-kind tables into entity types, records
// and links, and gives every virtual key, budget and rate limit one owner, in a single transaction.
//
// It builds a plan from the old rows, checks it, and only then applies it. Contributors supply parts
// of both: this package ships the one for teams, customers and the rows every build owns, and a
// deployment that keeps more of the organization registers its own. Run records itself as a
// migration, so it applies once; Preflight runs the same plan and check without writing.
package entitycutover

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/migrator"
	"gorm.io/gorm"
)

// MigrationID is the id the cutover records in the migrations table once applied.
const MigrationID = "entity_cutover_v1"

// Owner kinds this package assigns besides entity types.
const (
	OwnerVirtualKey     = "virtual_key"
	OwnerProviderConfig = "provider_config"
	OwnerModelConfig    = "model_config"
	OwnerProvider       = "provider"
)

// Severity says what a finding does to the cutover.
type Severity string

const (
	// SeverityInfo is reported and changes nothing.
	SeverityInfo Severity = "info"
	// SeverityApplied is a deliberate difference the cutover applies and reports, such as a budget
	// that had two owners keeping its oldest.
	SeverityApplied Severity = "applied"
	// SeverityStop prevents the cutover from applying.
	SeverityStop Severity = "stop"
)

// Finding is one thing the plan or the check noticed.
type Finding struct {
	Severity Severity `json:"severity"`
	Code     string   `json:"code"`
	Message  string   `json:"message"`
}

// OwnerAssignment gives one row of a table its owner.
type OwnerAssignment struct {
	Table     string
	RowID     string
	OwnerType string
	OwnerID   string
}

// RateLimitCopy gives a record its own copy of a rate limit another holder keeps.
type RateLimitCopy struct {
	RowID     string
	OwnerType string
	OwnerID   string
}

// Plan is everything the cutover will write, and what it noticed while building it.
type Plan struct {
	Entities []tables.TableEntity
	Links    []tables.TableEntityLink
	Owners   []OwnerAssignment
	Copies   []RateLimitCopy
	Findings []Finding
	// Data lets contributors hand state from planning to checking.
	Data map[string]any
	// storedEntities and storedLinks are what the entity tables held before planning, so a cutover that
	// runs after another plans only what is missing.
	storedEntities map[recordKey]bool
	storedLinks    []tables.TableEntityLink
	// plannedEntities indexes the first indexed records of Entities.
	plannedEntities map[recordKey]bool
	indexed         int
}

// recordKey names a record by its type and id.
type recordKey struct{ entityType, id string }

// HasRecord reports whether the record is stored already, or planned.
func (p *Plan) HasRecord(entityType, id string) bool {
	// Contributors append to Entities directly, so the index catches up here.
	if p.plannedEntities == nil {
		p.plannedEntities = map[recordKey]bool{}
	}
	for ; p.indexed < len(p.Entities); p.indexed++ {
		e := &p.Entities[p.indexed]
		p.plannedEntities[recordKey{e.EntityType, e.ID}] = true
	}
	return p.storedEntities[recordKey{entityType, id}] || p.plannedEntities[recordKey{entityType, id}]
}

// Stored reports whether the record was stored before this cutover.
func (p *Plan) Stored(entityType, id string) bool {
	return p.storedEntities[recordKey{entityType, id}]
}

// Add records a finding.
func (p *Plan) Add(severity Severity, code, format string, args ...any) {
	p.Findings = append(p.Findings, Finding{Severity: severity, Code: code, Message: fmt.Sprintf(format, args...)})
}

// Stops reports whether any finding prevents applying.
func (p *Plan) Stops() bool {
	return slices.ContainsFunc(p.Findings, func(f Finding) bool { return f.Severity == SeverityStop })
}

// Contributor supplies part of the plan from the old rows, and checks the plan against them.
type Contributor interface {
	// Name names the contributor in reports.
	Name() string
	// Plan adds records, links, owners and findings to plan from the rows tx reads.
	Plan(ctx context.Context, tx *gorm.DB, plan *Plan) error
	// Verify compares what the old rows say with what the plan will produce, adding a stop finding for
	// every difference that is not deliberate.
	Verify(ctx context.Context, tx *gorm.DB, plan *Plan) error
}

// Applier is a contributor that writes rows of its own after the plan's records, links and owners,
// in the same transaction.
type Applier interface {
	Apply(ctx context.Context, tx *gorm.DB, plan *Plan) error
}

// Report is what a preflight or a run concluded.
type Report struct {
	Applied   bool      `json:"applied"`
	Entities  int       `json:"entities"`
	Links     int       `json:"links"`
	Owners    int       `json:"owners"`
	Findings  []Finding `json:"findings"`
	Completed time.Time `json:"completed,omitzero"`
}

// ErrStopped is returned when the check found a difference that prevents the cutover.
var ErrStopped = errors.New("entity cutover stopped: the check found differences, see the report")

// Done reports whether the cutover has already been applied.
func Done(ctx context.Context, db *gorm.DB) (bool, error) {
	return doneAs(ctx, db, MigrationID)
}

// doneAs reports whether a cutover recorded under migrationID has been applied.
func doneAs(ctx context.Context, db *gorm.DB, migrationID string) (bool, error) {
	mg := db.WithContext(ctx).Migrator()
	if !mg.HasTable(migrator.DefaultOptions.TableName) {
		return false, nil
	}
	var count int64
	err := db.WithContext(ctx).Table(migrator.DefaultOptions.TableName).
		Where(migrator.DefaultOptions.IDColumnName+" = ?", migrationID).Count(&count).Error
	return count > 0, err
}

// Preflight builds and checks the plan without writing anything.
func Preflight(ctx context.Context, db *gorm.DB, contributors ...Contributor) (*Report, error) {
	var plan *Plan
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		plan, err = buildAndVerify(ctx, tx, contributors)
		if err != nil {
			return err
		}
		return errRollback
	})
	if err != nil && !errors.Is(err, errRollback) {
		return nil, err
	}
	return reportOf(plan, false), nil
}

// errRollback ends a read-only transaction.
var errRollback = errors.New("rollback")

// Run builds, checks and applies the plan once, recording itself as a migration. It returns the
// report, and ErrStopped with the report when the check found a difference that is not deliberate.
// A cutover already applied is a no-op.
func Run(ctx context.Context, db *gorm.DB, logger schemas.Logger, contributors ...Contributor) (*Report, error) {
	return RunAs(ctx, db, logger, MigrationID, contributors...)
}

// RunAs is Run recorded under its own migration id, for a deployment that copies the parts of the
// organization it owns after the core cutover has run. It holds the cluster's migration lock, so of
// several servers starting together one copies and the others find it done.
func RunAs(ctx context.Context, db *gorm.DB, logger schemas.Logger, migrationID string, contributors ...Contributor) (*Report, error) {
	if done, err := doneAs(ctx, db, migrationID); err != nil || done {
		return &Report{Applied: done}, err
	}
	var report *Report
	err := configstore.WithMigrationLock(ctx, db, logger, func() error {
		if done, err := doneAs(ctx, db, migrationID); err != nil || done {
			report = &Report{Applied: done}
			return err
		}
		return configstore.RunSingleMigration(ctx, nil, db, logger, &migrator.Migration{
			ID: migrationID,
			Migrate: func(tx *gorm.DB) error {
				var err error
				report, err = migrate(ctx, tx, logger, contributors)
				return err
			},
			Rollback: func(tx *gorm.DB) error { return nil },
		})
	})
	// Without a lock to wait on, another process may apply the migration after the check above.
	if err == nil && report == nil {
		report = &Report{Applied: true}
	}
	return report, err
}

// migrate builds, checks and applies the plan inside the migration's transaction.
func migrate(ctx context.Context, tx *gorm.DB, logger schemas.Logger, contributors []Contributor) (*Report, error) {
	plan, err := buildAndVerify(ctx, tx, contributors)
	if err != nil {
		return nil, err
	}
	if plan.Stops() {
		for _, f := range plan.Findings {
			logger.Error("[entity cutover] %s %s: %s", f.Severity, f.Code, f.Message)
		}
		return reportOf(plan, false), ErrStopped
	}
	if err := apply(ctx, tx, plan); err != nil {
		return reportOf(plan, false), err
	}
	for _, c := range contributors {
		if a, ok := c.(Applier); ok {
			if err := a.Apply(ctx, tx, plan); err != nil {
				return reportOf(plan, false), fmt.Errorf("%s: apply: %w", c.Name(), err)
			}
		}
	}
	for _, f := range plan.Findings {
		logger.Warn("[entity cutover] %s %s: %s", f.Severity, f.Code, f.Message)
	}
	return reportOf(plan, true), nil
}

// buildAndVerify runs every contributor's planning, then every contributor's check.
func buildAndVerify(ctx context.Context, tx *gorm.DB, contributors []Contributor) (*Plan, error) {
	plan := &Plan{Data: map[string]any{}, storedEntities: map[recordKey]bool{}}
	if err := loadStored(tx, plan); err != nil {
		return nil, err
	}
	for _, c := range contributors {
		if err := c.Plan(ctx, tx, plan); err != nil {
			return nil, fmt.Errorf("%s: plan: %w", c.Name(), err)
		}
	}
	if err := dropOwnedClaims(tx, plan); err != nil {
		return nil, err
	}
	AssignClaims(plan)
	assignKeyOwners(plan)
	checkPlanShape(plan)
	for _, c := range contributors {
		if err := c.Verify(ctx, tx, plan); err != nil {
			return nil, fmt.Errorf("%s: verify: %w", c.Name(), err)
		}
	}
	return plan, nil
}

// loadStored reads the records and links the entity tables already hold.
func loadStored(tx *gorm.DB, plan *Plan) error {
	if tx.Migrator().HasTable(&tables.TableEntity{}) {
		var rows []struct{ EntityType, ID string }
		if err := tx.Table("governance_entities").Select("entity_type, id").Find(&rows).Error; err != nil {
			return fmt.Errorf("read stored records: %w", err)
		}
		for _, r := range rows {
			plan.storedEntities[recordKey{r.EntityType, r.ID}] = true
		}
	}
	if tx.Migrator().HasTable(&tables.TableEntityLink{}) {
		if err := tx.Find(&plan.storedLinks).Error; err != nil {
			return fmt.Errorf("read stored links: %w", err)
		}
	}
	return nil
}

// copyRateLimit plans a copy of a shared rate limit for a record that does not keep the original, which
// would otherwise be left without a limit. It reports false for a budget or a claimant that is not a record.
func copyRateLimit(plan *Plan, table, rowID, holder string, c OwnerCandidate) bool {
	if table != rateLimitsTable || !tables.IsEntityOwnerType(c.OwnerType) {
		return false
	}
	plan.Copies = append(plan.Copies, RateLimitCopy{RowID: rowID, OwnerType: c.OwnerType, OwnerID: c.OwnerID})
	plan.Add(SeverityApplied, "shared_"+table, "%s %s was shared; %s keeps it and %s %s gets a copy with the usage so far",
		table, rowID, holder, c.OwnerType, c.OwnerID)
	return true
}

// dropOwnedClaims leaves a budget or rate limit that has an owner with it: whatever an earlier cutover
// or a later write settled stands. A claim by another owner is reported.
func dropOwnedClaims(tx *gorm.DB, plan *Plan) error {
	for key, value := range plan.Data {
		table, isClaims := strings.CutPrefix(key, "claims:")
		claims, _ := value.(Claims)
		if !isClaims || len(claims) == 0 {
			continue
		}
		var rows []struct{ ID, OwnerType, OwnerID string }
		if err := tx.Table(table).Select("id, owner_type, owner_id").
			Where("owner_type IS NOT NULL AND owner_type <> '' AND owner_id IS NOT NULL AND owner_id <> ''").Find(&rows).Error; err != nil {
			return fmt.Errorf("read the owners of %s: %w", table, err)
		}
		for _, r := range rows {
			for _, c := range claims[r.ID] {
				if c.OwnerType != r.OwnerType || c.OwnerID != r.OwnerID {
					if copyRateLimit(plan, table, r.ID, r.OwnerType+" "+r.OwnerID, c) {
						continue
					}
					plan.Add(SeverityApplied, "owner_kept_"+table, "%s %s belongs to %s %s, which keeps it; %s %s held it too",
						table, r.ID, r.OwnerType, r.OwnerID, c.OwnerType, c.OwnerID)
				}
			}
			delete(claims, r.ID)
		}
	}
	return nil
}

// checkPlanShape stops on records that would collide inside one type, and on links to records that
// neither exist nor are planned.
func checkPlanShape(plan *Plan) {
	type key = recordKey
	ids, names, sources := map[key]bool{}, map[key]bool{}, map[key]bool{}
	for _, e := range plan.Entities {
		if ids[key{e.EntityType, e.ID}] {
			plan.Add(SeverityStop, "duplicate_id", "two %s records have id %q", e.EntityType, e.ID)
		}
		ids[key{e.EntityType, e.ID}] = true
		if names[key{e.EntityType, e.Name}] {
			plan.Add(SeverityStop, "duplicate_name", "two %s records are named %q", e.EntityType, e.Name)
		}
		names[key{e.EntityType, e.Name}] = true
		// Compared as they are written, trimmed.
		if source := trimmedOrNil(e.SourceID); source != nil {
			if sources[key{e.EntityType, *source}] {
				plan.Add(SeverityStop, "duplicate_source_id", "two %s records have source id %q", e.EntityType, *source)
			}
			sources[key{e.EntityType, *source}] = true
		}
	}
	for _, l := range plan.Links {
		known := func(k key) bool { return ids[k] || plan.storedEntities[k] }
		if !known(key{l.ChildType, l.ChildID}) || !known(key{l.ParentType, l.ParentID}) {
			plan.Add(SeverityStop, "dangling_link", "%s %s is linked to %s %s, which does not exist", l.ChildType, l.ChildID, l.ParentType, l.ParentID)
		}
	}
}

// apply writes the plan: records, then links, then owners.
func apply(ctx context.Context, tx *gorm.DB, plan *Plan) error {
	tx = tx.WithContext(ctx)
	if len(plan.Entities) > 0 {
		for i := range plan.Entities {
			plan.Entities[i].SourceID = trimmedOrNil(plan.Entities[i].SourceID)
		}
		// Written without hooks, which would rebuild the JSON fields from parsed maps the plan does not fill.
		if err := tx.Session(&gorm.Session{SkipHooks: true}).CreateInBatches(plan.Entities, 500).Error; err != nil {
			return fmt.Errorf("copy entity records: %w", err)
		}
	}
	if len(plan.Links) > 0 {
		if err := tx.CreateInBatches(plan.Links, 500).Error; err != nil {
			return fmt.Errorf("copy entity links: %w", err)
		}
	}
	for _, o := range plan.Owners {
		if err := tx.Table(o.Table).Where("id = ?", o.RowID).
			UpdateColumns(map[string]any{"owner_type": o.OwnerType, "owner_id": o.OwnerID}).Error; err != nil {
			return fmt.Errorf("set owner of %s %s: %w", o.Table, o.RowID, err)
		}
	}
	for _, c := range plan.Copies {
		var row tables.TableRateLimit
		if err := tx.Where("id = ?", c.RowID).Take(&row).Error; err != nil {
			return fmt.Errorf("read shared rate limit %s: %w", c.RowID, err)
		}
		row.ID = tables.RateLimitCopyID(c.RowID, c.OwnerType, c.OwnerID)
		row.OwnerType, row.OwnerID = &c.OwnerType, &c.OwnerID
		if err := tx.Session(&gorm.Session{SkipHooks: true}).Create(&row).Error; err != nil {
			return fmt.Errorf("copy rate limit %s for %s %s: %w", c.RowID, c.OwnerType, c.OwnerID, err)
		}
	}
	return nil
}

// trimmedOrNil trims a source id as a record's save does, and returns nil for a blank one.
func trimmedOrNil(s *string) *string {
	if s == nil {
		return nil
	}
	trimmed := strings.TrimSpace(*s)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

// reportOf summarizes a plan.
func reportOf(plan *Plan, applied bool) *Report {
	if plan == nil {
		return &Report{}
	}
	r := &Report{Applied: applied, Entities: len(plan.Entities), Links: len(plan.Links), Owners: len(plan.Owners), Findings: plan.Findings}
	if applied {
		r.Completed = time.Now()
	}
	return r
}

// rateLimitsTable is the one table whose rows several holders could name.
const rateLimitsTable = "governance_rate_limits"

// OwnerCandidate is one row that claims to own a budget or rate limit.
type OwnerCandidate struct {
	OwnerType string
	OwnerID   string
	CreatedAt time.Time
}

// AssignOwners gives each row of table the oldest of the owners claiming it, by creation time then
// owner id, and reports every row that had more than one. A record that loses a rate limit gets a copy.
func AssignOwners(plan *Plan, table string, claims map[string][]OwnerCandidate) {
	rowIDs := make([]string, 0, len(claims))
	for id := range claims {
		rowIDs = append(rowIDs, id)
	}
	slices.Sort(rowIDs)
	for _, rowID := range rowIDs {
		candidates := claims[rowID]
		slices.SortFunc(candidates, func(a, b OwnerCandidate) int {
			if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
				return c
			}
			return strings.Compare(a.OwnerType+":"+a.OwnerID, b.OwnerType+":"+b.OwnerID)
		})
		unique := slices.CompactFunc(slices.Clone(candidates), func(a, b OwnerCandidate) bool {
			return a.OwnerType == b.OwnerType && a.OwnerID == b.OwnerID
		})
		winner := unique[0]
		plan.Owners = append(plan.Owners, OwnerAssignment{Table: table, RowID: rowID, OwnerType: winner.OwnerType, OwnerID: winner.OwnerID})
		if len(unique) > 1 {
			var losers []string
			for _, c := range unique[1:] {
				if copyRateLimit(plan, table, rowID, winner.OwnerType+" "+winner.OwnerID, c) {
					continue
				}
				losers = append(losers, c.OwnerType+" "+c.OwnerID)
			}
			if len(losers) == 0 {
				continue
			}
			plan.Add(SeverityApplied, "shared_"+table, "%s %s was held by %s %s and %s; %s %s keeps it",
				table, rowID, winner.OwnerType, winner.OwnerID, strings.Join(losers, ", "), winner.OwnerType, winner.OwnerID)
		}
	}
}

// Claims collects the owners claiming each row, keyed by row id.
type Claims map[string][]OwnerCandidate

// Add records that ownerType ownerID claims rowID.
func (c Claims) Add(rowID, ownerType, ownerID string, createdAt time.Time) {
	if rowID == "" || ownerID == "" {
		return
	}
	c[rowID] = append(c[rowID], OwnerCandidate{OwnerType: ownerType, OwnerID: ownerID, CreatedAt: createdAt})
}

// ClaimsFor returns the claims map a plan collects for one table, so several contributors add to it
// before AssignClaims settles it.
func ClaimsFor(plan *Plan, table string) Claims {
	key := "claims:" + table
	if c, ok := plan.Data[key].(Claims); ok {
		return c
	}
	c := Claims{}
	plan.Data[key] = c
	return c
}

// AssignClaims settles every table's collected claims into owner assignments. The last contributor
// to plan calls it; it is idempotent per table.
func AssignClaims(plan *Plan) {
	var keys []string
	for k := range plan.Data {
		if strings.HasPrefix(k, "claims:") {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		if plan.Data["assigned:"+k] != nil {
			continue
		}
		AssignOwners(plan, strings.TrimPrefix(k, "claims:"), plan.Data[k].(Claims))
		plan.Data["assigned:"+k] = true
	}
}

// uintID renders an integer row id the way owner ids are stored.
func uintID(id uint) string { return strconv.FormatUint(uint64(id), 10) }

// keyOwnersKey is where contributors record each virtual key's owner before it is settled.
const keyOwnersKey = "virtual_key_owners"

// SetKeyOwner records the owner a virtual key gets. A later contributor may replace it.
func SetKeyOwner(plan *Plan, keyID, ownerType, ownerID string) {
	owners, _ := plan.Data[keyOwnersKey].(map[string]OwnerCandidate)
	if owners == nil {
		owners = map[string]OwnerCandidate{}
		plan.Data[keyOwnersKey] = owners
	}
	owners[keyID] = OwnerCandidate{OwnerType: ownerType, OwnerID: ownerID}
}

// assignKeyOwners turns the recorded key owners into owner assignments.
func assignKeyOwners(plan *Plan) {
	owners, _ := plan.Data[keyOwnersKey].(map[string]OwnerCandidate)
	ids := make([]string, 0, len(owners))
	for id := range owners {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		o := owners[id]
		plan.Owners = append(plan.Owners, OwnerAssignment{Table: "governance_virtual_keys", RowID: id, OwnerType: o.OwnerType, OwnerID: o.OwnerID})
	}
}
