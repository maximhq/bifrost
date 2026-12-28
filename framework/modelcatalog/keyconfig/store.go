// Package keyconfig caches per-key configuration (allowed/blacklisted
// models, aliases) for every configured provider. It is a pure
// transformation: callers push raw schemas.Key slices in via SetProvider /
// Replace, and the store exposes derived views (aggregated allow/block
// lists, alias-owner index, per-key entries) for routing-time queries.
//
// The store performs no I/O — it does not know about configstore, the
// network, or persistence. The composer (ModelCatalog) owns fetching keys
// from the config store and pushing them in.
//
// Aggregation semantics — provider-level blacklist as the intersection across
// enabled keys, last-enabled-key-wins on alias collisions — are ported from
// bifrost-enterprise/core/loadbalancing/plugin.go and extended with per-key
// alias retention so routing can resolve (provider, model) → (keyID, AliasConfig).
package keyconfig

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
)

// KeyEntry is the per-key configuration snapshot the store maintains. Slice
// and map fields are owned by the store; callers must not mutate.
type KeyEntry struct {
	KeyID       string
	Name        string
	Enabled     bool
	Allowed     schemas.WhiteList
	Blacklisted schemas.BlackList
	Aliases     schemas.KeyAliases

	vllmModelName string
	hasCredential bool // a value, or a config the key mints its bearer from
}

// allowsModel reports whether the key is enabled and its lists admit the requested model name.
func (e *KeyEntry) allowsModel(model string) bool {
	return e.Enabled && !e.Blacklisted.IsBlocked(model) && e.Allowed.IsAllowed(model)
}

// canonicalModel returns the model this key's own aliases resolve the requested name to, or the
// name itself when none matches. The first lookup answers an exact alias as ResolveConfig does,
// without its allocation.
func (e *KeyEntry) canonicalModel(model string) string {
	if cfg, ok := e.Aliases[model]; ok && !schemas.IsRegexEntry(model) {
		return cfg.CanonicalModel(model)
	}
	if cfg := e.Aliases.ResolveConfig(model); cfg != nil {
		return cfg.CanonicalModel(model)
	}
	return model
}

// serves reports whether the key can serve the requested model name: its lists admit it and, on a
// vLLM key pinned to one served model, the name resolves to that model.
func (e *KeyEntry) serves(model string) bool {
	return e.allowsModel(model) && e.Aliases.MatchesVLLMServedName(model, e.vllmModelName)
}

// AllowsVLLMModel reports whether this key can serve the public model name.
func (e KeyEntry) AllowsVLLMModel(model string) bool {
	return e.serves(model)
}

// HasVLLMServedName reports whether the key is pinned to a single served model.
func (e KeyEntry) HasVLLMServedName() bool {
	return e.vllmModelName != ""
}

// KeySelection is what a request says about the keys it may use. The zero value restricts nothing.
type KeySelection struct {
	PinnedID   string   // key the request is pinned to; wins over PinnedName
	PinnedName string   // key the request is pinned to, by name
	Restricted bool     // only AllowedIDs may be used
	AllowedIDs []string // read when Restricted; empty allows none

	NeedsCredential bool // the provider's keys cannot go without a credential, so one that has none is unusable
}

// HasPin reports whether the request is pinned to one key.
func (sel *KeySelection) HasPin() bool {
	return sel.PinnedID != "" || sel.PinnedName != ""
}

// pins reports whether e is the key the request is pinned to.
func (sel *KeySelection) pins(e *KeyEntry) bool {
	if sel.PinnedID != "" {
		return e.KeyID == sel.PinnedID
	}
	return sel.PinnedName != "" && e.Name == sel.PinnedName
}

// permits reports whether the pin, the allowed IDs and e's credential let the request use e.
func (sel *KeySelection) permits(e *KeyEntry) bool {
	return (!sel.HasPin() || sel.pins(e)) && (!sel.Restricted || slices.Contains(sel.AllowedIDs, e.KeyID)) &&
		(!sel.NeedsCredential || e.hasCredential)
}

// AliasOwner identifies which key owns an alias and carries its AliasConfig.
// Routing uses KeyID to pick credentials; Config carries the deployment /
// region overrides that must be applied alongside.
type AliasOwner struct {
	KeyID  string
	Config schemas.AliasConfig
}

