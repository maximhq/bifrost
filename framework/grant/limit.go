package grant

import (
	"slices"

	"github.com/maximhq/bifrost/core/schemas"
)

// LimitOwnerKind identifies what kind of entity a limit hangs off. These are the values a
// schemas.Limit carries in OwnerKind. An open string, like PermitType, so a deployment resolving an
// owner of its own can name it without this package changing. The kinds that do exist are named
// below rather than wherever each is resolved, because telling one limit from another is a single
// vocabulary and a reader should not have to know which layer introduced a kind.
type LimitOwnerKind string

// Every kind of limit owner, declared together and grouped by owner. Within an owner the kinds
// run from the widest scope to the narrowest: the owner's own limits, spent by every request it
// makes; its per-provider limits, spent only by requests that provider serves; and its per-model
// limits, spent only by requests for that model.
//
// Once resolved for an attempt, a request's limits are one flat list, and these are what tell them
// apart afterwards: a refusal has to say whether it was your key's budget or your team's, and a
// caller looking at several limits of the same shape needs to know which is which.
//
// Nothing registers or enumerates them. Enforcement covers every kind, so a limit carrying any of
// these is checked and charged by the same path, and a deployment that resolves an owner of its own
// declares its kind here and is enforced by construction.
const (
	// Owned by a virtual key.
	LimitOwnerVirtualKey               LimitOwnerKind = "vk"
	LimitOwnerVirtualKeyProviderConfig LimitOwnerKind = "vk_provider_config"
	LimitOwnerVirtualKeyModelConfig    LimitOwnerKind = "vk_model_config"

	// Owned by an access profile attached to a user. Named for the user rather than generically,
	// because a profile attached to something else is a different owner: see the team, business
	// unit and customer profile kinds below, which exist for exactly the reason this comment once
	// anticipated - a refusal has to say whose profile it was.
	LimitOwnerUserAccessProfile               LimitOwnerKind = "user_access_profile"
	LimitOwnerUserAccessProfileProviderConfig LimitOwnerKind = "user_access_profile_provider_config"
	LimitOwnerUserAccessProfileModelConfig    LimitOwnerKind = "user_access_profile_model_config"

	// Owned by an access profile attached to a team, business unit or customer. The money is the
	// entity's: it is charged on every request made under the entity - by a member or with a key the
	// entity owns - whichever permit admitted the model. One owner each, for the same reason the
	// permit kinds are separate: a caller told only that "an access profile is exhausted" cannot tell
	// whose.
	LimitOwnerTeamAccessProfile                       LimitOwnerKind = "team_access_profile"
	LimitOwnerTeamAccessProfileProviderConfig         LimitOwnerKind = "team_access_profile_provider_config"
	LimitOwnerTeamAccessProfileModelConfig            LimitOwnerKind = "team_access_profile_model_config"
	LimitOwnerBusinessUnitAccessProfile               LimitOwnerKind = "business_unit_access_profile"
	LimitOwnerBusinessUnitAccessProfileProviderConfig LimitOwnerKind = "business_unit_access_profile_provider_config"
	LimitOwnerBusinessUnitAccessProfileModelConfig    LimitOwnerKind = "business_unit_access_profile_model_config"
	LimitOwnerCustomerAccessProfile                   LimitOwnerKind = "customer_access_profile"
	LimitOwnerCustomerAccessProfileProviderConfig     LimitOwnerKind = "customer_access_profile_provider_config"
	LimitOwnerCustomerAccessProfileModelConfig        LimitOwnerKind = "customer_access_profile_model_config"

	// Owned by the user a request is attributed to, directly: a per-model limit assigned straight
	// to the user rather than derived from an access profile they hold. Kept distinct from the
	// LimitOwnerUserAccessProfile* kinds because a refusal has to say which one ran out, and from
	// LimitOwnerVirtualKey because a caller can be told to stop counting a request against the key
	// that granted it while still counting it against the user who made it.
	LimitOwnerUserModelConfig LimitOwnerKind = "user_model_config"

	// Owned by the organization above the caller. Spent by every request made under anything they
	// contain.
	LimitOwnerTeam         LimitOwnerKind = "team"
	LimitOwnerBusinessUnit LimitOwnerKind = "business_unit"
	LimitOwnerCustomer     LimitOwnerKind = "customer"

	// Owned by a project, which is not part of the organization above the caller. A project is a
	// scope a request opts into rather than a container the caller sits inside, so what it funds
	// is spent by whoever names it and by nobody else: a caller's own limits and their
	// organization's are untouched by it, and the same caller reaching the same model outside the
	// project answers to none of these.
	LimitOwnerProject               LimitOwnerKind = "project"
	LimitOwnerProjectProviderConfig LimitOwnerKind = "project_provider_config"
	LimitOwnerProjectModelConfig    LimitOwnerKind = "project_model_config"

	// Owned by no one in the organization. A provider's limits are the deployment's own, and a model
	// config's are scoped to a (model, provider) pattern. Neither is anybody's allowance, so a
	// refusal naming one of these is telling the caller about the deployment rather than about
	// themselves.
	LimitOwnerProvider    LimitOwnerKind = "provider"
	LimitOwnerModelConfig LimitOwnerKind = "model_config"
)

