package datasheet

import (
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

// capabilityPresence records the providers a capability lookup could answer for:
// every provider the usable rows of the model-parameters sheet name. A row that
// names no provider is not reachable — the loader skips it — so it carries no
// presence.
//
// It over-approximates what LoadModelCapabilities can resolve rather than
// recording what it did, so a provider reported absent here cannot answer for any
// model at all — which is what lets the request path skip the lookup. Presence is
// structural: a row whose own load failed is still present, so the next request
// retries it.
type capabilityPresence struct {
	// providers holds every spelling LoadModelCapabilities matches a row's
	// provider under: the name as the sheet writes it, its normalizeProvider
	// folding, and both lowercased, since the match is exact and the lookup keeps
	// the caller's casing.
	providers map[string]struct{}
	// everyProvider reports presence for any provider. No sheet row sets it — a row
	// naming no provider is not reachable, so it carries no presence — and only the
	// test seam below does, for a substituted capability loader that answers for
	// whatever pair it likes.
	everyProvider bool
}

// withProvider returns presence that also reports provider present.
func (p capabilityPresence) withProvider(provider string) capabilityPresence {
	if p.providers == nil {
		p.providers = make(map[string]struct{})
	}
	folded := normalizeProvider(provider)
	for _, spelling := range [...]string{provider, folded, strings.ToLower(provider), strings.ToLower(folded)} {
		p.providers[spelling] = struct{}{}
	}
	return p
}

// holds reports whether a lookup asking for name may be answered from the rows.
func (p capabilityPresence) holds(name string) bool {
	_, ok := p.providers[name]
	return ok
}

// sheetReadSignalForTest, when set, runs right after HasCapabilityRows' first sheet
// read completes. A test uses it to publish a row into the sheet at that exact
// point, so the gap between the two reads is reached without a timer. It is nil in
// production, where the check costs one load.
var sheetReadSignalForTest func()

// finalSheetReadSignalForTest, when set, runs right after HasCapabilityRows' LAST
// sheet read completes and before the answer is settled. A test uses it to install a
// params patch at the only point where the sheet has already been read for the last
// time, so the patch re-check is reached without a timer. It is nil in production.
var finalSheetReadSignalForTest func()

// HasCapabilityRows reports whether a capability record could answer for
// provider: a model-parameters row naming it, or a params override installed for
// it. False means LoadModelCapabilities cannot return a record for any model on
// that provider, so a lookup can answer nil without building the cache key it
// would never hit. True promises nothing about a particular model — only that the
// lookup has to run.
//
// The sheet's presence and the patches' live under different locks and are read in
// turn, never held together, which respects the store's lock order. Because a
// reload can move a provider out of the patches and into the sheet between the two
// reads, a patch miss re-checks the sheet: answering absent from a stale sheet
// snapshot would skip a row that is published by now. Both reads are of values
// each source rebuilds whole, so the answer stays a conservative
// over-approximation — it may report a stale provider present, never a live one
// absent.
func (s *Store) HasCapabilityRows(provider schemas.ModelProvider) bool {
	name := string(provider)
	s.mu.RLock()
	presence := s.capabilityPresence.load()
	s.mu.RUnlock()
	if signal := sheetReadSignalForTest; signal != nil {
		signal()
	}
	if presence.everyProvider || presence.holds(name) {
		return true
	}
	// A params patch is keyed by the provider lowercased, and one can describe a
	// model the sheet does not list. The flag lets the usual deployment with no
	// overrides answer this without taking the overrides' lock at all.
	if s.patchCapabilities.Load() {
		s.entryOverridesMu.RLock()
		_, patched := s.patchCapabilityProviders.load()[strings.ToLower(name)]
		s.entryOverridesMu.RUnlock()
		if patched {
			return true
		}
	}
	// A reload or a patch removal between the first sheet read and here can publish
	// the provider into the sheet, so the sheet is read again before it is reported
	// absent.
	s.mu.RLock()
	presence = s.capabilityPresence.load()
	s.mu.RUnlock()
	if signal := finalSheetReadSignalForTest; signal != nil {
		signal()
	}
	if presence.everyProvider || presence.holds(name) {
		return true
	}
	// A patch installed after the patch phase above — including one installed while
	// the sheet was being read for the second time — also makes the provider
	// reachable, so the patch source is read once more before answering absent. This
	// keeps the over-approximation on the safe side: a patch removed just after this
	// check still reports present, which costs a lookup that misses but never skips
	// one that would have answered.
	if s.patchCapabilities.Load() {
		s.entryOverridesMu.RLock()
		_, patched := s.patchCapabilityProviders.load()[strings.ToLower(name)]
		s.entryOverridesMu.RUnlock()
		if patched {
			return true
		}
	}
	// The window that remains is inherent to answering from separate sources: a patch
	// installed after this last read is not seen here. It reports absent only for the
	// request that raced the install; the patch is visible to every later call.
	return false
}

// SetCapabilityProvidersForTest replaces the presence the sheet reports. A nil
// providers reports every provider present — the presence a substituted capability
// loader needs, since it answers for whatever pair it likes — and a non-nil one
// reports exactly those providers.
func (s *Store) SetCapabilityProvidersForTest(providers []schemas.ModelProvider) {
	presence := capabilityPresence{everyProvider: providers == nil}
	for _, provider := range providers {
		presence = presence.withProvider(string(provider))
	}
	s.mu.Lock()
	s.capabilityPresence.store(presence)
	s.mu.Unlock()
}

// patchCapabilityProvidersOf returns the lowercased providers of patches, the
// spelling paramsPatchKey folds them to.
func patchCapabilityProvidersOf(patches map[string]paramsPatch) map[string]struct{} {
	providers := make(map[string]struct{}, len(patches))
	for _, patch := range patches {
		providers[patch.provider] = struct{}{}
	}
	return providers
}
