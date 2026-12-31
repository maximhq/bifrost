package routing

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/maximhq/bifrost/plugins/routing/complexity"
)

// Routers whose classifier settings are identical share one set of classifiers, so a request
// two such routers see is classified once and the same phrases are embedded once. The helpers
// below key a router's classifiers by those settings and find the routers that share them.

// classifierKey names the classifier settings the router classifies with, as
// classifierShareKey made it. Routers with the same key use the same
// classifiers and reuse one classification within a request. Empty for a
// router that shares neither.
func (rt *modelRouterRuntime) classifierKey() string {
	if rt.shareKey == nil {
		return ""
	}
	if key := rt.shareKey.Load(); key != nil {
		return *key
	}
	return ""
}

// classifierShareKey names a router's classifier settings, so routers that
// classify alike can be told apart from ones that do not. Everything that can
// change a classification or what it costs is part of it: the classifier, its
// semantic, decision and llm blocks, the phrases and the tier boundaries. The
// session block is left out, because each router applies its own session
// memory to the answer afterwards.
//
// A router with a suggestions block gets no key, enabled or not: what its
// classifier captures, and what a suggestion run reads back, is keyed by the
// router, so it keeps classifiers of its own.
func classifierShareKey(resolved *complexity.AnalyzerConfig) string {
	if resolved == nil || resolved.Suggestions != nil {
		return ""
	}
	settings := *resolved
	settings.Session = nil
	data, err := json.Marshal(settings)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// classifiersUsed reports whether a router other than rt classifies with rt's
// classifiers.
func classifiersUsed(routers map[string]*modelRouterRuntime, rt *modelRouterRuntime) bool {
	if rt.semantic == nil {
		return false
	}
	for _, other := range routers {
		if other != rt && other.semantic == rt.semantic {
			return true
		}
	}
	return false
}

// routerWithClassifierKey returns a router other than id that classifies with
// the given settings, for a router with the same settings to join.
func routerWithClassifierKey(routers map[string]*modelRouterRuntime, id, key string) *modelRouterRuntime {
	if key == "" {
		return nil
	}
	for otherID, other := range routers {
		if otherID != id && other.classifierKey() == key {
			return other
		}
	}
	return nil
}

// joinModelRouterRuntime serves a router on the classifiers a router with the
// same classifier settings already uses. Nothing is built or warmed: the new
// runtime holds only the router's own settings. It has no capture, which stays
// with the router the classifiers were built for.
func (p *RoutingPlugin) joinModelRouterRuntime(id string, with *modelRouterRuntime) *modelRouterRuntime {
	state := &modelRouterState{}
	return &modelRouterRuntime{
		id:             id,
		record:         p.routerRecordReader(id),
		config:         &state.config,
		sessionEnabled: &state.sessionEnabled,
		shareKey:       &state.shareKey,
		semantic:       with.semantic,
		llm:            with.llm,
	}
}
