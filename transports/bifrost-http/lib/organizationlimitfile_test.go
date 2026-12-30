package lib

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

// These tests state what the limits config.json gives teams and customers become over starts. Where such a
// limit is stored is known to storedOrganizationLimits and editOrganizationLimits alone.

// storedOrganizationLimits returns the caps stored for each team and customer, by owner, as storedLimits
// writes them.
func storedOrganizationLimits(t *testing.T, config *Config) map[string][]string {
	t.Helper()
	db := config.ConfigStore.DB()
	out := map[string][]string{}
	add := func(owner string, budgets []tables.TableBudget, rateLimit *tables.TableRateLimit) {
		caps := []string{}
		for _, b := range budgets {
			caps = append(caps, fmt.Sprintf("%s %v/%s used %v", b.ID, b.MaxLimit, b.ResetDuration, b.CurrentUsage))
		}
		if rateLimit != nil {
			caps = append(caps, fmt.Sprintf("%s %d tokens/%s used %d", rateLimit.ID, *rateLimit.TokenMaxLimit, *rateLimit.TokenResetDuration, rateLimit.TokenCurrentUsage))
		}
		slices.Sort(caps)
		out[owner] = caps
	}
	var teams []tables.TableTeam
	require.NoError(t, db.Preload("Budgets").Preload("RateLimit").Find(&teams).Error)
	for _, team := range teams {
		add("team "+team.ID, team.Budgets, team.RateLimit)
	}
	var customers []tables.TableCustomer
	require.NoError(t, db.Preload("Budgets").Preload("RateLimit").Find(&customers).Error)
	for _, customer := range customers {
		add("customer "+customer.ID, customer.Budgets, customer.RateLimit)
	}
	return out
}

// organizationFileText is the governance section of a file that limits two teams and two customers to cap dollars
// and cap tokens, in each way a file can: team ml and customer globex list their budgets themselves, customer
// acme names one with budget_id, and team web is named by one. budgets says how ml and globex state theirs:
// "listed", "empty", or "left out". suffix is added to every owner's name.
func organizationFileText(cap int, budgets, suffix string) string {
	inline := func(id string) string {
		switch budgets {
		case "listed":
			return fmt.Sprintf(`"budgets": [{"id": "%[1]s-day", "max_limit": %[2]d, "reset_duration": "1d"}, {"id": "%[1]s-month", "max_limit": %[2]d, "reset_duration": "1M"}],`, id, cap)
		case "empty":
			return `"budgets": [],`
		}
		return ""
	}
	return fmt.Sprintf(`{
	"budgets": [
		{"id": "web-budget", "max_limit": %[1]d, "reset_duration": "1M", "team_id": "web"},
		{"id": "acme-budget", "max_limit": %[1]d, "reset_duration": "1M"}
	],
	"rate_limits": [
		{"id": "ml-rate", "token_max_limit": %[1]d, "token_reset_duration": "1h"},
		{"id": "globex-rate", "token_max_limit": %[1]d, "token_reset_duration": "1h"}
	],
	"customers": [
		{"id": "acme", "name": "acme%[2]s", "budget_id": "acme-budget"},
		{"id": "globex", "name": "globex%[2]s", %[4]s "rate_limit_id": "globex-rate"}
	],
	"teams": [
		{"id": "ml", "name": "ml%[2]s", "customer_id": "acme", %[3]s "rate_limit_id": "ml-rate"},
		{"id": "web", "name": "web%[2]s"}
	]
}`, cap, suffix, inline("ml"), inline("globex"))
}

// organizationLimits is what a start leaves stored: the caps of the budgets ml lists, of those globex lists and
// of every other row of the file, and what the dashboard added. A cap of zero is none, and leaves the budgets out.
func organizationLimits(ml, globex, listed int, dashboard map[string]string) map[string][]string {
	own := func(id string, cap int) []string {
		rate := fmt.Sprintf("%s-rate %d tokens/1h used 4", id, listed)
		if cap == 0 {
			return []string{rate}
		}
		return []string{fmt.Sprintf("%s-day %d/1d used 3", id, cap), fmt.Sprintf("%s-month %d/1M used 3", id, cap), rate}
	}
	limits := map[string][]string{
		"team ml": own("ml", ml), "customer globex": own("globex", globex),
		"team web": {fmt.Sprintf("web-budget %d/1M used 3", listed)}, "customer acme": {fmt.Sprintf("acme-budget %d/1M used 3", listed)},
	}
	for owner, cap := range dashboard {
		limits[owner] = append(limits[owner], cap)
		slices.Sort(limits[owner])
	}
	return limits
}

