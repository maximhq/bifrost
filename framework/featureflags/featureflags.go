// Package featureflags provides a process-wide boolean toggle registry with
// layered configuration sources: the default declared in code, the override
// saved in the config store and the value config.json pins.
//
// Precedence (highest wins):
//
//	config.json file  >  configstore DB  >  code default
//
// The saved overrides are the live store's feature flag records, which follow
// the database as every record does: a toggle is written there and its record
// read back. A pinned flag refuses a toggle (Validate), so config.json and
// Helm values cannot be overridden at runtime; its row stays, and counts again
// once the pin is removed.
package featureflags

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/maximhq/bifrost/framework/livestore"
	liveregistry "github.com/maximhq/bifrost/framework/livestore/registry"
)

// pinsTable is the live-store table the values config.json pins live in. A process has one flag
// store.
const pinsTable = "feature_flag_pins"

// Source records which configuration layer produced the effective value.
// Surfaced in the API/UI so operators can see why a flag is on or off
// without grepping logs.
type Source string

const (
	SourceDefault Source = "default"
	SourceDB      Source = "db"
	SourceFile    Source = "file"
)

var (
	// ErrFlagNotFound means the id is neither registered in code nor
	// present in the store's override map.
	ErrFlagNotFound = errors.New("feature flag not found")
	// ErrFlagLocked means the flag's value is pinned by config.json or
	// Helm. The operator must edit the file (or redeploy) to change it.
	ErrFlagLocked = errors.New("feature flag is locked by config.json")
	// ErrFlagUnregistered means the flag exists in the override store but
	// no code registered it, so toggling has no effect. The caller should
	// DELETE the stale row instead.
	ErrFlagUnregistered = errors.New("feature flag has no code registration")
	// ErrFlagEnterpriseOnly means the flag is marked EnterpriseOnly in
	// its registration and the current process is running in OSS mode.
	// Such flags are inert: IsEnabled always returns false and toggling
	// is rejected.
	ErrFlagEnterpriseOnly = errors.New("feature flag is enterprise-only")
)

// FlagStatus is the API/UI-facing snapshot of a single flag. ID is the
// stable identifier; DisplayName is what the UI renders. Keeping both on
// the wire lets the UI show the friendly label as the primary text and the
// id as muted secondary text for debugging.
type FlagStatus struct {
	ID             string `json:"id"`
	DisplayName    string `json:"display_name"`
	Description    string `json:"description"`
	Default        bool   `json:"default"`
	Enabled        bool   `json:"enabled"`
	Source         Source `json:"source"`
	Locked         bool   `json:"locked"`
	Registered     bool   `json:"registered"`
	EnterpriseOnly bool   `json:"enterprise_only"`
	UpdatedAt      int64  `json:"updated_at,omitempty"`
}

// Config controls Store behavior.
type Config struct {
	// IsEnterprise should be true when the binary is the enterprise build.
	// Flags registered with EnterpriseOnly=true are inert when this is
	// false: IsEnabled returns false, Validate rejects with ErrFlagEnterpriseOnly,
	// and the UI renders them disabled. Wired from initFeatureFlags by
	// checking schemas.BifrostContextKeyIsEnterprise on the bootstrap ctx.
	IsEnterprise bool
}

// override is the value that applies to a flag in place of its code default: config.json's pin, or
// the saved toggle.
type override struct {
	enabled   bool
	source    Source
	writtenAt int64
}

// Store answers the effective state of every flag. The saved overrides are the live store's records,
// and pins holds the values config.json sets, written once at boot.
type Store struct {
	pins         *livestore.Table[string, override]
	saved        *livestore.Collection[liveregistry.FeatureFlag]
	isEnterprise bool
}

// New creates a Store reading live's feature flag records, with no pins. ApplyFile adds them during
// boot.
func New(live *livestore.Store, cfg Config) (*Store, error) {
	if live == nil {
		return nil, fmt.Errorf("feature flags: %w", livestore.ErrNoLiveStore)
	}
	pins, err := live.NewTable[string, override](context.Background(), pinsTable)
	if err != nil {
		return nil, err
	}
	return &Store{pins: pins, saved: live.Collections.FeatureFlags, isEnterprise: cfg.IsEnterprise}, nil
}

