package grant

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The limits are flat and each says what it covers, so a caller asks one question and never has
// to know which level of an owner configured what.
func TestLimitsOwnedBy(t *testing.T) {
	t.Run("scoped to one provider and one model", func(t *testing.T) {
		limits := LimitsOwnedBy(LimitOwnerVirtualKeyModelConfig, "mc-7", "gpt-4o on openai", "openai", "gpt-4o", "b-1", "b-2")

		require.Len(t, limits, 2)
		assert.Equal(t, schemas.Limit{
			ID: "b-1", OwnerKind: string(LimitOwnerVirtualKeyModelConfig),
			OwnerID: "mc-7", OwnerName: "gpt-4o on openai",
			Provider: "openai", Model: "gpt-4o",
		}, limits[0])
		assert.Equal(t, "b-2", limits[1].ID)
	})

	t.Run("an empty axis is a wildcard on that axis", func(t *testing.T) {
		// An owner's own budget names neither, so it covers everything the owner does.
		ownerWide := LimitsOwnedBy(LimitOwnerTeam, "team-1", "Platform", "", "", "b-team")
		require.Len(t, ownerWide, 1)
		assert.Empty(t, ownerWide[0].Provider)
		assert.Empty(t, ownerWide[0].Model)

		// A provider permit's names the provider but not the model.
		perProvider := LimitsOwnedBy(LimitOwnerProjectProviderConfig, "7", "Some Project", "openai", "", "b-openai")
		require.Len(t, perProvider, 1)
		assert.Equal(t, "openai", perProvider[0].Provider)
		assert.Empty(t, perProvider[0].Model)
	})

	t.Run("a record with no identity cannot be enforced, so it is dropped", func(t *testing.T) {
		limits := LimitsOwnedBy(LimitOwnerVirtualKeyModelConfig, "vk1", "Key", "", "", "b-1", "", "b-2")
		assert.Equal(t, []string{"b-1", "b-2"}, limitIDs(limits))

		assert.Nil(t, LimitsOwnedBy(LimitOwnerVirtualKeyModelConfig, "vk1", "Key", "", "", ""),
			"nothing enforceable is nothing at all, not an empty limit")
		assert.Nil(t, LimitsOwnedBy(LimitOwnerVirtualKeyModelConfig, "vk1", "Key", "", ""))
	})
}

// A request mixes limits from several owners, so a check specific to one owner has to ask about
// that owner. The failure this prevents is quiet: gating a project's budget check on "any budget at
// all" fires it whenever the team has one, and the project's check then passes while the team's budget
// is exhausted.
func TestLimitsFrom(t *testing.T) {
	limits := []schemas.Limit{
		{ID: "b-project", OwnerKind: string(LimitOwnerProject), OwnerID: "proj-1"},
		{ID: "b-project-openai", OwnerKind: string(LimitOwnerProjectProviderConfig), OwnerID: "proj-1:1", Provider: "openai"},
		{ID: "b-team", OwnerKind: string(LimitOwnerTeam), OwnerID: "team-1"},
		{ID: "b-customer", OwnerKind: string(LimitOwnerCustomer), OwnerID: "cust-1"},
	}

	t.Run("one owner", func(t *testing.T) {
		assert.Equal(t, []string{"b-team"}, limitIDs(LimitsFrom(limits, LimitOwnerTeam)))
		assert.Equal(t, []string{"b-customer"}, limitIDs(LimitsFrom(limits, LimitOwnerCustomer)))
	})

	t.Run("several owners, in the order the limits are listed", func(t *testing.T) {
		projectOwned := LimitsFrom(limits, LimitOwnerProject, LimitOwnerProjectProviderConfig)
		assert.Equal(t, []string{"b-project", "b-project-openai"}, limitIDs(projectOwned))
	})

	t.Run("an owner that governs nothing here", func(t *testing.T) {
		// Nil rather than empty: there is nothing of this owner's to check, which is what a
		// caller gates on.
		assert.Nil(t, LimitsFrom(limits, "user"))
		assert.Nil(t, LimitsFrom(nil, LimitOwnerTeam))
	})

	t.Run("asking about no owner asks about nothing", func(t *testing.T) {
		assert.Nil(t, LimitsFrom(limits))
	})

	// The two questions a caller can ask of one resolved set, and why they are not interchangeable.
	t.Run("what governs this at all, versus what this owner governs", func(t *testing.T) {
		require.Len(t, limits, 4, "everything funding this request, whoever owns it")

		assert.Len(t, LimitsFrom(limits, LimitOwnerProject, LimitOwnerProjectProviderConfig), 2)
		assert.Len(t, LimitsFrom(limits, LimitOwnerTeam), 1)

		// A request funded only by its team: "is anything governing this?" says yes, "is the project
		// governing this?" says no. A check on the project's budgets must follow the second.
		teamOnly := []schemas.Limit{{ID: "b-team", OwnerKind: string(LimitOwnerTeam), OwnerID: "team-1"}}
		assert.NotEmpty(t, teamOnly)
		assert.Empty(t, LimitsFrom(teamOnly, LimitOwnerProject, LimitOwnerProjectProviderConfig))
	})
}

