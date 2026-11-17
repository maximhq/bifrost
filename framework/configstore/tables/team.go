package tables

import (
	"encoding/json"
	"strings"
	"time"

	"gorm.io/gorm"
)

// LegacyTeam is a row of the retired governance_teams table. Teams are entity records now; this
// model is kept only for migrations and the one-time entity cutover, and nothing else reads or
// writes the table.
type LegacyTeam struct {
	ID          string  `gorm:"primaryKey;type:varchar(255)" json:"id"`
	Name        string  `gorm:"type:varchar(255);not null;uniqueIndex" json:"name"`
	CustomerID  *string `gorm:"type:varchar(255);index" json:"customer_id,omitempty"` // A team can belong to a customer
	RateLimitID *string `gorm:"type:varchar(255);index" json:"rate_limit_id,omitempty"`
	SourceID    *string `gorm:"type:varchar(255);uniqueIndex" json:"source_id,omitempty"`

	// Relationships, as the old migrations declared them.
	Customer  *LegacyCustomer     `gorm:"foreignKey:CustomerID" json:"customer,omitempty"`
	Budgets   []LegacyOwnedBudget `gorm:"foreignKey:TeamID;constraint:OnDelete:CASCADE" json:"budgets,omitempty"`
	RateLimit *TableRateLimit     `gorm:"foreignKey:RateLimitID" json:"rate_limit,omitempty"`

	Profile       *string        `gorm:"type:text" json:"-"`
	ParsedProfile map[string]any `gorm:"-" json:"profile"`

	Config       *string        `gorm:"type:text" json:"-"`
	ParsedConfig map[string]any `gorm:"-" json:"config"`

	Claims       *string        `gorm:"type:text" json:"-"`
	ParsedClaims map[string]any `gorm:"-" json:"claims"`

	CalendarAligned bool `gorm:"default:false" json:"calendar_aligned"`

	// AccessProfile is a config-file-only field naming the enterprise access profile the team holds
	// in place of budgets and a rate limit of its own. Not persisted: the enterprise build attaches the
	// profile when this entry is written from config.json (see Config.GovernanceFileSync). Part of the
	// config hash, so changing it in the file is a change to the team's declaration.
	AccessProfile string `gorm:"-" json:"access_profile,omitempty"`
	// DisableContentLogging is the team's own say on whether request and response content is
	// persisted for its traffic. Tri-state on purpose: nil inherits (the layers below the team, then
	// client.disable_content_logging), true forces content off, false forces it on. The team sits
	// above the user and every credential, so its decision cannot be reopened by a virtual key or
	// provider key. No gorm default: a default tag would make GORM write the default for a nil
	// pointer on insert and collapse "inherit" into "false".
	DisableContentLogging *bool `gorm:"type:boolean" json:"disable_content_logging,omitempty"`

	// Config hash is used to detect the changes synced from config.json file
	// Every time we sync the config.json file, we will update the config hash
	ConfigHash string `gorm:"type:varchar(255);null" json:"config_hash"`

	CreatedAt time.Time `gorm:"index;not null" json:"created_at"`
	UpdatedAt time.Time `gorm:"index;not null" json:"updated_at"`
}

// TableName sets the table name for each model
func (LegacyTeam) TableName() string { return "governance_teams" }

// BeforeSave hook for LegacyTeam to serialize JSON fields
func (t *LegacyTeam) BeforeSave(tx *gorm.DB) error {
	if t.SourceID != nil {
		v := strings.TrimSpace(*t.SourceID)
		if v == "" {
			t.SourceID = nil
		} else {
			*t.SourceID = v
		}
	}
	if t.ParsedProfile != nil {
		data, err := json.Marshal(t.ParsedProfile)
		if err != nil {
			return err
		}
		t.Profile = new(string(data))
	} else {
		t.Profile = nil
	}
	if t.ParsedConfig != nil {
		data, err := json.Marshal(t.ParsedConfig)
		if err != nil {
			return err
		}
		t.Config = new(string(data))
	} else {
		t.Config = nil
	}
	if t.ParsedClaims != nil {
		data, err := json.Marshal(t.ParsedClaims)
		if err != nil {
			return err
		}
		t.Claims = new(string(data))
	} else {
		t.Claims = nil
	}
	return nil
}

// AfterFind deserializes the JSON fields.
func (t *LegacyTeam) AfterFind(tx *gorm.DB) error {
	if t.Profile != nil {
		if err := json.Unmarshal([]byte(*t.Profile), &t.ParsedProfile); err != nil {
			return err
		}
	}
	if t.Config != nil {
		if err := json.Unmarshal([]byte(*t.Config), &t.ParsedConfig); err != nil {
			return err
		}
	}
	if t.Claims != nil {
		if err := json.Unmarshal([]byte(*t.Claims), &t.ParsedClaims); err != nil {
			return err
		}
	}
	return nil
}

// LegacyOwnedBudget is the owner columns of a governance_budgets row as the retired per-kind owners
// referenced them. Migrations only.
type LegacyOwnedBudget struct {
	ID             string  `gorm:"primaryKey;type:varchar(255)"`
	TeamID         *string `gorm:"type:varchar(255);index"`
	CustomerID     *string `gorm:"type:varchar(255);index"`
	BusinessUnitID *string `gorm:"type:varchar(255);index"`
}

// TableName sets the table name.
func (LegacyOwnedBudget) TableName() string { return "governance_budgets" }

// LegacyOwnedVirtualKey is the owner columns of a governance_virtual_keys row, retired in favour of
// the owner pair. Migrations and the cutover only.
type LegacyOwnedVirtualKey struct {
	ID             string  `gorm:"primaryKey;type:varchar(255)"`
	TeamID         *string `gorm:"type:varchar(255);index"`
	CustomerID     *string `gorm:"type:varchar(255);index"`
	BusinessUnitID *string `gorm:"type:varchar(255);index"`
}

// TableName sets the table name.
func (LegacyOwnedVirtualKey) TableName() string { return "governance_virtual_keys" }
