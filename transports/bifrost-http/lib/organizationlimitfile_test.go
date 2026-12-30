package lib

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// These tests state what the limits config.json gives teams and customers become over starts. Where such a
// limit is stored is known to storedOrganizationLimits and editOrganizationLimits alone.

// storedOrganizationLimits returns the caps stored for each team and customer, by owner, as storedLimits
// writes them. A rate limit is shown without its ID, which is the limit's and not the one the file gives it.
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
			caps = append(caps, fmt.Sprintf("%d tokens/%s used %d", *rateLimit.TokenMaxLimit, *rateLimit.TokenResetDuration, rateLimit.TokenCurrentUsage))
		}
		slices.Sort(caps)
		out[owner] = caps
	}
	var teams []tables.TableTeam
	require.NoError(t, db.Find(&teams).Error)
	require.NoError(t, configstore.ShowTeamLimits(context.Background(), db, teams))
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
		rate := fmt.Sprintf("%d tokens/1h used 4", listed)
		if cap == 0 {
			return []string{rate}
		}
		return []string{rate, fmt.Sprintf("%s-day %d/1d used 3", id, cap), fmt.Sprintf("%s-month %d/1M used 3", id, cap)}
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
	require.NoError(t, db.Model(&tables.TableLimitWindow{}).Where("max_cost IS NOT NULL").UpdateColumn("max_cost", 50).Error)
	require.NoError(t, db.Model(&tables.TableLimitWindow{}).Where("max_tokens IS NOT NULL").UpdateColumn("max_tokens", 50).Error)
	var web tables.TableLimit
	require.NoError(t, db.Where("scope = ? AND scope_id = ?", tables.LimitScopeTeam, "web").First(&web).Error)
	require.NoError(t, db.Create(&tables.TableLimitWindow{ID: "added-to-web", LimitID: web.ID, ResetPeriod: "1d", MaxCost: schemas.Ptr(7.0)}).Error)
	require.NoError(t, config.ConfigStore.CreateBudget(ctx, &tables.TableBudget{ID: "added-to-acme", MaxLimit: 7, ResetDuration: "1d", CustomerID: schemas.Ptr("acme")}))
}

// asBeforeTheUpgrade puts the limits of teams and keys back into the budgets and rate limits they were before they
// had windows, as a version without windows left them, and has the next start convert them again. What an entry of the file
// stated itself has no hash there.
func asBeforeTheUpgrade(t *testing.T, config *Config) {
	t.Helper()
	require.NoError(t, config.ConfigStore.DB().Transaction(func(tx *gorm.DB) error {
		tx = tx.Session(&gorm.Session{SkipHooks: true})
		scopes := map[string]string{tables.LimitScopeTeam: "convert_team_limits", tables.ModelConfigScopeVirtualKey: "convert_virtual_key_model_configs_to_limits"}
		for scope, migration := range scopes {
			var limits []tables.TableLimit
			require.NoError(t, tx.Where("scope = ?", scope).Find(&limits).Error)
			for _, limit := range limits {
				budget, rateLimit, hasRateLimit := tables.TableBudget{}, tables.TableRateLimit{ID: "old-" + limit.ID}, false
				var owner any = &tables.TableTeam{}
				switch scope {
				case tables.LimitScopeTeam:
					budget.TeamID = limit.ScopeID
				case tables.ModelConfigScopeVirtualKey:
					config := tables.TableModelConfig{ID: "old-" + limit.ID, ModelName: limit.Model, Provider: limit.Provider, Scope: scope, ScopeID: limit.ScopeID}
					require.NoError(t, tx.Omit(clause.Associations).Create(&config).Error)
					budget.ModelConfigID, owner = &config.ID, &config
				}
				var rows []tables.TableLimitV2Row
				require.NoError(t, tx.Where("limit_id = ?", limit.ID).Find(&rows).Error)
				hashOf := func(kind, id string) (hash string) {
					for _, row := range rows {
						if row.Kind == kind && (row.V2ID == id || id == "") && row.ConfigHash != nil {
							hash = *row.ConfigHash
						}
					}
					return hash
				}
				for _, row := range rows {
					if row.Kind == tables.V2KindRateLimit {
						rateLimit.ID, rateLimit.ConfigHash = row.V2ID, hashOf(row.Kind, row.V2ID)
					}
				}
				var windows []tables.TableLimitWindow
				require.NoError(t, tx.Where("limit_id = ?", limit.ID).Find(&windows).Error)
				for _, w := range windows {
					var used tables.TableLimitCounter
					require.NoError(t, tx.Where("window_id = ?", w.ID).Limit(1).Find(&used).Error)
					opened := w.CreatedAt
					if used.WindowStart != nil {
						opened = *used.WindowStart
					}
					if w.MaxCost != nil {
						budget.ID, budget.MaxLimit, budget.ResetDuration = w.ID, *w.MaxCost, w.ResetPeriod
						budget.CurrentUsage, budget.LastReset, budget.ConfigHash = used.Cost, opened, hashOf(tables.V2KindBudget, w.ID)
						require.NoError(t, tx.Omit(clause.Associations).Create(&budget).Error)
					}
					if w.MaxTokens != nil {
						hasRateLimit = true
						rateLimit.TokenMaxLimit, rateLimit.TokenResetDuration = w.MaxTokens, &w.ResetPeriod
						rateLimit.TokenCurrentUsage, rateLimit.TokenLastReset = used.Tokens, opened
					}
					require.NoError(t, tx.Where("window_id = ?", w.ID).Delete(&tables.TableLimitCounter{}).Error)
				}
				if hasRateLimit {
					require.NoError(t, tx.Omit(clause.Associations).Create(&rateLimit).Error)
					id := *limit.ScopeID
					if budget.ModelConfigID != nil {
						id = *budget.ModelConfigID
					}
					require.NoError(t, tx.Model(owner).Where("id = ?", id).UpdateColumn("rate_limit_id", rateLimit.ID).Error)
				}
			}
			require.NoError(t, tx.Where("scope = ?", scope).Delete(&tables.TableLimit{}).Error)
			require.EqualValues(t, 1, tx.Table("migrations").Where("id = ?", migration).Delete(map[string]any{}).RowsAffected)
		}
		var left int64
		require.NoError(t, tx.Model(&tables.TableLimitWindow{}).Count(&left).Error)
		require.Zero(t, left, "a window without a limit")
		return nil
	}))
}