// providerState is the immutable snapshot stored per provider. Writers
// build a fresh providerState off-lock and slot it into the entries map
// under the write lock, so readers always see a consistent set of derived
// views — never a torn mix of pre- and post-refresh state.
type providerState struct {
	entries     []KeyEntry
	allowed     schemas.WhiteList
	blacklisted schemas.BlackList
	aliasIndex  map[string]AliasOwner
	// aliasPatterns holds regex: aliases in match order, tried after an aliasIndex miss.
	aliasPatterns []patternAlias
}

// patternAlias is one regex: alias with the lists of the key that owns it.
type patternAlias struct {
	pattern     string
	owner       AliasOwner
	allowed     schemas.WhiteList
	blacklisted schemas.BlackList
}

// Store keeps every provider's key configuration as one snapshot in a live-store table. Writers
// (Replace, SetProvider, SetKeylessProvider, RemoveProvider) hold writeMu while they build the next
// snapshot and publish it whole, so readers take no lock and see the old snapshot or the new one,
// never a mix.
type Store struct {
	writeMu sync.Mutex // serializes writers; readers take no lock
	// snapshot holds one entry, under snapshotKey: every provider's state. A
	// published map is never changed.
	snapshot *livestore.Table[string, map[schemas.ModelProvider]*providerState]
	logger   schemas.Logger

	// writeGen counts entry mutations; the composer's model→provider memo
	// stamps it to detect staleness. Atomic so readers skip mu.
	writeGen atomic.Uint64
}

// snapshotTable names the live-store table holding the per-provider state. A
// process runs one model catalog, so the name is fixed.
const snapshotTable = "model_catalog_key_config"

// snapshotKey is the one key of the snapshot table.
const snapshotKey = "providers"

// New constructs an empty Store keeping its per-provider state in live, which
// is required.
func New(live *livestore.Store, logger schemas.Logger) (*Store, error) {
	if live == nil {
		return nil, fmt.Errorf("keyconfig: %w", livestore.ErrNoLiveStore)
	}
	if logger == nil {
		logger = bifrost.NewNoOpLogger()
	}
	snapshot, err := live.NewTable[string, map[schemas.ModelProvider]*providerState](context.Background(), snapshotTable)
	if err != nil {
		return nil, err
	}
	return &Store{snapshot: snapshot, logger: logger}, nil
}

// current returns the published snapshot; it is empty before the first write.
func (s *Store) current() map[schemas.ModelProvider]*providerState {
	m, _ := s.snapshot.Get(snapshotKey)
	return m
}

// publishWith publishes a copy of the current snapshot with provider's state
// set to st, or dropped when st is nil. Callers hold writeMu.
func (s *Store) publishWith(provider schemas.ModelProvider, st *providerState) {
	next := maps.Clone(s.current())
	if next == nil {
		next = make(map[schemas.ModelProvider]*providerState)
	}
	if st == nil {
		delete(next, provider)
	} else {
		next[provider] = st
	}
	s.snapshot.Put(snapshotKey, next)
	s.writeGen.Add(1)
}

// Replace resets the store to reflect the snapshot. Providers present in the
// previous state but absent from snapshot are dropped. The new snapshot is
// published whole: readers see either the full old snapshot or the full new
// one, never an interleaving. Use on initial load and on full cross-pod
// resyncs. keyless names the custom providers configured as keyless
// (is_key_less); only those are unrestricted with zero keys, any other provider
// with no routable key is dropped.
func (s *Store) Replace(snapshot map[schemas.ModelProvider][]schemas.Key, keyless ...schemas.ModelProvider) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	next := make(map[schemas.ModelProvider]*providerState, len(snapshot))
	for p, keys := range snapshot {
		if st := s.buildState(p, keys, slices.Contains(keyless, p)); st != nil {
			next[p] = st
		}
	}
	s.snapshot.Put(snapshotKey, next)
	s.writeGen.Add(1)
}

// WriteGen returns the monotonic count of entry mutations.
func (s *Store) WriteGen() uint64 {
	return s.writeGen.Load()
}

// SetProvider replaces the cached state for one provider. Call after a
// successful key add / update / delete for that provider. A provider left with
// no routable key is dropped; use SetKeylessProvider for a keyless one.
func (s *Store) SetProvider(provider schemas.ModelProvider, keys []schemas.Key) {
	s.setProvider(provider, keys, false)
}

