package lib

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// club is a kind of owner a build adds, as its row and as its entry in config.json. Note is a field only the build knows.
type club struct {
	ID              string               `gorm:"primaryKey" json:"id"`
	Name            string               `gorm:"uniqueIndex" json:"name"`
	CalendarAligned bool                 `json:"calendar_aligned"`
	Note            string               `json:"note"`
	Budgets         []tables.TableBudget `gorm:"-" json:"budgets"`
	BudgetID        *string              `gorm:"-" json:"budget_id"`
	RateLimitID     *string              `gorm:"-" json:"rate_limit_id"`
	ConfigHash      string               `json:"-"`
}

// clubFile starts a gateway of a build that adds clubs to config.json.
type clubFile struct {
	limitFile
	writes   []string              // what the build was asked to save in the last start, in order
	refusal  func(id string) error // what its save of a club returns
	governor func(id string) (string, error)
}

// newClubFile makes a clubFile for one mode of source_of_truth.
func newClubFile(t *testing.T, mode string) *clubFile {
	f := &clubFile{limitFile: limitFile{t: t, dir: createTempDir(t), sourceOfTruth: mode}}
	governance.RegisterLegacyLimitGuard(func(_ context.Context, _ *gorm.DB, kind, id string) (string, error) {
		if kind == "club" && f.governor != nil {
			return f.governor(id)
		}
		return "", nil
	})
	t.Cleanup(func() { governance.RegisterLegacyLimitGuard(nil) })
	return f
}

// start boots with these clubs and this governance section, as limitFile.start does.
func (f *clubFile) start(clubs, governance string, then func(*Config)) map[string][]string {
	f.t.Helper()
	f.writes = nil
	RegisterConfigStoreReadyHook(func(_ context.Context, config *Config) error {
		require.NoError(f.t, config.ConfigStore.DB().AutoMigrate(&club{}))
		RegisterLimitOwnerKinds(f.kind(clubs))
		return nil
	})
	defer RegisterConfigStoreReadyHook(nil)
	defer RegisterLimitOwnerKinds()
	return f.limitFile.start("{"+governance+"}", then)
}

// kind is the kind of the clubs, with the entries of this JSON list.
func (f *clubFile) kind(entries string) LimitOwnerKind {
	var clubs []club
	require.NoError(f.t, json.Unmarshal([]byte("["+entries+"]"), &clubs))
	byID, out := map[string]club{}, []configstore.RegisteredOwner{}
	for _, c := range clubs {
		text, err := json.Marshal(c)
		require.NoError(f.t, err)
		if _, twice := byID[c.ID]; !twice {
			byID[c.ID] = c
		}
		out = append(out, configstore.RegisteredOwner{ID: c.ID, Name: c.Name, CalendarAligned: c.CalendarAligned, Budgets: c.Budgets,
			BudgetID: c.BudgetID, RateLimitID: c.RateLimitID, ConfigHash: string(text)})
	}
	return LimitOwnerKind{
		Scope: "club", Noun: "club", Table: "clubs", Entries: out,
		Budget: func(b *tables.TableBudget) **string { return &b.BusinessUnitID },
		Write: func(ctx context.Context, tx *gorm.DB, id string, how LimitOwnerWrite) error {
			c := byID[id]
			c.ConfigHash = how.ConfigHash
			write := "update " + id
			if how.New {
				write = "create " + id
			}
			if how.KeepsLimits {
				write += ", keeps its limits"
			}
			f.writes = append(f.writes, write)
			var err error
			switch {
			case how.New:
				err = tx.WithContext(ctx).Create(&c).Error
			case how.KeepsLimits:
				err = tx.WithContext(ctx).Omit("calendar_aligned").Save(&c).Error
			default:
				err = tx.WithContext(ctx).Save(&c).Error
			}
			if err == nil && f.refusal != nil {
				err = f.refusal(id)
			}
			return err
		},
	}
}

// aboutClubs are those of lines that say something of a club.
func aboutClubs(lines []string) (out []string) {
	for _, line := range lines {
		if strings.Contains(line, "club") {
			out = append(out, line)
		}
	}
	return out
}

