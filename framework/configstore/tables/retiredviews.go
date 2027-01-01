package tables

import (
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// RetiredOwnerIDs are the per-kind owner fields responses still carry beside the owner pair.
// Deprecated: read owner_type and owner_id.
type RetiredOwnerIDs struct {
	TeamID         *string `json:"team_id,omitempty"`
	CustomerID     *string `json:"customer_id,omitempty"`
	BusinessUnitID *string `json:"business_unit_id,omitempty"`
}

// RetiredOwnerIDsOf spreads an owner pair into the per-kind fields. Any other kind of owner fills none.
func RetiredOwnerIDsOf(ownerType, ownerID *string) RetiredOwnerIDs {
	var ids RetiredOwnerIDs
	if ownerType == nil || ownerID == nil {
		return ids
	}
	switch *ownerType {
	case EntityTypeTeam:
		ids.TeamID = ownerID
	case EntityTypeCustomer:
		ids.CustomerID = ownerID
	case schemas.EntityTypeBusinessUnit:
		ids.BusinessUnitID = ownerID
	}
	return ids
}

// BudgetView is a budget as the routes that predate entity records return it.
type BudgetView struct {
	TableBudget
	RetiredOwnerIDs
}

// BudgetViews shapes budgets for those routes. Nil stays nil, so an empty list is still left out.
func BudgetViews(budgets []TableBudget) []BudgetView {
	if budgets == nil {
		return nil
	}
	views := make([]BudgetView, len(budgets))
	for i, b := range budgets {
		views[i] = BudgetView{TableBudget: b, RetiredOwnerIDs: RetiredOwnerIDsOf(b.OwnerType, b.OwnerID)}
	}
	return views
}

// TeamView is a team record as the team routes and virtual key responses return it.
type TeamView struct {
	ID                    string            `json:"id"`
	Name                  string            `json:"name"`
	CustomerID            *string           `json:"customer_id,omitempty"`
	RateLimitID           *string           `json:"rate_limit_id,omitempty"`
	SourceID              *string           `json:"source_id,omitempty"`
	Customer              *CustomerView     `json:"customer,omitempty"`
	Budgets               []BudgetView      `json:"budgets,omitempty"`
	RateLimit             *TableRateLimit   `json:"rate_limit,omitempty"`
	VirtualKeys           []TableVirtualKey `json:"virtual_keys,omitempty"`
	VirtualKeyCount       int64             `json:"virtual_key_count"`
	Profile               map[string]any    `json:"profile"`
	Config                map[string]any    `json:"config"`
	Claims                map[string]any    `json:"claims"`
	CalendarAligned       bool              `json:"calendar_aligned"`
	DisableContentLogging *bool             `json:"disable_content_logging,omitempty"`
	ConfigHash            string            `json:"config_hash"`
	CreatedAt             time.Time         `json:"created_at"`
	UpdatedAt             time.Time         `json:"updated_at"`
}

// CustomerView is a customer record as the customer routes and virtual key responses return it.
type CustomerView struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	RateLimitID     *string           `json:"rate_limit_id,omitempty"`
	Budgets         []BudgetView      `json:"budgets,omitempty"`
	RateLimit       *TableRateLimit   `json:"rate_limit,omitempty"`
	Teams           []TeamView        `json:"teams"`
	VirtualKeys     []TableVirtualKey `json:"virtual_keys"`
	VirtualKeyCount int64             `json:"virtual_key_count"`
	TeamCount       int               `json:"team_count"`
	CalendarAligned bool              `json:"calendar_aligned"`
	ConfigHash      string            `json:"config_hash"`
	CreatedAt       time.Time         `json:"created_at"`
	UpdatedAt       time.Time         `json:"updated_at"`
}

// NewTeamView shapes a team record, without the customer it is linked to.
func NewTeamView(e *TableEntity) TeamView {
	return TeamView{
		ID: e.ID, Name: e.Name, SourceID: e.SourceID,
		RateLimitID: e.RateLimitID(), RateLimit: e.RateLimit, Budgets: BudgetViews(e.Budgets),
		VirtualKeyCount: e.VirtualKeyCount,
		Profile:         e.ParsedProfile, Config: e.ParsedConfig, Claims: e.ParsedClaims,
		CalendarAligned: e.CalendarAligned, DisableContentLogging: e.DisableContentLogging,
		ConfigHash: e.ConfigHash, CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt,
	}
}

// NewCustomerView shapes a customer record, without its teams and keys.
func NewCustomerView(e *TableEntity) CustomerView {
	return CustomerView{
		ID: e.ID, Name: e.Name,
		RateLimitID: e.RateLimitID(), RateLimit: e.RateLimit, Budgets: BudgetViews(e.Budgets),
		VirtualKeyCount: e.VirtualKeyCount, CalendarAligned: e.CalendarAligned,
		ConfigHash: e.ConfigHash, CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt,
	}
}

// SetCustomer places the team under a customer, both as an ID and as a nested record.
func (t *TeamView) SetCustomer(customer *CustomerView) {
	t.CustomerID, t.Customer = &customer.ID, customer
}
