// Package circuitbreaker implements header-signal circuit breaking: a policy
// watches a provider+model route and redirects requests to its fallback while
// the circuit is open.
package circuitbreaker

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/twsl/bifrost/twsl/types"
)

const (
	// PluginName is the built-in plugin name used in plugin status and routing logs.
	PluginName = "circuit-breaker"
	// policiesKey is the single entry holding the policy snapshot in the live store.
	policiesKey = "policies"
)

// ErrUnavailable means the plugin was not initialized in this process, so a
// management request cannot make its state follow a saved policy.
var ErrUnavailable = errors.New("circuit breaker is unavailable")

// The live store owns both pieces of state: the policy snapshot is a table the
// manager writes after a config-store write, and circuits are table entries
// keyed by policy name (or "<name>\0<key id>" for a sub-circuit). Neither is
// kept on BifrostContext or in a package-level map.
type Store struct {
	policies *livestore.Table[string, *PolicySnapshot]
	circuits *livestore.Table[string, *CircuitState]
}

// PolicySnapshot is the immutable set of policies published on every reload.
// Readers never change it.
type PolicySnapshot struct {
	Policies []types.CircuitBreakerPolicy
}

// CircuitState is the runtime state of one circuit.
type CircuitState struct {
	Status    string    `json:"status"`
	OpenedAt  time.Time `json:"opened_at"`
	Cooldown  int64     `json:"cooldown"` // nanoseconds on the wire
	ExpiresAt time.Time `json:"expires_at"`
}

// NewStore creates the plugin's live-store tables. It is called once at boot,
// before the config is loaded.
func NewStore(ctx context.Context, live *livestore.Store) (*Store, error) {
	if live == nil {
		return nil, livestore.ErrNoLiveStore
	}
	policies, err := live.NewTable[string, *PolicySnapshot](ctx, "circuit_breaker_policies")
	if err != nil {
		return nil, err
	}
	circuits, err := live.NewTable[string, *CircuitState](ctx, "circuit_breaker_circuits")
	if err != nil {
		return nil, err
	}
	return &Store{policies: policies, circuits: circuits}, nil
}

// SetPolicies publishes a fresh snapshot. The caller copies its policies.
func (s *Store) SetPolicies(cfg *types.CircuitBreakerConfig) {
	policies := []types.CircuitBreakerPolicy(nil)
	if cfg != nil {
		policies = append(policies, cfg.Policies...)
	}
	s.policies.Put(policiesKey, &PolicySnapshot{Policies: policies})
}

// Snapshot returns the current policy snapshot, or nil when none was loaded.
func (s *Store) Snapshot() *PolicySnapshot {
	snapshot, _ := s.policies.Get(policiesKey)
	return snapshot
}

// circuitKey builds the key of a main circuit or a per-key sub-circuit.
func circuitKey(policyName, keyID string) string {
	if keyID == "" {
		return policyName
	}
	return policyName + "\x00" + keyID
}

// IsOpen reports whether the named circuit is open right now. An expired entry
// is removed so the next request probes the primary.
func (s *Store) IsOpen(key string, now time.Time) bool {
	state, ok := s.circuits.Get(key)
	if !ok || state == nil {
		return false
	}
	if !now.Before(state.ExpiresAt) {
		s.circuits.Delete(key)
		return false
	}
	return state.Status == "open"
}

// Open opens a circuit for cooldown, replacing any previous state.
func (s *Store) Open(key string, cooldown time.Duration, now time.Time) {
	state := &CircuitState{
		Status:    "open",
		OpenedAt:  now,
		Cooldown:  int64(cooldown),
		ExpiresAt: now.Add(cooldown),
	}
	s.circuits.PutWithTTL(key, state, cooldown)
}

// State returns a snapshot of the live circuits for the admin API. Expired
// entries are left out; they are removed lazily on the next read by a request.
func (s *Store) State() map[string]CircuitState {
	out := make(map[string]CircuitState)
	now := time.Now()
	s.circuits.Range(func(key string, state *CircuitState) bool {
		if state != nil && now.Before(state.ExpiresAt) {
			out[key] = *state
		}
		return true
	})
	return out
}

// Reset drops every circuit, used when policies are replaced wholesale.
func (s *Store) Reset() {
	s.circuits.Flush()
}

// Manager is the admin-side handle on the plugin's state. It makes memory
// follow a policy write; it never writes the config store itself.
type Manager struct {
	store *Store
}

// Store returns the plugin's live-store handles.
func (p *Plugin) Store() *Store { return p.store }

// Manager returns the admin handle on this plugin's live state.
func (p *Plugin) Manager() *Manager { return NewManager(p.store) }

// NewManager builds the manager for a plugin store.
func NewManager(store *Store) *Manager {
	return &Manager{store: store}
}

// ReloadPolicies publishes the policies read back from the config store.
func (m *Manager) ReloadPolicies(cfg *types.CircuitBreakerConfig) error {
	m.store.SetPolicies(cfg)
	m.store.Reset()
	return nil
}

// State returns the current circuit states for GET /api/circuit-breaker/state.
func (m *Manager) State() map[string]CircuitState {
	return m.store.State()
}

// policyNameOf splits a state key into its policy name and optional key ID.
func policyNameOf(stateKey string) (string, string) {
	if i := strings.IndexByte(stateKey, 0); i >= 0 {
		return stateKey[:i], stateKey[i+1:]
	}
	return stateKey, ""
}