// SetKeylessProvider is SetProvider for a custom provider configured as
// keyless (is_key_less), which stays unrestricted when it has no keys.
func (s *Store) SetKeylessProvider(provider schemas.ModelProvider, keys []schemas.Key) {
	s.setProvider(provider, keys, true)
}

// setProvider builds one provider's state from its keys and stores it, or drops the provider when
// it has no routable key and is not keyless.
func (s *Store) setProvider(provider schemas.ModelProvider, keys []schemas.Key, keyless bool) {
	st := s.buildState(provider, keys, keyless)
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.publishWith(provider, st)
}

// RemoveProvider drops all state for the provider. Call on provider delete.
func (s *Store) RemoveProvider(provider schemas.ModelProvider) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.publishWith(provider, nil)
}

// EntriesFor returns all per-key entries for the provider (including
// individually-disabled keys), or nil when the provider has no routable
// keys at all and was dropped from the store. Returns a defensive slice
// copy; KeyEntry fields share underlying memory with the store and must
// not be mutated.
func (s *Store) EntriesFor(provider schemas.ModelProvider) []KeyEntry {
	st := s.load(provider)
	if st == nil {
		return nil
	}
	out := make([]KeyEntry, len(st.entries))
	copy(out, st.entries)
	return out
}

// EntryFor returns the entry for one (provider, keyID), or false if absent.
func (s *Store) EntryFor(provider schemas.ModelProvider, keyID string) (KeyEntry, bool) {
	st := s.load(provider)
	if st == nil {
		return KeyEntry{}, false
	}
	for _, e := range st.entries {
		if e.KeyID == keyID {
			return e, true
		}
	}
	return KeyEntry{}, false
}

// AllowedFor returns the aggregated whitelist: union of enabled keys' Models
// minus per-key Blacklisted, or ["*"] when any enabled key is unrestricted or
// the provider is a zero-key keyless custom provider.
func (s *Store) AllowedFor(provider schemas.ModelProvider) schemas.WhiteList {
	st := s.load(provider)
	if st == nil {
		return nil
	}
	return slices.Clone(st.allowed)
}

// BlacklistedFor returns the intersection of enabled keys' BlacklistedModels.
// A model is provider-wide blocked only when *every* enabled key blacklists
// it — matching the LB semantics that a model is only fully unavailable when
// no key can serve it. Entries preserve the original casing of the first key
// that blacklisted the model (the intersection itself is case-insensitive),
// consistent with AllowedFor.
func (s *Store) BlacklistedFor(provider schemas.ModelProvider) schemas.BlackList {
	st := s.load(provider)
	if st == nil {
		return nil
	}
	return slices.Clone(st.blacklisted)
}

// IsAllowed reports whether at least one enabled key can actually serve the
// model on this provider — a key whose allow-list permits it and whose
// blacklist does not block it. Returns false for unknown providers (no state ⇒
// no allowance). This mirrors KeysAllowingModel (true ⇔ KeysAllowingModel
// returns a non-empty set), so it is safe to use as a routing pre-filter: a
// true result guarantees a routable key exists. Keyless unrestricted providers
// (keyless custom providers with no keys) allow everything, since there is
// no per-key allow-list to route through.
func (s *Store) IsAllowed(provider schemas.ModelProvider, model string) bool {
	st := s.load(provider)
	if st == nil {
		return false
	}
	// Keyless unrestricted provider: no per-key entries to gate on, but the
	// aggregated allow-list ("*") governs and ambient/IAM auth routes without a key.
	if len(st.entries) == 0 {
		return st.allowed.IsAllowed(model) && !st.blacklisted.IsBlocked(model)
	}
	return anyKeyAllows(st, model)
}

// anyKeyAllows reports whether any enabled key in the snapshot can serve the
// model (allowed and not blacklisted). Shares the per-key gating predicate with
// KeysAllowingModel.
func anyKeyAllows(st *providerState, model string) bool {
	for i := range st.entries {
		if st.entries[i].allowsModel(model) {
			return true
		}
	}
	return false
}

