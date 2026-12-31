package tables

import (
	"fmt"
	"time"

	"gorm.io/gorm"
)

// TableRateLimit defines rate limiting rules for virtual keys using flexible max+reset approach
type TableRateLimit struct {
	ID string `gorm:"primaryKey;type:varchar(255)" json:"id"`

	// Token limits with flexible duration
	TokenMaxLimit      *int64    `gorm:"default:null" json:"token_max_limit,omitempty"`          // Maximum tokens allowed
	TokenResetDuration *string   `gorm:"type:varchar(50)" json:"token_reset_duration,omitempty"` // e.g., "30s", "5m", "1h", "1d", "1w", "1M", "1Y", or "never"
	TokenCurrentUsage  int64     `gorm:"default:0" json:"token_current_usage"`                   // Current token usage
	TokenLastReset     time.Time `gorm:"index" json:"token_last_reset"`                          // Last time token counter was reset

	// TokenUsageResetEpoch records an actual usage clear, not calendar adoption.
	TokenUsageResetEpoch int64 `gorm:"type:bigint;not null;default:0" json:"token_usage_reset_epoch"`

	// ExcludeCachedReadTokens leaves the tokens a provider served from its prompt
	// cache out of the token count this limit charges: a request is charged its
	// total tokens minus its cached read tokens. Cache writes always count. False
	// (the default) charges the total.
	ExcludeCachedReadTokens bool `gorm:"not null;default:false" json:"exclude_cached_read_tokens"`

	// KeepStoredExcludeCachedReadTokens asks an update of this row to keep the stored
	// ExcludeCachedReadTokens, read under the update's row lock, instead of the value
	// on this struct. A write whose request leaves the flag out sets it, so a flag saved
	// after that write read the row survives. Never persisted or serialized.
	KeepStoredExcludeCachedReadTokens bool `gorm:"-" json:"-"`

	// Request limits with flexible duration
	RequestMaxLimit      *int64    `gorm:"default:null" json:"request_max_limit,omitempty"`          // Maximum requests allowed
	RequestResetDuration *string   `gorm:"type:varchar(50)" json:"request_reset_duration,omitempty"` // e.g., "30s", "5m", "1h", "1d", "1w", "1M", "1Y", or "never"
	RequestCurrentUsage  int64     `gorm:"default:0" json:"request_current_usage"`                   // Current request usage
	RequestLastReset     time.Time `gorm:"index" json:"request_last_reset"`                          // Last time request counter was reset

	// RequestUsageResetEpoch is independent of token resets; zero means unknown.
	RequestUsageResetEpoch int64 `gorm:"type:bigint;not null;default:0" json:"request_usage_reset_epoch"`

	// Deprecated: set calendar_aligned on the parent access profile / VK / team
	// instead. Kept for backward compatibility with older config.json files;
	// loading config.json promotes any true value here to the owner's top-level
	// CalendarAligned.
	CalendarAlignedInput *bool `gorm:"-" json:"calendar_aligned,omitempty"`

	// Derived from the owning entity. See TableBudget.IsCalendarAligned.
	IsCalendarAligned bool `gorm:"-" json:"-"`

	// Config hash is used to detect the changes synced from config.json file
	// Every time we sync the config.json file, we will update the config hash
	ConfigHash string `gorm:"type:varchar(255);null" json:"config_hash"`

	CreatedAt time.Time `gorm:"index;not null" json:"created_at"`
	UpdatedAt time.Time `gorm:"index;not null" json:"updated_at"`
}

// TableName sets the table name for each model
func (TableRateLimit) TableName() string { return "governance_rate_limits" }

