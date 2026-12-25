package governance

import (
	"context"
	"sync"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/stretchr/testify/require"
)

// TestATeamNeverNamesABudgetTheStoreCannotCheck: replacing a team's budget publishes the team and its
// budgets in one refresh. A request reads the team's budget IDs and checks each through the store,
// which counts a budget once its Budgets subscriber has seeded it. So when the subscribers learn
// of the new budget, the team must still name the old one, still checkable, and once the old one is
// removed, the team must name the new one, already checkable: at no point does the team name a
// budget the store would skip.
func TestATeamNeverNamesABudgetTheStoreCannotCheck(t *testing.T) {
	oldBudget := &configstoreTables.TableBudget{ID: "b-old", MaxLimit: 10, ResetDuration: "1M"}
	team := buildTeam("team-1", "Replaced budget", oldBudget)
	h := newLiveHarness(t, &configstore.GovernanceConfig{Teams: []configstoreTables.TableTeam{*team}}, nil)

	var mu sync.Mutex
	var store *LocalGovernanceStore
	var unchecked []string
	// Subscribed before the store, so it runs ahead of the store's own seeding in each call: what
	// it sees is what a request reading the team at that moment would see.
	cancel := h.live.Collections.Budgets.Subscribe(func(ctx context.Context, _ []livestore.Change[registry.Budget]) {
		mu.Lock()
		defer mu.Unlock()
		if store == nil {
			return
		}
		team, ok := h.live.Collections.Teams.Get("team-1")
		if !ok {
			return
		}
		for _, id := range team.BudgetIDs {
			if store.LoadBudget(ctx, id) == nil {
				unchecked = append(unchecked, id)
			}
		}
	})
	t.Cleanup(cancel)
	s := h.mustGovernanceStore(NewMockLogger(), nil)
	mu.Lock()
	store = s
	mu.Unlock()
	require.NotNil(t, s.LoadBudget(context.Background(), "b-old"))

	replaced := *team
	replaced.Budgets = []configstoreTables.TableBudget{{ID: "b-new", MaxLimit: 20, ResetDuration: "1M"}}
	h.putTeam(&replaced)

	mu.Lock()
	defer mu.Unlock()
	require.Empty(t, unchecked, "the team named a budget the store could not check yet")
	held, ok := h.live.Collections.Teams.Get("team-1")
	require.True(t, ok)
	require.Equal(t, []string{"b-new"}, held.BudgetIDs)
	require.NotNil(t, s.LoadBudget(context.Background(), "b-new"))
	require.Nil(t, s.LoadBudget(context.Background(), "b-old"))
}
