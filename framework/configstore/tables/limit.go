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

// PeriodGoesOn reports whether what was used since start on one window of l still counts at now on another of the given
// period, when a save moves the cap it was used on there. switched is whether that save turned the calendar alignment of
// l on or off: a switch to the calendar lets the open period go on, whenever it began, in a period that follows the
// calendar.
func (l *TableLimit) PeriodGoesOn(start time.Time, period string, resetConfig *BudgetResetConfig, switched bool, now time.Time) bool {
	switch {
	case l.CalendarAligned && IsCalendarAlignableDuration(period):
		return switched || !start.Before(GetCalendarPeriodStart(period, now, resetConfig.QuarterStart()))
	default:
		return now.Sub(start) < PeriodLength(period)
	}
}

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
// row's ID and kind (V2KindBudget and the others; a budget and a rate limit may
// share an ID), the limit and consumer it became, the window a budget became and the windows
// a rate limit's token and request caps became, a rate limit's creation time, which v2 column or
// table held it (Link) and the config hash of a row config.json declared. The upgrade writes it and
// sets CreatedAt itself, so a row written with none keeps none. MaxCost is the cap of a budget made in the dashboard
// that an entry of config.json shares its window with, whose own cap may be the window's. Nothing loads it into memory;
// it goes with its limit, or with the window a budget became.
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
	MaxCost         *float64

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

// What a v2 row was, as TableLimitV2Row.Kind records it.
const (
	V2KindBudget      = "budget"
	V2KindRateLimit   = "rate_limit"
	V2KindModelConfig = "model_config"
)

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

// LowestCaps returns sources with one cap per unit and reset period, the lowest: a higher one is left out with what was
// used of it and what it was raised by. Of equal ones one whose period still runs at now stays before one whose period is
// over, then the most used, then the first by source and ID. The rows given are not changed.
func LowestCaps(now time.Time, sources ...V2LimitSource) []V2LimitSource {
	type unit struct{ name, period string }
	type held struct {
		source, budget int
		limit, used    float64
		over           bool
	}
	over := func(source V2LimitSource, period *string, quarter time.Month, created, last time.Time) bool {
		if period == nil {
			return false
		}
		_, _, over := V2Period(*period, source.CalendarAligned, quarter, created, last, now)
		return over
	}
	on := func(name string, period *string) unit {
		if period == nil || *period == "" {
			return unit{name, ResetDurationNever}
		}
		return unit{name, *period}
	}
	lowest := map[unit]held{}
	note := func(u unit, h held) {
		other, ok := lowest[u]
		if !ok || h.limit < other.limit || h.limit == other.limit && (other.over && !h.over || other.over == h.over && h.used > other.used) {
			lowest[u] = h
		}
	}
	out := slices.Clone(sources)
	for i := range out {
		out[i].Budgets = slices.SortedStableFunc(slices.Values(out[i].Budgets), func(a, b TableBudget) int { return strings.Compare(a.ID, b.ID) })
		for j := range out[i].Budgets {
			b := &out[i].Budgets[j]
			note(on("cost", &b.ResetDuration), held{i, j, b.MaxLimit, b.CurrentUsage, over(out[i], &b.ResetDuration, b.ResetConfig.QuarterStart(), b.CreatedAt, b.LastReset)})
		}
		if r := out[i].RateLimit; r != nil {
			if r.TokenMaxLimit != nil {
				note(on("tokens", r.TokenResetDuration), held{source: i, limit: float64(*r.TokenMaxLimit), used: float64(r.TokenCurrentUsage),
					over: over(out[i], r.TokenResetDuration, QuarterStartNotApplicable, r.CreatedAt, r.TokenLastReset)})
			}
			if r.RequestMaxLimit != nil {
				note(on("requests", r.RequestResetDuration), held{source: i, limit: float64(*r.RequestMaxLimit), used: float64(r.RequestCurrentUsage),
					over: over(out[i], r.RequestResetDuration, QuarterStartNotApplicable, r.CreatedAt, r.RequestLastReset)})
			}
		}
	}
	for i := range out {
		var budgets []TableBudget
		for j, b := range out[i].Budgets {
			if h := lowest[on("cost", &b.ResetDuration)]; h.source == i && h.budget == j {
				budgets = append(budgets, b)
			}
		}
		out[i].Budgets = budgets
		if out[i].RateLimit == nil {
			continue
		}
		r := *out[i].RateLimit
		if h, ok := lowest[on("tokens", r.TokenResetDuration)]; ok && h.source != i {
			r.TokenMaxLimit, r.TokenResetDuration = nil, nil
		}
		if h, ok := lowest[on("requests", r.RequestResetDuration)]; ok && h.source != i {
			r.RequestMaxLimit, r.RequestResetDuration = nil, nil
		}
		out[i].RateLimit = &r
	}
	return out
}

