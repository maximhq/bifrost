package registry

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

// TestEntitiesPageAndRecord checks that entity pages walk every record in (type, id) order, that a
// record carries its rate limit ID and budget IDs (found by the owner pair, budgets in ID order),
// calendar flag and tri-state content-logging decision, that a key with no row is left out, and
// that links are read by ID and from either end, the way a customer's teams are found.
func TestEntitiesPageAndRecord(t *testing.T) {
	ctx := context.Background()
	db := newProviderDB(t, nil).DB()
	team, customer := tables.EntityTypeTeam, tables.EntityTypeCustomer
	insert(t, db,
		ownRateLimit(rateLimitRow("rl-team", 1), team, "team-a"), ownRateLimit(rateLimitRow("rl-cust", 2), customer, "cust-a"),
		&tables.TableEntity{EntityType: customer, ID: "cust-c", Name: "Charlie"},
		&tables.TableEntity{EntityType: customer, ID: "cust-a", Name: "Alpha", CalendarAligned: true},
		&tables.TableEntity{EntityType: customer, ID: "cust-b", Name: "Bravo"},
		&tables.TableEntity{EntityType: team, ID: "team-c", Name: "Core", DisableContentLogging: ptr(false)},
		&tables.TableEntity{EntityType: team, ID: "team-a", Name: "Apps", CalendarAligned: true, DisableContentLogging: ptr(true)},
		&tables.TableEntity{EntityType: team, ID: "team-b", Name: "Billing"},
		ownBudget(createdAt(budgetRow("tb-2", 1), time.Unix(100, 0)), team, "team-a"), ownBudget(createdAt(budgetRow("tb-1", 2), time.Unix(200, 0)), team, "team-a"),
		ownBudget(budgetRow("cb-1", 3), customer, "cust-a"),
		&tables.TableEntityLink{ChildType: team, ChildID: "team-a", ParentType: customer, ParentID: "cust-a", IsPrimary: true, Source: tables.EntityLinkSourceManual},
		&tables.TableEntityLink{ChildType: team, ChildID: "team-b", ParentType: customer, ParentID: "cust-a", IsPrimary: true, Source: tables.EntityLinkSourceManual},
		&tables.TableEntityLink{ChildType: team, ChildID: "team-b", ParentType: customer, ParentID: "cust-b", Source: tables.EntityLinkSourceManual},
	)

	var records []*Entity
	after := ""
	for {
		rows, next, err := EntitiesPage(ctx, db, after, 2)
		require.NoError(t, err)
		records = append(records, rows...)
		if next == "" {
			break
		}
		after = next
	}
	keys := make([]string, 0, len(records))
	for _, r := range records {
		keys = append(keys, EntityRecordKey(r))
	}
	require.Equal(t, []string{"customer:cust-a", "customer:cust-b", "customer:cust-c", "team:team-a", "team:team-b", "team:team-c"}, keys)
	require.Equal(t, &Entity{
		Key: "team:team-a", Type: team, ID: "team-a", Name: "Apps", RateLimitID: "rl-team",
		BudgetIDs: []string{"tb-2", "tb-1"}, CalendarAligned: true, DisableContentLogging: ptr(true),
	}, records[3], "budgets in the order they were created")
	require.Nil(t, records[4].DisableContentLogging, "a team that inherits")
	require.Equal(t, ptr(false), records[5].DisableContentLogging, "a team that keeps content on")
	require.Empty(t, records[5].BudgetIDs)
	require.Equal(t, &Entity{Key: "customer:cust-a", Type: customer, ID: "cust-a", Name: "Alpha", RateLimitID: "rl-cust", BudgetIDs: []string{"cb-1"}, CalendarAligned: true}, records[0])

	got, err := EntitiesByKey(ctx, db, []string{EntityKey(team, "team-b"), EntityKey(team, "missing"), "malformed"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "team-b", got[0].ID)
	got, err = EntitiesByKey(ctx, db, []string{EntityKey(customer, "missing"), EntityKey(customer, "cust-c")})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "cust-c", got[0].ID)
	got, err = EntitiesByKey(ctx, db, []string{EntityKey(customer, "missing")})
	require.NoError(t, err)
	require.Empty(t, got)

	links, next, err := EntityLinksPage(ctx, db, "", 10)
	require.NoError(t, err)
	require.Empty(t, next)
	require.Len(t, links, 3)
	require.Equal(t, &EntityLink{ID: NumericID(1), ChildType: team, ChildID: "team-a", ParentType: customer, ParentID: "cust-a", Primary: true}, links[0], "links in creation order")
	require.Equal(t, "team:team-b", EntityLinkChild(links[2]))
	require.Equal(t, "customer:cust-b", EntityLinkParent(links[2]))
	byID, err := EntityLinksByID(ctx, db, []string{NumericID(2), NumericID(99), "not-a-number"})
	require.NoError(t, err)
	require.Len(t, byID, 1)
	require.Equal(t, "team-b", byID[0].ChildID)

	intoAlpha, err := EntityLinksByParents(ctx, db, []string{EntityKey(customer, "cust-a")})
	require.NoError(t, err)
	childIDs := make([]string, 0, len(intoAlpha))
	for _, l := range intoAlpha {
		childIDs = append(childIDs, l.ChildID)
	}
	require.ElementsMatch(t, []string{"team-a", "team-b"}, childIDs, "a customer's teams")
	ofBilling, err := EntityLinksByChildren(ctx, db, []string{EntityKey(team, "team-b")})
	require.NoError(t, err)
	require.Len(t, ofBilling, 2, "a team placed in two customers")
}

// TestEntityTypesReadTheSeededTypes checks that the migration's built-in types are read by page and
// by slug, with what customers contain.
func TestEntityTypesReadTheSeededTypes(t *testing.T) {
	ctx := context.Background()
	db := newProviderDB(t, nil).DB()
	types, next, err := EntityTypesPage(ctx, db, "", 10)
	require.NoError(t, err)
	require.Empty(t, next)
	slugs := make([]string, 0, len(types))
	for _, et := range types {
		slugs = append(slugs, EntityTypeSlug(et))
	}
	require.Equal(t, []string{tables.EntityTypeCustomer, tables.EntityTypeTeam}, slugs)
	require.Equal(t, []string{tables.EntityTypeTeam}, types[0].MemberTypes)
	require.True(t, types[0].BuiltIn)
	require.Empty(t, types[1].MemberTypes)

	got, err := EntityTypesBySlug(ctx, db, []string{tables.EntityTypeTeam, "missing"})
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, tables.EntityAttachmentUsers, got[0].Attachment)
}

// createdAt sets a budget's creation time and returns it.
func createdAt(b *tables.TableBudget, at time.Time) *tables.TableBudget {
	b.CreatedAt = at
	return b
}
