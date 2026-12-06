package tables

import "time"

// TableCircuitBreakerConfig holds the workspace's circuit breaker policies as
// one JSON document. There is only ever one row: policies are a small
// configuration set and the management API replaces them as a whole.
type TableCircuitBreakerConfig struct {
	ID           int       `gorm:"primaryKey" json:"id"`
	PoliciesJSON string    `gorm:"column:policies_json;type:text;not null" json:"policies_json"`
	UpdatedAt    time.Time `gorm:"index;not null" json:"updated_at"`
}

// TableName pins the physical table name.
func (TableCircuitBreakerConfig) TableName() string { return "circuit_breaker_config" }