// clubRows reads each club as "name note", with "calendar" when it is aligned and "again" when the next start applies its
// entry again.
func clubRows(t *testing.T, config *Config) map[string]string {
	t.Helper()
	var rows []club
	require.NoError(t, config.ConfigStore.DB().Find(&rows).Error)
	out := map[string]string{}
	for _, c := range rows {
		out[c.ID] = strings.TrimSpace(c.Name + " " + c.Note)
		if c.CalendarAligned {
			out[c.ID] += " calendar"
		}
		if c.ConfigHash == "" {
			out[c.ID] += " again"
		}
	}
	return out
}

// clubsWithLimits are the parts of a file whose chess club has a budget and a rate limit config.json lists and one its own
// entry states, each cap at listed or own.
func clubsWithLimits(listed, own int, note string) (clubs, governance string) {
	return fmt.Sprintf(`{"id": "chess", "name": "Chess", "note": %q, "budgets": [{"id": "own", "max_limit": %d, "reset_duration": "1d"}], "budget_id": "listed", "rate_limit_id": "rate"}`, note, own),
		fmt.Sprintf(`"budgets": [{"id": "listed", "max_limit": %[1]d, "reset_duration": "1M"}], "rate_limits": [{"id": "rate", "token_max_limit": %[1]d, "token_reset_duration": "1h"}]`, listed)
}

// TestAKindABuildAddsHasTheLimitsOfTheFile follows the limits of a club across starts: they are what the entry states and
// what it names of governance.budgets and governance.rate_limits, keep their usage when a cap changes, and stay when the
// file no longer has the club, whose removal is the build's.
func TestAKindABuildAddsHasTheLimitsOfTheFile(t *testing.T) {
	caps := func(listed, own, cost, tokens int) map[string][]string {
		return map[string][]string{"chess: *": {
			fmt.Sprintf("listed %d/1M used %d", listed, cost), fmt.Sprintf("own %d/1d used %d", own, cost), fmt.Sprintf("rate %d tokens/1h used %d", listed, tokens)}}
	}
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		t.Run("source_of_truth="+mode, func(t *testing.T) {
			log := initTestLogger()
			f := newClubFile(t, mode)
			created, updated, again := []string{"create chess"}, []string{"update chess"}, []string(nil)
			if mode != "" {
				created, updated = []string{"create chess"}, []string{"update chess"}
				again = updated
			}

			clubs, governance := clubsWithLimits(100, 10, "")
			require.Equal(t, caps(100, 10, 0, 0), f.start(clubs, governance, func(config *Config) {
				require.Len(t, config.GovernanceFileSync.RegisteredOwners, 1)
				require.Equal(t, "chess", config.GovernanceFileSync.RegisteredOwners[0].ID)
				useLimits(t, config)
			}))
			require.Equal(t, created, f.writes)
			require.NotContains(t, strings.Join(log.Warnings(), " "), "no owner has", "a club has what its entry names")

			require.Equal(t, caps(100, 10, 3, 4), f.start(clubs, governance, func(config *Config) {
				require.Len(t, config.GovernanceFileSync.RegisteredOwners, len(again))
			}))
			require.Equal(t, again, f.writes, "the file as it was")

			clubs, governance = clubsWithLimits(100, 20, "plays on Mondays")
			require.Equal(t, caps(100, 20, 3, 4), f.start(clubs, governance, func(config *Config) {
				require.Equal(t, map[string]string{"chess": "Chess plays on Mondays"}, clubRows(t, config))
			}))
			require.Equal(t, updated, f.writes)

			_, governance = clubsWithLimits(200, 20, "")
			require.Equal(t, caps(200, 20, 3, 4), f.start(clubs, governance, nil), "a listed cap changed, the entry did not")
			_, governance = clubsWithLimits(300, 20, "")
			require.Equal(t, caps(300, 20, 3, 4), f.start("", governance, nil), "a listed cap changed, and there is no entry")
			require.Empty(t, f.writes)
			require.Equal(t, caps(300, 20, 3, 4), f.start("", `"budgets": [], "rate_limits": []`, nil), "nothing left of it")

			require.Equal(t, map[string][]string{"chess: *": {"own 20/1d used 3"}},
				f.start(`{"id": "chess", "name": "Chess", "budgets": [{"id": "own", "max_limit": 20, "reset_duration": "1d"}]}`, "", nil), "the entry names less")
			require.Empty(t, f.start(`{"id": "chess", "name": "Chess"}`, "", nil), "the entry states nothing")
			require.Empty(t, log.Fatals())
			require.Empty(t, aboutClubs(log.Warnings()))
			require.Empty(t, aboutClubs(log.Errors()))
		})
	}
}

