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

// Plan is everything the cutover will write, and what it noticed while building it.
type Plan struct {
	Entities []tables.TableEntity
	Links    []tables.TableEntityLink
	Owners   []OwnerAssignment
	Findings []Finding
	// Data lets contributors hand state from planning to checking.
	Data map[string]any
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
// organization it owns after the core cutover has run.
func RunAs(ctx context.Context, db *gorm.DB, logger schemas.Logger, migrationID string, contributors ...Contributor) (*Report, error) {
	if done, err := doneAs(ctx, db, migrationID); err != nil || done {
		return &Report{Applied: done}, err
	}
	var report *Report
	err := configstore.RunSingleMigration(ctx, nil, db, logger, &migrator.Migration{
		ID: migrationID,
		Migrate: func(tx *gorm.DB) error {
			plan, err := buildAndVerify(ctx, tx, contributors)
			if err != nil {
				return err
			}
			report = reportOf(plan, false)
			if plan.Stops() {
				for _, f := range plan.Findings {
					logger.Error("[entity cutover] %s %s: %s", f.Severity, f.Code, f.Message)
				}
				return ErrStopped
			}
			if err := apply(ctx, tx, plan); err != nil {
				return err
			}
			for _, c := range contributors {
				if a, ok := c.(Applier); ok {
					if err := a.Apply(ctx, tx, plan); err != nil {
						return fmt.Errorf("%s: apply: %w", c.Name(), err)
					}
				}
			}
			report = reportOf(plan, true)
			for _, f := range plan.Findings {
				logger.Warn("[entity cutover] %s %s: %s", f.Severity, f.Code, f.Message)
			}
			return nil
		},
		Rollback: func(tx *gorm.DB) error { return nil },
	})
	if err != nil {
		return report, err
	}
	return report, nil
}

// buildAndVerify runs every contributor's planning, then every contributor's check.
func buildAndVerify(ctx context.Context, tx *gorm.DB, contributors []Contributor) (*Plan, error) {
	plan := &Plan{Data: map[string]any{}}
	for _, c := range contributors {
		if err := c.Plan(ctx, tx, plan); err != nil {
			return nil, fmt.Errorf("%s: plan: %w", c.Name(), err)
		}
	}
	AssignClaims(plan)
	assignKeyOwners(plan)
	if err := checkPlanShape(tx, plan); err != nil {
		return nil, err
	}
	for _, c := range contributors {
		if err := c.Verify(ctx, tx, plan); err != nil {
			return nil, fmt.Errorf("%s: verify: %w", c.Name(), err)
		}
	}
	return plan, nil
}

// checkPlanShape stops on records that would collide inside one type, and on links to records the
// plan does not create.
func checkPlanShape(tx *gorm.DB, plan *Plan) error {
	type key struct{ t, v string }
	ids, names, sources := map[key]bool{}, map[key]bool{}, map[key]bool{}
	// Records an earlier cutover already copied are valid link ends.
	existing := map[key]bool{}
	var rows []struct{ EntityType, ID string }
	if tx.Migrator().HasTable(&tables.TableEntity{}) {
		if err := tx.Table("governance_entities").Select("entity_type, id").Find(&rows).Error; err != nil {
			return err
		}
	}
	for _, r := range rows {
		existing[key{r.EntityType, r.ID}] = true
	}
	for _, e := range plan.Entities {
		if ids[key{e.EntityType, e.ID}] {
			plan.Add(SeverityStop, "duplicate_id", "two %s records have id %q", e.EntityType, e.ID)
		}
		ids[key{e.EntityType, e.ID}] = true
		if names[key{e.EntityType, e.Name}] {
			plan.Add(SeverityStop, "duplicate_name", "two %s records are named %q", e.EntityType, e.Name)
		}
		names[key{e.EntityType, e.Name}] = true
		if e.SourceID != nil && strings.TrimSpace(*e.SourceID) != "" {
			if sources[key{e.EntityType, *e.SourceID}] {
				plan.Add(SeverityStop, "duplicate_source_id", "two %s records have source id %q", e.EntityType, *e.SourceID)
			}
			sources[key{e.EntityType, *e.SourceID}] = true
		}
	}
	for _, l := range plan.Links {
		known := func(k key) bool { return ids[k] || existing[k] }
		if !known(key{l.ChildType, l.ChildID}) || !known(key{l.ParentType, l.ParentID}) {
			plan.Add(SeverityStop, "dangling_link", "%s %s is linked to %s %s, which does not exist", l.ChildType, l.ChildID, l.ParentType, l.ParentID)
		}
	}
	return nil
}

// apply writes the plan: records, then links, then owners.
func apply(ctx context.Context, tx *gorm.DB, plan *Plan) error {
	tx = tx.WithContext(ctx)
	if len(plan.Entities) > 0 {
		if err := tx.CreateInBatches(plan.Entities, 500).Error; err != nil {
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
	return nil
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

// OwnerCandidate is one row that claims to own a budget or rate limit.
type OwnerCandidate struct {
	OwnerType string
	OwnerID   string
	CreatedAt time.Time
}

// AssignOwners gives each row of table the oldest of the owners claiming it, by creation time then
// owner id, and reports every row that had more than one.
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
				losers = append(losers, c.OwnerType+" "+c.OwnerID)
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

// KeyOwner returns the owner recorded for a virtual key.
func KeyOwner(plan *Plan, keyID string) (OwnerCandidate, bool) {
	owners, _ := plan.Data[keyOwnersKey].(map[string]OwnerCandidate)
	o, ok := owners[keyID]
	return o, ok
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
