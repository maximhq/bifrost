package tables

import (
	"cmp"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// TableLimit is one limit: the caps one owner has at one place. The place is the owner (a scope
// and, for any owner but the global one, a scope ID, as a model config names its owner), a provider
// (nil for every provider) and a model ("*" for every model). A place holds at most one limit: the
// idx_limit_place index keeps it unique, an absent scope ID or provider counting as one value. The
// two switches hold for every window of the limit, and its caps are its windows (TableLimitWindow).
// idx_limits_created_at_id is the order a list of limits is paged in.
type TableLimit struct {
	ID                      string    `gorm:"primaryKey;type:varchar(255);index:idx_limits_created_at_id,priority:2" json:"id"`
	Scope                   string    `gorm:"type:varchar(50);not null;uniqueIndex:idx_limit_place,priority:1" json:"scope"`
	ScopeID                 *string   `gorm:"type:varchar(255);uniqueIndex:idx_limit_place,priority:2,expression:coalesce(scope_id\\,'')" json:"scope_id,omitempty"`
	Provider                *string   `gorm:"type:varchar(255);uniqueIndex:idx_limit_place,priority:3,expression:coalesce(provider\\,'')" json:"provider,omitempty"`
	Model                   string    `gorm:"type:varchar(255);not null;default:'*';uniqueIndex:idx_limit_place,priority:4" json:"model"`
	CalendarAligned         bool      `gorm:"not null;default:false" json:"calendar_aligned"`
	ExcludeCachedReadTokens bool      `gorm:"not null;default:false" json:"exclude_cached_read_tokens"` // leaves cached read tokens out of every token cap
	CreatedAt               time.Time `gorm:"not null;index:idx_limits_created_at_id,priority:1" json:"created_at"`
	UpdatedAt               time.Time `gorm:"not null" json:"updated_at"`
}

// TableName sets the table name.
func (TableLimit) TableName() string { return "governance_limits" }

// TableLimitWindow is one reset period of a limit and its caps on cost, tokens and requests, at
// least one of them. A limit has at most one window per period. The window's ID stays the same when
// an edit changes its period, so its counters and whatever else names the window follow it; its
// overrides end with the period they were granted on. UsageResetAt is the window's last Reset Usage:
// a counter last cleared before it counts as zero; nil means the window's usage was never reset.
// CalendarAlignedAt is when the window's limit was switched to calendar periods and AlignedFromPeriod the
// reset period the window had then: the rolling period open at that instant goes on in the calendar period
// that holds it (CarriedPeriod). They are set together by the switch and cleared together when it is turned
// off; nil means no period was carried over.
// CreatedAt is when the window was made: a rolling period no charge has written a counter for yet
// starts no earlier than it. BeforeSave refuses a window the gateway could not enforce.
type TableLimitWindow struct {
	ID                string             `gorm:"primaryKey;type:varchar(255)" json:"id"`
	LimitID           string             `gorm:"type:varchar(255);not null;uniqueIndex:idx_limit_window_period,priority:1" json:"limit_id"`
	ResetPeriod       string             `gorm:"type:varchar(50);not null;uniqueIndex:idx_limit_window_period,priority:2" json:"reset_period"` // as a budget's reset duration: "1h", "1d", "1M", "1Q", "never", ...
	MaxCost           *float64           `json:"max_cost,omitempty"`
	MaxTokens         *int64             `json:"max_tokens,omitempty"`
	MaxRequests       *int64             `json:"max_requests,omitempty"`
	ResetConfig       *BudgetResetConfig `gorm:"column:reset_config;type:text;serializer:json" json:"reset_config,omitempty"` // a quarterly period's quarter start; a value that does not decode fails the read
	UsageResetAt      *time.Time         `json:"usage_reset_at,omitempty"`
	CalendarAlignedAt *time.Time         `json:"calendar_aligned_at,omitempty"`
	AlignedFromPeriod *string            `gorm:"type:varchar(50)" json:"aligned_from_period,omitempty"`
	CreatedAt         time.Time          `gorm:"not null" json:"created_at"`

	// Limit exists to declare the cascade constraint and is never read or serialized.
	Limit *TableLimit `gorm:"foreignKey:LimitID;constraint:OnDelete:CASCADE" json:"-"`
}

// TableName sets the table name.
func (TableLimitWindow) TableName() string { return "governance_limit_windows" }

// CarriedPeriod returns when the rolling period open at the window's switch to calendar periods began, for a
// consumer whose periods are counted from anchor, and the start of the calendar period it goes on in. The switch
// is one write to the window, so whoever reads a counter applies this to it. ok is false when the window carried
// no period over: it was never switched, or its reset period has no calendar boundary.
func (w *TableLimitWindow) CarriedPeriod(anchor time.Time) (opened, boundary time.Time, ok bool) {
	if w.CalendarAlignedAt == nil || w.AlignedFromPeriod == nil || !IsCalendarAlignableDuration(w.ResetPeriod) {
		return time.Time{}, time.Time{}, false
	}
	opened = RollingWindowStart(anchor, ResetLength(*w.AlignedFromPeriod), *w.CalendarAlignedAt)
	return opened, GetCalendarPeriodStart(w.ResetPeriod, *w.CalendarAlignedAt, w.ResetConfig.QuarterStart()), true
}

// CountsSince is when the usage a counter of w holds began to count, for a counter whose period began at start and
// that was last cleared at cleared, zero for never. A rebuild from the request logs reads them from there. A counter
// never cleared counts from the period's start, or from when w was made when that is later: a calendar period can
// have begun long before w. One cleared before w was made holds usage w took over from another window, which counts
// from that clear.
func (w *TableLimitWindow) CountsSince(start, cleared time.Time) time.Time {
	switch {
	case cleared.IsZero() && start.Before(w.CreatedAt):
		return w.CreatedAt
	case !cleared.IsZero() && (cleared.Before(w.CreatedAt) || start.Before(cleared)):
		return cleared
	default:
		return start
	}
}

// BeforeSave refuses a window the gateway could not enforce, on every GORM create and save of the
// row: the rules are those validateLimitWindow lists.
func (w *TableLimitWindow) BeforeSave(tx *gorm.DB) error {
	return validateLimitWindow(w.ResetPeriod, w.ResetConfig, w.MaxCost, w.MaxTokens, w.MaxRequests)
}

// TableLimitCounter is one counter of a limit's window: the cost, tokens and requests charged to
// one consumer (a type and an ID; both empty for the limit's owner) in the window's current
// period. WindowStart is when that period began. UsageResetAt is when the counter was last cleared,
// by its period's reset or a Reset Usage, or began to count when another window counted its usage first
// (CountsSince); nil is not known, which counts as cleared before any Reset Usage of the window.
// PeriodsFrom is when a consumer that counted before it had this limit began to: its rolling periods are counted from there, so each ends when it would have, and nil counts them from
// the window's creation. It is written with the row and never changed. V2BudgetID and V2RateLimitID name
// the v2 budget and rate limit whose usage the counter took over, an owner's as a consumer's: request logs
// written before the upgrade name those rows.
//
// The table has no foreign key. A window can have a counter per consumer, so removing a window must not
// delete all its counters in the transaction that removes it: the counters of a window that is gone
// are cleaned in batches. The consumer names rows of different tables by its type, so no
// foreign key can follow it.
type TableLimitCounter struct {
	WindowID      string  `gorm:"primaryKey;type:varchar(255);not null"`
	ConsumerType  string  `gorm:"primaryKey;type:varchar(32);not null;default:''"`
	ConsumerID    string  `gorm:"primaryKey;type:varchar(255);not null;default:''"`
	Cost          float64 `gorm:"not null;default:0"`
	Tokens        int64   `gorm:"not null;default:0"`
	Requests      int64   `gorm:"not null;default:0"`
	WindowStart   *time.Time
	UsageResetAt  *time.Time
	PeriodsFrom   *time.Time
	V2BudgetID    *string `gorm:"column:v2_budget_id;type:varchar(255)"`
	V2RateLimitID *string `gorm:"column:v2_rate_limit_id;type:varchar(255)"`
}

// TableName sets the table name.
func (TableLimitCounter) TableName() string { return "governance_limit_counters" }

// TableLimitOverride is one consumer's raised cap on a window (both consumer columns empty for
// the limit's owner): Amount is added to the window's cap while the override is active, Mode says
// how long it stays active, and CyclesRemaining, CyclesTotal and AnchorReset count a cycles
// override's periods, as a budget's override columns do. Removing the window or changing its period
// removes its overrides. The consumer has no foreign key, as on TableLimitCounter.
type TableLimitOverride struct {
	WindowID        string             `gorm:"primaryKey;type:varchar(255);not null"`
	ConsumerType    string             `gorm:"primaryKey;type:varchar(32);not null;default:''"`
	ConsumerID      string             `gorm:"primaryKey;type:varchar(255);not null;default:''"`
	Amount          float64            `gorm:"not null"`
	Mode            BudgetOverrideMode `gorm:"type:varchar(20);not null"`
	CyclesRemaining int                `gorm:"not null;default:0"`
	CyclesTotal     int                `gorm:"not null;default:0"`
	AnchorReset     *time.Time

	// Window exists to declare the cascade constraint and is never read.
	Window *TableLimitWindow `gorm:"foreignKey:WindowID;constraint:OnDelete:CASCADE"`
}

// TableName sets the table name.
func (TableLimitOverride) TableName() string { return "governance_limit_overrides" }

// TableLimitV2Row keeps what a downgrade to v2 cannot work out from the limit tables alone: a v2
// row's ID and kind (Kind is "budget", "rate_limit" or "model_config"; a budget and a rate limit may
// share an ID), the limit and consumer it became, the window a budget became and the windows
// a rate limit's token and request caps became, a rate limit's creation time, which v2 column or
// table held it (Link) and the config hash of a row config.json declared. The upgrade writes it and
// sets CreatedAt itself, so a row written with none keeps none. Nothing loads it into memory; it goes
// with its limit, or with the window a budget became.
type TableLimitV2Row struct {
	Kind            string     `gorm:"primaryKey;type:varchar(20);not null"`
	V2ID            string     `gorm:"column:v2_id;primaryKey;type:varchar(255);not null"`
	LimitID         string     `gorm:"type:varchar(255);not null;index:idx_limit_v2_rows_limit"`
	ConsumerType    string     `gorm:"type:varchar(32);not null;default:''"`
	ConsumerID      string     `gorm:"type:varchar(255);not null;default:''"`
	WindowID        *string    `gorm:"type:varchar(255);index:idx_limit_v2_rows_window"`
	TokenWindowID   *string    `gorm:"type:varchar(255)"`
	RequestWindowID *string    `gorm:"type:varchar(255)"`
	CreatedAt       *time.Time `gorm:"autoCreateTime:false"`
	Link            string     `gorm:"type:varchar(30);not null"`
	ConfigHash      *string    `gorm:"type:varchar(255)"`

	// Limit and Window exist to declare the cascade constraints and are never read.
	Limit  *TableLimit       `gorm:"foreignKey:LimitID;constraint:OnDelete:CASCADE"`
	Window *TableLimitWindow `gorm:"foreignKey:WindowID;constraint:OnDelete:CASCADE"`
}

// TableName sets the table name.
func (TableLimitV2Row) TableName() string { return "governance_limit_v2_rows" }

// LimitConfig is a limit as a request body and config.json carry it, inline on its owner: the owner,
// provider and model come from where it sits. CalendarAligned and ExcludeCachedReadTokens hold for
// every window.
type LimitConfig struct {
	CalendarAligned         bool                `json:"calendar_aligned"`
	ExcludeCachedReadTokens bool                `json:"exclude_cached_read_tokens"`
	Windows                 []LimitWindowConfig `json:"windows"`
}

// LimitWindowConfig is one window of a LimitConfig: a reset period and its caps. A window without an
// ID is matched to a saved one by its period; the server gives a new window its ID.
type LimitWindowConfig struct {
	ID          string             `json:"id,omitempty"`
	Reset       string             `json:"reset"`
	ResetConfig *BudgetResetConfig `json:"reset_config,omitempty"`
	Cost        *float64           `json:"cost,omitempty"`
	Tokens      *int64             `json:"tokens,omitempty"`
	Requests    *int64             `json:"requests,omitempty"`
}

// Validate refuses a limit two of whose windows carry one ID or one reset period, and a window the
// window row refuses (validateLimitWindow), naming the window by its index. A nil limit has no window
// to refuse.
func (c *LimitConfig) Validate() error {
	if c == nil {
		return nil
	}
	ids := make(map[string]int, len(c.Windows))
	periods := make(map[string]int, len(c.Windows))
	for i := range c.Windows {
		w := &c.Windows[i]
		if w.ID != "" {
			if j, taken := ids[w.ID]; taken {
				return fmt.Errorf("windows[%d]: id %q is already used by windows[%d]", i, w.ID, j)
			}
			ids[w.ID] = i
		}
		if j, taken := periods[w.Reset]; taken {
			return fmt.Errorf("windows[%d]: reset period %q is already used by windows[%d]", i, w.Reset, j)
		}
		periods[w.Reset] = i
		if err := validateLimitWindow(w.Reset, w.ResetConfig, w.Cost, w.Tokens, w.Requests); err != nil {
			return fmt.Errorf("windows[%d]: %w", i, err)
		}
	}
	return nil
}

// Merge returns the limit two declarations of one place make: a window per period of either, with the lower
// of each cap and the first one's ID, and each switch on when either has it on. An ID both use for windows of different
// periods stays with the first of them, and the other is a new window.
func (c LimitConfig) Merge(o LimitConfig) LimitConfig {
	out := LimitConfig{CalendarAligned: c.CalendarAligned || o.CalendarAligned, ExcludeCachedReadTokens: c.ExcludeCachedReadTokens || o.ExcludeCachedReadTokens, Windows: slices.Clone(c.Windows)}
	for _, w := range o.Windows {
		i := slices.IndexFunc(out.Windows, func(held LimitWindowConfig) bool { return held.Reset == w.Reset })
		if i < 0 {
			out.Windows = append(out.Windows, w)
			continue
		}
		held := &out.Windows[i]
		held.Cost, held.Tokens, held.Requests = lowerCap(held.Cost, w.Cost), lowerCap(held.Tokens, w.Tokens), lowerCap(held.Requests, w.Requests)
		if held.ID == "" {
			held.ID = w.ID
		}
		if held.ResetConfig == nil {
			held.ResetConfig = w.ResetConfig
		}
	}
	for i := range out.Windows {
		id := out.Windows[i].ID
		if slices.ContainsFunc(out.Windows[:i], func(earlier LimitWindowConfig) bool { return id != "" && earlier.ID == id }) {
			out.Windows[i].ID = ""
		}
	}
	return out
}

// lowerCap returns the lower of two caps, nil being no cap.
func lowerCap[N int64 | float64](a, b *N) *N {
	if a == nil || (b != nil && *b < *a) {
		return b
	}
	return a
}

// RemovedLimitFieldError says Field no longer sets a limit of Owner. An API answers its text, which tells the caller
// what to send instead.
type RemovedLimitFieldError struct{ Field, Owner string }

// Error names the field and what replaced it.
func (e *RemovedLimitFieldError) Error() string {
	return fmt.Sprintf("%q is no longer a field of %s: set its caps in \"limit\", one window per reset period", e.Field, e.Owner)
}

// RefuseV2LimitFields returns a *RemovedLimitFieldError naming the first field of the JSON object data that set a budget or a
// rate limit before limits had windows, null included. owner says what the object is, for the message. An
// owner whose limits are a LimitConfig calls it when it is decoded, so an old body or config.json is refused
// rather than read as an owner without limits.
func RefuseV2LimitFields(data []byte, owner string) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	for _, name := range []string{"budgets", "budget", "rate_limit", "calendar_aligned", "budget_id", "rate_limit_id"} {
		if _, ok := fields[name]; ok {
			return &RemovedLimitFieldError{Field: name, Owner: owner}
		}
	}
	return nil
}