// TestAWrongEntryOfAKindABuildAddsIsSkipped checks that an entry that cannot be applied leaves its owner as it is stored,
// or makes none, with one warning that names it and what is wrong, while the entries beside it are applied. The next start
// tries it again.
func TestAWrongEntryOfAKindABuildAddsIsSkipped(t *testing.T) {
	const good, stored = `{"id": "go", "name": "Go", "budgets": [{"id": "b", "max_limit": 5, "reset_duration": "1d"}]}`, `{"id": "chess", "name": "Chess", "budgets": [{"id": "own", "max_limit": 10, "reset_duration": "1d"}]}`
	long := strings.Repeat("x", 256)
	for _, tc := range []struct{ name, entry, warning string }{
		{"no ID", `{"name": "Bridge"}`, `a club ("Bridge") is skipped, because it has no ID`},
		{"no name", `{"id": "chess"}`, `club "chess" ("") is skipped and stays as it is stored, because it has no name`},
		{"a second entry", `{"id": "go", "name": "Baduk"}`, `config.json has club "go" twice, and the second entry is skipped`},
		{"a budget there is none of", `{"id": "chess", "name": "Chess!", "budget_id": "gone"}`, `club "chess" ("Chess!") is skipped and stays as it is stored, because budget "gone", which it names, does not exist`},
		{"a rate limit there is none of", `{"id": "bridge", "name": "Bridge", "rate_limit_id": "gone"}`, `club "bridge" ("Bridge") is skipped, because rate limit "gone", which it names, does not exist`},
		{"an empty rate limit ID", `{"id": "chess", "name": "Chess!", "rate_limit_id": ""}`, `club "chess" ("Chess!") is skipped and stays as it is stored, because rate limit "", which it names, does not exist`},
		{"a cap below zero", `{"id": "chess", "name": "Chess", "budgets": [{"id": "own", "max_limit": -1, "reset_duration": "1d"}]}`, `club "chess" ("Chess") is skipped and stays as it is stored, because its budget "own": `},
		{"a period that is none", `{"id": "chess", "name": "Chess", "budgets": [{"id": "own", "max_limit": 1, "reset_duration": "soon"}]}`, `club "chess" ("Chess") is skipped and stays as it is stored, because its budget "own": `},
		{"an ID too long for a budget", `{"id": "chess", "name": "Chess", "budgets": [{"id": "` + long + `", "max_limit": 1, "reset_duration": "1d"}]}`, `is longer than 255 characters`},
		{"the name of another", `{"id": "chess", "name": "Go"}`, `club "chess" ("Go") is skipped and stays as it is stored, because `},
		{"a new one with the name of another", `{"id": "bridge", "name": "Go", "budgets": [{"id": "c", "max_limit": 5, "reset_duration": "1d"}]}`, `club "bridge" ("Go") is skipped, because `},
	} {
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			t.Run(tc.name+"/source_of_truth="+mode, func(t *testing.T) {
				initTestLogger()
				f := newClubFile(t, mode)
				f.start(stored, "", func(config *Config) { useLimits(t, config) })
				for i := range 2 {
					log := initTestLogger()
					want := map[string][]string{"chess: *": {"own 10/1d used 3"}, "go: *": {"b 5/1d used 0"}}
					require.Equal(t, want, f.start(good+","+tc.entry, "", func(config *Config) {
						require.Equal(t, map[string]string{"chess": "Chess", "go": "Go"}, clubRows(t, config))
					}), "start %d", i+1)
					warnings := aboutClubs(log.Warnings())
					require.Len(t, warnings, 1)
					require.Contains(t, warnings[0], tc.warning)
					require.Empty(t, log.Fatals())
					require.Empty(t, aboutClubs(log.Errors()))
				}
			})
		}
	}
}

