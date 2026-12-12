package handlers

import (
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
)

// decisionsModality is the output modality that marks a model served on a
// decisions endpoint, the value OpenRouter's /v1/models reports for its own
// decision models.
const decisionsModality = "decisions"

// keyEntriesByProvider holds each provider's key entries for one listing, read
// from the catalog once per provider and only when a key alias row needs them.
type keyEntriesByProvider map[schemas.ModelProvider][]modelcatalog.KeyConfigEntry

func (k *keyEntriesByProvider) get(catalog *modelcatalog.ModelCatalog, provider schemas.ModelProvider) []modelcatalog.KeyConfigEntry {
	entries, ok := (*k)[provider]
	if !ok {
		if *k == nil {
			*k = keyEntriesByProvider{}
		}
		entries = catalog.KeyConfigEntries(provider)
		(*k)[provider] = entries
	}
	return entries
}

// servesOnlyDecisionsOnEveryKey reports whether every request for the listed model
// lands on a decision-only model (lib.Config.ServesOnlyDecisions). A name that is no
// key's alias is checked as itself. An alias is checked through each enabled key
// that may serve it, by that key's own target, since key selection can send the
// request through any of them and two keys can map the same alias to different
// models, while the catalog's alias index keeps only one of them. A key that allows
// the name without aliasing it sends the name as is. When no enabled key may serve
// the name, the catalog's alias decides.
func servesOnlyDecisionsOnEveryKey(config *lib.Config, keys *keyEntriesByProvider, provider schemas.ModelProvider, listed string) bool {
	catalog := config.ModelCatalog
	if catalog == nil {
		return config.ServesOnlyDecisions(provider, listed, listed)
	}
	owner, ok := catalog.ResolveAlias(provider, listed)
	if !ok {
		return config.ServesOnlyDecisions(provider, listed, listed)
	}
	entries := keys.get(catalog, provider)
	checked, lastTarget := false, ""
	for i := range entries {
		entry := &entries[i]
		if !entry.Enabled || !entry.Allowed.IsAllowed(listed) || entry.Blacklisted.IsBlocked(listed) {
			continue
		}
		target := keyAliasTarget(entry.Aliases, listed)
		// Keys mostly agree on an alias's target, so a target is checked once in a row.
		if checked && target == lastTarget {
			continue
		}
		checked, lastTarget = true, target
		if !config.ServesOnlyDecisions(provider, listed, target) {
			return false
		}
	}
	if !checked {
		return config.ServesOnlyDecisions(provider, listed, lib.AliasTarget(&owner.Config, listed))
	}
	return true
}

// keyAliasTarget returns the model one key sends for the listed name. An exact
// alias is read in place; only a case-insensitive or pattern match goes through
// ResolveConfig, which returns a copy.
func keyAliasTarget(aliases schemas.KeyAliases, listed string) string {
	if alias, ok := aliases[listed]; ok {
		return lib.AliasTarget(&alias, listed)
	}
	return lib.AliasTarget(aliases.ResolveConfig(listed), listed)
}

// tagDecisionModels adds the decisions output modality to each listed model its
// provider serves on the decisions endpoint and on nothing else (see
// tagDecisionModel).
func tagDecisionModels(config *lib.Config, resp *schemas.BifrostListModelsResponse) {
	if config == nil || resp == nil {
		return
	}
	var keys keyEntriesByProvider
	for i := range resp.Data {
		tagDecisionModel(config, &keys, &resp.Data[i])
	}
}

// tagDecisionModel adds the decisions output modality to a model its provider
// serves on the decisions endpoint and on nothing else, through every key that may
// serve it (see lib.Config.ServesOnlyDecisions and servesOnlyDecisionsOnEveryKey),
// so an OpenAI-compatible client can tell decision models from chat models by
// architecture.output_modalities alone, as it already can for OpenRouter's. A
// model that also serves chat is left as it is, so a client does not stop offering
// it for chat, and so is a model that already reports the modality.
//
// The id is of the form "<provider>/<model>". The architecture and its slice are
// replaced rather than written through: they may alias catalog or cached provider
// data.
func tagDecisionModel(config *lib.Config, keys *keyEntriesByProvider, row *schemas.Model) {
	if config == nil || row == nil {
		return
	}
	if row.Architecture != nil && slices.Contains(row.Architecture.OutputModalities, decisionsModality) {
		return
	}
	provider, model, ok := strings.Cut(row.ID, "/")
	if !ok || provider == "" || model == "" {
		return
	}
	if !servesOnlyDecisionsOnEveryKey(config, keys, schemas.ModelProvider(provider), model) {
		return
	}
	var arch schemas.Architecture
	if row.Architecture != nil {
		arch = *row.Architecture
	}
	modalities := make([]string, 0, len(arch.OutputModalities)+1)
	arch.OutputModalities = append(append(modalities, arch.OutputModalities...), decisionsModality)
	row.Architecture = &arch
}