// V2Period returns when the period a row last reset at last counts in began, when the period of now began, and
// whether the first is over, by the rules budgets and rate limits reset by. A reset by hand does not move a rolling
// schedule, so there the start is a point on the schedule and not the last reset.
func V2Period(duration string, aligned bool, quarter time.Month, created, last, now time.Time) (start, current time.Time, over bool) {
	if last.IsZero() {
		last = created
	}
	if aligned && IsCalendarAlignableDuration(duration) {
		current = GetCalendarPeriodStart(duration, now, quarter)
		return last, current, current.After(last)
	}
	length := ResetLength(duration)
	if length <= 0 || IsNeverResetDuration(duration) {
		return last, last, false
	}
	anchor := created
	if anchor.IsZero() {
		anchor = last
	}
	current = RollingWindowStart(anchor, length, now)
	return RollingWindowStart(anchor, length, last), current, RollingResetDue(anchor, last, current, length)
}

// LimitWindowUse is a window with what its limit's owner used of it in the period it counts, and the owner's raised
// cap on it. ClearedAt is when that usage was last cleared, in Unix nanoseconds, 0 when it is not known.
type LimitWindowUse struct {
	TableLimitWindow
	Cost             float64
	Tokens, Requests int64
	Start            time.Time
	ClearedAt        int64
	Override         *TableLimitOverride
}

// periodCleared is when the period u belongs to began with its usage cleared, in Unix nanoseconds, 0 when that is not
// known. A Reset Usage inside the period does not move it.
func (u *LimitWindowUse) periodCleared() int64 {
	return min(u.ClearedAt, u.Start.UnixNano())
}

// V2FromLimit is LimitFromV2 the other way: the budgets and the rate limit that show limit to a caller that knows
// limits as those. Each window that caps cost is a budget with the window's ID. The token and request caps are one
// rate limit with the limit's ID. That has one period for each of the two, so of several windows that cap tokens, or
// requests, it shows the shortest; an edit that leaves the rate limit out keeps the others (EditV2). A unit no window caps
// is shown without a cap and a period, with what was used of it in the period of the one that is capped.
func V2FromLimit(limit *TableLimit, windows []LimitWindowUse) V2LimitSource {
	out := V2LimitSource{CalendarAligned: limit.CalendarAligned}
	var tokens, requests *LimitWindowUse
	shorter := func(w, than *LimitWindowUse) bool {
		return than == nil || PeriodLength(w.ResetPeriod) < PeriodLength(than.ResetPeriod)
	}
	for i := range windows {
		w := &windows[i]
		if w.MaxTokens != nil && shorter(w, tokens) {
			tokens = w
		}
		if w.MaxRequests != nil && shorter(w, requests) {
			requests = w
		}
		if w.MaxCost == nil {
			continue
		}
		b := TableBudget{ID: w.ID, MaxLimit: *w.MaxCost, ResetDuration: w.ResetPeriod, ResetConfig: w.ResetConfig, CurrentUsage: w.Cost,
			LastReset: w.Start, UsageResetEpoch: w.periodCleared(), IsCalendarAligned: limit.CalendarAligned, CreatedAt: w.CreatedAt, UpdatedAt: limit.UpdatedAt}
		if o := w.Override; o != nil {
			b.OverrideAmount, b.OverrideMode, b.OverrideCyclesTotal, b.OverrideCyclesRemaining = o.Amount, o.Mode, o.CyclesTotal, o.CyclesTotal
			b.OverrideAnchorReset = o.AnchorReset
			b.RefreshOverrideCyclesRemaining()
		}
		out.Budgets = append(out.Budgets, b)
	}
	if tokens == nil && requests == nil {
		return out
	}
	r := &TableRateLimit{ID: limit.ID, ExcludeCachedReadTokens: limit.ExcludeCachedReadTokens, IsCalendarAligned: limit.CalendarAligned,
		CreatedAt: limit.CreatedAt, UpdatedAt: limit.UpdatedAt}
	if tokens != nil {
		r.TokenMaxLimit, r.TokenResetDuration = tokens.MaxTokens, &tokens.ResetPeriod
	} else {
		tokens = requests
	}
	if requests != nil {
		r.RequestMaxLimit, r.RequestResetDuration = requests.MaxRequests, &requests.ResetPeriod
	} else {
		requests = tokens
	}
	r.TokenCurrentUsage, r.TokenLastReset, r.TokenUsageResetEpoch = tokens.Tokens, tokens.Start, tokens.periodCleared()
	r.RequestCurrentUsage, r.RequestLastReset, r.RequestUsageResetEpoch = requests.Requests, requests.Start, requests.periodCleared()
	out.RateLimit = r
	return out
}