// AnyKeyResolves reports whether some enabled key that sel permits can serve model and resolves it,
// through that key's own aliases, to a canonical model accept takes; a nil accept takes any. A
// pinned selection permits the pinned key alone, so a provider that does not hold it has none.
// known is false when the store holds no keys for the provider (unknown, keyless or no routable
// key), so it cannot answer. It stops at the first such key: O(keys) list and alias lookups at worst.
func (s *Store) AnyKeyResolves(provider schemas.ModelProvider, model string, sel KeySelection, accept func(canonical string) bool) (resolves, known bool) {
	st := s.load(provider)
	if st == nil || len(st.entries) == 0 {
		return false, false
	}
	for i := range st.entries {
		e := &st.entries[i]
		if sel.permits(e) && e.serves(model) && (accept == nil || accept(e.canonicalModel(model))) {
			return true, true
		}
	}
	return false, true
}

// HoldsPinnedKey reports whether the key sel pins is one of the provider's, usable or not.
func (s *Store) HoldsPinnedKey(provider schemas.ModelProvider, sel KeySelection) bool {
	st := s.load(provider)
	if st == nil {
		return false
	}
	for i := range st.entries {
		if sel.pins(&st.entries[i]) {
			return true
		}
	}
	return false
}

// ResolveAlias returns which key owns the alias on this provider and its
// AliasConfig. AliasConfig is a value copy — safe to mutate without
// affecting store state (though inner pointer fields like Region remain
// shared; treat the returned Config as read-only).
func (s *Store) ResolveAlias(provider schemas.ModelProvider, model string) (AliasOwner, bool) {
	st := s.load(provider)
	if st == nil {
		return AliasOwner{}, false
	}
	// aliasIndex is keyed lowercase; match the case-insensitive contract
	// of schemas.KeyAliases.ResolveConfig.
	if owner, ok := st.aliasIndex[strings.ToLower(model)]; ok {
		return owner, true
	}
	if schemas.IsRegexEntry(model) {
		return AliasOwner{}, false
	}
	for _, pa := range st.aliasPatterns {
		// A pattern counts only when its own key can serve the model.
		if !pa.allowed.IsAllowed(model) || pa.blacklisted.IsBlocked(model) {
			continue
		}
		if cfg, ok := schemas.ExpandPatternAlias(pa.pattern, pa.owner.Config, model); ok {
			return AliasOwner{KeyID: pa.owner.KeyID, Config: cfg}, true
		}
	}
	return AliasOwner{}, false
}

// Providers returns every provider with cached state. Used by callers
// (notably the load balancer) that need to enumerate the routing-eligible
// provider set.
func (s *Store) Providers() []schemas.ModelProvider {
	m := s.current()
	out := make([]schemas.ModelProvider, 0, len(m))
	for p := range m {
		out = append(out, p)
	}
	return out
}

// KeysAllowingModel returns the IDs of enabled keys whose Allowed list
// includes the model and whose Blacklisted list does not block it. Used by
// routing to skip keys that cannot serve the request without scanning each
// key's Models slice itself.
func (s *Store) KeysAllowingModel(provider schemas.ModelProvider, model string) []string {
	st := s.load(provider)
	if st == nil {
		return nil
	}
	var out []string
	for i := range st.entries {
		if st.entries[i].allowsModel(model) {
			out = append(out, st.entries[i].KeyID)
		}
	}
	return out
}

// load returns the providerState for one provider, or nil when the provider
// isn't in the store. The returned *providerState is immutable once published.
func (s *Store) load(provider schemas.ModelProvider) *providerState {
	return s.current()[provider]
}

