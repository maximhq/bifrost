package registry

import (
	"context"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
)

// CustomerByName names the customer collection's name index, for GetBy.
const CustomerByName = "name"

// Team is one team as request handling reads it: its name, the customer it belongs to, and its own
// content-logging decision. What it may use is its limit, a record of its own (LimitByScope).
type Team struct {
	ID, Name   string
	CustomerID string
	// DisableContentLogging is the team's own say on content logging: nil inherits, true turns
	// content off, false keeps it on.
	DisableContentLogging *bool
}

// Customer is one customer as request handling reads it: its name. What it may use is its limit, a record of its own
// (LimitByScope).
type Customer struct{ ID, Name string }

// HeldRateLimits returns which of the rate limits named, nil for none, belong to who names them: one an owner whose
// limits are windows now kept is left out.
func HeldRateLimits(ctx context.Context, db *gorm.DB, named []*string) ([]string, error) {
	var ids, held []string
	for _, id := range named {
		if id != nil {
			ids = append(ids, *id)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	q := configstore.WithoutKeptRateLimits(db.WithContext(ctx).Model(&tables.TableRateLimit{}))
	err := q.Where(queryscope.InStrings(q, "id", ids)).Pluck("id", &held).Error
	return held, err
}

// TeamID is a team record's primary key.
func TeamID(t *Team) string { return t.ID }

// TeamCustomerID is the customer a team belongs to, "" for none.
func TeamCustomerID(t *Team) string { return t.CustomerID }

// TeamsPage reads up to limit teams with IDs after the cursor, in ID order, and returns the next
// cursor, "" after the last page.
func TeamsPage(ctx context.Context, db *gorm.DB, after string, limit int) ([]*Team, string, error) {
	rows, err := readTeams(ctx, db, func(q *gorm.DB) *gorm.DB {
		return q.Where("id > ?", after).Order("id").Limit(limit)
	})
	if err != nil || len(rows) < limit {
		return rows, "", err
	}
	return rows, rows[len(rows)-1].ID, nil
}

// TeamsByID reads the teams with these IDs; an ID with no row is left out.
func TeamsByID(ctx context.Context, db *gorm.DB, ids []string) ([]*Team, error) {
	return readTeams(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where(queryscope.InStrings(q, "id", ids)) })
}

// TeamsByCustomers reads the teams belonging to these customers.
func TeamsByCustomers(ctx context.Context, db *gorm.DB, customerIDs []string) ([]*Team, error) {
	return readTeams(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where(queryscope.InStrings(q, "customer_id", customerIDs)) })
}

// readTeams loads the team rows where selects.
func readTeams(ctx context.Context, db *gorm.DB, where func(*gorm.DB) *gorm.DB) ([]*Team, error) {
	var rows []struct {
		ID, Name              string
		CustomerID            *string
		DisableContentLogging *bool
	}
	q := db.WithContext(ctx).Table("governance_teams").Select("id, name, customer_id, disable_content_logging")
	if err := where(q).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*Team, 0, len(rows))
	for _, r := range rows {
		out = append(out, &Team{
			ID: r.ID, Name: r.Name, CustomerID: deref(r.CustomerID), DisableContentLogging: r.DisableContentLogging,
		})
	}
	return out, nil
}

// CustomerID is a customer record's primary key.
func CustomerID(c *Customer) string { return c.ID }

// CustomerName is a customer's key in the name index.
func CustomerName(c *Customer) string { return c.Name }

// CustomersPage reads up to limit customers with IDs after the cursor, in ID order, and returns
// the next cursor, "" after the last page.
func CustomersPage(ctx context.Context, db *gorm.DB, after string, limit int) ([]*Customer, string, error) {
	rows, err := readCustomers(ctx, db, func(q *gorm.DB) *gorm.DB {
		return q.Where("id > ?", after).Order("id").Limit(limit)
	})
	if err != nil || len(rows) < limit {
		return rows, "", err
	}
	return rows, rows[len(rows)-1].ID, nil
}

// CustomersByID reads the customers with these IDs; an ID with no row is left out.
func CustomersByID(ctx context.Context, db *gorm.DB, ids []string) ([]*Customer, error) {
	return readCustomers(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where(queryscope.InStrings(q, "id", ids)) })
}

// readCustomers loads the customer rows where selects.
func readCustomers(ctx context.Context, db *gorm.DB, where func(*gorm.DB) *gorm.DB) ([]*Customer, error) {
	var rows []*Customer
	err := where(db.WithContext(ctx).Table("governance_customers").Select("id, name")).Scan(&rows).Error
	return rows, err
}