// LimitsOwnedBy names the limits one owner imposes, from the identifiers of the records that
// enforce them. provider and model are recorded on each for description, empty when the limit is
// scoped to neither; see schemas.Limit for why nothing selects on them.
//
// Identifiers rather than records, for the reason on schemas.Limit, and it is also what keeps this
// package out of the business of what a budget row looks like: whoever reads those rows already
// knows their shape, and all this needs from them is an identity. Records without one are skipped,
// since a limit that cannot be loaded cannot be enforced.
func LimitsOwnedBy(kind LimitOwnerKind, ownerID, ownerName, provider, model string, ids ...string) []schemas.Limit {
	if len(ids) == 0 {
		return nil
	}
	limits := make([]schemas.Limit, 0, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		limits = append(limits, schemas.Limit{
			ID:        id,
			OwnerKind: string(kind),
			OwnerID:   ownerID,
			OwnerName: ownerName,
			Provider:  provider,
			Model:     model,
		})
	}
	if len(limits) == 0 {
		return nil
	}
	return limits
}

// LimitsFrom keeps the limits owned by any of kinds, and is how a caller that enforces one owner's
// limits asks about exactly that owner.
//
// It exists because "does anything govern this?" and "does this owner govern this?" are different
// questions, and a request's limits come from several owners at once. A check written against one
// owner, a key's budgets say, must gate on that owner's own limits, or it fires on a team's
// budget and then reports on the key's, which passes while the team is exhausted. Passing no kinds
// keeps nothing, since asking about no owner is asking about nothing.
func LimitsFrom(limits []schemas.Limit, kinds ...LimitOwnerKind) []schemas.Limit {
	if len(limits) == 0 || len(kinds) == 0 {
		return nil
	}
	owned := make([]schemas.Limit, 0, len(limits))
	for _, limit := range limits {
		if slices.Contains(kinds, LimitOwnerKind(limit.OwnerKind)) {
			owned = append(owned, limit)
		}
	}
	if len(owned) == 0 {
		return nil
	}
	return owned
}

// Limits is the one implementation of schemas.Limits.
//
// Resolving them is the caller's to do and its answer is taken as given. Which owners are charged
// is a question about how a deployment is configured, and this package would have to learn what a
// project, a team or a model config is in order to have an opinion. So it holds the answer without
// deriving it.
//
// One limit reached twice is still one limit, so what is held is deduplicated. That is not an
// opinion about which owners are charged; it is that charging one budget twice for a single request
// is never what a deployment meant, however its owners overlap. A team or customer reached through
// two permits, or a customer named directly as well as through its team, arrives twice and must not
// be billed twice.
type Limits struct {
	budgets    []schemas.Limit
	rateLimits []schemas.Limit
	limits     []schemas.Limit
}

// NewLimits holds the limits an attempt answers to: its budgets, its rate limits and its limits with
// windows. Every list is copied as well as deduplicated, so a caller that keeps its slice cannot alter
// what the attempt is held to.
func NewLimits(budgets, rateLimits []schemas.Limit, limits ...schemas.Limit) *Limits {
	return &Limits{
		budgets:    dedupedLimits(budgets),
		rateLimits: dedupedLimits(rateLimits),
		limits:     dedupedLimits(limits),
	}
}

// Budgets implements schemas.Limits. A copy, not the internal slice: enforcement, billing, and
// logging all read the same settled Limits for one attempt, and a caller sorting or overwriting
// what it got back must not change what the next reader sees.
func (l *Limits) Budgets() []schemas.Limit {
	if l == nil {
		return nil
	}
	return slices.Clone(l.budgets)
}

// RateLimits implements schemas.Limits. See Budgets for why this returns a copy.
func (l *Limits) RateLimits() []schemas.Limit {
	if l == nil {
		return nil
	}
	return slices.Clone(l.rateLimits)
}

// Limits implements schemas.Limits. See Budgets for why this returns a copy.
func (l *Limits) Limits() []schemas.Limit {
	if l == nil {
		return nil
	}
	return slices.Clone(l.limits)
}

// dedupedLimits keeps the first occurrence of each limit and consumer, in the order given: two
// consumers of one limit each count their own usage, so both are kept. First rather than
// last because the order is the order refusals report in, what the deployment imposes before what
// the owner is funded by, and a limit reached again later has already been accounted for.
//
// A limit without an ID is dropped rather than kept: whoever enforces a limit loads it by ID, so
// one that names no record cannot be enforced, and treating every unnamed limit as the same limit
// would silently collapse distinct ones. The same rule LimitsOwnedBy applies when it builds them.
func dedupedLimits(limits []schemas.Limit) []schemas.Limit {
	if len(limits) == 0 {
		return nil
	}
	deduped := make([]schemas.Limit, 0, len(limits))
	seen := make(map[schemas.LimitRef]struct{}, len(limits))
	for _, limit := range limits {
		if limit.ID == "" {
			continue
		}
		if _, already := seen[limit.Ref()]; already {
			continue
		}
		seen[limit.Ref()] = struct{}{}
		deduped = append(deduped, limit)
	}
	if len(deduped) == 0 {
		return nil
	}
	return deduped
}