// editOrganizationLimits does what the dashboard does to a file's limits: every cap set to 50, and a second
// cost cap for team web and customer acme that the file never declares.
func editOrganizationLimits(t *testing.T, config *Config) {
	t.Helper()
	ctx, db := context.Background(), config.ConfigStore.DB()
	require.NoError(t, db.Model(&tables.TableBudget{}).Where("1 = 1").UpdateColumn("max_limit", 50).Error)
	require.NoError(t, db.Model(&tables.TableRateLimit{}).Where("1 = 1").UpdateColumn("token_max_limit", 50).Error)
	require.NoError(t, config.ConfigStore.CreateBudget(ctx, &tables.TableBudget{ID: "added-to-web", MaxLimit: 7, ResetDuration: "1d", TeamID: schemas.Ptr("web")}))
	require.NoError(t, config.ConfigStore.CreateBudget(ctx, &tables.TableBudget{ID: "added-to-acme", MaxLimit: 7, ResetDuration: "1d", CustomerID: schemas.Ptr("acme")}))
}

// What the limits a file gives teams and customers become over starts, in both modes. A start keeps the usage
// of every cap the file still names, and a second start on the same file changes nothing.
//
// With source_of_truth config.json a limit the file does not name goes and one it names is set to the file's
// cap, but for the budgets a team lists itself: those are made when missing and not edited after. Otherwise a
// row is applied when it changed in the file since the last start. The budgets a customer lists are read again
// when the rest of its entry changed, and then replace all it has; those a team lists are only ever added.
func TestTeamAndCustomerLimitsInAFileFollowItAcrossStarts(t *testing.T) {
	initTestLogger()
	const onAcme, onWeb = "added-to-acme 7/1d used 0", "added-to-web 7/1d used 0"
	both := map[string]string{"customer acme": onAcme, "team web": onWeb}
	webOnly := map[string]string{"team web": onWeb}
	for _, tc := range []struct {
		name string
		// file is started on after two starts on the original file and a dashboard edit.
		file             string
		split, fileIsLaw map[string][]string
		// unstated is an owner whose limit the split mode case says nothing about.
		unstated string
	}{
		{"the file as it was", organizationFileText(10, "listed", ""),
			organizationLimits(50, 50, 50, both), organizationLimits(50, 10, 10, nil), ""},
		{"every cap changed, the owners' entries otherwise as they were", organizationFileText(20, "listed", ""),
			organizationLimits(50, 50, 20, both), organizationLimits(50, 20, 20, nil), "customer acme"},
		{"every cap and the owners' entries changed", organizationFileText(20, "listed", "-2"),
			organizationLimits(50, 20, 20, webOnly), organizationLimits(50, 20, 20, nil), ""},
		{"the owners' budgets left out", organizationFileText(10, "left out", "-2"),
			organizationLimits(50, 0, 50, webOnly), organizationLimits(0, 0, 10, nil), ""},
		{"the owners' budgets empty", organizationFileText(10, "empty", "-2"),
			organizationLimits(50, 0, 50, webOnly), organizationLimits(0, 0, 10, nil), ""},
		{"every section left out", `{}`,
			organizationLimits(50, 50, 50, both), organizationLimits(50, 50, 50, both), ""},
		{"every section empty", `{"budgets": [], "rate_limits": [], "customers": [], "teams": []}`,
			organizationLimits(50, 50, 50, both), map[string][]string{}, ""},
	} {
		for mode, want := range map[string]map[string][]string{"": tc.split, SourceOfTruthConfigJSON: tc.fileIsLaw} {
			t.Run("source_of_truth="+mode+"/"+tc.name, func(t *testing.T) {
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				start := func(file string, then func(*testing.T, *Config)) map[string][]string {
					var limits map[string][]string
					f.start(file, func(config *Config) {
						limits = storedOrganizationLimits(t, config)
						if then != nil {
							then(t, config)
						}
					})
					return limits
				}
				original := organizationFileText(10, "listed", "")
				start(original, useLimits)
				require.Equal(t, organizationLimits(10, 10, 10, nil), start(original, editOrganizationLimits), "the same file again")
				got := start(tc.file, nil)
				require.Equal(t, got, start(tc.file, nil), "started again on the same file")
				if tc.unstated != "" && mode == "" {
					delete(got, tc.unstated)
					delete(want, tc.unstated)
				}
				require.Equal(t, want, got)
			})
		}
	}
}
