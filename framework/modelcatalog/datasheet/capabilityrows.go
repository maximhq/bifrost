package datasheet

import (
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

// capabilityPresence records the providers a capability lookup could answer for:
// every provider the usable rows of the model-parameters sheet name, plus every
// provider a params patch describes. A row that names no provider is not
// reachable — the loader skips it — so it carries no presence.
//
// It over-approximates what LoadModelCapabilities can resolve rather than
// recording what it did, so a provider reported absent here cannot answer for any
// model at all — which is what lets the request path skip the lookup. Presence is
// structural: a row whose own load failed is still present, so the next request
// retries it.
//
// A Store publishes one immutable value of it per rebuild, so a reader never sees
// the sheet and the patches from different reloads.
type capabilityPresence struct {
	providers     map[string]struct{} // every spelling LoadModelCapabilities matches a row's provider under
	everyProvider bool                // reports presence for any provider; only the test seam sets it
}

// withProvider returns presence that also reports provider present. A row's provider
// is matched exactly, keeping the caller's casing, so every spelling the lookup
// accepts is stored: the name as the sheet writes it, its normalizeProvider folding,
// and both lowercased.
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

// rebuildCapabilityPresence publishes the sheet's and the patches' presence as one
// immutable set: it is called with no lock held, so presenceRebuildMu can serialize
// every rebuild, and holds both source locks together (mu → entryOverridesMu) so the
// published set is one point in time, not two reads a reload can move a provider between.
func (s *Store) rebuildCapabilityPresence() {
	s.presenceRebuildMu.Lock()
	defer s.presenceRebuildMu.Unlock()
	s.mu.RLock()
	s.entryOverridesMu.RLock()
	presence := s.capabilityPresence.load()
	patched := s.patchCapabilityProviders.load()
	s.entryOverridesMu.RUnlock()
	s.mu.RUnlock()
	providers := make(map[string]struct{}, len(presence.providers)+len(patched))
	for spelling := range presence.providers {
		providers[spelling] = struct{}{}
	}
	for provider := range patched {
		providers[strings.ToLower(provider)] = struct{}{}
	}
	s.capabilityPresenceAll.Store(&capabilityPresence{providers: providers, everyProvider: presence.everyProvider})
}

// HasCapabilityRows reports whether a capability record could answer for
// provider: a model-parameters row naming it, or a params override installed for
// it. False means LoadModelCapabilities cannot return a record for any model on
// that provider, so a lookup can answer nil without building the cache key it
// would never hit. True promises nothing about a particular model — only that the
// lookup has to run.
//
// The answer is one load of the set the store republishes whenever the sheet or
// the patches change, so the usual deployment takes no lock at all. The lowercased
// name is checked too, because a patch's providers are stored folded. A provider
// published after that load reads as absent for the request that raced it, and
// present to every later one.
func (s *Store) HasCapabilityRows(provider schemas.ModelProvider) bool {
	presence := s.capabilityPresenceAll.Load()
	if presence == nil {
		return false
	}
	name := string(provider)
	return presence.everyProvider || presence.holds(name) || presence.holds(strings.ToLower(name))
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
	s.rebuildCapabilityPresence()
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