// validateLimitWindow checks one window as the gateway enforces it: a reset period ParseDuration reads
// and that is longer than zero ("never" included), at least one cap, a cost cap that is a finite
// number of zero or more, token and request caps above zero, and a quarter definition only on a
// quarterly period, with its month unset or 1 to 12.
func validateLimitWindow(period string, resetConfig *BudgetResetConfig, cost *float64, tokens, requests *int64) error {
	if d, err := ParseDuration(period); err != nil {
		return fmt.Errorf("invalid reset period %q", period)
	} else if d <= 0 {
		return fmt.Errorf("reset period must be longer than zero: %q", period)
	}
	if cost == nil && tokens == nil && requests == nil {
		return fmt.Errorf("a window needs a cost, token or request cap")
	}
	if cost != nil && (!(*cost >= 0) || math.IsInf(*cost, 1)) {
		return fmt.Errorf("cost cap must be a finite number of zero or more, got: %v", *cost)
	}
	if tokens != nil && *tokens <= 0 {
		return fmt.Errorf("token cap must be greater than zero, got: %d", *tokens)
	}
	if requests != nil && *requests <= 0 {
		return fmt.Errorf("request cap must be greater than zero, got: %d", *requests)
	}
	if resetConfig == nil {
		return nil
	}
	if !IsQuarterlyDuration(period) {
		return fmt.Errorf("reset_config is only valid on a quarterly reset period, got: %s", period)
	}
	// Zero means unset and reads back as January, so only an out-of-range non-zero month is refused.
	if month := resetConfig.QuarterStartMonth; month != 0 && (month < int(time.January) || month > int(time.December)) {
		return fmt.Errorf("quarter_start_month must be between 1 and 12, got: %d", month)
	}
	return nil
}