// TestABudgetWithoutAnIDOfAKindABuildAddsIsLeftOut checks that the rest of its entry is applied.
func TestABudgetWithoutAnIDOfAKindABuildAddsIsLeftOut(t *testing.T) {
	log := initTestLogger()
	f := newClubFile(t, "")
	require.Equal(t, map[string][]string{"chess: *": {"own 10/1d used 0"}}, f.start(
		`{"id": "chess", "name": "Chess", "budgets": [{"max_limit": 5, "reset_duration": "1M"}, {"id": "own", "max_limit": 10, "reset_duration": "1d"}]}`, "", nil))
	require.Equal(t, []string{`config.json: a budget of club "chess" on "1M" is left out, because it has no ID`}, aboutClubs(log.Warnings()))
	require.Empty(t, log.Fatals())
}

// TestAnEntryThatNamesABudgetOfASkippedOneStarts checks a club that names a budget only a skipped club states: it gets no
// budget from it, and the gateway starts.
func TestAnEntryThatNamesABudgetOfASkippedOneStarts(t *testing.T) {
	const budget = `"budgets": [{"id": "b", "max_limit": 5, "reset_duration": "1d"}]`
	for _, tc := range []struct{ name, skipped string }{
		{"skipped before the save", `{"id": "chess", ` + budget + `}`},
		{"refused by the save", `{"id": "chess", "name": "Taken", ` + budget + `}`},
	} {
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			t.Run(tc.name+"/source_of_truth="+mode, func(t *testing.T) {
				initTestLogger()
				f := newClubFile(t, mode)
				for i := range 2 {
					log := initTestLogger()
					require.Empty(t, f.start(`{"id": "other", "name": "Taken"},`+tc.skipped+`,{"id": "go", "name": "Go", "budget_id": "b"}`, "", func(config *Config) {
						require.Equal(t, map[string]string{"other": "Taken", "go": "Go"}, clubRows(t, config))
					}), "start %d", i+1)
					require.Empty(t, log.Fatals())
					if i == 0 {
						require.Contains(t, strings.Join(aboutClubs(append(log.Warnings(), log.Errors()...)), "\n"), `budget "b"`)
					}
				}
			})
		}
	}
}

// TestWhoHasABudgetThatAKindABuildAddsStates checks a budget that two owners state: the first of two clubs has it, and a
// team, customer or key before a club. Every start says so and gives the same answer.
func TestWhoHasABudgetThatAKindABuildAddsStates(t *testing.T) {
	const chess, bridge, listed = `{"id": "chess", "name": "Chess", "budget_id": "b"}`, `{"id": "bridge", "name": "Bridge", "budget_id": "b"}`, `"budgets": [{"id": "b", "max_limit": 10, "reset_duration": "1d"}]`
	for _, tc := range []struct{ name, clubs, governance, owner, loser string }{
		{"two clubs", chess + "," + bridge, listed, "chess: *", "club bridge"},
		{"two clubs the other way round", bridge + "," + chess, listed, "bridge: *", "club chess"},
		{"a club and a team", chess, `"teams": [{"id": "t", "name": "t"}], "budgets": [{"id": "b", "max_limit": 10, "reset_duration": "1d", "team_id": "t"}]`, "t: *", "club chess"},
		{"a club and a customer", chess, listed + `, "customers": [{"id": "c", "name": "c", "budget_id": "b"}]`, "c: *", "club chess"},
		{"a club and a key", chess, `"virtual_keys": [{"id": "k", "name": "k", "value": "sk-bf-k", "budgets": [{"id": "b", "max_limit": 10, "reset_duration": "1d"}]}]`, "k: *", "club chess"},
	} {
		for _, mode := range []string{"", SourceOfTruthConfigJSON} {
			t.Run(tc.name+"/source_of_truth="+mode, func(t *testing.T) {
				f := newClubFile(t, mode)
				used := 0
				for range 3 {
					log := initTestLogger()
					require.Equal(t, map[string][]string{tc.owner: {fmt.Sprintf("b 10/1d used %d", used)}}, f.start(tc.clubs, tc.governance, func(config *Config) {
						if used == 0 {
							useLimits(t, config)
						}
					}))
					require.Empty(t, log.Fatals())
					require.Contains(t, strings.Join(log.Errors(), "\n"), tc.loser+" has no budget from it")
					used = 3
				}
			})
		}
	}
}