// override returns what applies to id in place of its code default, if anything does.
func (s *Store) override(id string) (override, bool) {
	if pin, ok := s.pins.Get(id); ok {
		return pin, true
	}
	if rec, ok := s.saved.Get(id); ok {
		return override{enabled: rec.Enabled, source: SourceDB, writtenAt: rec.UpdatedAt}, true
	}
	return override{}, false
}

// IsEnabled is the hot-path read. Unregistered/unknown flags return false so
// guarding code can treat "I don't recognize this id" as "off." Enterprise-
// only flags always return false in OSS mode regardless of any override,
// which lets guarding code use the flag uniformly across builds without
// extra plumbing.
func (s *Store) IsEnabled(id string) bool {
	def, registered := LookupDef(id)
	if registered && def.EnterpriseOnly && !s.isEnterprise {
		return false
	}
	if o, ok := s.override(id); ok {
		return o.enabled
	}
	return registered && def.DefaultFor(s.isEnterprise)
}

// Validate reports whether a toggle of id would be accepted: ErrFlagUnregistered when no code
// registered it, ErrFlagEnterpriseOnly for an enterprise-only flag in OSS mode, ErrFlagLocked when
// config.json pins it. A caller checks the toggle before writing the database.
func (s *Store) Validate(id string) error {
	def, registered := LookupDef(id)
	if !registered {
		return fmt.Errorf("%w: %q", ErrFlagUnregistered, id)
	}
	if def.EnterpriseOnly && !s.isEnterprise {
		return fmt.Errorf("%w: %q", ErrFlagEnterpriseOnly, id)
	}
	if _, pinned := s.pins.Get(id); pinned {
		return fmt.Errorf("%w: %q", ErrFlagLocked, id)
	}
	return nil
}

// ApplyFile pins id to a value from config.json during boot. A pin applies to this process alone:
// each one trusts its own file.
func (s *Store) ApplyFile(id string, enabled bool) {
	s.pins.Put(id, override{enabled: enabled, source: SourceFile, writtenAt: time.Now().UnixNano()})
}

// List returns a status row for every flag known to the process: registered flags (always included,
// even when at default) plus any override whose code registration was removed. Sorted by id for
// deterministic output.
func (s *Store) List() []FlagStatus {
	defs := map[string]FlagDef{}
	for _, d := range RegisteredDefs() {
		defs[d.ID] = d
	}
	out := make([]FlagStatus, 0, len(defs))
	for _, d := range defs {
		out = append(out, s.statusFor(d, true))
	}
	orphan := func(id string) {
		if _, listed := defs[id]; !listed {
			defs[id] = FlagDef{ID: id}
			out = append(out, s.statusFor(defs[id], false))
		}
	}
	s.pins.Range(func(id string, _ override) bool {
		orphan(id)
		return true
	})
	s.saved.Range(func(rec *liveregistry.FeatureFlag) bool {
		orphan(rec.ID)
		return true
	})
	slices.SortFunc(out, func(a, b FlagStatus) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// Status returns the status of a single flag. Unregistered flags with no
// override return ErrFlagNotFound.
func (s *Store) Status(id string) (FlagStatus, error) {
	def, registered := LookupDef(id)
	if !registered {
		if _, ok := s.override(id); !ok {
			return FlagStatus{}, fmt.Errorf("%w: %q", ErrFlagNotFound, id)
		}
		def = FlagDef{ID: id}
	}
	return s.statusFor(def, registered), nil
}

// statusFor is the status of the flag def declares.
func (s *Store) statusFor(def FlagDef, registered bool) FlagStatus {
	// Default is reported per build, so the UI's "default" label and a reset
	// to default both mean what this binary actually does.
	buildDefault := def.DefaultFor(s.isEnterprise)
	status := FlagStatus{
		ID:             def.ID,
		DisplayName:    def.DisplayName,
		Description:    def.Description,
		Default:        buildDefault,
		Enabled:        buildDefault,
		Source:         SourceDefault,
		Registered:     registered,
		EnterpriseOnly: def.EnterpriseOnly,
	}
	if o, ok := s.override(def.ID); ok {
		status.Enabled = o.enabled
		status.Source = o.source
		status.Locked = o.source == SourceFile
		status.UpdatedAt = o.writtenAt
	}
	// In OSS mode, enterprise-only flags are forced off and reported as
	// locked so the UI can render them disabled without needing to look
	// up the build mode separately.
	if def.EnterpriseOnly && !s.isEnterprise {
		status.Enabled = false
		status.Locked = true
	}
	return status
}