// DerivedWindowID is the ID of a limit's window for a period when no saved ID is carried over to it:
// the MD5 of "w/<limit ID>/<period>" written as a UUID, which is the text Postgres gives for
// md5('w/' || limit_id || '/' || period)::uuid::text, so a window ID derived in Go and one derived in
// SQL are the same.
func DerivedWindowID(limitID, period string) string {
	return uuid.UUID(md5.Sum([]byte("w/" + limitID + "/" + period))).String()
}

// The v2 table or column that held a budget or rate limit, as TableLimitV2Row.Link records it.
const (
	V2LinkModelConfig        = "mc"
	V2LinkConfigProvider     = "config_provider"      // config_providers.budget_id and rate_limit_id
	V2LinkVirtualKey         = "virtual_key"          // governance_budgets.virtual_key_id, governance_virtual_keys.rate_limit_id
	V2LinkVirtualKeyProvider = "virtual_key_provider" // the same through governance_virtual_key_provider_configs
	V2LinkTeam               = "team"
	V2LinkCustomer           = "customer"
)

// The scopes of the limits a team and a customer own.
const (
	LimitScopeTeam     = "team"
	LimitScopeCustomer = "customer"
)

// v2LimitScopeOrder is the order in which the scopes keep a rate limit that several places name. A scope it does
// not list comes after these.
var v2LimitScopeOrder = []string{ModelConfigScopeGlobal, ModelConfigScopeVirtualKey, LimitScopeTeam, LimitScopeCustomer}