// The owner kinds are one vocabulary for telling limits apart after they have been flattened into
// a single list, so two kinds must never share a value: a collision would silently merge what a
// refusal needs to distinguish, and nothing would fail to compile.
func TestLimitOwnerKindsAreDistinct(t *testing.T) {
	kinds := []LimitOwnerKind{
		LimitOwnerUserAccessProfile, LimitOwnerUserAccessProfileProviderConfig,
		LimitOwnerTeam, LimitOwnerBusinessUnit, LimitOwnerCustomer,
		LimitOwnerProject, LimitOwnerProjectProviderConfig,
		LimitOwnerModelConfig,
		LimitOwnerVirtualKeyModelConfig, LimitOwnerProjectModelConfig,
		LimitOwnerUserAccessProfileModelConfig, LimitOwnerUserModelConfig,
	}
	seen := make(map[LimitOwnerKind]bool, len(kinds))
	for _, k := range kinds {
		assert.NotEmpty(t, string(k), "an owner kind with no value cannot name an owner")
		assert.False(t, seen[k], "%q is declared twice", k)
		seen[k] = true
	}
	assert.Len(t, seen, len(kinds))
}

// A project's own limits and its per-provider limits have to be separable, for the same reason the
// owner's own and its provider permit's are everywhere else: what one provider's permit funds
// cannot answer for a request served by another.
func TestProjectLimitsSeparateTheProjectFromItsProviderConfig(t *testing.T) {
	limits := []schemas.Limit{
		{ID: "b-project", OwnerKind: string(LimitOwnerProject), OwnerID: "proj-1"},
		{ID: "b-project-openai", OwnerKind: string(LimitOwnerProjectProviderConfig), OwnerID: "proj-1:7"},
		{ID: "b-key", OwnerKind: string(LimitOwnerVirtualKeyModelConfig), OwnerID: "vk-1"},
	}
	assert.Equal(t, []string{"b-project"}, limitIDs(LimitsFrom(limits, LimitOwnerProject)))
	assert.Equal(t, []string{"b-project-openai"}, limitIDs(LimitsFrom(limits, LimitOwnerProjectProviderConfig)))
	assert.Equal(t, []string{"b-project", "b-project-openai"},
		limitIDs(LimitsFrom(limits, LimitOwnerProject, LimitOwnerProjectProviderConfig)))
}