// PeriodLength is the length of a reset period to order windows by, one that never ends or cannot be read being the
// longest.
func PeriodLength(period string) time.Duration {
	if d := ResetLength(period); d > 0 && !IsNeverResetDuration(period) {
		return d
	}
	return math.MaxInt64
}

// V2LimitEdit is a change of a limit by a caller that knows it as budgets and a rate limit. A nil CalendarAligned,
// Budgets or RateLimit leaves that part as it is stored. Budgets are all the limit is to have: one with an ID is the
// window of that ID, one without is new. A RateLimit replaces the token and the request cap V2FromLimit shows. A longer
// period's cap it does not show stays while the RateLimit caps tokens, or requests, and goes with a RateLimit that caps
// none. One with KeepStoredExcludeCachedReadTokens leaves what the limit does with cached reads as it is, when both have a
// token or request cap: a limit without one has no rate limit yet, or no longer.
type V2LimitEdit struct {
	CalendarAligned *bool
	Budgets         *[]TableBudget
	RateLimit       *TableRateLimit
}

// EditV2 returns the limit that c, as it is stored, becomes by edit. The token and request caps no edit names keep
// their periods, whatever becomes of a budget that shared a window with them.
func (c LimitConfig) EditV2(edit V2LimitEdit) LimitConfig {
	first := V2LimitSource{CalendarAligned: c.CalendarAligned}
	if edit.CalendarAligned != nil {
		first.CalendarAligned = *edit.CalendarAligned
	}
	exclude := false // cached reads, as the edit's rate limit has it
	if r := edit.RateLimit; r != nil {
		exclude = r.ExcludeCachedReadTokens
		if r.KeepStoredExcludeCachedReadTokens {
			exclude = c.ExcludeCachedReadTokens && (r.TokenMaxLimit != nil || r.RequestMaxLimit != nil) &&
				slices.ContainsFunc(c.Windows, func(w LimitWindowConfig) bool { return w.Tokens != nil || w.Requests != nil })
		}
	}
	var rest []V2LimitSource
	for _, w := range c.Windows {
		if edit.Budgets == nil && w.Cost != nil {
			first.Budgets = append(first.Budgets, TableBudget{ID: w.ID, MaxLimit: *w.Cost, ResetDuration: w.Reset, ResetConfig: w.ResetConfig})
		}
		kept := TableRateLimit{TokenMaxLimit: w.Tokens, TokenResetDuration: &w.Reset, RequestMaxLimit: w.Requests, RequestResetDuration: &w.Reset}
		if r := edit.RateLimit; r != nil {
			// The merge takes the lower cap of one period, so the period the edit names is the edit's.
			if r.TokenMaxLimit == nil || w.Reset == periodOrNone(r.TokenResetDuration) || c.shortest(w.Reset, func(o LimitWindowConfig) *int64 { return o.Tokens }) {
				kept.TokenMaxLimit = nil
			}
			if r.RequestMaxLimit == nil || w.Reset == periodOrNone(r.RequestResetDuration) || c.shortest(w.Reset, func(o LimitWindowConfig) *int64 { return o.Requests }) {
				kept.RequestMaxLimit = nil
			}
			kept.ExcludeCachedReadTokens = exclude
		} else {
			kept.ExcludeCachedReadTokens = c.ExcludeCachedReadTokens
		}
		if kept.TokenMaxLimit != nil || kept.RequestMaxLimit != nil {
			rest = append(rest, V2LimitSource{RateLimit: &kept})
		}
	}
	if edit.Budgets != nil {
		first.Budgets = *edit.Budgets
	}
	if edit.RateLimit != nil {
		r := *edit.RateLimit
		r.ExcludeCachedReadTokens = exclude
		first.RateLimit = &r
	}
	return LimitFromV2(append([]V2LimitSource{first}, rest...)...)
}

// shortest says whether reset is the shortest of the periods whose window has a cap of the kind that of reads.
func (c LimitConfig) shortest(reset string, of func(LimitWindowConfig) *int64) bool {
	return !slices.ContainsFunc(c.Windows, func(w LimitWindowConfig) bool {
		return of(w) != nil && PeriodLength(w.Reset) < PeriodLength(reset)
	})
}

// periodOrNone returns the reset period of a rate limit's cap, "" when it has none.
func periodOrNone(period *string) string {
	if period == nil {
		return ""
	}
	return *period
}