// What the limits a file gives teams and customers become over starts, in both modes. A start keeps the usage
// of every cap the file still names, and a second start on the same file changes nothing.
//
// With source_of_truth config.json a limit the file does not name goes and one it names is set to the file's
// cap, but for the budgets a team lists itself: those are made when missing and not edited after. Otherwise a
// row is applied when it changed in the file since the last start. The budgets a customer lists are read again
// when the rest of its entry changed, and then replace all it has; those a team lists are only ever added.
//
// All of it holds too when the start on the edited file is the one that upgrades a database without windows.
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
			for _, upgraded := range []bool{false, true} {
				t.Run(fmt.Sprintf("source_of_truth=%s/upgraded=%t/%s", mode, upgraded, tc.name), func(t *testing.T) {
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
					require.Equal(t, organizationLimits(10, 10, 10, nil), start(original, func(t *testing.T, config *Config) {
						editOrganizationLimits(t, config)
						if upgraded {
							asBeforeTheUpgrade(t, config)
						}
					}), "the same file again")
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
}

// An edit of one budget in the file, on a database this version made and on one the start upgrades. The budget keeps its ID and
// its usage while it stays with its owner, whatever else of the entry changes, and starts at zero with another one, which keeps
// the budget it has. The rate limits beside it stay as they are, and a second start on the file changes nothing.
func TestAnEditOfAnOwnersBudgetInTheFile(t *testing.T) {
	initTestLogger()
	type budget struct {
		id, owner, period string
		cap               int
	}
	file := func(kind, way, suffix string, budgets ...budget) string {
		var listed, entries []string
		for _, owner := range []string{"one", "two"} {
			own, stated := []string{}, ""
			for _, b := range budgets {
				text := fmt.Sprintf(`{"id": "%s", "max_limit": %d, "reset_duration": "%s"`, b.id, b.cap, b.period)
				switch {
				case b.owner != owner:
				case way == "in the entry":
					own = append(own, text+"}")
				default:
					listed = append(listed, text+fmt.Sprintf(`, "%s_id": "%s"}`, kind, owner))
				}
			}
			if way == "in the entry" {
				stated = `"budgets": [` + strings.Join(own, ", ") + `], `
			}
			entries = append(entries, fmt.Sprintf(`{"id": "%[1]s", "name": "%[1]s%[2]s", %[3]s"rate_limit_id": "rate-%[1]s"}`, owner, suffix, stated))
		}
		return `{"budgets": [` + strings.Join(listed, ", ") + `], "rate_limits": [{"id": "rate-one", "token_max_limit": 10, "token_reset_duration": "1h"}, {"id": "rate-two", "token_max_limit": 10, "token_reset_duration": "1h"}], "` + kind + `s": [` + strings.Join(entries, ", ") + `]}`
	}
	b, other := budget{"b", "one", "1M", 10}, budget{"other", "two", "1d", 30}
	for _, way := range []struct {
		kind, name string
		onlyMade   bool   // a stored budget keeps its cap and period
		inSplit    string // what a budget that is given to another owner does without source_of_truth
	}{
		{"team", "in the entry", true, "moves"},
		{"team", "listed for the owner", false, "stays"},
	} {
		for _, edit := range []struct {
			name string
			b    budget
			more []budget
		}{
			{"nothing of the budget", b, nil},
			{"cap", budget{"b", "one", "1M", 20}, nil},
			{"period", budget{"b", "one", "1d", 10}, nil},
			{"owner", budget{"b", "two", "1M", 10}, nil},
			{"owner, which has one", budget{"b", "two", "1M", 10}, []budget{other}},
		} {
			for _, mode := range []string{"", SourceOfTruthConfigJSON} {
				for _, upgraded := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%s/%s/source_of_truth=%s/upgraded=%t", way.kind, way.name, edit.name, mode, upgraded), func(t *testing.T) {
						const rate = "10 tokens/1h used 4"
						one, two := []string{rate}, []string{rate}
						if len(edit.more) > 0 {
							two = append(two, "other 30/1d used 3")
						}
						moves := edit.b.owner != b.owner
						switch {
						case !moves && way.onlyMade, moves && mode == "" && way.inSplit == "stays":
							one = append(one, "b 10/1M used 3")
						case !moves:
							one = append(one, fmt.Sprintf("b %d/%s used 3", edit.b.cap, edit.b.period))
						case mode != "" || way.inSplit == "moves":
							two = append(two, "b 10/1M used 0")
						}
						slices.Sort(one)
						slices.Sort(two)
						want := map[string][]string{way.kind + " one": one, way.kind + " two": two}

						f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
						log := initTestLogger()
						f.start(file(way.kind, way.name, "", append([]budget{b}, edit.more...)...), func(config *Config) {
							useLimits(t, config)
							if upgraded {
								asBeforeTheUpgrade(t, config)
							}
						})
						for start := range 2 {
							f.start(file(way.kind, way.name, " renamed", append([]budget{edit.b}, edit.more...)...), func(config *Config) {
								require.Equal(t, want, storedOrganizationLimits(t, config), "start %d on the edited file", start+1)
							})
							require.Empty(t, log.fatals)
						}
					})
				}
			}
		}
	}
}