// buildState applies the aggregation rules: skip disabled keys and full
// blacklists, union allowed minus per-key blacklisted, intersect blacklists
// across enabled keys for the provider-level set, last-enabled-key-wins on
// alias collisions with a warning. Returns nil when the provider has no
// routable keys (all disabled or fully block-all) and isn't a zero-key
// keyless custom provider — such providers are dropped from the store
// entirely, since this cache exists for routing-time queries, not
// inspection. The configstore remains the source of truth for the full
// configured-key set.
//
// Safe to call without holding s.writeMu: it only reads its parameters and
// s.logger, and writes only to local variables.
//
// Only a provider the caller marks keyless is unrestricted with zero keys. A
// custom provider that needs keys but has none (its only key was rejected at
// save, or deleted) can serve nothing, so it must not claim every model and win
// the catalog's pick for a bare model name over a provider that can serve it.
func (s *Store) buildState(provider schemas.ModelProvider, keys []schemas.Key, keyless bool) *providerState {
	var (
		allModelsAllowed bool
		enabledKeysCount int
		allowed          schemas.WhiteList
		// blacklistAgg accumulates the cross-key blacklist intersection. Keyed by
		// lowercased model for case-insensitive counting; name holds the original
		// casing of the first key that blacklisted it, so the emitted blacklist
		// preserves casing like allowed does.
		blacklistAgg = make(map[string]struct {
			count int
			name  string
		})
		aliasIndex    = make(map[string]AliasOwner)
		aliasPatterns []patternAlias
		entries       = make([]KeyEntry, 0, len(keys))
	)

	// Keyless custom providers with no keys are unrestricted — there's no
	// allow-list to derive from.
	if len(keys) == 0 && keyless && !bifrost.IsStandardProvider(provider) {
		allModelsAllowed = true
	}

	for _, key := range keys {
		enabled := key.Enabled == nil || *key.Enabled
		var vllmModelName string
		if provider == schemas.VLLM && key.VLLMKeyConfig != nil {
			vllmModelName = key.VLLMKeyConfig.ModelName
		}
		entries = append(entries, KeyEntry{
			KeyID:         key.ID,
			Name:          key.Name,
			Enabled:       enabled,
			Allowed:       key.Models,
			Blacklisted:   key.BlacklistedModels,
			Aliases:       key.Aliases,
			vllmModelName: vllmModelName,
			hasCredential: strings.TrimSpace(key.Value.GetValue()) != "" || key.OAuthKeyConfig != nil || key.AnthropicKeyConfig.HasWorkloadIdentity(),
		})

		if !enabled || key.BlacklistedModels.IsBlockAll() {
			continue
		}
		enabledKeysCount++

		for _, m := range key.BlacklistedModels {
			lower := strings.ToLower(m)
			agg := blacklistAgg[lower]
			if agg.count == 0 {
				agg.name = m
			}
			agg.count++
			blacklistAgg[lower] = agg
		}

		if key.Models.IsUnrestricted() {
			allModelsAllowed = true
		} else {
			for _, m := range key.Models {
				if key.BlacklistedModels.IsBlocked(m) {
					continue
				}
				// Literal dedup: a regex entry from another key must not swallow an exact name.
				if !slices.ContainsFunc(allowed, func(s string) bool { return strings.EqualFold(s, m) }) {
					allowed = append(allowed, m)
				}
			}
		}

		for _, pattern := range key.Aliases.PatternKeys() {
			aliasPatterns = append(aliasPatterns, patternAlias{
				pattern:     pattern,
				owner:       AliasOwner{KeyID: key.ID, Config: key.Aliases[pattern]},
				allowed:     key.Models,
				blacklisted: key.BlacklistedModels,
			})
		}
		for aliasName, cfg := range key.Aliases {
			if schemas.IsRegexEntry(aliasName) {
				continue
			}
			// Normalize to lowercase so the cross-key alias index matches the
			// case-insensitive semantic of schemas.KeyAliases.ResolveConfig
			// and schemas.KeyAliases.Validate's intra-key uniqueness check.
			// Without this, two keys that differ only in alias casing would
			// silently both land in the index and the collision warning
			// would never fire.
			normalizedAlias := strings.ToLower(aliasName)
			if prev, exists := aliasIndex[normalizedAlias]; exists && prev.KeyID != key.ID {
				s.logger.Debug("keyconfig: alias %q on provider %s defined by both key %s and key %s; last enabled key wins",
					aliasName, provider, prev.KeyID, key.ID)
			}
			aliasIndex[normalizedAlias] = AliasOwner{KeyID: key.ID, Config: cfg}
		}
	}

	if enabledKeysCount == 0 && !allModelsAllowed {
		return nil
	}

	if allModelsAllowed {
		allowed = schemas.WhiteList{"*"}
	}

	var blacklisted schemas.BlackList
	for _, agg := range blacklistAgg {
		if agg.count == enabledKeysCount {
			blacklisted = append(blacklisted, agg.name)
		}
	}

	return &providerState{
		entries:       entries,
		allowed:       allowed,
		blacklisted:   blacklisted,
		aliasIndex:    aliasIndex,
		aliasPatterns: aliasPatterns,
	}
}