// TestALimitGoesToTheOwnerTheFileNames moves a budget and a rate limit between a club and the other owners by what
// config.json says of each, over three starts: from the first one on the new owner has them, with nothing used, and the old
// one does not, also when the file named both before.
func TestALimitGoesToTheOwnerTheFileNames(t *testing.T) {
	// party is an owner by its entry with the limits and without. row is what the budget in governance.budgets has to name it,
	// and stated is whether its entry states the budget itself instead.
	type party struct {
		name, section, place, with, without, row string
		stated                                   bool
	}
	const budget = `"id": "b", "max_limit": 10, "reset_duration": "1d"`
	entry := func(text string) func(limits string) string {
		return func(limits string) string { return "{" + text + limits + "}" }
	}
	chess, team, customer := entry(`"id": "chess", "name": "Chess"`), entry(`"id": "t", "name": "t"`), entry(`"id": "c", "name": "c"`)
	key, model := entry(`"id": "k", "name": "k", "value": "sk-bf-k"`), entry(`"id": "m", "model_name": "gpt-4o"`)
	const rate = `, "rate_limit_id": "r"`
	clubs := []party{
		{name: "club", place: "chess: *", with: chess(`, "budget_id": "b"` + rate), without: chess("")},
		{name: "club stating it", place: "chess: *", with: chess(`, "budgets": [{` + budget + `}]` + rate), without: chess(""), stated: true},
	}
	others := []party{
		{name: "team", section: "teams", place: "t: *", with: team(rate), without: team(""), row: `, "team_id": "t"`},
		{name: "customer", section: "customers", place: "c: *", with: customer(rate), without: customer(""), row: `, "customer_id": "c"`},
		{name: "customer naming it", section: "customers", place: "c: *", with: customer(`, "budget_id": "b"` + rate), without: customer("")},
		{name: "key", section: "virtual_keys", place: "k: *", with: key(rate), without: key(""), row: `, "virtual_key_id": "k"`},
		{name: "model", section: "model_configs", place: "gpt-4o", with: model(`, "budget_ids": ["b"]` + rate), without: model("")},
	}
	// file has the club and the other owner, one or both with the limits.
	file := func(club, other party, clubHas, otherHas bool) (string, string) {
		clubs, entry, row, listed := club.without, other.without, "", true
		if clubHas {
			clubs, listed = club.with, !club.stated
		}
		if otherHas {
			entry, row, listed = other.with, other.row, true
		}
		budgets := ""
		if listed {
			budgets = "{" + budget + row + "}"
		}
		return clubs, fmt.Sprintf(`"budgets": [%s], "rate_limits": [{"id": "r", "token_max_limit": 10, "token_reset_duration": "1h"}], %q: [%s]`, budgets, other.section, entry)
	}
	for _, mode := range []string{"", SourceOfTruthConfigJSON} {
		for _, club := range clubs {
			for _, other := range others {
				for _, way := range []struct {
					name              string
					clubHad, otherHad bool // in the file before
					clubHas, otherHas bool // and now
				}{{"to the club", false, true, true, false}, {"to the club, named by both before", true, true, true, false}, {"from the club", true, false, false, true}} {
					t.Run(fmt.Sprintf("source_of_truth=%s/%s and %s/%s", mode, club.name, other.name, way.name), func(t *testing.T) {
						log, f := initTestLogger(), newClubFile(t, mode)
						clubs, governance := file(club, other, way.clubHad, way.otherHad)
						had, has := club.place, other.place
						if way.otherHad {
							had, has = other.place, club.place
						}
						require.Equal(t, map[string][]string{had: {"b 10/1d used 0", "r 10 tokens/1h used 0"}}, f.start(clubs, governance, func(config *Config) { useLimits(t, config) }))
						want := map[string][]string{has: {"b 10/1d used 0", "r 10 tokens/1h used 0"}}
						clubs, governance = file(club, other, way.clubHas, way.otherHas)
						for start := range 3 {
							require.Equal(t, want, f.start(clubs, governance, nil), "start %d", start+1)
						}
						require.Empty(t, log.Fatals())
					})
				}
			}
		}
	}
}