// A budget the file moves between a key and a team goes to its new owner from zero, beside the one that owner has,
// on a database this version made and on one the start upgrades.
func TestABudgetMovesBetweenOwnersInTheFile(t *testing.T) {
	initTestLogger()
	const b, other = `{"id": "b", "max_limit": 10, "reset_duration": "1M"}`, `{"id": "other", "max_limit": 30, "reset_duration": "1d"}`
	kinds := []string{"virtual_key", "team"}
	file := func(budgets map[string]string) string {
		var sections []string
		for _, kind := range kinds {
			value := ""
			if kind == "virtual_key" {
				value = `"value": "sk-bf-ci", `
			}
			sections = append(sections, fmt.Sprintf(`"%[1]ss": [{"id": "%[1]s", "name": "%[1]s", %[2]s"budgets": [%[3]s]}]`, kind, value, budgets[kind]))
		}
		return `{` + strings.Join(sections, ", ") + `}`
	}
	for _, from := range kinds {
		for _, to := range kinds {
			if from == to {
				continue
			}
			for _, has := range []bool{false, true} {
				for _, mode := range []string{"", SourceOfTruthConfigJSON} {
					for _, upgraded := range []bool{false, true} {
						t.Run(fmt.Sprintf("%s to %s/has one=%t/source_of_truth=%s/upgraded=%t", from, to, has, mode, upgraded), func(t *testing.T) {
							before, after, want := map[string]string{from: b}, map[string]string{to: b}, []string{"b 10/1M used 0"}
							if has {
								before[to], after[to] = other, other+", "+b
								want = append(want, "other 30/1d used 3")
							}
							f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
							log := initTestLogger()
							f.start(file(before), func(config *Config) {
								useLimits(t, config)
								if upgraded {
									asBeforeTheUpgrade(t, config)
								}
							})
							for start := range 2 {
								f.start(file(after), func(config *Config) {
									require.Empty(t, log.fatals)
									require.Equal(t, map[string][]string{to + ": *": want}, storedLimits(t, config), "start %d on the edited file", start+1)
								})
							}
						})
					}
				}
			}
		}
	}
}