// BeforeSave hook for RateLimit to validate reset duration formats
func (rl *TableRateLimit) BeforeSave(tx *gorm.DB) error {
	// Validate token reset duration if provided
	if rl.TokenResetDuration != nil {
		if d, err := ParseDuration(*rl.TokenResetDuration); err != nil {
			return fmt.Errorf("invalid token reset duration format: %s", *rl.TokenResetDuration)
		} else if d <= 0 {
			return fmt.Errorf("token reset duration cannot be zero or negative: %s", *rl.TokenResetDuration)
		}
	}

	// Validate request reset duration if provided
	if rl.RequestResetDuration != nil {
		if d, err := ParseDuration(*rl.RequestResetDuration); err != nil {
			return fmt.Errorf("invalid request reset duration format: %s", *rl.RequestResetDuration)
		} else if d <= 0 {
			return fmt.Errorf("request reset duration cannot be zero or negative: %s", *rl.RequestResetDuration)
		}
	}

	// Validate that if a max limit is set, a reset duration is also provided
	if rl.TokenMaxLimit != nil && rl.TokenResetDuration == nil {
		return fmt.Errorf("token_reset_duration is required when token_max_limit is set")
	}

	if rl.RequestMaxLimit != nil && rl.RequestResetDuration == nil {
		return fmt.Errorf("request_reset_duration is required when request_max_limit is set")
	}

	// Making sure token limit is greater than zero
	if rl.TokenMaxLimit != nil && *rl.TokenMaxLimit <= 0 {
		return fmt.Errorf("token_max_limit cannot be zero or negative: %d", *rl.TokenMaxLimit)
	}

	// Making sure request limit is greater than zero
	if rl.RequestMaxLimit != nil && *rl.RequestMaxLimit <= 0 {
		return fmt.Errorf("request_max_limit cannot be zero or negative: %d", *rl.RequestMaxLimit)
	}

	return nil
}

// NextResets returns when the token and request counters next reset, nil for a
// counter without a reset duration. Both counters anchor on CreatedAt, as in the
// rate-limit reset path, and rate limits have no quarter definition.
func (rl *TableRateLimit) NextResets(now time.Time) (token, request *time.Time) {
	if rl == nil {
		return nil, nil
	}
	if rl.TokenResetDuration != nil {
		token = NextResetAt(*rl.TokenResetDuration, rl.IsCalendarAligned, rl.CreatedAt, rl.TokenLastReset, now, QuarterStartNotApplicable)
	}
	if rl.RequestResetDuration != nil {
		request = NextResetAt(*rl.RequestResetDuration, rl.IsCalendarAligned, rl.CreatedAt, rl.RequestLastReset, now, QuarterStartNotApplicable)
	}
	return token, request
}

// AdoptCalendarAlignment re-anchors this rate limit's open counters onto the
// calendar grid they have just been told to follow, and reports whether either
// moved. Counterpart to TableBudget.AdoptCalendarAlignment; the reasoning for
// moving the boundary rather than resetting is documented there.
//
// The two counters are decided independently: they carry their own durations and
// their own LastReset values, so a monthly token limit can adopt the month
// boundary while an hourly request limit stays rolling in the same call.
// Usage is never cleared - the operator changed a schedule, not a quota.
func (rl *TableRateLimit) AdoptCalendarAlignment(now time.Time) bool {
	if rl == nil || !rl.IsCalendarAligned {
		return false
	}
	adopt := func(duration *string, lastReset *time.Time) bool {
		if duration == nil || !IsCalendarAlignableDuration(*duration) {
			return false
		}
		// Rate limits carry no quarter definition, so the fiscal start is not
		// applicable here; see QuarterStartNotApplicable.
		start := GetCalendarPeriodStart(*duration, now, QuarterStartNotApplicable)
		if !start.After(*lastReset) {
			return false
		}
		*lastReset = start
		return true
	}
	// Both counters are evaluated; || would short-circuit and leave the second
	// one on a stale boundary whenever the first adopted.
	tokenMoved := adopt(rl.TokenResetDuration, &rl.TokenLastReset)
	requestMoved := adopt(rl.RequestResetDuration, &rl.RequestLastReset)
	return tokenMoved || requestMoved
}

// RollingWindowsEnded is TableBudget.RollingWindowEnded for each counter, which carry their own durations
// and LastReset values. A counter without a duration has no window to end.
func (rl *TableRateLimit) RollingWindowsEnded(now time.Time) (token, request bool) {
	if rl == nil {
		return false, false
	}
	token = rl.TokenResetDuration != nil && rollingWindowEnded(*rl.TokenResetDuration, rl.CreatedAt, rl.TokenLastReset, now)
	request = rl.RequestResetDuration != nil && rollingWindowEnded(*rl.RequestResetDuration, rl.CreatedAt, rl.RequestLastReset, now)
	return token, request
}