// TestAnAccessProfileAndTheFileOverAKindABuildAdds checks which of the two funds a club. Unless the file decides, a club
// under a profile gets the rest of its entry but no limits, and keeps its calendar switch; one whose profile could not be
// looked up has its entry applied again at the next start. A file that decides gives it its limits, and the build is told.
func TestAnAccessProfileAndTheFileOverAKindABuildAdds(t *testing.T) {
	const plain, funded = `{"id": "chess", "name": "Chess"}`, `{"id": "chess", "name": "Chess", "note": "plays", "calendar_aligned": true, "budgets": [{"id": "own", "max_limit": 10, "reset_duration": "1d"}]}`
	const refused = `config.json declares limits for club chess, which is governed by access profile "Gold"`
	run := func(t *testing.T, mode string, governor func(string) (string, error)) (*clubFile, *testLogger, map[string][]string, map[string]string) {
		log := initTestLogger()
		f := newClubFile(t, mode)
		f.start(plain, "", nil)
		f.governor = governor
		var rows map[string]string
		limits := f.start(funded, "", func(config *Config) { rows = clubRows(t, config) })
		require.Empty(t, log.Fatals())
		return f, log, limits, rows
	}
	gold := func(string) (string, error) { return "Gold", nil }

	t.Run("the database has a say", func(t *testing.T) {
		f, log, limits, rows := run(t, "", gold)
		require.Empty(t, limits)
		require.Equal(t, map[string]string{"chess": "Chess plays"}, rows)
		require.Equal(t, []string{"update chess, keeps its limits"}, f.writes)
		warnings := aboutClubs(log.Warnings())
		require.Len(t, warnings, 1)
		require.Contains(t, warnings[0], refused)
		require.Empty(t, f.start(funded, "", nil))
		require.Empty(t, f.writes, "the entry did not change")
	})
	t.Run("the lookup fails", func(t *testing.T) {
		f, log, limits, rows := run(t, "", func(string) (string, error) { return "", errors.New("no answer") })
		require.Empty(t, limits)
		require.Equal(t, map[string]string{"chess": "Chess plays again"}, rows)
		require.Len(t, aboutClubs(log.Errors()), 1)
		require.Contains(t, aboutClubs(log.Errors())[0], "no answer")
		f.governor = nil
		require.Equal(t, map[string][]string{"chess: *": {"own 10/1d used 0"}}, f.start(funded, "", func(config *Config) {
			require.Equal(t, map[string]string{"chess": "Chess plays calendar"}, clubRows(t, config))
		}))
	})
	t.Run("the file decides", func(t *testing.T) {
		f, log, limits, rows := run(t, SourceOfTruthConfigJSON, gold)
		require.Equal(t, map[string][]string{"chess: *": {"own 10/1d used 0"}}, limits)
		require.Equal(t, map[string]string{"chess": "Chess plays calendar"}, rows)
		require.Equal(t, []string{"update chess"}, f.writes)
		require.Empty(t, aboutClubs(log.Warnings()))
	})
}

// TestAFailedSaveOfAKindABuildAddsStopsTheStart checks that an error the entry is not to blame for writes nothing of the
// governance section and is what the start says.
func TestAFailedSaveOfAKindABuildAddsStopsTheStart(t *testing.T) {
	log := initTestLogger()
	f := newClubFile(t, "")
	f.refusal = func(string) error { return errors.New("connection lost") }
	clubs, governance := clubsWithLimits(100, 10, "")
	require.Empty(t, f.start(clubs, governance+`, "teams": [{"id": "t", "name": "t"}]`, func(config *Config) {
		require.Empty(t, clubRows(t, config))
		var teams int64
		require.NoError(t, config.ConfigStore.DB().Model(&tables.TableTeam{}).Count(&teams).Error)
		require.Zero(t, teams)
	}))
	require.Equal(t, []string{`failed to sync governance config: failed to save club "chess": connection lost`}, log.Fatals())
}

// TestAClubGoneWhileItsEntryIsSavedIsTriedAgain checks that the sync starts over when the build finds no row to update.
func TestAClubGoneWhileItsEntryIsSavedIsTriedAgain(t *testing.T) {
	log := initTestLogger()
	f := newClubFile(t, "")
	attempts := 0
	f.refusal = func(id string) error {
		if attempts++; attempts == 1 {
			return configstore.ErrNotFound
		}
		return nil
	}
	clubs, governance := clubsWithLimits(100, 10, "")
	require.Len(t, f.start(clubs, governance, nil)["chess: *"], 3)
	require.Equal(t, []string{"create chess", "create chess"}, f.writes)
	require.Empty(t, log.Fatals())
}