// An owner whose limits an access profile decides gets none from the file: not at the start that brings its entry, nor at a
// later one, when nothing in the file has changed any more. What the file states beside the limit it has stays out too, also
// when another owner has it, which keeps it.
func TestAFileNeverGivesAGovernedOwnerALimit(t *testing.T) {
	initTestLogger()
	const limited = `"budgets": [{"id": "own", "max_limit": 10, "reset_duration": "1M"}], "rate_limit_id": "r"`
	for _, tc := range []struct{ name, owner, before, after string }{
		{"team", "team ml", "", `"teams": [{"id": "ml", "name": "ml", ` + limited + `}]`},
		{"customer", "customer ml", "", `"customers": [{"id": "ml", "name": "ml", "budget_id": "b", "rate_limit_id": "r"}]`},
		{"virtual key", "ci: *", "", `"teams": [{"id": "ml", "name": "ml"}], "virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "team_id": "ml", ` + limited + `}]`},
		{"customer with a limit", "customer ml", `"customers": [{"id": "ml", "name": "ml", "budgets": [{"id": "own", "max_limit": 10, "reset_duration": "1d"}]}]`,
			`"customers": [{"id": "ml", "name": "ml", "budgets": [{"id": "own", "max_limit": 10, "reset_duration": "1d"}], "budget_id": "b", "rate_limit_id": "r"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &limitFile{t: t, dir: createTempDir(t)}
			want := []string{}
			if tc.before != "" {
				f.start(`{"budgets": [], "rate_limits": [], `+tc.before+`}`, nil)
				want = []string{"own 10/1d used 0"}
			}
			governs(t, "ml")
			file := `{"budgets": [{"id": "b", "max_limit": 20, "reset_duration": "1M"}], "rate_limits": [{"id": "r", "token_max_limit": 10, "token_reset_duration": "1h"}], ` + tc.after + `}`
			var first []string
			for start := range 3 {
				f.start(file, func(config *Config) {
					caps := append(storedOrganizationLimits(t, config)[tc.owner], storedLimits(t, config)[tc.owner]...)
					require.ElementsMatch(t, want, caps, "start %d", start+1)
					var rows, rateLimits []string
					require.NoError(t, config.ConfigStore.DB().Model(&tables.TableBudget{}).Order("id").Pluck("id", &rows).Error)
					require.NoError(t, config.ConfigStore.DB().Model(&tables.TableRateLimit{}).Order("id").Pluck("id", &rateLimits).Error)
					if rows = append(rows, rateLimits...); start == 0 {
						first = rows
					}
					require.Equal(t, first, rows, "start %d: the budgets and rate limits without an owner", start+1)
				})
			}
		})
	}
}

// A budget that the file takes from another team or key for a team whose limits an access profile decides stays where it
// is, at every start.
func TestAFileTakesNoBudgetForAGovernedOwner(t *testing.T) {
	const own, x = `{"id": "own", "max_limit": 5, "reset_duration": "1h"}`, `{"id": "x", "max_limit": 10, "reset_duration": "1d"}`
	for _, kind := range []string{"team"} {
		file := func(ml, web, key string) string {
			return fmt.Sprintf(`{"%ss": [{"id": "ml", "name": "ml", "budgets": [%s]}, {"id": "web", "name": "web", "budgets": [%s]}], "virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", "budgets": [%s]}]}`, kind, ml, web, key)
		}
		for name, before := range map[string]string{"of the same kind": file(own, x, ""), "a key": file(own, "", x)} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				initTestLogger()
				f := &limitFile{t: t, dir: createTempDir(t)}
				f.start(before, func(config *Config) { useLimits(t, config) })
				want := f.start(before, nil)
				require.Len(t, want, 2)
				governs(t, "ml")
				for start := range 3 {
					log := initTestLogger()
					require.Equal(t, want, f.start(file(own+", "+x, "", ""), nil), "start %d", start+1)
					require.Empty(t, log.fatals)
					if start == 0 { // the entry changed
						require.Contains(t, strings.Join(log.Warnings(), " "), "config.json declares limits for "+kind+" ml, which is governed by access profile")
					}
				}
			})
		}
	}
}

// A budget that a file gives to two owners goes to one of them, and an error in the log names both: of two kinds a key has
// it before a team and a team before a customer, of one kind the later entry, and the owner governance.budgets lists it for
// before one whose entry states it. A customer's own budget is a row, which refuses a second owner.
func TestABudgetOfTwoOwnersInAFile(t *testing.T) {
	initTestLogger()
	const inline = `"budgets": [{"id": "x", "max_limit": 10, "reset_duration": "1M"}]`
	acme, ml := `{"id": "acme", "name": "acme", `+inline+`}`, `{"id": "ml", "name": "ml", `+inline+`}`
	beta, ops := `{"id": "beta", "name": "beta", `+inline+`}`, `{"id": "ops", "name": "ops", `+inline+`}`
	named := `{"id": "acme", "name": "acme", "budget_id": "x"}`
	bare := func(id string) string { return fmt.Sprintf(`{"id": "%[1]s", "name": "%[1]s"}`, id) }
	keys := `"virtual_keys": [{"id": "ci", "name": "ci", "value": "sk-bf-ci", ` + inline + `}], `
	file := func(owner, customers, teams string) string {
		budgets := ""
		if owner != "" {
			budgets = `"budgets": [{"id": "x", "max_limit": 10, "reset_duration": "1M"` + strings.TrimPrefix(owner, "listed") + `}], `
		}
		return `{` + budgets + `"rate_limits": [], "customers": [` + customers + `], "teams": [` + teams + `]}`
	}
	for _, tc := range []struct{ name, before, file, refused, owner, without string }{
		{"two customers", "", file("", acme+", "+beta, ""), "a record with this id already exists", "", ""},
		{"a customer and a team", "", file("", acme, ml), "", "team ml", "customer acme"},
		{"two customers name it", "", file("listed", named+`, {"id": "beta", "name": "beta", "budget_id": "x"}`, ""), "budget x is already owned by another entity", "", ""},
		{"listed for a team and named by a customer", "", file(`listed, "team_id": "ml"`, named, bare("ml")), "", "team ml", "customer acme"},
		{"listed for a team and stated by another", "", file(`listed, "team_id": "ml"`, "", bare("ml")+", "+ops), "", "team ml", "team ops"},
		{"listed for a customer and stated by a team", "", file(`listed, "customer_id": "acme"`, bare("acme"), ml), "", "customer acme", "team ml"},
		{"a second customer", file("", acme+", "+bare("beta"), ""), file("", acme+", "+beta, ""), "a record with this id already exists", "", ""},
		{"a customer after a team", file("", bare("acme"), ml), file("", acme, ml), "", "team ml", "customer acme"},
		{"two teams", "", file("", "", ml+", "+ops), "", "team ops", "team ml"},
		{"a key and a team", "", strings.Replace(file("", "", ml), "{", "{"+keys, 1), "", "virtual_key ci", "team ml"},
	} {
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			t.Run(tc.name+"/source_of_truth="+mode, func(t *testing.T) {
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				if tc.before != "" {
					f.start(tc.before, nil)
				}
				log := initTestLogger()
				if tc.refused != "" {
					f.start(tc.file, nil)
					require.Contains(t, strings.Join(log.fatals, "; "), tc.refused)
					return
				}
				for range 3 {
					f.start(tc.file, func(config *Config) {
						for owner, caps := range storedOrganizationLimits(t, config) {
							want := []string{}
							if owner == tc.owner {
								want = []string{"x 10/1M used 0"}
							}
							require.Equal(t, want, caps, owner)
						}
					})
					require.Empty(t, log.fatals)
				}
				require.Contains(t, strings.Join(log.errors, "; "), fmt.Sprintf("config.json names budget %q for more than one owner: %s has it, and %s has no budget from it", "x", tc.owner, tc.without))
			})
		}
	}
}

// Where config.json decides alone, a budget of governance.budgets that names a team the file no longer has limits
// nobody. The gateway starts, now and later, and says in the log what is wrong with the file.
func TestABudgetThatNamesAnOwnerTheFileNoLongerHas(t *testing.T) {
	for _, kind := range []string{"team"} {
		t.Run(kind, func(t *testing.T) {
			file := func(owners string) string {
				return fmt.Sprintf(`{"budgets": [{"id": "x", "max_limit": 10, "reset_duration": "1M", "%[1]s_id": "gone"}], "%[1]ss": [{"id": "stays", "name": "stays"}%[2]s]}`, kind, owners)
			}
			initTestLogger()
			f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: SourceOfTruthConfigJSON}
			f.start(file(`, {"id": "gone", "name": "gone"}`), func(config *Config) {
				require.Equal(t, map[string][]string{kind + " stays": {}, kind + " gone": {"x 10/1M used 0"}}, storedOrganizationLimits(t, config))
			})
			for range 3 {
				log := initTestLogger()
				f.start(file(""), func(config *Config) {
					require.Equal(t, map[string][]string{kind + " stays": {}}, storedOrganizationLimits(t, config))
				})
				require.Empty(t, log.fatals)
				require.Contains(t, strings.Join(log.errors, "; "), fmt.Sprintf(`budget "x" names %s "gone"`, kind))
			}
		})
	}
}

// A rate limit two owners state themselves under one ID stays with the first of them, with the caps that one states.
func TestARateLimitOfTwoOwnersHasTheCapsOfTheOneThatKeepsIt(t *testing.T) {
	initTestLogger()
	entry := func(id string, tokens int) string {
		return fmt.Sprintf(`{"id": "%[1]s", "name": "%[1]s", "rate_limit": {"id": "x", "token_max_limit": %[2]d, "token_reset_duration": "1h"}}`, id, tokens)
	}
	for _, kind := range []string{"team"} {
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			t.Run(kind+"/source_of_truth="+mode, func(t *testing.T) {
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				for range 2 {
					f.start(`{"`+kind+`s": [`+entry("acme", 10)+", "+entry("beta", 20)+`]}`, func(config *Config) {
						require.Equal(t, map[string][]string{kind + " acme": {"10 tokens/1h used 0"}, kind + " beta": {}}, storedOrganizationLimits(t, config))
					})
				}
			})
		}
	}
}

// A budget a team lists itself, and the rate limit a team or a customer states itself, keep the caps they are stored with:
// the dashboard's edit stays through a start on an entry that changed, with other caps in it, in both modes. A budget a
// customer lists follows the file.
func TestCapsAnOwnerStatesItselfAreOnlyMade(t *testing.T) {
	initTestLogger()
	file := func(cap int, name string) string {
		return fmt.Sprintf(`{
	"budgets": [], "rate_limits": [],
	"customers": [{"id": "acme", "name": "%[2]s", "budgets": [{"id": "acme-budget", "max_limit": %[1]d, "reset_duration": "1M"}], "rate_limit": {"id": "acme-rate", "token_max_limit": %[1]d, "token_reset_duration": "1h"}}],
	"teams": [{"id": "ml", "name": "%[2]s", "budgets": [{"id": "ml-budget", "max_limit": %[1]d, "reset_duration": "1M"}], "rate_limit": {"id": "ml-rate", "token_max_limit": %[1]d, "token_reset_duration": "1h"}}]
}`, cap, name)
	}
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+mode, func(t *testing.T) {
			f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
			f.start(file(10, "first"), func(config *Config) {
				useLimits(t, config)
				db := config.ConfigStore.DB()
				require.NoError(t, db.Model(&tables.TableBudget{}).Where("1 = 1").UpdateColumn("max_limit", 50).Error)
				require.NoError(t, db.Model(&tables.TableRateLimit{}).Where("1 = 1").UpdateColumn("token_max_limit", 50).Error)
				require.NoError(t, db.Model(&tables.TableLimitWindow{}).Where("max_cost IS NOT NULL").UpdateColumn("max_cost", 50).Error)
				require.NoError(t, db.Model(&tables.TableLimitWindow{}).Where("max_tokens IS NOT NULL").UpdateColumn("max_tokens", 50).Error)
			})
			for range 2 {
				f.start(file(20, "second"), func(config *Config) {
					require.Equal(t, map[string][]string{
						"team ml": {"50 tokens/1h used 4", "ml-budget 50/1M used 3"}, "customer acme": {"50 tokens/1h used 4", "acme-budget 20/1M used 3"},
					}, storedOrganizationLimits(t, config))
				})
			}
		})
	}
}

// A start leaves the limit of a team whose limits an access profile decides as it is, whatever the file says about the
// budget and the rate limit it is made of: the caps, the usage and the rows an upgrade kept stay, and neither is stored
// a second time beside it. A listed rate limit does not name its owner, so only the stored limit tells whose it is.
// With source_of_truth config.json the file decides for every owner.
func TestAStartLeavesTheLimitOfAGovernedOwnerAlone(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	file := func(cap int) string {
		return fmt.Sprintf(`{
	"budgets": [{"id": "b", "max_limit": %[1]d, "reset_duration": "1M", "team_id": "ml"}],
	"rate_limits": [{"id": "r", "token_max_limit": %[1]d, "token_reset_duration": "1h"}],
	"teams": [{"id": "ml", "name": "ml %[1]d", "rate_limit_id": "r"}]
}`, cap)
	}
	for _, upgraded := range []bool{false, true} {
		t.Run(fmt.Sprintf("upgraded=%t", upgraded), func(t *testing.T) {
			f := &limitFile{t: t, dir: createTempDir(t)}
			f.start(file(10), func(config *Config) {
				if !upgraded {
					useLimits(t, config)
					return
				}
				db := config.ConfigStore.DB()
				require.NoError(t, config.ConfigStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
					return config.ConfigStore.DeleteOwnerLimits(ctx, tx, tables.LimitScopeTeam, "ml")
				}))
				require.NoError(t, db.Create(&tables.TableRateLimit{ID: "r", TokenMaxLimit: schemas.Ptr(int64(10)), TokenResetDuration: schemas.Ptr("1h"), TokenCurrentUsage: 4}).Error)
				require.NoError(t, db.Create(&tables.TableBudget{ID: "b", MaxLimit: 10, ResetDuration: "1M", CurrentUsage: 3, TeamID: schemas.Ptr("ml")}).Error)
				require.NoError(t, db.Model(&tables.TableTeam{}).Where("id = ?", "ml").UpdateColumn("rate_limit_id", "r").Error)
				require.NoError(t, configstore.ConvertV2Limits(ctx, db, logger, "convert_teams_again", tables.LimitScopeTeam, tables.TableTeam{}.TableName()))
			})
			governance.RegisterLegacyLimitGuard(func(_ context.Context, _ *gorm.DB, holderKind, holderID string) (string, error) {
				if holderKind == governance.LegacyLimitHolderTeam && holderID == "ml" {
					return "Engineering Baseline", nil
				}
				return "", nil
			})
			t.Cleanup(func() { governance.RegisterLegacyLimitGuard(nil) })
			kept := []string{}
			if upgraded {
				kept = []string{"b used 3", "r used 4"}
			}
			for range 2 { // the second start on a file changes nothing
				f.start(file(20), func(config *Config) {
					require.Equal(t, map[string][]string{"team ml": {"10 tokens/1h used 4", "b 10/1M used 3"}}, storedOrganizationLimits(t, config))
					db, rows := config.ConfigStore.DB(), []string{}
					var budgets []tables.TableBudget
					require.NoError(t, db.Find(&budgets).Error)
					for _, b := range budgets {
						rows = append(rows, fmt.Sprintf("%s used %v", b.ID, b.CurrentUsage))
					}
					var rateLimits []tables.TableRateLimit
					require.NoError(t, db.Find(&rateLimits).Error)
					for _, rl := range rateLimits {
						rows = append(rows, fmt.Sprintf("%s used %d", rl.ID, rl.TokenCurrentUsage))
					}
					require.Equal(t, kept, rows, "the rows beside the limit")
					var unheld int64
					require.NoError(t, configstore.WithoutKeptRateLimits(db.Model(&tables.TableRateLimit{})).Count(&unheld).Error)
					require.Zero(t, unheld, "the kept rate limit is still the team's")
				})
			}
		})
	}
}

// A budget of governance.budgets leaves a team once the start applies its row and the row no longer names the
// owner: always where config.json decides, otherwise when the row changed, which its owner alone is not. A budget the owner's
// entry states stays its own, whoever the row names. The rate limit beside it stays as it is.
func TestAListedBudgetThatNamesItsOwnerNoMore(t *testing.T) {
	const rate = "10 tokens/1h used 4"
	for _, kind := range []string{"team"} {
		listed := func(cap int, owner string) string {
			if owner != "" {
				owner = fmt.Sprintf(`, "%s_id": %q`, kind, owner)
			}
			return fmt.Sprintf(`{"id": "b", "max_limit": %d, "reset_duration": "1M"%s}`, cap, owner)
		}
		file := func(budget, name, entry string) string {
			return fmt.Sprintf(`{"budgets": [%s], "rate_limits": [{"id": "r", "token_max_limit": 10, "token_reset_duration": "1h"}], "%ss": [{"id": "acme", "name": %q, "rate_limit_id": "r"%s}]}`, budget, kind, name, entry)
		}
		stated := `, "budgets": [` + listed(10, "") + `]`
		for _, tc := range []struct {
			name, before, after string
			split, decides      []string // what stays by default, and where config.json decides
		}{
			{"only its owner changed", file(listed(10, "acme"), "acme", ""), file(listed(10, ""), "acme", ""), []string{rate, "b 10/1M used 3"}, []string{rate}},
			{"the name of the entry too", file(listed(10, "acme"), "acme", ""), file(listed(10, ""), "renamed", ""), []string{rate, "b 10/1M used 3"}, []string{rate}},
			{"its amount too", file(listed(10, "acme"), "acme", ""), file(listed(11, ""), "acme", ""), []string{rate}, []string{rate}},
			{"stated by the entry", file(listed(10, "acme"), "acme", stated), file(listed(10, ""), "acme", stated), []string{rate, "b 10/1M used 3"}, []string{rate, "b 10/1M used 3"}},
			{"stated by the entry, which it no longer is", file(listed(10, ""), "acme", stated), file(listed(10, ""), "acme", ""), []string{rate, "b 10/1M used 3"}, []string{rate}},
		} {
			for mode, want := range map[string][]string{"": tc.split, SourceOfTruthConfigJSON: tc.decides} {
				t.Run(fmt.Sprintf("%s/%s/source_of_truth=%s", kind, tc.name, mode), func(t *testing.T) {
					initTestLogger()
					f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
					f.start(tc.before, func(config *Config) { useLimits(t, config) })
					for start := range 2 {
						log := initTestLogger()
						f.start(tc.after, func(config *Config) {
							require.Equal(t, map[string][]string{kind + " acme": want}, storedOrganizationLimits(t, config), "start %d on the edited file", start+1)
						})
						require.Empty(t, log.fatals)
					}
				})
			}
		}
	}
}

// A budget that governance.budgets lists twice for a team has the cap of the last row.
func TestABudgetListedTwiceHasTheLastCap(t *testing.T) {
	for _, kind := range []string{"team"} {
		file := func(caps ...int) string {
			var rows []string
			for _, cap := range caps {
				rows = append(rows, fmt.Sprintf(`{"id": "b", "max_limit": %d, "reset_duration": "1M", "%s_id": "acme"}`, cap, kind))
			}
			return fmt.Sprintf(`{"budgets": [%s], "%ss": [{"id": "acme", "name": "acme"}]}`, strings.Join(rows, ", "), kind)
		}
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			t.Run(kind+"/source_of_truth="+mode, func(t *testing.T) {
				initTestLogger()
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				f.start(file(10), func(config *Config) { useLimits(t, config) })
				for start := range 2 {
					f.start(file(10, 77), func(config *Config) {
						require.Equal(t, map[string][]string{kind + " acme": {"b 77/1M used 3"}}, storedOrganizationLimits(t, config), "start %d with the second row", start+1)
					})
				}
			})
		}
	}
}

// TestARateLimitAnEntryStatesWithoutAnIDHoldsNobody checks that a rate limit the entry of a team states without an ID makes no
// limit and stops no start, and that the owner keeps the budget stated beside it.
func TestARateLimitAnEntryStatesWithoutAnIDHoldsNobody(t *testing.T) {
	for _, kind := range []string{"team"} {
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			t.Run(kind+"/source_of_truth="+mode, func(t *testing.T) {
				f := &limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}
				rateLimit := `"rate_limit": {"token_max_limit": 700, "token_reset_duration": "1h"}`
				for range 3 {
					log := initTestLogger()
					f.start(`{"`+kind+`s": [{"id": "o1", "name": "o1", `+rateLimit+`}, {"id": "o2", "name": "o2", "budgets": [{"id": "b", "max_limit": 5, "reset_duration": "1d"}], `+rateLimit+`}]}`, func(config *Config) {
						require.Equal(t, map[string][]string{kind + " o1": {}, kind + " o2": {"b 5/1d used 0"}}, storedOrganizationLimits(t, config))
					})
					require.Empty(t, log.fatals)
				}
			})
		}
	}
}

// A listed cap that no limit can have does not stop a start when only a team under an access profile would have it. A
// warning says that the file limits it for nothing. One that another owner has too stops the start.
func TestACapOfAnOwnerUnderAProfileStopsNoStart(t *testing.T) {
	for _, kind := range []string{"team"} {
		file := func(period string, tokens int, second string) string {
			return fmt.Sprintf(`{"budgets": [{"id": "b", "max_limit": 10, "reset_duration": %q, "%[2]s_id": "acme"}], "rate_limits": [{"id": "r", "token_max_limit": %[3]d, "token_reset_duration": "1h"}],
				"%[2]ss": [{"id": "acme", "name": "acme", "rate_limit_id": "r"}%[4]s]}`, period, kind, tokens, second)
		}
		for name, text := range map[string]string{"period": file("monthly", 1000, ""), "tokens": file("1d", 0, "")} {
			for _, before := range []string{file("1d", 1000, ""), fmt.Sprintf(`{"%ss": [{"id": "acme", "name": "acme"}]}`, kind)} {
				t.Run(fmt.Sprintf("%s/%s/with a limit=%t", kind, name, strings.Contains(before, `"b"`)), func(t *testing.T) {
					initTestLogger()
					f, want := &limitFile{t: t, dir: createTempDir(t)}, map[string][]string{}
					f.start(before, func(config *Config) { want = storedOrganizationLimits(t, config) })
					governs(t, "acme")
					for range 2 {
						log := initTestLogger()
						f.start(text, func(config *Config) { require.Equal(t, want, storedOrganizationLimits(t, config)) })
						if name == "tokens" && !strings.Contains(before, `"b"`) {
							require.NotEmpty(t, log.fatals, "a listed rate limit that is not stored is written whoever names it")
							continue
						}
						require.Empty(t, log.fatals)
						require.Contains(t, strings.Join(log.Warnings(), " "), "config.json declares limits for "+kind+" acme, which is governed by access profile")
					}
				})
			}
		}
		t.Run(kind+"/of another owner too", func(t *testing.T) {
			initTestLogger()
			f := &limitFile{t: t, dir: createTempDir(t)}
			f.start(file("1d", 1000, ""), nil)
			governs(t, "acme")
			log := initTestLogger()
			f.start(file("1d", 0, `, {"id": "beta", "name": "beta", "rate_limit_id": "r"}`), nil)
			require.NotEmpty(t, log.fatals)
		})
	}
}