// LimitPlace is where a limit holds: a provider ("" for every provider) and a model (ModelConfigAllModels for every
// model) of the owner (Scope, ScopeID), whose ID is empty for the global scope.
type LimitPlace struct{ Scope, ScopeID, Provider, Model string }

// String names the place in a log line.
func (p LimitPlace) String() string {
	name := p.Scope
	if p.ScopeID != "" {
		name += " " + p.ScopeID
	}
	if p.Provider != "" {
		name += " provider " + p.Provider
	}
	if p.Model != "" && p.Model != ModelConfigAllModels {
		name += " model " + p.Model
	}
	return name
}

// Compare orders places by which keeps a rate limit both name: by scope (v2LimitScopeOrder, then by name), scope
// ID, provider and model. The first keeps it. The upgrade and the config.json sync both ask it, since a file
// and the database it was converted from would otherwise disagree at every start.
func (p LimitPlace) Compare(o LimitPlace) int {
	rank := func(scope string) int {
		if i := slices.Index(v2LimitScopeOrder, scope); i >= 0 {
			return i
		}
		return len(v2LimitScopeOrder)
	}
	return cmp.Or(cmp.Compare(rank(p.Scope), rank(o.Scope)), strings.Compare(p.Scope, o.Scope), strings.Compare(p.ScopeID, o.ScopeID),
		strings.Compare(p.Provider, o.Provider), strings.Compare(p.Model, o.Model))
}