// The limits a request answers to are resolved by its caller and held as one list. This package
// does not work them out: which owners are charged is a question about how a deployment is
// configured, and answering it here would mean learning what a project, a team or a model config
// is.
func TestNewLimits(t *testing.T) {
	given := []schemas.Limit{
		{ID: "l-provider", OwnerKind: string(LimitOwnerModelConfig), OwnerID: "openai", Provider: "openai"},
		{ID: "l-key", OwnerKind: string(LimitOwnerVirtualKeyModelConfig), OwnerID: "vk1"},
		{ID: "l-team", OwnerKind: string(LimitOwnerTeam), OwnerID: "team-1"},
	}

	t.Run("nothing resolved reads as nothing", func(t *testing.T) {
		// Nil rather than empty: nothing limits the attempt, which is what a caller gates on.
		assert.Nil(t, NewLimits().Limits())
		assert.Nil(t, NewLimits([]schemas.Limit{}...).Limits())
	})

	t.Run("what was resolved is what comes back, in order", func(t *testing.T) {
		assert.Equal(t, []string{"l-provider", "l-key", "l-team"}, limitIDs(NewLimits(given...).Limits()),
			"the order given, which is the order refusals report in")
	})

	t.Run("the caller cannot alter what the attempt is held to", func(t *testing.T) {
		mine := append([]schemas.Limit(nil), given...)
		limits := NewLimits(mine...)
		mine[0].ID = "mutated"

		assert.Equal(t, "l-provider", limits.Limits()[0].ID)
	})

	t.Run("mutating what a getter returned does not alter what a later reader sees", func(t *testing.T) {
		// Enforcement, billing, and logging all read one settled Limits for an attempt. A getter
		// handing back its own slice would let whichever reads first corrupt what the rest read
		// after it.
		limits := NewLimits(given...)

		got := limits.Limits()
		got[0].ID = "mutated"
		assert.Equal(t, "l-provider", limits.Limits()[0].ID)
	})

	t.Run("a limit reached twice is one limit", func(t *testing.T) {
		// Owners overlap: a team or customer can be reached through two permits, and a customer
		// can be named directly as well as through its team. Charging the same limit twice for
		// one request is never what that meant.
		limits := NewLimits(given[0], given[2], given[1], given[2])

		assert.Equal(t, []string{"l-provider", "l-team", "l-key"}, limitIDs(limits.Limits()),
			"the first occurrence, so the order refusals report in survives")
	})

	t.Run("each consumer of a limit is held to it once", func(t *testing.T) {
		// One limit given to two consumers counts each one's usage apart, so both are kept.
		held := func(id string) schemas.Limit {
			return schemas.Limit{ID: "l1", ConsumerType: "consumer", ConsumerID: id}
		}
		assert.Equal(t, []schemas.Limit{held("a"), held("b")}, NewLimits(held("a"), held("b"), held("a")).Limits())
	})

	t.Run("the same limit reached as two owners keeps the first", func(t *testing.T) {
		// A degenerate configuration, but it has to resolve to something deterministic rather than
		// to one row billed under two names.
		limits := NewLimits(
			schemas.Limit{ID: "l-shared", OwnerKind: string(LimitOwnerTeam), OwnerID: "team-1"},
			schemas.Limit{ID: "l-shared", OwnerKind: string(LimitOwnerCustomer), OwnerID: "cust-1"},
		)

		require.Len(t, limits.Limits(), 1)
		assert.Equal(t, string(LimitOwnerTeam), limits.Limits()[0].OwnerKind)
	})

	t.Run("an unnamed limit is dropped rather than collapsed", func(t *testing.T) {
		// Whoever enforces a limit loads it by ID, so one that names no record cannot be enforced,
		// and deduplicating by ID would otherwise fold every unnamed limit into the first of them.
		limits := NewLimits(
			schemas.Limit{ID: "", OwnerKind: string(LimitOwnerTeam), OwnerID: "team-1"},
			given[1],
			schemas.Limit{ID: "", OwnerKind: string(LimitOwnerCustomer), OwnerID: "cust-1"},
		)

		assert.Equal(t, []string{"l-key"}, limitIDs(limits.Limits()))
		assert.Nil(t, NewLimits(schemas.Limit{}, schemas.Limit{}).Limits(), "nothing named survives, so nothing is resolved")
	})

	t.Run("no limits answer to nothing", func(t *testing.T) {
		var missing *Limits
		assert.Nil(t, missing.Limits())
	})
}
