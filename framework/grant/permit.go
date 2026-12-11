package grant

import (
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

// Wildcard marks an unrestricted list: every value is allowed, or every value is blocked, depending
// on which kind of list carries it.
//
// The lists a permit carries are schemas.WhiteList and schemas.BlackList, so what a list means
// travels on its type: a list holding only the wildcard is unrestricted, an empty list holds
// nothing, and membership ignores case. Key IDs are the one exception: they are identifiers, so
// whoever matches them does so exactly rather than through the type's membership methods (see
// composeKeyIDs), and only their wildcard is read off the type.
const Wildcard = "*"

// PermitType identifies what kind of source a permit's access comes from. These are the values a
// schemas.Permit reports from Type. An open string: kinds are declared by whoever resolves permits
// of that kind, so this package needs no list of them.
type PermitType string

// The permit kinds this package names. The type stays open, so these are not the only kinds that
// can exist. They are the ones PrettyString can render, which is why they are declared here rather
// than wherever permits of each kind are resolved: a refusal has to read the same whichever kind it
// names.
const (
	// PermitVirtualKey marks permits whose access comes from a virtual key.
	PermitVirtualKey PermitType = "vk"
	// PermitAccessProfile marks permits whose access comes from a profile attached to a caller.
	PermitAccessProfile PermitType = "access_profile"
	// PermitTeamAccessProfile, PermitBusinessUnitAccessProfile and PermitCustomerAccessProfile mark
	// permits whose access comes from a profile attached to a team, business unit or customer. Such a
	// profile applies to everything under the entity - its members' requests and the keys it owns -
	// and joins the caller's other permits under union, so it widens what may be reached. One kind
	// each rather than one shared kind, because a refusal has to say whose profile it named: "your
	// team's access profile" and "your business unit's" are different answers.
	PermitTeamAccessProfile         PermitType = "team_access_profile"
	PermitBusinessUnitAccessProfile PermitType = "business_unit_access_profile"
	PermitCustomerAccessProfile     PermitType = "customer_access_profile"
	// PermitProject marks permits whose access comes from a project a request names. A project is
	// not something the caller belongs to but something the request opts into, so it grants
	// alongside whatever the caller already holds rather than instead of it. PrettyString needs no
	// case for it: the identifier already reads as prose, which is the only reason the others have
	// one.
	PermitProject PermitType = "project"
)

// entityAccessProfileSuffix ends the permit kind of a profile attached to an entity record.
const entityAccessProfileSuffix = "_access_profile"

// EntityAccessProfilePermit is the permit kind for an access profile attached to a record of the
// given entity type: the type's slug followed by "_access_profile". Team, business unit and customer
// therefore keep PermitTeamAccessProfile, PermitBusinessUnitAccessProfile and
// PermitCustomerAccessProfile, and every other type gets a kind of its own.
func EntityAccessProfilePermit(entityType string) PermitType {
	return PermitType(entityType + entityAccessProfileSuffix)
}

// EntityOfAccessProfilePermit is the inverse of EntityAccessProfilePermit: the entity type whose
// profile a permit kind names, and false for any other kind, including a user's PermitAccessProfile.
func EntityOfAccessProfilePermit(t PermitType) (string, bool) {
	entityType, found := strings.CutSuffix(string(t), entityAccessProfileSuffix)
	return entityType, found && entityType != ""
}

// PrettyString is what a refusal calls this permit kind: "your team's access profile", not
// "team_access_profile". An entity's profile is named after its type's slug in words, so a type a
// deployment defines reads as well as the built-in ones. Any other kind with no case renders as its
// identifier, which is ugly but still says what ran out.
func (t PermitType) PrettyString() string {
	switch t {
	case PermitVirtualKey:
		return "virtual key"
	case PermitAccessProfile:
		return "access profile"
	}
	if entityType, ok := EntityOfAccessProfilePermit(t); ok {
		return strings.ReplaceAll(entityType, "_", " ") + " access profile"
	}
	// PermitProject lands here on purpose: the identifier already reads as prose.
	return string(t)
}

// Permit is the one implementation of schemas.Permit.
//
// It is a snapshot for one attempt. The provider permits carry a copy of the configuration they
// came from, so a source reloaded mid-attempt cannot change what that attempt has already resolved.
// A later attempt builds its own and picks the reload up.
type Permit struct {
	permitType PermitType
	id         string
	name       string
	isActive   bool
	isExpired  bool

	providerPermits   []schemas.ProviderPermit
	mcpPermits        []schemas.MCPPermit
	agentPermits      []string
	allowAllProviders bool

	relayPermits []schemas.RelayPermit
	level        int
}

// PermitOption configures a Permit at construction. Options keep NewPermit's required arguments
// stable while letting a source set the occasional extra, so a resolver that does not need one is
// unaffected.
type PermitOption func(*Permit)

// WithAgentPermits grants the named Agent Gateway registrations.
func WithAgentPermits(agentNames []string) PermitOption {
	return func(p *Permit) { p.agentPermits = slices.Clone(agentNames) }
}

// WithRelayPermits grants the given relays, each with the routes it allows.
func WithRelayPermits(permits []schemas.RelayPermit) PermitOption {
	return func(p *Permit) {
		p.relayPermits = make([]schemas.RelayPermit, len(permits))
		for i, rp := range permits {
			p.relayPermits[i] = schemas.RelayPermit{Relay: rp.Relay, Routes: slices.Clone(rp.Routes)}
		}
	}
}

// WithAllowAllProviders grants every provider, including ones the permit holds no provider permit
// for: those are allowed with all models and all keys, while a provider it does hold a permit for
// still applies that permit's rules. See schemas.Permit.AllowsAllProviders.
func WithAllowAllProviders(allow bool) PermitOption {
	return func(p *Permit) { p.allowAllProviders = allow }
}

// WithLevel places the permit on the caller's side when levels intersect (see schemas.Permit.Level).
// The default, 0, is the caller's own; negative levels are ignored.
func WithLevel(level int) PermitOption {
	return func(p *Permit) {
		if level > 0 {
			p.level = level
		}
	}
}

// NewPermit builds a Permit. See schemas.Permit for what each value means. The lists are deep
// copied, down to each entry's own slices and its Weight pointer, so a resolver that keeps its
// slices (or the value behind a Weight pointer) cannot alter what an attempt was admitted under.
func NewPermit(
	permitType PermitType,
	id string,
	name string,
	isActive bool,
	isExpired bool,
	providerPermits []schemas.ProviderPermit,
	mcpPermits []schemas.MCPPermit,
	opts ...PermitOption,
) *Permit {
	p := &Permit{
		permitType:      permitType,
		id:              id,
		name:            name,
		isActive:        isActive,
		isExpired:       isExpired,
		providerPermits: cloneProviderPermits(providerPermits),
		mcpPermits:      cloneMCPPermits(mcpPermits),
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// cloneProviderPermits deep-copies each entry: slices.Clone on the outer slice only copies the
// struct values, and AllowedModels, BlacklistedModels, KeyIDs, and the value behind Weight would
// otherwise still alias the source's own slices and pointer.
func cloneProviderPermits(providerPermits []schemas.ProviderPermit) []schemas.ProviderPermit {
	cloned := slices.Clone(providerPermits)
	for i := range cloned {
		cloned[i].AllowedModels = slices.Clone(cloned[i].AllowedModels)
		cloned[i].BlacklistedModels = slices.Clone(cloned[i].BlacklistedModels)
		cloned[i].KeyIDs = slices.Clone(cloned[i].KeyIDs)
		if cloned[i].Weight != nil {
			weight := *cloned[i].Weight
			cloned[i].Weight = &weight
		}
	}
	return cloned
}

// cloneMCPPermits deep-copies each entry's Tools slice, for the same reason cloneProviderPermits
// copies each entry's nested slices.
func cloneMCPPermits(mcpPermits []schemas.MCPPermit) []schemas.MCPPermit {
	cloned := slices.Clone(mcpPermits)
	for i := range cloned {
		cloned[i].Tools = slices.Clone(cloned[i].Tools)
	}
	return cloned
}

// Type implements schemas.Permit.
func (p *Permit) Type() string {
	if p == nil {
		return ""
	}
	return string(p.permitType)
}

// ID implements schemas.Permit.
func (p *Permit) ID() string {
	if p == nil {
		return ""
	}
	return p.id
}

// Name implements schemas.Permit.
func (p *Permit) Name() string {
	if p == nil {
		return ""
	}
	return p.name
}

// IsActive implements schemas.Permit.
func (p *Permit) IsActive() bool {
	return p != nil && p.isActive
}

// IsExpired implements schemas.Permit.
func (p *Permit) IsExpired() bool {
	return p != nil && p.isExpired
}

// ProviderPermits implements schemas.Permit. A copy, not the permit's own slice: the permit is a
// snapshot for the whole attempt, read by every consumer that asks what it permits, and a caller
// mutating what it got back must not change what the next reader sees.
func (p *Permit) ProviderPermits() []schemas.ProviderPermit {
	if p == nil {
		return nil
	}
	return cloneProviderPermits(p.providerPermits)
}

// MCPPermits implements schemas.Permit. See ProviderPermits for why this returns a copy.
func (p *Permit) MCPPermits() []schemas.MCPPermit {
	if p == nil {
		return nil
	}
	return cloneMCPPermits(p.mcpPermits)
}

// AgentPermits implements schemas.Permit. See ProviderPermits for why this returns a copy.
func (p *Permit) AgentPermits() []string {
	if p == nil {
		return nil
	}
	return slices.Clone(p.agentPermits)
}

// AllowsAllProviders implements schemas.Permit.
func (p *Permit) AllowsAllProviders() bool {
	return p != nil && p.allowAllProviders
}

// Level implements schemas.Permit.
func (p *Permit) Level() int {
	if p == nil {
		return 0
	}
	return p.level
}

// RelayPermits implements schemas.Permit. See ProviderPermits for why this returns a copy.
func (p *Permit) RelayPermits() []schemas.RelayPermit {
	if p == nil {
		return nil
	}
	out := make([]schemas.RelayPermit, len(p.relayPermits))
	for i, rp := range p.relayPermits {
		out[i] = schemas.RelayPermit{Relay: rp.Relay, Routes: slices.Clone(rp.Routes)}
	}
	return out
}

// The rules below are written against schemas.Permit rather than *Permit, so the fold asks every
// permit it holds the same questions whichever implementation answers them.

// isNilPermit reports whether p is nothing at all, including an interface holding a nil pointer.
func isNilPermit(p schemas.Permit) bool {
	return isNil(p)
}

// allowsProvider reports whether the permit permits provider at all. A permit with no provider
// permit permits none (deny by default), and so does a permit that is not there, unless the permit
// allows all providers, which grants even a provider it holds no permit for.
func allowsProvider(p schemas.Permit, provider string) bool {
	if isNilPermit(p) {
		return false
	}
	for _, pp := range p.ProviderPermits() {
		if pp.Provider == provider {
			return true
		}
	}
	return p.AllowsAllProviders()
}

// blacklistsModel reports whether any of the permit's provider permits for provider blocks model.
// One blocking provider permit blocks the provider for that model outright.
func blacklistsModel(p schemas.Permit, provider string, model string) bool {
	if isNilPermit(p) {
		return false
	}
	for _, pp := range p.ProviderPermits() {
		if pp.Provider == provider && pp.BlacklistedModels.IsBlocked(model) {
			return true
		}
	}
	return false
}

func allowsAgent(p schemas.Permit, agentName string) bool {
	return !isNilPermit(p) && slices.Contains(p.AgentPermits(), agentName)
}

// allowsRelay reports whether the permit allows routeID on this relay. There is no allow-all
// across relays, as there is none for agents: a holder reaches exactly the relays it is granted.
// Within a relay, ["*"] allows every route (and calls no route matched), and a list allows only
// those route IDs. The first permit entry for the relay decides, as for MCP clients.
func allowsRelay(p schemas.Permit, endpointName, routeID string) bool {
	if isNilPermit(p) {
		return false
	}
	// This package's own permit is read in place; RelayPermits hands out a copy.
	var rps []schemas.RelayPermit
	if own, ok := p.(*Permit); ok {
		rps = own.relayPermits
	} else {
		rps = p.RelayPermits()
	}
	for i := range rps {
		if rps[i].Relay == endpointName {
			return rps[i].AllowsRoute(routeID)
		}
	}
	return false
}

// allowsTool reports whether the permit permits toolPattern. The MCP permit that holds a client
// decides for that client: a client with a permit here is never widened by another permit of the
// same source.
//
// A client is identified by its stable id, the same as mcpEntries: a rename can leave two entries
// for the same client under different names, and the first one still has to be the one that
// decides, not whichever one the pattern's current name happens to match.
func allowsTool(p schemas.Permit, toolPattern string) bool {
	if isNilPermit(p) {
		return false
	}
	handledClients := make(map[string]struct{})
	for _, mp := range p.MCPPermits() {
		clientName := mp.ClientName
		if clientName == "" {
			continue
		}
		clientKey := mp.Client
		if clientKey == "" {
			clientKey = clientName
		}
		if _, handled := handledClients[clientKey]; handled {
			continue
		}
		handledClients[clientKey] = struct{}{}
		if toolPattern != clientName+"-"+Wildcard && !strings.HasPrefix(toolPattern, clientName+"-") {
			continue
		}
		if toolPattern == clientName+"-"+Wildcard {
			return len(mp.Tools) > 0
		}
		if mp.Tools.IsUnrestricted() {
			return true
		}
		return mp.Tools.Contains(strings.TrimPrefix(toolPattern, clientName+"-"))
	}
	return false
}

// allowsModelByName is the name-matching counterpart of Access.permitAllowsModel, for the coarse
// provider gates that must not resolve model names.
//
// blacklistsModel is checked first, across every provider-permit entry for provider, before any
// entry gets to allow the model: a permit can hold more than one provider-permit entry for the
// same provider (two provider configs on one key, for instance), and one entry allowing what a
// later entry blacklists must not let the model through first.
func allowsModelByName(p schemas.Permit, provider string, model string) bool {
	if isNilPermit(p) {
		return false
	}
	if model != "" && blacklistsModel(p, provider, model) {
		return false
	}
	found := false
	for _, pp := range p.ProviderPermits() {
		if pp.Provider != provider {
			continue
		}
		found = true
		if model == "" {
			return true
		}
		if providerPermitAllowsModel(&pp, model) {
			return true
		}
	}
	// A provider the permit lists keeps its own model rules even under allow-all; only a provider it
	// lists no permit for is opened up by allow-all, and then every model of it is allowed.
	if !found && p.AllowsAllProviders() {
		return true
	}
	return false
}

// providerPermitAllowsModel applies one provider permit's model rules by name only, resolving
// nothing. An empty model means there is nothing to filter on, which keeps the permit.
func providerPermitAllowsModel(pp *schemas.ProviderPermit, model string) bool {
	if model == "" {
		return true
	}
	return pp.AllowedModels.IsAllowed(model) && !pp.BlacklistedModels.IsBlocked(model)
}

// weightedProviderPermitFor returns the permit's first provider permit for provider that sets a
// weight, or nil when none does.
func weightedProviderPermitFor(p schemas.Permit, provider string) *schemas.ProviderPermit {
	if isNilPermit(p) {
		return nil
	}
	pps := p.ProviderPermits()
	for i := range pps {
		pp := &pps[i]
		if pp.Provider == provider && pp.Weight != nil {
			return pp
		}
	}
	return nil
}

// providerPermitFor returns the permit's first provider permit for provider, or nil when it holds
// none.
func providerPermitFor(p schemas.Permit, provider string) *schemas.ProviderPermit {
	if isNilPermit(p) {
		return nil
	}
	pps := p.ProviderPermits()
	for i := range pps {
		if pps[i].Provider == provider {
			return &pps[i]
		}
	}
	return nil
}

// eachProviderPermit visits the permit's provider permits. A provider named by nothing but
// whitespace is skipped: no comparison anywhere would match it, so it could only ever be selected
// and then fail downstream. visit returns false to stop, which this reports back.
func eachProviderPermit(p schemas.Permit, visit func(pp *schemas.ProviderPermit) bool) bool {
	if isNilPermit(p) {
		return true
	}
	pps := p.ProviderPermits()
	for i := range pps {
		pp := &pps[i]
		if strings.TrimSpace(pp.Provider) == "" {
			continue
		}
		if !visit(pp) {
			return false
		}
	}
	return true
}

// mcpEntries returns the tool patterns a permit permits, in MCP permit order, with duplicates
// collapsed. The first MCP permit holding a client decides for that client.
func mcpEntries(p schemas.Permit) []string {
	if isNilPermit(p) {
		return []string{}
	}
	mps := p.MCPPermits()
	entries := newUniqueEntries(len(mps))
	handledClients := make(map[string]struct{})
	for _, mp := range mps {
		if mp.ClientName == "" {
			continue
		}
		clientKey := mp.Client
		if clientKey == "" {
			clientKey = mp.ClientName
		}
		if _, handled := handledClients[clientKey]; handled {
			continue
		}
		handledClients[clientKey] = struct{}{}
		if len(mp.Tools) == 0 {
			continue
		}
		if mp.Tools.IsUnrestricted() {
			entries.add(mp.ClientName + "-" + Wildcard)
			continue
		}
		for _, tool := range mp.Tools {
			if tool == "" {
				continue
			}
			entries.add(mp.ClientName + "-" + tool)
		}
	}
	return entries.list()
}