// DerivedLimitID is the ID of the limit on every model at p when no model config gives it one: the MD5 of the
// place's parts written as a UUID, so a place gets one ID wherever it is worked out. A provider's is the MD5 of
// "provider/<name>", any other owner's of "<scope>/<scope ID>" or "<scope>/<scope ID>/<provider>".
func (p LimitPlace) DerivedLimitID() string {
	name := p.Scope + "/" + p.ScopeID
	switch {
	case p.Scope == ModelConfigScopeGlobal:
		name = "provider/" + p.Provider
	case p.Provider != "":
		name += "/" + p.Provider
	}
	return uuid.UUID(md5.Sum([]byte(name))).String()
}

// V2LimitSource is what one v2 row held at a place: its budgets, its rate limit and whether they reset on the
// calendar. The row is a model config, or a provider, key, team or customer with limits of its own.
type V2LimitSource struct {
	CalendarAligned bool
	Budgets         []TableBudget
	RateLimit       *TableRateLimit
}

// LimitFromV2 returns the limit that the v2 rows at one place make, the model config's first: a window per reset
// period, which the cost, token and request caps on that period share, the lowest of each. A window takes the ID
// and quarter of its first budget, by source and then by ID. One no budget names has no ID: a save matches it to
// the stored window on its period, and a new one is DerivedWindowID. The limit is calendar aligned as its first
// source is, and leaves cached reads out when any rate limit does. A cap without a reset period was enforced and never reset,
// so it is on a "never" window. The limit has no window when no source has a cap.
//
// It checks no cap or period, so that the upgrade can convert a row a save would refuse.
func LimitFromV2(sources ...V2LimitSource) LimitConfig {
	var limit LimitConfig
	window := func(period string, first LimitWindowConfig) *LimitWindowConfig {
		if period == "" {
			period = ResetDurationNever
		}
		i := slices.IndexFunc(limit.Windows, func(w LimitWindowConfig) bool { return w.Reset == period })
		if i < 0 {
			first.Reset = period
			i, limit.Windows = len(limit.Windows), append(limit.Windows, first)
		}
		return &limit.Windows[i]
	}
	for i, source := range sources {
		limit.CalendarAligned = limit.CalendarAligned || i == 0 && source.CalendarAligned
		for _, b := range slices.SortedStableFunc(slices.Values(source.Budgets), func(a, b TableBudget) int { return strings.Compare(a.ID, b.ID) }) {
			w := window(b.ResetDuration, LimitWindowConfig{ID: b.ID, ResetConfig: b.ResetConfig})
			w.Cost = lowerCap(w.Cost, &b.MaxLimit)
		}
	}
	for _, source := range sources {
		r := source.RateLimit
		if r == nil {
			continue
		}
		limit.ExcludeCachedReadTokens = limit.ExcludeCachedReadTokens || r.ExcludeCachedReadTokens
		if r.TokenMaxLimit != nil {
			w := window(periodOrNone(r.TokenResetDuration), LimitWindowConfig{})
			w.Tokens = lowerCap(w.Tokens, r.TokenMaxLimit)
		}
		if r.RequestMaxLimit != nil {
			w := window(periodOrNone(r.RequestResetDuration), LimitWindowConfig{})
			w.Requests = lowerCap(w.Requests, r.RequestMaxLimit)
		}
	}
	return limit
}

// periodOrNone returns the reset period of a rate limit's cap, "" when it has none.
func periodOrNone(period *string) string {
	if period == nil {
		return ""
	}
	return *period
}
