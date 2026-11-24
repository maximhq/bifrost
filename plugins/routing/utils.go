package routing

import (
	"fmt"
	"strings"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/plugins/routing/rules"
)

// resolveGovernanceScope reports who the request is governed as, for matching rules and reading rule
// variables. Returns ok=false when the request carries a credential that may not be used (unknown,
// inactive or expired), which skips rule evaluation the same way the downstream governance checks refuse
// such a request.
//
// The scope is read off the context, where resolving the request's access stamped it. Nothing here loads
// a credential: a rule asks which key, team or customer a request belongs to, and a request granted
// access by something other than a key has those answers too.
func (p *RoutingPlugin) resolveGovernanceScope(ctx *schemas.BifrostContext) (rules.GovernanceScope, bool) {
	access, err := p.governance.ResolveAccess(ctx)
	if err != nil {
		// A request nothing settled who it is: governance refuses it downstream, and there is no
		// scope to match rules against here.
		return rules.GovernanceScope{}, false
	}
	if access == nil {
		return rules.GovernanceScope{}, true
	}
	teamIDs, _ := ctx.Value(schemas.BifrostContextKeyGovernanceTeamIDs).([]string)
	customerIDs, _ := ctx.Value(schemas.BifrostContextKeyGovernanceCustomerIDs).([]string)
	return rules.GovernanceScope{
		VirtualKeyID:    bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceVirtualKeyID),
		VirtualKeyName:  bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceVirtualKeyName),
		UserID:          bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyUserID),
		TeamID:          bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceTeamID),
		TeamName:        bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceTeamName),
		TeamIDs:         teamIDs,
		CustomerID:      bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceCustomerID),
		CustomerName:    bifrost.GetStringFromContext(ctx, schemas.BifrostContextKeyGovernanceCustomerName),
		CustomerIDs:     customerIDs,
		Entities:        schemas.ContextEntityKeys(ctx),
		EntityNames:     schemas.ContextEntityNameKeys(ctx),
		EntityTypeDepth: p.entityTypeDepth(),
	}, true
}

// warnFallbacksOutsideAccess notes in the routing trail each fallback the request's access does
// not allow. Governance refuses such a fallback before it reaches its provider, and once the chain
// runs out the caller is answered with the primary's error, so without this a misconfigured router
// reads as a fallback that never ran. The chain is left as it was written: the refusal is
// governance's to make, per attempt. The warning is logged under engine and names who wrote the
// chain (writer, e.g. "Model router"), so an operator looks in the right place. Only a matched
// router target that names fallbacks pays for the check. Each fallback is judged on the access
// governance will match it against.
func (p *RoutingPlugin) warnFallbacksOutsideAccess(ctx *schemas.BifrostContext, engine, writer, name string, requestType schemas.RequestType, fallbacks []schemas.Fallback) {
	for _, fb := range fallbacks {
		access, err := p.governance.ResolveFallbackAccess(ctx, fb.Provider, requestType)
		if err != nil || access == nil {
			return
		}
		// A model check also fails for a provider the access does not allow, so an allowed fallback
		// costs one check and the provider is asked only to word a refusal.
		if access.IsModelAllowed(string(fb.Provider), fb.Model) {
			continue
		}
		reason := fmt.Sprintf("model %s is not allowed on %s for this request", fb.Model, fb.Provider)
		if !access.IsProviderAllowed(string(fb.Provider)) {
			reason = fmt.Sprintf("provider %s is not allowed for this request", fb.Provider)
		}
		ctx.AppendRoutingEngineLog(engine, schemas.LogLevelWarn, fmt.Sprintf("%s '%s': fallback %s/%s will be refused by governance: %s", writer, name, fb.Provider, fb.Model, reason))
	}
}

// maxLoggedExemplarChars bounds one operator-supplied tier phrase echoed into
// a routing log line.
const maxLoggedExemplarChars = 120

// truncateExemplarForLog bounds one operator-supplied tier phrase echoed into a
// routing log. It cuts on runes so a multi-byte phrase cannot be split
// mid-character, and returns "" for a phrase that carries nothing to show.
func truncateExemplarForLog(phrase string) string {
	trimmed := strings.TrimSpace(phrase)
	runes := []rune(trimmed)
	if len(runes) <= maxLoggedExemplarChars {
		return trimmed
	}
	return string(runes[:maxLoggedExemplarChars]) + "..."
}

// withMatchedExemplar appends the exemplar a semantic classification landed on
// to a routing log line. A generation that cannot name its match omits the
// suffix rather than printing an empty one, which would read as a real match
// against the empty string.
func withMatchedExemplar(message, exemplar string) string {
	matched := truncateExemplarForLog(exemplar)
	if matched == "" {
		return message
	}
	return fmt.Sprintf("%s matched=%q", message, matched)
}

// entityTypeDepthReader is implemented by a governance plugin that knows the organization's entity types.
type entityTypeDepthReader interface {
	EntityTypeDepth(entityType string) (int, bool)
}

// entityTypeDepth returns the governance plugin's type depth lookup, or nil when it has none.
func (p *RoutingPlugin) entityTypeDepth() func(string) (int, bool) {
	if reader, ok := p.governance.(entityTypeDepthReader); ok {
		return reader.EntityTypeDepth
	}
	return nil
}
